package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// startWorkroomLiveRelay creates and connects a real live Workroom relay+sink+client
// bound to the active turn so `abort`, `steer`, `approve_tool`, quarantine evictions,
// and live Diff updates all flow through ONE shared sink/consumer map (P1-01, P1-06, P1-08, P2-09).
func startWorkroomLiveRelay(
	parentCtx context.Context,
	rt *daemonRuntime,
	workroomID string,
	sink *workroomTimelineSink,
) (*workroom.Client, *workroom.Relay, func()) {
	relayCtx, cancel := context.WithCancel(parentCtx)
	relay := workroom.NewRelay(workroomID, rt.store, sink)
	if cursor, ok, err := rt.store.WorkroomCursor(parentCtx, workroomID); err == nil && ok {
		relay.Restore(cursor.AfterSeq, cursor.RedactionVersion)
	}
	dial := func(dialCtx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
		return ws.Dial(dialCtx, rawURL, protocols, headers)
	}
	client := workroom.NewClient(rt.enrollment.ControlURL, rt.token, workroomID, relay, dial)
	relay.SetTurnOutcomeCommandAcknowledger(client.AckCommandOutcomeForTurn)
	// P1-01: Restrict command admission strictly to runs owned by THIS live process!
	relay.SetCommandOwnershipChecker(sink.OwnsLiveRun)
	relay.SetCommandResultHandler(func(cmdCtx context.Context, cmd workroom.Command) (string, error) {
		return sink.DeliverCommand(cmdCtx, cmd)
	})
	relay.SetQuarantineHook(func(seq int64, redactedID string) {
		client.PurgeQuarantinedCommands(seq, redactedID)
		if err := sink.EvictQuarantinedArtifacts(seq, redactedID); err != nil {
			sink.mu.Lock()
			sink.evictionErr = errors.Join(sink.evictionErr, err)
			sink.mu.Unlock()
		}
	})
	// P1-06: Before executing any dequeued buffered command, re-verify against the
	// current durable cursor/tombstones (never executing a pre-redaction command!).
	relay.SetCommandVerifier(func(vCtx context.Context, cmd workroom.Command) error {
		if cmd.CoveredSeq != nil && *cmd.CoveredSeq > 0 {
			if q, qErr := rt.store.IsSequenceOrEventQuarantined(vCtx, workroomID, *cmd.CoveredSeq, ""); qErr != nil {
				return qErr
			} else if q {
				return fmt.Errorf("command %s references quarantined seq %d", cmd.ID, *cmd.CoveredSeq)
			}
		}
		if ids, idErr := rt.store.ListQuarantinedEventIDs(vCtx, workroomID); idErr != nil {
			return idErr
		} else if len(ids) > 0 && len(cmd.Payload) > 0 {
			raw := string(cmd.Payload)
			for _, id := range ids {
				if id != "" && strings.Contains(raw, id) {
					return fmt.Errorf("command %s references quarantined event %q", cmd.ID, id)
				}
			}
		}
		return nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(relayCtx)
	}()
	// P1-06: Wait briefly on the initial join/catch-up barrier so local redaction_version
	// and quarantine tombstones are synchronized before seed materialization or commands!
	joinCtx, cancelJoin := context.WithTimeout(parentCtx, 2*time.Second)
	_ = client.WaitInitialJoin(joinCtx)
	cancelJoin()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return client, relay, stop
}

// verifyAdmittedWorktreeIdentity confirms the resolved physical `--path` matches Control's
// admitted worktree identity BEFORE acquiring the local writer lock or starting any child
// process (P1-01).
func verifyAdmittedWorktreeIdentity(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	identity worktreeid.Identity,
) error {
	if admitted.LocalWorktreeID != "" && admitted.LocalWorktreeID != identity.WorktreeID {
		return fmt.Errorf("resolved physical worktree %q != Control admitted local_worktree_id %q", identity.WorktreeID, admitted.LocalWorktreeID)
	}
	if admitted.WorktreeID == "" {
		return nil
	}
	if admitted.LocalWorktreeID != "" {
		return nil
	}
	summary, _, err := summarizeWorktree(ctx, identity.Toplevel)
	if err != nil {
		return fmt.Errorf("summarize worktree for admission verification: %w", err)
	}
	regBody, err := json.Marshal(registrationBody{
		SchemaVersion:    "symmetry.v2.worktree_registration",
		InstanceID:       rt.instanceID(),
		WorktreeID:       identity.WorktreeID,
		GitDirFSID:       identity.GitDirFSID,
		ToplevelFSID:     identity.ToplevelFSID,
		GitCommonDirFSID: identity.CommonDirFSID,
		Toplevel:         identity.Toplevel,
		GitDir:           identity.GitDir,
		DisplayPath:      identity.Toplevel,
		ReadOnly:         &summary,
	})
	if err != nil {
		return err
	}
	scrubbed, err := rt.scrubStructured(regBody)
	if err != nil {
		return err
	}
	ack, err := rt.client.RegisterWorktree(ctx, rt.token, rt.instanceID(), identity.WorktreeID, scrubbed)
	if err != nil {
		return fmt.Errorf("verify physical worktree against admitted worktree %s: %w", admitted.WorktreeID, err)
	}
	if ack.WorktreeID != "" && ack.WorktreeID != admitted.WorktreeID {
		return fmt.Errorf("physical worktree %q maps to Control %q != admitted %q", identity.WorktreeID, ack.WorktreeID, admitted.WorktreeID)
	}
	if ack.LocalWorktreeID != "" && ack.LocalWorktreeID != identity.WorktreeID {
		return fmt.Errorf("Control local_worktree_id %q != physical %q", ack.LocalWorktreeID, identity.WorktreeID)
	}
	return nil
}

// verifyMaterializedSeedReceipt reads back the exact materialized `seed.json` from disk,
// verifies its SHA-256 equals Control's authoritative `expectedSHA` (when supplied), and
// emits the daemon/adapter-owned `SeedReceipt` bound to `(run_id, turn_id, seed_room_seq,
// seed_sha256)` (P1-03).
func verifyMaterializedSeedReceipt(seedPath, runID, turnID string, expectedSeq int64, expectedSHA string) (*control.SeedReceipt, string, error) {
	raw, err := os.ReadFile(seedPath)
	if err != nil {
		return nil, "", fmt.Errorf("read materialized seed %q: %w", seedPath, err)
	}
	sum := sha256.Sum256(raw)
	actualSHA := hex.EncodeToString(sum[:])
	if expectedSHA != "" && actualSHA != expectedSHA {
		return nil, "", fmt.Errorf("materialized seed digest %q != Control authoritative seed_sha256 %q", actualSHA, expectedSHA)
	}
	return &control.SeedReceipt{
		RunID:       runID,
		TurnID:      turnID,
		SeedRoomSeq: expectedSeq,
		SeedSHA256:  actualSHA,
	}, actualSHA, nil
}

// knownHarnessAdapter identifies a supported native harness binary whose CLI flags,
// seed input delivery, read-only sandbox policy, and structured stream framing are
// owned by the daemon (P1-03, P1-04, P1-11).
func knownHarnessAdapter(binaryPath string) (string, bool) {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(binaryPath), filepath.Ext(binaryPath)))
	switch base {
	case "codex":
		return "codex", true
	case "claude", "claude-code", "claude_code":
		return "claude", true
	case "pi":
		return "pi", true
	case "omp":
		return "omp", true
	case "opencode":
		return "opencode", true
	case "dsh":
		return "dsh", true
	default:
		return "", false
	}
}

