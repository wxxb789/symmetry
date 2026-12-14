package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

const (
	launchStopGrace = 10 * time.Second
	snapshotEnvVar  = "SYMMETRY_HARNESS_SNAPSHOT"
)

// runLaunch is the only supervised launch path. It binds one verified
// immutable bundle, one credential source, and one physical writer claim, then
// records a durable stop receipt before the Control release.
func runLaunch(ctx context.Context, args []string, stdout io.Writer) error {
	return runLaunchWithStreams(ctx, args, stdout, nil)
}

func runLaunchWithStreams(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("launch", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the worktree")
	runID := flags.String("run", "", "owning run id")
	session := flags.String("session", "", "owning harness session id")
	credentialSource := flags.String("credential", "", "credential source: team|local")
	credentialName := flags.String("credential-name", "", "team credential name for --credential team")
	claimID := flags.String("claim", "", "run claim id (team credential fence)")
	generation := flags.Int64("generation", 0, "run generation (team credential fence)")
	runtimeEpoch := flags.Int64("runtime-epoch", 0, "lease runtime epoch (team credential fence)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	argv := flags.Args()
	if *runID == "" || *session == "" {
		return errors.New("launch requires --run and --session")
	}
	if *claimID == "" || *generation <= 0 {
		return errors.New("launch requires the live run fence: --claim and --generation (>0)")
	}
	if len(argv) == 0 {
		return errors.New("launch requires the supervised command after --")
	}

	source, err := parseCredentialSource(*credentialSource)
	if err != nil {
		return err
	}

	runtime, err := openRuntime(ctx)
	if err != nil {
		return err
	}
	defer runtime.close()

	if source == harness.InstanceLocal && runtime.enrollment.InstanceKind == "automation" {
		return errors.New("instance_local credentials are not allowed for an automation instance")
	}

	summary, identity, err := summarizeWorktree(ctx, *path)
	if err != nil {
		return err
	}
	if _, err := registerWorktree(ctx, runtime, identity, summary); err != nil {
		return fmt.Errorf("register worktree for launch: %w", err)
	}

	// Acquire or reconcile the exclusive local writer lock. If an earlier
	// attempt left an `admitting` row because Control's claim ACK was lost
	// BEFORE StartTree was ever authorized, an exact retry of the same
	// `(worktree_id, run_id, session, claim_id, generation, runtime_epoch)`
	// reconciles the persisted launch_id against Control and atomically
	// CAS-es `admitting -> starting` so at most one caller ever wins the right
	// to invoke StartTree. Any `starting` or `started` row fails closed with
	// ErrLaunchAlreadyActive.
	generatedLaunchID := newLaunchIncarnationID()
	claimOpts := claimWriterOptions{
		LaunchID:           generatedLaunchID,
		ReceiptID:          "rcpt-" + generatedLaunchID,
		ClaimID:            *claimID,
		Generation:         *generation,
		RuntimeEpoch:       *runtimeEpoch,
		HasEpoch:           true,
		ReconcileAdmitting: true,
	}
	admittedLock, err := claimWriterWithOptions(ctx, runtime, identity.WorktreeID, *runID, *session, claimOpts)
	if err != nil {
		return err
	}
	launchID := admittedLock.LaunchID
	receiptID := admittedLock.ReceiptID
	if receiptID == "" {
		receiptID = "rcpt-" + launchID
	}

	var runEnvDataRoot string
	var runEnvSegments []string
	purgeRunEnv := func() error {
		if runEnvDataRoot != "" && len(runEnvSegments) > 0 {
			if err := harnesssync.PurgeRunEnvUnderRoot(runEnvDataRoot, runEnvSegments); err != nil {
				return fmt.Errorf("purge launch run-env %s: %w", strings.Join(runEnvSegments, "/"), err)
			}
		}
		return nil
	}

	// A claim taken for a launch that never started a process still needs a
	// durable proven-stop receipt before it may be released; otherwise the claim
	// could only be cleared by an operator flag, which a turn must never do.
	abort := func(cause error) error {
		purgeErr := purgeRunEnv()
		mechanism := stopMechanism()
		if mechanism == "" {
			return errors.Join(cause, purgeErr)
		}
		// Abort can follow a credential or bundle fetch that consumed the whole
		// launch deadline; the durable receipt must not inherit an expired one.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
		defer cancel()
		if err := runtime.store.RecordWorktreeRelease(cleanupCtx, state.WorktreeRelease{
			WorktreeID:     identity.WorktreeID,
			OwnerRunID:     *runID,
			OwnerSessionID: *session,
			LaunchID:       launchID,
			ReceiptID:      receiptID,
			ClaimID:        *claimID,
			Generation:     *generation,
			RuntimeEpoch:   *runtimeEpoch,
			OSMechanism:    mechanism,
			Pid:            0,
			ProvenAt:       utcNow(),
		}); err != nil {
			return errors.Join(cause, purgeErr, err)
		}
		if _, err := releaseWriter(cleanupCtx, runtime, identity.WorktreeID, *runID, *session); err != nil {
			return errors.Join(cause, purgeErr, err)
		}
		return errors.Join(cause, purgeErr)
	}

	secret, err := resolveRunCredential(ctx, runtime, source, *credentialName, control.RunFence{
		RunID:        *runID,
		ClaimID:      *claimID,
		Generation:   *generation,
		RuntimeEpoch: *runtimeEpoch,
	})
	if err != nil {
		return abort(err)
	}

	revision, engine, err := frozenRunBundle(ctx, runtime, *runID)
	if err != nil {
		return abort(err)
	}
	snapshot, err := engine.FreezeForRun(revision, runSnapshotDir(*runID, runtime.enrollment.Scope()))
	if err != nil {
		return abort(fmt.Errorf("freeze harness bundle for run %s: %w", *runID, err))
	}

	home, err := ensureRunHome(*runID, runtime.enrollment.Scope())
	if err != nil {
		return abort(err)
	}
	childEnv, err := supervise.BuildEnv(os.Environ(), supervise.EnvPolicy{
		CredentialSource: source,
		TeamSecret:       secret,
		RunHome:          home,
		Extra:            []string{snapshotEnvVar + "=" + snapshot},
	})
	if err != nil {
		return abort(err)
	}
	dataRoot, err := harnessDataRoot()
	if err != nil {
		return abort(err)
	}
	// Isolate every launch's projected run-env directory by
	// (scope, run_id, credential_source, launch_id) and purge it on
	// exit/abort/release so a team_credential launch can NEVER inherit
	// personal auth overlays (e.g. auth.json) from a prior instance_local launch.
	runEnvDataRoot = dataRoot
	runEnvSegments = []string{"run-env", runtime.enrollment.Scope(), *runID, string(source), launchID}
	childArgs := append([]string(nil), argv[1:]...)
	if source == harness.TeamCredential {
		nativeEnv, err := harnesssync.ProjectNativeConfigEnvUnderRoot(dataRoot, runEnvSegments, revision)
		if err != nil {
			return abort(fmt.Errorf("project native CLI config for run %s: %w", *runID, err))
		}
		if adapter, ok := registry.Default().ByExecutable(argv[0]); ok {
			childEnv = harness.MergeEnv(childEnv, adapter.ProjectEnvAliases(nativeEnv))
		}
		childEnv = harness.MergeEnv(childEnv, nativeEnv)
	} else {
		// In instance_local mode, keep personal OAuth roots intact AND bind
		// the frozen run bundle's approved config via each harness's
		// documented CLI flags/includes or auth-preserving overlay.
		binding, err := harnesssync.BindInstanceLocalRun(dataRoot, runEnvSegments, argv[0], revision, childEnv)
		if err != nil {
			return abort(fmt.Errorf("bind instance_local config for run %s: %w", *runID, err))
		}
		if len(binding.ExtraArgs) > 0 {
			childArgs = append(binding.ExtraArgs, childArgs...)
		}
		if len(binding.ExtraEnv) > 0 {
			childEnv = harness.MergeEnv(childEnv, binding.ExtraEnv)
		}
	}

	// P1-9: Persist the managed launch association BEFORE starting the child
	// process so a live collector (`serve`) never classifies early transcript
	// lines as local_adhoc. Fail cleanly via abort if persistence fails.
	if kind := inferLaunchHarnessKind(argv[0]); kind != "" {
		if err := runtime.store.RecordManagedLaunch(ctx, state.ManagedLaunch{
			RunID:           *runID,
			HarnessKind:     kind,
			NativeSessionID: *session,
			WorktreePath:    identity.Toplevel,
			ToplevelFSID:    identity.ToplevelFSID,
			GitDirFSID:      identity.GitDirFSID,
			CommonDirFSID:   identity.CommonDirFSID,
			LaunchedAt:      utcNow(),
		}); err != nil {
			return abort(fmt.Errorf("persist managed launch association: %w", err))
		}
	}

	stopReceipt := launchStopReceipt{
		runtime: runtime,
		base: state.WorktreeRelease{
			WorktreeID:     identity.WorktreeID,
			OwnerRunID:     *runID,
			OwnerSessionID: *session,
			LaunchID:       launchID,
			ReceiptID:      receiptID,
			ClaimID:        *claimID,
			Generation:     *generation,
			RuntimeEpoch:   *runtimeEpoch,
		},
		purge: purgeRunEnv,
	}
	stream := stderr != nil
	var stdoutSink, stderrSink supervise.Sink
	if stream {
		// Child output is untrusted: route both pipes through the resident
		// scrubbing boundary before any byte reaches the IPC response writer.
		// Status lines and scrubbed chunks share one writer lock so frames never
		// interleave.
		stdout = &lockedWriter{writer: stdout}
		stderr = &lockedWriter{writer: stderr}
		var sinkErr error
		stdoutSink, sinkErr = newScrubbedSink(runtime.boundary, stdout)
		if sinkErr != nil {
			return abort(sinkErr)
		}
		stderrSink, sinkErr = newScrubbedSink(runtime.boundary, stderr)
		if sinkErr != nil {
			return abort(sinkErr)
		}
	}
	outcome, runErr := supervise.Run(ctx, supervise.Plan{
		Command: supervise.Command{
			Path:      argv[0],
			Args:      childArgs,
			Dir:       identity.Toplevel,
			Env:       childEnv,
			Stream:    stream,
			Stdout:    stdoutSink,
			Stderr:    stderrSink,
			StopGrace: launchStopGrace,
		},
		Receipt: stopReceipt,
		OnStarted: func(startCtx context.Context, handle *supervise.Handle) error {
			_ = runtime.store.TransitionWorktreeLockLaunchState(startCtx, identity.WorktreeID, *runID, *session, launchID, state.LaunchStateStarting, state.LaunchStateStarted)
			_, err := fmt.Fprintf(stdout, "launched %s pid %d for run %s at %s\n", argv[0], handle.Pid(), *runID, snapshot)
			return err
		},
	})
	if !outcome.Proof.Proven {
		if outcome.Pid == 0 {
			// The child never existed: record the no-launch stop receipt and
			// release the claim instead of stranding the writer fence.
			return abort(runErr)
		}
		// Containment is unproven: the writer fence must stay in place.
		return runErr
	}
	if _, err := fmt.Fprintf(stdout, "supervised command exited: %v\n", outcome.ExitErr); err != nil {
		runErr = errors.Join(runErr, err)
	}
	return runErr
}

// lockedWriter serializes daemon status lines with scrubbed child chunks so
// one IPC frame writer never interleaves two concurrent producers.
type lockedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(p)
}

// newScrubbedSink streams one child output pipe through the resident scrubbing
// boundary. Resolved spans are emitted immediately; a credential split across
// arbitrary read boundaries is held until resolved, and the trailing buffered
// bytes are flushed on EOF (an unresolved open candidate is withheld instead of
// emitted raw).
func newScrubbedSink(boundary *egress.Boundary, out io.Writer) (supervise.Sink, error) {
	stream, err := boundary.NewStream()
	if err != nil {
		return nil, err
	}
	return supervise.SinkFunc(func(_ context.Context, reader io.Reader) error {
		buffer := make([]byte, 32<<10)
		for {
			n, readErr := reader.Read(buffer)
			if n > 0 {
				emitted, _, err := stream.Delta(buffer[:n])
				if err != nil {
					return err
				}
				if len(emitted) > 0 {
					if _, err := out.Write(emitted); err != nil {
						return err
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
		tail, _, err := stream.Close(false)
		if err != nil {
			return err
		}
		if len(tail) > 0 {
			_, err = out.Write(tail)
		}
		return err
	}), nil
}

// launchStopReceipt persists launch stop proof and releases the writer claim.
// Purge runs even when the remote release fails, because the claim's durable
// stop receipt is already journaled for replay.
type launchStopReceipt struct {
	runtime *daemonRuntime
	base    state.WorktreeRelease
	purge   func() error
}

// RecordStop implements supervise.Receipt.
func (receipt launchStopReceipt) RecordStop(ctx context.Context, proof proc.StopProof) error {
	release := receipt.base
	release.OSMechanism = proof.OSMechanism
	release.Pid = proof.Pid
	release.ProvenAt = utcNow()
	if err := receipt.runtime.store.RecordWorktreeRelease(ctx, release); err != nil {
		return errors.Join(err, receipt.purge())
	}
	purgeErr := receipt.purge()
	if _, err := releaseWriter(ctx, receipt.runtime, release.WorktreeID, release.OwnerRunID, release.OwnerSessionID); err != nil {
		return errors.Join(purgeErr, err)
	}
	return purgeErr
}

// purgeStaleLaunchRunEnv retries cleanup of any disposable launch run-env
// directory left behind after stop proof (both instance_local and
// team_credential subdirectories for the stopped launch incarnation).
func purgeStaleLaunchRunEnv(scope, runID, launchID string) error {
	if scope == "" || runID == "" || launchID == "" {
		return nil
	}
	dataRoot, err := harnessDataRoot()
	if err != nil {
		return err
	}
	var errs []error
	for _, source := range []harness.CredentialSource{harness.InstanceLocal, harness.TeamCredential} {
		if err := harnesssync.PurgeRunEnvUnderRoot(dataRoot, []string{"run-env", scope, runID, string(source), launchID}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// resolveRunCredential selects exactly one credential origin for a run and
// registers any team secret with the scrubbing boundary before launch, so no
// process output can echo it unscrubbed.
func resolveRunCredential(
	ctx context.Context,
	runtime *daemonRuntime,
	source harness.CredentialSource,
	name string,
	fence control.RunFence,
) (*harness.TeamSecret, error) {
	if source == harness.InstanceLocal {
		return nil, nil
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("team credentials require --credential-name")
	}
	if fence.RunID == "" || fence.ClaimID == "" || fence.Generation <= 0 {
		return nil, errors.New("team credentials require the live run fence: --claim and --generation")
	}

	credential, err := runtime.client.FetchTeamCredential(ctx, runtime.token, runtime.instanceID(), name, fence)
	if err != nil {
		return nil, err
	}
	secret, err := harness.NewTeamSecret(credential.ProviderKey, credential.Value)
	if err != nil {
		return nil, err
	}
	if err := runtime.registerTeamSecretForRun(fence.RunID, secret.ChildEnvValue()); err != nil {
		return nil, err
	}
	return &secret, nil
}

func inferLaunchHarnessKind(command string) string {
	adapter, ok := registry.Default().ByExecutable(command)
	if !ok {
		return ""
	}
	return string(adapter.Kind())
}

func stopMechanism() string {
	return proc.Mechanism()
}

func parseCredentialSource(value string) (harness.CredentialSource, error) {
	switch harness.CredentialSource(strings.TrimSpace(value)) {
	case harness.TeamCredential:
		return harness.TeamCredential, nil
	case harness.InstanceLocal:
		return harness.InstanceLocal, nil
	}
	return "", fmt.Errorf("launch requires --credential team|local, got %q", value)
}

// frozenRunBundle fetches the authoritative bundle revision bound to runID
// (`runs.bundle_revision_id`) from Control (falling back to cached copy by ID
// if already cached locally) and verifies its seal before freezing.
func frozenRunBundle(ctx context.Context, runtime *daemonRuntime, runID string) (harnesssync.BundleRevision, *harnesssync.Engine, error) {
	response, err := runtime.client.FetchHarnessBundleForRun(ctx, runtime.token, runtime.instanceID(), runID)
	if err != nil {
		return harnesssync.BundleRevision{}, nil, fmt.Errorf("fetch authoritative bundle for run %s: %w", runID, err)
	}
	if response == nil || response.Bundle == nil {
		return harnesssync.BundleRevision{}, nil, fmt.Errorf("run %s requires a published team harness bundle", runID)
	}
	revision, err := wireRevision(response.Bundle)
	if err != nil {
		return harnesssync.BundleRevision{}, nil, err
	}
	approvals, err := runtime.client.FetchHarnessApprovals(ctx, runtime.token, runtime.instanceID())
	if err != nil {
		return harnesssync.BundleRevision{}, nil, fmt.Errorf("fetch harness approvals for run %s: %w", runID, err)
	}
	if err := saveApprovals(ctx, runtime.store, approvals); err != nil {
		return harnesssync.BundleRevision{}, nil, err
	}
	engine, err := harnessEngine(ctx, runtime.store, runtime.enrollment, utcNow)
	if err != nil {
		return harnesssync.BundleRevision{}, nil, err
	}
	return revision, engine, nil
}

func newLaunchIncarnationID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("launch-%d", time.Now().UTC().UnixNano())
	}
	return "launch-" + hex.EncodeToString(raw[:])
}

// ensureRunHome creates the daemon-owned per-run home directory so team mode
// never reads the member's personal CLI state.
func ensureRunHome(runID, scope string) (string, error) {
	root, err := harnessDataRoot()
	if err != nil {
		return "", err
	}
	home := filepath.Join(root, "runs", scope, runID, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", fmt.Errorf("create run home: %w", err)
	}
	return home, nil
}

// runSnapshotDir is the per-run freeze target inside the enrollment namespace.
func runSnapshotDir(runID, scope string) string {
	root, err := harnessDataRoot()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "runs", scope, runID)
}
