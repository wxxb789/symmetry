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
	"runtime"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const (
	launchStopGrace = 10 * time.Second
	snapshotEnvVar  = "SYMMETRY_HARNESS_SNAPSHOT"
)

// runLaunch is the only supervised launch path. It binds one verified
// immutable bundle, one credential source, and one physical writer claim, then
// records a durable stop receipt before the Control release.
func runLaunch(ctx context.Context, args []string, stdout io.Writer) error {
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
	childEnv, err := harness.BuildChildEnv(source, secret, os.Environ(), home)
	if err != nil {
		return abort(err)
	}
	childEnv = append(childEnv, snapshotEnvVar+"="+snapshot)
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
		childEnv = append(childEnv, nativeEnv...)
		// OMP resolves PI_CONFIG_DIR and PI_CODING_AGENT_DIR; ensure team-mode
		// OMP launches receive the projected omp dir in PI_CODING_AGENT_DIR as
		// well when launching omp directly.
		if strings.EqualFold(strings.TrimSuffix(filepath.Base(argv[0]), filepath.Ext(argv[0])), "omp") {
			for _, entry := range nativeEnv {
				if k, v, ok := strings.Cut(entry, "="); ok && k == "PI_CONFIG_DIR" {
					childEnv = append(childEnv, "PI_CODING_AGENT_DIR="+v)
					break
				}
			}
		}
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
			childEnv = append(childEnv, binding.ExtraEnv...)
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

	tree, err := proc.StartTree(proc.Spec{Path: argv[0], Args: childArgs, Dir: identity.Toplevel, Env: childEnv})
	if err != nil {
		return abort(fmt.Errorf("start supervised command: %w", err))
	}
	// Best-effort advance `starting -> started` for observability; the lock is
	// already exclusively fenced at `starting`, and the child process is now
	// live so we MUST continue to wait and stop it cleanly.
	_ = runtime.store.TransitionWorktreeLockLaunchState(ctx, identity.WorktreeID, *runID, *session, launchID, state.LaunchStateStarting, state.LaunchStateStarted)
	// finishStopped owns the whole post-start containment path: stop and prove
	// the tree gone, persist the durable stop receipt, purge the disposable
	// run-env directory, and release the writer claim. cause carries any earlier
	// reporting error so containment still runs before the caller sees it.
	finishStopped := func(cause error) error {
		mechanism, err := proveStoppedTree(ctx, tree)
		if err != nil {
			// Containment is unproven: the writer fence must stay in place.
			return errors.Join(cause, err)
		}
		// tree.Wait may block for the whole turn, so the outer launch context can
		// already be past its 15-minute cap when the CLI exits. Persisting stop
		// proof and releasing the claim MUST NOT inherit that expired deadline:
		// without the receipt, releaseWriter can never clear the claim.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
		defer cancel()
		receipt := state.WorktreeRelease{
			WorktreeID:     identity.WorktreeID,
			OwnerRunID:     *runID,
			OwnerSessionID: *session,
			LaunchID:       launchID,
			ReceiptID:      receiptID,
			ClaimID:        *claimID,
			Generation:     *generation,
			RuntimeEpoch:   *runtimeEpoch,
			OSMechanism:    mechanism,
			Pid:            tree.Pid(),
			ProvenAt:       utcNow(),
		}
		if err := runtime.store.RecordWorktreeRelease(cleanupCtx, receipt); err != nil {
			return errors.Join(cause, err, purgeRunEnv())
		}
		purgeErr := purgeRunEnv()
		if _, err := releaseWriter(cleanupCtx, runtime, identity.WorktreeID, *runID, *session); err != nil {
			// The receipt is durable; replay with `symmetryd release`.
			return errors.Join(cause, purgeErr, err)
		}
		return errors.Join(cause, purgeErr)
	}

	if _, err := fmt.Fprintf(stdout, "launched %s pid %d for run %s at %s\n", argv[0], tree.Pid(), *runID, snapshot); err != nil {
		// Reporting failed after the child started. Never return without
		// containment: an unreported supervisor must not keep mutating the
		// checkout or retain the writer claim without stop proof.
		return finishStopped(err)
	}

	waitErr := tree.Wait()
	reportErr := func() error {
		_, err := fmt.Fprintf(stdout, "supervised command exited: %v\n", waitErr)
		return err
	}()
	// Even a failed exit report must still prove containment and record the
	// durable receipt for any surviving descendants.
	return finishStopped(reportErr)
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

// proveStoppedTree terminates whatever is left of the supervised tree and
// returns the platform mechanism that proves it is gone.
func proveStoppedTree(ctx context.Context, tree *proc.Tree) (string, error) {
	mechanism := stopMechanism()
	if mechanism == "" {
		return "", fmt.Errorf("no durable stop mechanism is available on %s", runtime.GOOS)
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
	defer cancel()
	if err := tree.Stop(stopCtx, launchStopGrace); err != nil {
		return "", fmt.Errorf("%w: %v", proc.ErrTreeStillRunning, err)
	}
	return mechanism, nil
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
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(command), filepath.Ext(command)))
	switch base {
	case "claude", "claude-code", "claude_code":
		return string(harness.ClaudeCode)
	case "codex":
		return "codex"
	case "omp":
		return "omp"
	case "pi":
		return "pi"
	case "omo":
		return "omo"
	case "opencode":
		return "opencode"
	case "dsh":
		return "dsh"
	case "antigravity":
		return "antigravity"
	default:
		return ""
	}
}

func stopMechanism() string {
	switch runtime.GOOS {
	case "windows":
		return "windows_job_object"
	case "linux":
		return "linux_process_group"
	}
	return ""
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