// prepareNativeHarnessInvocation binds the verified canonical seed file into the
// native harness's own CLI prompt/input contract (and read-only sandbox flags when
// accessMode == "readonly") instead of relying on an unread env hint (P1-03, P1-04, P1-11).
// Returns `(args, adapterName, nativeSeedBound, steerMode, err)`.
func prepareNativeHarnessInvocation(argv []string, accessMode, liveWorktreeDir, execDir, seedFile string) ([]string, string, bool, string, error) {
	if len(argv) == 0 {
		return nil, "", false, "unsupported", errors.New("turn requires a non-empty command")
	}
	if accessMode == "readonly" {
		if err := enforceReadOnlyArgv(argv, liveWorktreeDir); err != nil {
			return nil, "", false, "unsupported", err
		}
	}
	args := append([]string(nil), argv[1:]...)
	adapter, known := knownHarnessAdapter(argv[0])
	if !known {
		return args, "", false, "unsupported", nil
	}
	seedPrompt := fmt.Sprintf("Read and execute strictly from the canonical Symmetry turn seed file at %s", seedFile)
	switch adapter {
	case "codex":
		if accessMode == "readonly" && !hasArgValue(args, "--sandbox", "read-only") {
			args = append([]string{"--sandbox", "read-only", "--cd", execDir}, args...)
		}
		if !hasAnyFlag(args, "-f", "--file", "--prompt-file", "-p") {
			args = append(args, seedPrompt)
		}
		return args, adapter, true, "native_mid_turn", nil
	case "claude":
		if accessMode == "readonly" && !hasArgValue(args, "--permission-mode", "plan") {
			args = append([]string{"--permission-mode", "plan"}, args...)
		}
		if !hasAnyFlag(args, "-p", "--print") {
			args = append(args, "-p", seedPrompt)
		}
		return args, adapter, true, "native_mid_turn", nil
	case "pi", "omp", "opencode", "dsh":
		if accessMode == "readonly" && !hasAnyFlag(args, "--readonly", "--read-only", "--permission-mode") {
			args = append([]string{"--read-only"}, args...)
		}
		if !hasAnyFlag(args, "-p", "--prompt") {
			args = append(args, "-p", seedPrompt)
		}
		return args, adapter, true, "native_mid_turn", nil
	default:
		return args, "", false, "unsupported", nil
	}
}

