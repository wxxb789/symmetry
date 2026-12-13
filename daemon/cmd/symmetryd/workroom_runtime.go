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
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/state"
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
) (*workroom.Client, *workroom.Relay, func(), error) {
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
	// current Control repeatable-read state + durable tombstones (never executing a pre-redaction command!).
	relay.SetCommandVerifier(func(vCtx context.Context, cmd workroom.Command) error {
		if _, pullErr := client.PullEventsNow(vCtx); pullErr != nil {
			return fmt.Errorf("synchronize authoritative workroom state before command %s: %w", cmd.ID, pullErr)
		}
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
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	// P1-06: Fail closed if initial join/redaction synchronization fails!
	joinCtx, cancelJoin := context.WithTimeout(parentCtx, 5*time.Second)
	joinErr := client.WaitInitialJoin(joinCtx)
	cancelJoin()
	if joinErr != nil {
		stop()
		return nil, nil, func() {}, fmt.Errorf("initial workroom join/redaction synchronization failed: %w", joinErr)
	}
	return client, relay, stop, nil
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
		return "claude_code", true
	case "pi":
		return "pi", true
	case "omp":
		return "omp", true
	case "opencode":
		return "opencode", true
	case "dsh":
		return "dsh", true
	case "copilot":
		return "copilot", true
	default:
		return "", false
	}
}

// resolveTrustedHarnessExecutable verifies that `binaryPath` resolves to an allowlisted
// Goal 0012 harness binary from the system PATH (not an arbitrary caller-supplied path
// that merely shares a basename!). When `FindExecutable` misses, returns `trustedProvider=false`
// and an explicit error (NEVER claiming trust on a miss!) (P1-04, P1-11).
func resolveTrustedHarnessExecutable(binaryPath string) (string, string, bool, error) {
	adapter, known := knownHarnessAdapter(binaryPath)
	if !known {
		return binaryPath, "", false, nil
	}
	if adapter == string(harness.Copilot) {
		return binaryPath, adapter, false, fmt.Errorf("harness %q dispatch is unimplemented until Goal 0031", adapter)
	}
	var kind harness.Kind
	switch adapter {
	case "codex":
		kind = harness.Codex
	case "claude_code":
		kind = harness.ClaudeCode
	case "pi":
		kind = harness.Pi
	case "omp":
		kind = harness.Omp
	case "opencode":
		kind = harness.Opencode
	case "dsh":
		kind = harness.Dsh
	default:
		return binaryPath, adapter, false, fmt.Errorf("unsupported harness adapter %q", adapter)
	}
	// Bare executable name (no path separators): resolve strictly from trusted PATH!
	if filepath.Base(binaryPath) == binaryPath && !strings.ContainsAny(binaryPath, `/\`) {
		if found, ok := harness.FindExecutable(kind.Executable(), nil); ok {
			return found, adapter, true, nil
		}
		return binaryPath, adapter, false, fmt.Errorf("trusted harness executable %q not found on PATH", kind.Executable())
	}
	// Caller supplied an explicit path: only trust it as a verified Goal 0012 provider
	// if it matches the canonical executable resolved from PATH!
	if found, ok := harness.FindExecutable(kind.Executable(), nil); ok {
		cleanCaller, err1 := filepath.Abs(binaryPath)
		cleanFound, err2 := filepath.Abs(found)
		if err1 == nil && err2 == nil && strings.EqualFold(filepath.Clean(cleanCaller), filepath.Clean(cleanFound)) {
			return found, adapter, true, nil
		}
	}
	return binaryPath, adapter, false, fmt.Errorf("harness executable %q does not match trusted PATH binary %q", binaryPath, kind.Executable())
}

// prepareNativeHarnessInvocation binds the verified canonical seed file into the
// native harness's own CLI prompt/input contract (and read-only sandbox flags when
// accessMode == "readonly") instead of relying on an unread env hint (P1-03, P1-04, P1-11).
// Returns `(resolvedExe, args, adapterName, trustedProvider, nativeSeedBound, steerMode, err)`.
func prepareNativeHarnessInvocation(argv []string, accessMode, liveWorktreeDir, execDir, seedFile string, canonicalSeedBytes []byte) (string, []string, string, bool, bool, string, error) {
	if len(argv) == 0 {
		return "", nil, "", false, false, "unsupported", errors.New("turn requires a non-empty command")
	}
	if accessMode == "readonly" {
		if err := enforceReadOnlyArgv(argv, liveWorktreeDir); err != nil {
			return "", nil, "", false, false, "unsupported", err
		}
	}
	args := append([]string(nil), argv[1:]...)
	resolvedExe, adapter, trustedProvider, resolveErr := resolveTrustedHarnessExecutable(argv[0])
	if adapter == "" {
		return argv[0], args, "", false, false, "unsupported", nil
	}
	if resolveErr != nil && filepath.Base(argv[0]) == argv[0] && !strings.ContainsAny(argv[0], `/\`) {
		return "", nil, adapter, false, false, "unsupported", resolveErr
	}
	// P1-03: Never suppress canonical seed injection when caller-supplied prompt flags are
	// already present — fail closed instead of pretending nativeSeedBound=true!
	if hasAnyFlag(args, "-f", "--file", "--prompt-file", "-p", "--print", "--prompt") {
		return "", nil, "", false, false, "unsupported", fmt.Errorf("conflicting prompt flag in argv for %s (daemon owns canonical turn seed injection)", adapter)
	}
	seedPrompt := fmt.Sprintf("Read and execute strictly from the canonical Symmetry turn seed file at %s\n\nCanonical Turn Seed JSON:\n%s", seedFile, string(canonicalSeedBytes))
	switch adapter {
	case "codex":
		if accessMode == "readonly" {
			// P1-04: Construct a fixed, allowlisted Codex read-only invocation instead of
			// forwarding caller-controlled subcommands or flags behind a denylist!
			fixedArgs := []string{"exec", "--sandbox", "read-only", "--json", "--cd", execDir}
			if model, ok := extractAllowlistedModelFlag(args); ok {
				fixedArgs = append(fixedArgs, "--model", model)
			}
			fixedArgs = append(fixedArgs, seedPrompt)
			return resolvedExe, fixedArgs, adapter, trustedProvider, trustedProvider, "unsupported", nil
		}
		if len(args) == 0 {
			args = []string{"exec", "--json"}
		} else if !hasAnyFlag(args, "--json") {
			args = append(args, "--json")
		}
		args = append(args, seedPrompt)
		// P1-03: One-shot `codex exec --json` closes stdin for EOF immediately on launch,
		// so NEVER advertise `native_mid_turn` steering capability on a stdin-closed child!
		return resolvedExe, args, adapter, trustedProvider, trustedProvider, "unsupported", nil
	case "claude_code":
		if !hasAnyFlag(args, "--output-format") {
			args = append(args, "--output-format", "stream-json", "--verbose")
		}
		args = append(args, "-p", seedPrompt)
		// P1-03: One-shot `claude -p` closes stdin for EOF immediately on launch,
		// so NEVER advertise `native_mid_turn` steering capability on a stdin-closed child!
		return resolvedExe, args, adapter, trustedProvider, trustedProvider, "unsupported", nil
	case "pi", "omp", "opencode", "dsh":
		// P1-03: Fail closed for providers that lack a verified native seed-acceptance
		// parser in `workroom_bridge.go` — NEVER mark `nativeSeedBound=true` without
		// a corresponding provider-native acceptance branch!
		return "", nil, adapter, false, false, "unsupported", fmt.Errorf("provider %q lacks a verified native seed-consumption parser; route unsupported", adapter)
	default:
		return argv[0], args, "", false, false, "unsupported", nil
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

// extractAllowlistedModelFlag extracts an optional `--model <val>` flag from allowlisted readonly args.
func extractAllowlistedModelFlag(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "--model=") {
			v := strings.TrimSpace(strings.TrimPrefix(args[i], "--model="))
			if v != "" {
				return v, true
			}
		} else if args[i] == "--model" && i+1 < len(args) {
			v := strings.TrimSpace(args[i+1])
			if v != "" {
				return v, true
			}
		}
	}
	return "", false
}

// enforceReadOnlyArgv enforces a strict allowlisted read-only harness invocation policy for
// readonly/reconciliation turns (P1-04): ONLY verified `codex` resolved from trusted PATH is
// permitted, and ONLY an explicit small allowlist of read-only flags (`exec`, `--sandbox read-only`,
// `--json`, `--model <name>`) is accepted (no arbitrary subcommands, unknown flags, or live path refs).
func enforceReadOnlyArgv(argv []string, liveWorktreeDir string) error {
	if len(argv) == 0 {
		return errors.New("readonly turn requires a non-empty command")
	}
	_, adapter, trustedProvider, resolveErr := resolveTrustedHarnessExecutable(argv[0])
	if adapter == "" {
		return fmt.Errorf("readonly boundary violation: refusing arbitrary unrestricted binary %q in readonly mode (requires known read-only harness adapter)", argv[0])
	}
	if !trustedProvider || resolveErr != nil {
		return fmt.Errorf("readonly boundary violation: refusing untrusted/unresolved path %q in readonly mode (%v)", argv[0], resolveErr)
	}
	if adapter != "codex" {
		return fmt.Errorf("readonly boundary violation: harness %q does not provide a documented OS-enforced read-only sandbox (only codex --sandbox read-only is allowlisted for readonly turns)", adapter)
	}
	cleanLive := strings.ToLower(filepath.Clean(liveWorktreeDir))
	slashLive := strings.ToLower(filepath.ToSlash(filepath.Clean(liveWorktreeDir)))
	for _, arg := range argv {
		lower := strings.ToLower(strings.TrimSpace(arg))
		if cleanLive != "" && (strings.Contains(lower, cleanLive) || strings.Contains(strings.ToLower(filepath.ToSlash(arg)), slashLive)) {
			return fmt.Errorf("readonly boundary violation: argv %q references live checkout path", arg)
		}
	}
	// Strict allowlist of caller-supplied arguments in readonly mode.
	for i := 1; i < len(argv); i++ {
		arg := strings.TrimSpace(argv[i])
		lower := strings.ToLower(arg)
		switch {
		case i == 1 && lower == "exec":
			continue
		case lower == "--json":
			continue
		case lower == "--sandbox=read-only":
			continue
		case lower == "--sandbox":
			if i+1 >= len(argv) || strings.ToLower(strings.TrimSpace(argv[i+1])) != "read-only" {
				return fmt.Errorf("readonly boundary violation: %s --sandbox must be read-only", adapter)
			}
			i++
		case strings.HasPrefix(lower, "--model="):
			val := strings.TrimSpace(arg[len("--model="):])
			if val == "" || strings.HasPrefix(val, "-") {
				return fmt.Errorf("readonly boundary violation: invalid --model value %q", arg)
			}
		case lower == "--model":
			if i+1 >= len(argv) || strings.TrimSpace(argv[i+1]) == "" || strings.HasPrefix(strings.TrimSpace(argv[i+1]), "-") {
				return fmt.Errorf("readonly boundary violation: invalid --model argument")
			}
			i++
		default:
			return fmt.Errorf("readonly boundary violation: non-allowlisted argument %q disallowed on readonly turn", arg)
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
		upperK := strings.ToUpper(k)
		// P1-04: Always strip ambient VCS publication tokens/askpass from coding turns
		// so coding processes cannot reach isolated automation credentials.
		switch upperK {
		case "GH_TOKEN", "GITHUB_TOKEN", "AZURE_DEVOPS_EXT_PAT", "GIT_ASKPASS", "SSH_ASKPASS",
			"SYMMETRY_GDD_GITHUB_TOKEN", "SYMMETRY_GDD_AZURE_TOKEN":
			continue
		}
		if accessMode == "readonly" {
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

func pushScrubbedDiffProjection(
	ctx context.Context,
	rt *daemonRuntime,
	taskID, runID, worktreeID, localWorktreeID, launchID, receiptID string,
	snap agentswitch.GitSnapshot,
) error {
	if strings.TrimSpace(runID) == "" {
		return errors.New("diff projection requires non-empty writer run_id")
	}
	raw, err := json.Marshal(control.DiffProjectionRequest{
		RunID:           strings.TrimSpace(runID),
		WorktreeID:      strings.TrimSpace(worktreeID),
		LocalWorktreeID: strings.TrimSpace(localWorktreeID),
		LaunchID:        strings.TrimSpace(launchID),
		ReceiptID:       strings.TrimSpace(receiptID),
		Branch:          snap.Branch,
		Head:            snap.HEAD,
		Dirty:           snap.Dirty > 0,
		ChangedPaths:    snap.Dirty,
		DiffStat:        snap.DiffStat,
		PatchPreview:    snap.PatchPreview,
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

// reconcilePendingWorktreeEvidence serializes pending GitStatus + Diff projection capture
// under an exclusive per-worktree OS lock, re-reads the exact pending receipt from SQLite,
// re-resolves `WorktreePath` via `worktreeid.Resolve` to prove its physical `WorktreeID`
// matches the receipt BEFORE capturing Git/Diff or sending PUT, and flips `ready_for_release = 1`
// ONLY after capture & fenced PUT succeed (P1-01).
func reconcilePendingWorktreeEvidence(ctx context.Context, rt *daemonRuntime, rel *state.WorktreeRelease) (agentswitch.GitSnapshot, error) {
	var empty agentswitch.GitSnapshot
	if rel == nil {
		return empty, nil
	}
	osLock, lockErr := oslock.Acquire(oslock.KeyPath(filepath.Dir(rt.store.Path()), "worktree-evidence-locks", rel.WorktreeID), oslock.NonBlocking)
	if lockErr != nil {
		return empty, fmt.Errorf("acquire exclusive worktree evidence lock for %s: %w", rel.WorktreeID, lockErr)
	}
	defer osLock.Release()

	fresh, err := rt.store.WorktreeReleaseFor(ctx, rel.WorktreeID, rel.OwnerRunID)
	if err != nil {
		return empty, err
	}
	if fresh == nil {
		return empty, fmt.Errorf("%w: pending stop receipt vanished for worktree %s run %s", state.ErrWorktreeReleaseNotProven, rel.WorktreeID, rel.OwnerRunID)
	}
	if (rel.LaunchID != "" && fresh.LaunchID != rel.LaunchID) || (rel.ReceiptID != "" && fresh.ReceiptID != rel.ReceiptID) {
		return empty, fmt.Errorf("%w: stop receipt incarnation changed for worktree %s run %s", state.ErrWorktreeReleaseNotProven, rel.WorktreeID, rel.OwnerRunID)
	}
	wtPath := strings.TrimSpace(fresh.WorktreePath)
	if wtPath == "" {
		wtPath = strings.TrimSpace(rel.WorktreePath)
	}
	taskID := strings.TrimSpace(fresh.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(rel.TaskID)
	}
	if wtPath == "" {
		if pending, pErr := rt.store.PendingEvidenceWorktreeReleases(ctx); pErr == nil {
			for _, p := range pending {
				if p.WorktreeID == fresh.WorktreeID && p.OwnerRunID == fresh.OwnerRunID && p.WorktreePath != "" {
					wtPath = p.WorktreePath
					if taskID == "" {
						taskID = p.TaskID
					}
					break
				}
			}
		}
	}
	if !fresh.EvidencePending {
		rel.EvidencePending = false
		if wtPath != "" {
			if id, idErr := worktreeid.Resolve(ctx, wtPath); idErr == nil && id.WorktreeID == fresh.WorktreeID {
				if snap, sErr := agentswitch.GitStatus(ctx, id.Toplevel); sErr == nil {
					return snap, nil
				}
			}
		}
		return empty, nil
	}
	if wtPath == "" {
		return empty, fmt.Errorf("cannot recover pending worktree evidence for %s run %s: worktree_path unknown", fresh.WorktreeID, fresh.OwnerRunID)
	}
	// P1-01: Re-resolve WorktreePath and verify its physical WorktreeID matches the receipt
	// BEFORE running GitStatus or pushing Diff projection!
	resolved, resErr := worktreeid.Resolve(ctx, wtPath)
	if resErr != nil {
		return empty, fmt.Errorf("re-resolve worktree %q for pending evidence %s: %w", wtPath, fresh.WorktreeID, resErr)
	}
	if resolved.WorktreeID != fresh.WorktreeID {
		return empty, fmt.Errorf("physical worktree mismatch at %q: resolved %q != receipt %q", wtPath, resolved.WorktreeID, fresh.WorktreeID)
	}
	snap, err := agentswitch.GitStatus(ctx, resolved.Toplevel)
	if err != nil {
		return empty, fmt.Errorf("capture pending worktree evidence for %s run %s: %w", fresh.WorktreeID, fresh.OwnerRunID, err)
	}
	if taskID != "" {
		if err := pushScrubbedDiffProjection(ctx, rt, taskID, fresh.OwnerRunID, "", resolved.WorktreeID, fresh.LaunchID, fresh.ReceiptID, snap); err != nil {
			return snap, fmt.Errorf("push pending diff projection for task %s run %s: %w", taskID, fresh.OwnerRunID, err)
		}
	}
	if err := rt.store.MarkWorktreeReleaseEvidenceReady(ctx, fresh.WorktreeID, fresh.OwnerRunID, fresh.LaunchID, fresh.ReceiptID); err != nil {
		return snap, err
	}
	rel.EvidencePending = false
	return snap, nil
}

func runWorkroomDiff(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom diff", flag.ContinueOnError)
	taskID := flags.String("task", "", "task UUID")
	runID := flags.String("run", "", "owning writer run UUID (required)")
	worktreeID := flags.String("worktree", "", "Control worktree UUID (required)")
	launchID := flags.String("launch-id", "", "writer launch incarnation id (required unless resolved from local SQLite claim)")
	receiptID := flags.String("receipt-id", "", "writer receipt incarnation id (required unless resolved from local SQLite claim)")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*taskID) == "" || strings.TrimSpace(*runID) == "" || strings.TrimSpace(*worktreeID) == "" {
		return errors.New("workroom diff requires --task, --run, and --worktree")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	identity, err := worktreeid.Resolve(ctx, *worktreePath)
	if err != nil {
		return err
	}
	// P1-01: Serialize standalone `workroom diff` under the same per-worktree evidence OS lock!
	osLock, lockErr := oslock.Acquire(oslock.KeyPath(filepath.Dir(rt.store.Path()), "worktree-evidence-locks", identity.WorktreeID), oslock.NonBlocking)
	if lockErr != nil {
		return fmt.Errorf("acquire exclusive worktree evidence lock: %w", lockErr)
	}
	defer osLock.Release()

	effLaunchID := strings.TrimSpace(*launchID)
	effReceiptID := strings.TrimSpace(*receiptID)
	if effLaunchID == "" || effReceiptID == "" {
		if rel, rErr := rt.store.WorktreeReleaseFor(ctx, identity.WorktreeID, *runID); rErr == nil && rel != nil {
			if effLaunchID == "" {
				effLaunchID = strings.TrimSpace(rel.LaunchID)
			}
			if effReceiptID == "" {
				effReceiptID = strings.TrimSpace(rel.ReceiptID)
			}
		}
	}
	if effLaunchID == "" || effReceiptID == "" {
		if lock, ok, lErr := rt.store.WorktreeLockFor(ctx, identity.WorktreeID); lErr == nil && ok && lock.OwnerRunID == *runID {
			if effLaunchID == "" {
				effLaunchID = strings.TrimSpace(lock.LaunchID)
			}
			if effReceiptID == "" {
				effReceiptID = strings.TrimSpace(lock.ReceiptID)
			}
		}
	}
	if effLaunchID == "" || effReceiptID == "" {
		return errors.New("workroom diff requires --launch-id and --receipt-id (or a matching local SQLite claim/release)")
	}

	snap, err := agentswitch.GitStatus(ctx, identity.Toplevel)
	if err != nil {
		return err
	}
	if err := pushScrubbedDiffProjection(ctx, rt, *taskID, *runID, *worktreeID, identity.WorktreeID, effLaunchID, effReceiptID, snap); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"task_id":       *taskID,
		"run_id":        *runID,
		"worktree_id":   *worktreeID,
		"head":          snap.HEAD,
		"branch":        snap.Branch,
		"dirty":         snap.Dirty > 0,
		"changed_paths": snap.Dirty,
	})
}

// validateDispatchReceipt enforces Control's irreversible dispatch_only boundary receipt
// BEFORE launching or disclosing any seed bytes to a child process (P1-06).
func validateDispatchReceipt(receipt *control.StartTurnReceipt, runID, turnID string, expectedRV int64, expectedSeedSHA string) error {
	if receipt == nil {
		return errors.New("missing dispatch receipt")
	}
	if !receipt.Authorized {
		return errors.New("dispatch receipt not authorized")
	}
	if strings.TrimSpace(receipt.RunID) != runID {
		return fmt.Errorf("dispatch receipt run_id mismatch: got %q want %q", receipt.RunID, runID)
	}
	if strings.TrimSpace(receipt.TurnID) != turnID {
		return fmt.Errorf("dispatch receipt turn_id mismatch: got %q want %q", receipt.TurnID, turnID)
	}
	if receipt.RedactionVersion == nil || receipt.DispatchedRedactionVersion == nil {
		return errors.New("dispatch receipt missing redaction_version or dispatched_redaction_version")
	}
	if *receipt.RedactionVersion != expectedRV || *receipt.DispatchedRedactionVersion != expectedRV {
		return fmt.Errorf("dispatch receipt redaction_version mismatch: got (%d,%d) want %d", *receipt.RedactionVersion, *receipt.DispatchedRedactionVersion, expectedRV)
	}
	dispatchedAt := strings.TrimSpace(receipt.DispatchedAt)
	if dispatchedAt == "" {
		return errors.New("dispatch receipt missing dispatched_at")
	}
	if _, err := time.Parse(time.RFC3339Nano, dispatchedAt); err != nil {
		return fmt.Errorf("dispatch receipt invalid dispatched_at timestamp %q: %w", dispatchedAt, err)
	}
	if strings.TrimSpace(receipt.CanonicalSeedJSON) == "" {
		return errors.New("dispatch receipt missing canonical_seed_json")
	}
	gotSHA := strings.TrimSpace(receipt.SeedSHA256)
	if gotSHA == "" {
		return errors.New("dispatch receipt missing seed_sha256")
	}
	sum := sha256.Sum256([]byte(receipt.CanonicalSeedJSON))
	computedSHA := hex.EncodeToString(sum[:])
	if !strings.EqualFold(gotSHA, computedSHA) {
		return fmt.Errorf("dispatch receipt seed_sha256 %q does not match canonical_seed_json digest %q", gotSHA, computedSHA)
	}
	if expectedSeedSHA != "" && !strings.EqualFold(gotSHA, strings.TrimSpace(expectedSeedSHA)) {
		return fmt.Errorf("dispatch receipt seed_sha256 %q does not match admitted seed_sha256 %q", gotSHA, expectedSeedSHA)
	}
	return nil
}

func seedPayloadRedactionVersion(payload map[string]any) (int64, bool) {
	if payload == nil {
		return 0, false
	}
	raw, ok := payload["redaction_version"]
	if !ok {
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	default:
		return 0, false
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// settleUnstartedAdmittedWriter releases a writer claim whose Control admission committed
// but whose live relay join failed BEFORE any child process was launched (P1-06).
func settleUnstartedAdmittedWriter(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	worktreePath, launchID, receiptID string,
) error {
	if admitted == nil || admitted.AccessMode != "writer" {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
	defer cancel()
	wtID := strings.TrimSpace(admitted.LocalWorktreeID)
	wtToplevel := ""
	if wtID == "" {
		if id, err := worktreeid.Resolve(cleanupCtx, worktreePath); err == nil {
			wtID = id.WorktreeID
			wtToplevel = id.Toplevel
		}
	}
	if wtID == "" {
		return errors.New("settle unstarted writer claim: worktree identity unavailable")
	}
	if launchID == "" {
		launchID = admitted.LaunchID
	}
	if receiptID == "" {
		receiptID = admitted.ReceiptID
	}
	if receiptID == "" {
		receiptID = "rcpt-" + launchID
	}
	ownerSessionID := admitted.OwnerSessionID
	if ownerSessionID == "" {
		ownerSessionID = "session-" + admitted.RunID
	}
	mech := stopMechanism()
	if mech == "" {
		return errors.New("settle unstarted writer claim: stop mechanism unavailable")
	}
	rec := state.WorktreeRelease{
		WorktreeID:      wtID,
		OwnerRunID:      admitted.RunID,
		OwnerSessionID:  ownerSessionID,
		LaunchID:        launchID,
		ReceiptID:       receiptID,
		ClaimID:         admitted.ClaimID,
		Generation:      admitted.Generation,
		RuntimeEpoch:    admitted.RuntimeEpoch,
		OSMechanism:     mech,
		Pid:             0,
		ProvenAt:        utcNow(),
		EvidencePending: false,
		TaskID:          admitted.TaskID,
		WorktreePath:    wtToplevel,
	}
	if err := rt.store.RecordWorktreeRelease(cleanupCtx, rec); err != nil {
		return fmt.Errorf("journal no-launch stop receipt after join failure: %w", err)
	}
	if _, err := releaseWriter(cleanupCtx, rt, wtID, admitted.RunID, ownerSessionID); err != nil {
		return fmt.Errorf("release unstarted writer claim after join failure: %w", err)
	}
	return nil
}
