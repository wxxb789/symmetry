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

	// Recover an ambiguous prior admission for the exact same run/session/fence
	// if a previous claim timed out after Control committed, reusing its exact
	// launch_id idempotently instead of minting a conflicting new launch_id.
	launchID := ""
	if existing, found, err := runtime.store.WorktreeLockFor(ctx, identity.WorktreeID); err == nil && found &&
		existing.OwnerRunID == *runID && existing.OwnerSessionID == *session &&
		existing.ClaimID == *claimID && existing.Generation == *generation &&
		existing.RuntimeEpoch == *runtimeEpoch && existing.LaunchID != "" {
		launchID = existing.LaunchID
	}
	if launchID == "" {
		launchID = newLaunchIncarnationID()
	}
	receiptID := newLaunchIncarnationID()
	claimOpts := claimWriterOptions{
		LaunchID:     launchID,
		ClaimID:      *claimID,
		Generation:   *generation,
		RuntimeEpoch: *runtimeEpoch,
		HasEpoch:     true,
	}
	if _, err := claimWriterWithOptions(ctx, runtime, identity.WorktreeID, *runID, *session, claimOpts); err != nil {
		return err
	}

	// A claim taken for a launch that never started a process still needs a
	// durable proven-stop receipt before it may be released; otherwise the claim
	// could only be cleared by an operator flag, which a turn must never do.
	abort := func(cause error) error {
		mechanism := stopMechanism()
		if mechanism == "" {
			return cause
		}
		if err := runtime.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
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
			return errors.Join(cause, err)
		}
		if _, err := releaseWriter(ctx, runtime, identity.WorktreeID, *runID, *session); err != nil {
			return errors.Join(cause, err)
		}
		return cause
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
	nativeEnv, err := projectNativeConfigEnv(snapshot, revision)
	if err != nil {
		return abort(fmt.Errorf("project native CLI config for run %s: %w", *runID, err))
	}
	childEnv = append(childEnv, snapshotEnvVar+"="+snapshot)
	childEnv = append(childEnv, nativeEnv...)

	tree, err := proc.StartTree(proc.Spec{Path: argv[0], Args: argv[1:], Dir: identity.Toplevel, Env: childEnv})
	if err != nil {
		return abort(fmt.Errorf("start supervised command: %w", err))
	}
	if _, err := fmt.Fprintf(stdout, "launched %s pid %d for run %s at %s\n", argv[0], tree.Pid(), *runID, snapshot); err != nil {
		return err
	}

	waitErr := tree.Wait()
	if _, err := fmt.Fprintf(stdout, "supervised command exited: %v\n", waitErr); err != nil {
		return err
	}

	mechanism, err := proveStoppedTree(ctx, tree)
	if err != nil {
		// Containment is unproven: the writer fence must stay in place.
		return err
	}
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
	if err := runtime.store.RecordWorktreeRelease(ctx, receipt); err != nil {
		return err
	}
	if _, err := releaseWriter(ctx, runtime, identity.WorktreeID, *runID, *session); err != nil {
		// The receipt is durable; replay with `symmetryd release`.
		return err
	}
	return nil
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
	if err := runtime.boundary.Register([]string{runtime.token, secret.ChildEnvValue()}); err != nil {
		return nil, err
	}
	return &secret, nil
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

// projectNativeConfigEnv projects the frozen run snapshot's artifacts into
// run-private native CLI config directories inside `<snapshot>/.native-config/`
// and returns the standard config environment variables so supported CLIs
// (`claude`, `codex`, `opencode`, `pi`, `omp`) consume the frozen run bundle
// natively instead of reading mutable host config.
func projectNativeConfigEnv(snapshot string, revision harnesssync.BundleRevision) ([]string, error) {
	nativeRoot := filepath.Join(snapshot, ".native-config")
	dirs := map[string]string{
		"CLAUDE_CONFIG_DIR":   filepath.Join(nativeRoot, "claude"),
		"CODEX_HOME":          filepath.Join(nativeRoot, "codex"),
		"OPENCODE_CONFIG_DIR": filepath.Join(nativeRoot, "opencode"),
		"PI_AGENT_DIR":        filepath.Join(nativeRoot, "pi"),
		"OMP_CONFIG_DIR":      filepath.Join(nativeRoot, "omp"),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create native config dir %s: %w", dir, err)
		}
	}
	for _, artifact := range revision.Artifacts {
		target := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(artifact.TargetPath), "~/"), "/")
		var destBase string
		var rel string
		switch {
		case strings.HasPrefix(target, ".claude/"):
			destBase = dirs["CLAUDE_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".claude/")
		case strings.HasPrefix(target, ".codex/"):
			destBase = dirs["CODEX_HOME"]
			rel = strings.TrimPrefix(target, ".codex/")
		case strings.HasPrefix(target, ".config/opencode/"):
			destBase = dirs["OPENCODE_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".config/opencode/")
		case strings.HasPrefix(target, ".opencode/"):
			destBase = dirs["OPENCODE_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".opencode/")
		case strings.HasPrefix(target, ".pi/"):
			destBase = dirs["PI_AGENT_DIR"]
			rel = strings.TrimPrefix(target, ".pi/")
		case strings.HasPrefix(target, ".omp/"):
			destBase = dirs["OMP_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".omp/")
		case strings.HasPrefix(target, ".agents/"):
			// Shared skills/agents directory: mirror into every supported native config dir.
			for _, dir := range dirs {
				if err := copyArtifactToNativeDir(dir, strings.TrimPrefix(target, ".agents/"), artifact); err != nil {
					return nil, err
				}
			}
			continue
		default:
			continue
		}
		if err := copyArtifactToNativeDir(destBase, rel, artifact); err != nil {
			return nil, err
		}
	}
	return []string{
		"CLAUDE_CONFIG_DIR=" + dirs["CLAUDE_CONFIG_DIR"],
		"CODEX_HOME=" + dirs["CODEX_HOME"],
		"OPENCODE_CONFIG_DIR=" + dirs["OPENCODE_CONFIG_DIR"],
		"PI_AGENT_DIR=" + dirs["PI_AGENT_DIR"],
		"OMP_CONFIG_DIR=" + dirs["OMP_CONFIG_DIR"],
	}, nil
}

func copyArtifactToNativeDir(baseDir, relTarget string, artifact harnesssync.Artifact) error {
	cleanRel := filepath.Clean(filepath.FromSlash(relTarget))
	if cleanRel == "." || strings.HasPrefix(cleanRel, "..") || filepath.IsAbs(cleanRel) {
		return nil
	}
	for _, file := range artifact.Files {
		dest := filepath.Join(baseDir, cleanRel)
		if len(artifact.Files) > 1 || strings.HasSuffix(artifact.TargetPath, "/") || artifact.Kind == harnesssync.ArtifactSkill {
			dest = filepath.Join(baseDir, cleanRel, filepath.FromSlash(file.Path))
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		mode := file.Mode & 0o777
		if mode == 0 {
			mode = 0o600
		}
		if err := os.WriteFile(dest, file.Content, mode); err != nil {
			return err
		}
	}
	return nil
}

// runSnapshotDir is the per-run freeze target inside the enrollment namespace.
func runSnapshotDir(runID, scope string) string {
	root, err := harnessDataRoot()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "runs", scope, runID)
}