func hasAnyFlag(args []string, flags ...string) bool {
	for _, a := range args {
		for _, f := range flags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return true
			}
		}
	}
	return false
}

func hasArgValue(args []string, flagName, want string) bool {
	for i, a := range args {
		if a == flagName+"="+want {
			return true
		}
		if a == flagName && i+1 < len(args) && args[i+1] == want {
			return true
		}
	}
	return false
}

// enforceReadOnlyArgv enforces a real read-only harness invocation policy for
// readonly/reconciliation turns (P1-04): ONLY known harnesses invoked with their
// documented non-writing / read-only sandbox flags targeting ONLY the isolated
// snapshot directory are permitted; arbitrary unrestricted binaries and write-capable
// flags are explicitly refused!
func enforceReadOnlyArgv(argv []string, liveWorktreeDir string) error {
	if len(argv) == 0 {
		return errors.New("readonly turn requires a non-empty command")
	}
	adapter, known := knownHarnessAdapter(argv[0])
	if !known {
		return fmt.Errorf("readonly boundary violation: refusing arbitrary unrestricted binary %q in readonly mode (requires known read-only harness adapter)", argv[0])
	}
	cleanLive := strings.ToLower(filepath.Clean(liveWorktreeDir))
	slashLive := strings.ToLower(filepath.ToSlash(filepath.Clean(liveWorktreeDir)))
	for _, arg := range argv {
		lower := strings.ToLower(strings.TrimSpace(arg))
		if cleanLive != "" && (strings.Contains(lower, cleanLive) || strings.Contains(strings.ToLower(filepath.ToSlash(arg)), slashLive)) {
			return fmt.Errorf("readonly boundary violation: argv %q references live checkout path", arg)
		}
		switch lower {
		case "--dangerously-bypass-approvals-and-sandbox", "--dangerously-skip-permissions", "--write", "--allow-write",
			"--sandbox=danger-full-access", "--sandbox=workspace-write", "--permission-mode=bypasspermissions", "--permission-mode=acceptedits",
			"--full-auto", "--yolo":
			return fmt.Errorf("readonly boundary violation: write-capable flag %q disallowed on readonly turn", arg)
		}
	}
	for i := 1; i < len(argv); i++ {
		lower := strings.ToLower(strings.TrimSpace(argv[i]))
		if lower == "--sandbox" && i+1 < len(argv) && strings.ToLower(strings.TrimSpace(argv[i+1])) != "read-only" {
			return fmt.Errorf("readonly boundary violation: %s --sandbox must be read-only, got %q", adapter, argv[i+1])
		}
		if lower == "--permission-mode" && i+1 < len(argv) && strings.ToLower(strings.TrimSpace(argv[i+1])) != "plan" {
			return fmt.Errorf("readonly boundary violation: %s --permission-mode must be plan, got %q", adapter, argv[i+1])
		}
	}
	return nil
}

// buildScrubbedChildEnv scrubs inherited environment variables that leak or point at the
// live writer checkout path when running a readonly/reconciliation turn (P1-04).
func buildScrubbedChildEnv(accessMode, liveWorktreeDir, execDir string, extra []string) []string {
	cleanLive := filepath.Clean(liveWorktreeDir)
	lowerLive := strings.ToLower(cleanLive)
	slashLive := strings.ToLower(filepath.ToSlash(cleanLive))
	childEnv := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		if accessMode == "readonly" {
			upperK := strings.ToUpper(k)
			if upperK == "PWD" || upperK == "OLDPWD" || upperK == "GIT_DIR" || upperK == "GIT_WORK_TREE" || upperK == "GIT_INDEX_FILE" || upperK == "GIT_COMMON_DIR" {
				continue
			}
			lowerV := strings.ToLower(v)
			if cleanLive != "" && (strings.Contains(lowerV, lowerLive) || strings.Contains(strings.ToLower(filepath.ToSlash(v)), slashLive)) {
				continue
			}
		}
		childEnv = append(childEnv, kv)
	}
	if accessMode == "readonly" {
		childEnv = append(childEnv, "PWD="+execDir, "SYMMETRY_READONLY=1")
	}
	return append(childEnv, extra...)
}

// materializeReadOnlySnapshotFromShadow snapshots the checkout into a clean isolated
// read-only temp directory from an IMMUTABLE Git tree/index export via Goal 0012's isolated
// shadow (`NewIsolatedGitShadow` + `ls-tree`/`cat-file`), NEVER copying the live mutable
// working tree and ALWAYS failing closed on any shadow/snapshot error (P1-04).
func materializeReadOnlySnapshotFromShadow(ctx context.Context, srcDir string) (string, string, func(), error) {
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, srcDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("create isolated shadow for readonly snapshot: %w", err)
	}
	defer cleanupShadow()

	roDir, cleanup, err := exportImmutableGitTreeReadOnly(ctx, shadow)
	if err != nil {
		return "", "", nil, err
	}
	digest, err := hashTreeReadOnly(roDir)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	return roDir, digest, cleanup, nil
}

// exportImmutableGitTreeReadOnly materializes the committed HEAD tree directly from
// immutable Git object blobs inside the isolated shadow, completely decoupled from
// concurrent live writer edits on `shadow.WorkTree` (P1-04).
func exportImmutableGitTreeReadOnly(ctx context.Context, shadow worktreeid.IsolatedShadow) (string, func(), error) {
	roDir, err := os.MkdirTemp("", "symmetry-readonly-*")
	if err != nil {
		return "", nil, err
	}
	var createdDirs []string
	cleanup := func() {
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = os.Chmod(createdDirs[i], 0o700)
		}
		_ = filepath.WalkDir(roDir, func(p string, d os.DirEntry, err error) error {
			if err == nil {
				if d.IsDir() {
					_ = os.Chmod(p, 0o700)
				} else {
					_ = os.Chmod(p, 0o600)
				}
			}
			return nil
		})
		_ = os.RemoveAll(roDir)
	}

	lsOut, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "ls-tree", "-r", "-z", "HEAD")
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("list immutable HEAD tree for readonly snapshot: %w", err)
	}

	dirSeen := map[string]struct{}{}
	for _, rec := range bytes.Split(lsOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaBytes, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(metaBytes))
		if len(fields) < 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			continue
		}
		rel := string(pathBytes)
		if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") || strings.Contains(rel, "\\") {
			continue
		}
		blob, bErr := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "cat-file", "blob", fields[2])
		if bErr != nil {
			cleanup()
			return "", nil, fmt.Errorf("export immutable blob %q: %w", rel, bErr)
		}
		dst := filepath.Join(roDir, filepath.FromSlash(rel))
		parent := filepath.Dir(dst)
		if parent != roDir {
			if mkErr := os.MkdirAll(parent, 0o700); mkErr != nil {
				cleanup()
				return "", nil, mkErr
			}
			for p := parent; p != roDir && p != "." && p != string(filepath.Separator); p = filepath.Dir(p) {
				if _, seen := dirSeen[p]; !seen {
					dirSeen[p] = struct{}{}
					createdDirs = append(createdDirs, p)
				}
			}
		}
		if wErr := os.WriteFile(dst, blob, 0o400); wErr != nil {
			cleanup()
			return "", nil, wErr
		}
	}

	for i := len(createdDirs) - 1; i >= 0; i-- {
		_ = os.Chmod(createdDirs[i], 0o500)
	}
	_ = os.Chmod(roDir, 0o500)
	return roDir, cleanup, nil
}

func hashTreeReadOnly(rootDir string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(rootDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		_, _ = h.Write([]byte(filepath.ToSlash(rel)))
		_, _ = h.Write([]byte{0})
		if d.IsDir() {
			_, _ = h.Write([]byte("D\n"))
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		_, _ = h.Write([]byte(hex.EncodeToString(sum[:]) + "\n"))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func pushScrubbedDiffProjection(ctx context.Context, rt *daemonRuntime, taskID string, snap agentswitch.GitSnapshot) error {
	raw, err := json.Marshal(control.DiffProjectionRequest{
		Branch:       snap.Branch,
		Head:         snap.HEAD,
		Dirty:        snap.Dirty > 0,
		ChangedPaths: snap.Dirty,
		DiffStat:     snap.DiffStat,
		PatchPreview: snap.PatchPreview,
	})
	if err != nil {
		return err
	}
	scrubbed, err := rt.scrubStructured(raw)
	if err != nil {
		return err
	}
	return rt.client.UpdateDiffProjection(ctx, rt.token, taskID, scrubbed)
}

func runWorkroomDiff(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom diff", flag.ContinueOnError)
	taskID := flags.String("task", "", "task UUID")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*taskID) == "" {
		return errors.New("workroom diff requires --task")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	snap, err := agentswitch.GitStatus(ctx, *worktreePath)
	if err != nil {
		return err
	}
	if err := pushScrubbedDiffProjection(ctx, rt, *taskID, snap); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"task_id":       *taskID,
		"head":          snap.HEAD,
		"branch":        snap.Branch,
		"dirty":         snap.Dirty > 0,
		"changed_paths": snap.Dirty,
	})
}
