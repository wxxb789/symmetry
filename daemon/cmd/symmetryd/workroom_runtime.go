package main

import (
	"bufio"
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
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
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
		_ = sink.EvictQuarantinedArtifacts(seq, redactedID)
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
	// When Control only supplied the Control worktree UUID (no local_worktree_id), verify via
	// RegisterWorktree that THIS exact physical worktree maps to `admitted.WorktreeID`!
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
// seed_sha256)` so stock native CLIs never time out awaiting a test-only file protocol (P1-03).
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

// enforceReadOnlyArgv rejects read-only invocations that expose the live checkout path
// or pass known write/unrestricted flags without read-only policy enforcement (P1-04).
func enforceReadOnlyArgv(argv []string, liveWorktreeDir string) error {
	if len(argv) == 0 {
		return errors.New("readonly turn requires a non-empty command")
	}
	cleanLive := strings.ToLower(filepath.Clean(liveWorktreeDir))
	slashLive := strings.ToLower(filepath.ToSlash(filepath.Clean(liveWorktreeDir)))
	for _, arg := range argv {
		lower := strings.ToLower(strings.TrimSpace(arg))
		if cleanLive != "" && (strings.Contains(lower, cleanLive) || strings.Contains(strings.ToLower(filepath.ToSlash(arg)), slashLive)) {
			return fmt.Errorf("readonly boundary violation: argv %q references live checkout path", arg)
		}
		switch lower {
		case "--dangerously-bypass-approvals-and-sandbox", "--dangerously-skip-permissions", "--write", "--allow-write", "--sandbox=danger-full-access", "--sandbox=workspace-write":
			return fmt.Errorf("readonly boundary violation: write-capable flag %q disallowed on readonly turn", arg)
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

// scrubStreamWriter pipes child stdout/stderr through Goal 0012's streaming scrubber
// purely in memory — NEVER writing unscrubbed raw bytes to disk (P1-06).
type scrubStreamWriter struct {
	mu     sync.Mutex
	stream *egress.Stream
	buf    bytes.Buffer
	err    error
}

func newScrubStreamWriter(boundary *egress.Boundary) (*scrubStreamWriter, error) {
	stream, err := boundary.NewStream()
	if err != nil {
		return nil, err
	}
	return &scrubStreamWriter{stream: stream}, nil
}

func (w *scrubStreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	emitted, _, err := w.stream.Delta(p)
	if err != nil {
		w.err = err
		return 0, err
	}
	if len(emitted) > 0 {
		_, _ = w.buf.Write(emitted)
	}
	return len(p), nil
}

func (w *scrubStreamWriter) Finish() ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return nil, w.err
	}
	tail, _, err := w.stream.Close(false)
	if err != nil {
		return nil, err
	}
	if len(tail) > 0 {
		_, _ = w.buf.Write(tail)
	}
	return append([]byte(nil), w.buf.Bytes()...), nil
}

// supervisedTurnBridge parses the daemon's own supervised child stdout/NDJSON stream directly:
//   - Streams all human/reply lines strictly through Goal 0012's in-memory streaming scrubber (P1-06),
//   - Captures adapter-observed mutating tool invocations directly from structured NDJSON events
//     (NEVER trusting a child-writable JSON file to self-report `[]`) (P1-11),
//   - Bridges native approval prompts (`approval_request` -> pending prompt registration -> driver
//     decision written to child stdin -> child `approval_ack` confirmation) and steer delivery
//     (`steer` written to child stdin -> child `steer_ack` confirmation) in production (P1-03, P1-08)!
type supervisedTurnBridge struct {
	mu                 sync.Mutex
	runID              string
	turnID             string
	workroomID         string
	runToken           string
	expectedAdapter    string
	sink               *workroomTimelineSink
	rt                 *daemonRuntime
	stdin              *os.File
	stdinMu            sync.Mutex
	scrubWriter        *scrubStreamWriter
	stderrWriter       *scrubStreamWriter
	streamStarted      bool
	streamCompleted    bool
	adapterIdentified  bool
	observedSessionID  string
	mutatingTools      []string
	approvalConfirmChs map[string]chan error
	steerConfirmChs    map[string]chan error
	closed             bool
}

var knownMutatingTools = map[string]bool{
	"edit": true, "write": true, "apply_patch": true, "bash": true, "shell": true,
	"sh": true, "pwsh": true, "powershell": true, "cmd": true,
	"ast_edit": true, "delete": true, "rm": true, "mv": true, "create_file": true,
	"write_file": true, "run_command": true, "exec": true, "patch": true,
}

func newSupervisedTurnBridge(
	runID, turnID, workroomID, runToken, expectedAdapter string,
	sink *workroomTimelineSink,
	rt *daemonRuntime,
	boundary *egress.Boundary,
	stdin *os.File,
) (*supervisedTurnBridge, error) {
	sw, err := newScrubStreamWriter(boundary)
	if err != nil {
		return nil, err
	}
	errW, err := newScrubStreamWriter(boundary)
	if err != nil {
		return nil, err
	}
	return &supervisedTurnBridge{
		runID:              runID,
		turnID:             turnID,
		workroomID:         workroomID,
		runToken:           runToken,
		expectedAdapter:    strings.TrimSpace(expectedAdapter),
		sink:               sink,
		rt:                 rt,
		stdin:              stdin,
		scrubWriter:        sw,
		stderrWriter:       errW,
		mutatingTools:      []string{},
		approvalConfirmChs: map[string]chan error{},
		steerConfirmChs:    map[string]chan error{},
	}, nil
}

// DrainStderr scrubs child stderr separately so untrusted stderr lines can NEVER inject
// adapter NDJSON protocol frames or spoof tool/approval evidence (P1-11).
func (b *supervisedTurnBridge) DrainStderr(_ context.Context, r io.Reader) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if _, err := b.stderrWriter.Write(append(append([]byte(nil), line...), '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// Drain reads the child's stdout pipe line-by-line until EOF. Structured Symmetry adapter
// NDJSON frames (`{"symmetry_event": ...}`) drive native tool observation, prompt approval
// confirmation, and steer confirmation; all regular output passes through the streaming scrubber.
func (b *supervisedTurnBridge) Drain(ctx context.Context, r io.Reader) error {
	defer b.failPendingConfirmations(fmt.Errorf("%w: supervised turn stream ended before ack", workroom.ErrTransportUncertain))
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if b.tryHandleAdapterEvent(ctx, line) {
			continue
		}
		if _, err := b.scrubWriter.Write(append(append([]byte(nil), line...), '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (b *supervisedTurnBridge) tryHandleAdapterEvent(ctx context.Context, line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) < 2 || trimmed[0] != '{' || !bytes.Contains(trimmed, []byte(`"symmetry_event"`)) {
		return false
	}
	var ev struct {
		Kind              string         `json:"symmetry_event"`
		Adapter           string         `json:"adapter"`
		NativeSessionID   string         `json:"native_session_id"`
		Tool              string         `json:"tool"`
		Mutating          *bool          `json:"mutating"`
		ApprovalRequestID string         `json:"approval_request_id"`
		Payload           map[string]any `json:"payload"`
		CommandID         string         `json:"command_id"`
		Accepted          *bool          `json:"accepted"`
		Error             string         `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &ev); err != nil || ev.Kind == "" {
		return false
	}
	switch ev.Kind {
	case "turn_stream_ready":
		adapterName := strings.TrimSpace(ev.Adapter)
		b.mu.Lock()
		if adapterName != "" && (b.expectedAdapter == "" || strings.EqualFold(adapterName, b.expectedAdapter)) {
			b.streamStarted = true
			b.adapterIdentified = true
		}
		if s := strings.TrimSpace(ev.NativeSessionID); s != "" {
			b.observedSessionID = s
		}
		b.mu.Unlock()
		return true

	case "turn_complete":
		adapterName := strings.TrimSpace(ev.Adapter)
		b.mu.Lock()
		if b.streamStarted && b.adapterIdentified && (adapterName == "" || b.expectedAdapter == "" || strings.EqualFold(adapterName, b.expectedAdapter)) {
			b.streamCompleted = true
		}
		if s := strings.TrimSpace(ev.NativeSessionID); s != "" {
			b.observedSessionID = s
		}
		b.mu.Unlock()
		return true

	case "tool_use":
		b.mu.Lock()
		toolName := strings.TrimSpace(ev.Tool)
		// P1-11: Classify mutating tools strictly daemon-side from knownMutatingTools!
		// NEVER allow a child event's `mutating: false` to override a known mutating tool!
		isMut := knownMutatingTools[strings.ToLower(toolName)]
		if !isMut && ev.Mutating != nil && *ev.Mutating {
			isMut = true
		}
		if isMut && toolName != "" {
			if b.rt != nil {
				if cleaned, err := b.rt.scrubText([]byte(toolName)); err == nil {
					toolName = strings.TrimSpace(string(cleaned))
				}
			}
			b.mutatingTools = append(b.mutatingTools, toolName)
		}
		b.mu.Unlock()
		return true

	case "approval_request":
		if ev.ApprovalRequestID == "" || b.sink == nil {
			return true
		}
		nativeID := ev.ApprovalRequestID
		controlApprovalID := nativeID
		// P1-08: Register the native prompt on Control's REAL `POST /api/v2/runs/:run_id/approvals`
		// endpoint and map Control's returned UUID <-> native prompt ID!
		if b.rt != nil && b.rt.client != nil && b.runToken != "" {
			promptPayload := map[string]any{"native_prompt_id": nativeID}
			if ev.Tool != "" {
				promptPayload["tool"] = ev.Tool
			}
			for k, v := range ev.Payload {
				promptPayload[k] = v
			}
			if rawP, mErr := json.Marshal(promptPayload); mErr == nil {
				if scrubbedP, sErr := b.rt.scrubStructured(rawP); sErr == nil {
					var cleanMap map[string]any
					if json.Unmarshal(scrubbedP, &cleanMap) == nil {
						promptPayload = cleanMap
					}
				}
			}
			receipt, reqErr := b.rt.client.RequestApproval(ctx, b.runToken, b.runID, control.ApprovalRequestBody{
				WorkroomID: b.workroomID,
				TurnID:     b.turnID,
				Payload:    promptPayload,
			})
			if reqErr != nil {
				return true
			}
			controlApprovalID = receipt.ApprovalID
		}
		decisionCh, ackCh, err := b.sink.RegisterPendingApproval(b.runID, controlApprovalID)
		if err != nil {
			return true
		}
		confirmCh := make(chan error, 1)
		b.mu.Lock()
		b.approvalConfirmChs[nativeID] = confirmCh
		b.mu.Unlock()
		go b.bridgeApprovalDecision(ctx, controlApprovalID, nativeID, decisionCh, ackCh, confirmCh)
		return true

	case "approval_ack":
		b.mu.Lock()
		ch := b.approvalConfirmChs[ev.ApprovalRequestID]
		delete(b.approvalConfirmChs, ev.ApprovalRequestID)
		b.mu.Unlock()
		if ch != nil {
			if ev.Error != "" || (ev.Accepted != nil && !*ev.Accepted) {
				ch <- fmt.Errorf("child rejected approval %s: %s", ev.ApprovalRequestID, ev.Error)
			} else {
				ch <- nil
			}
		}
		return true

	case "steer_ack":
		b.mu.Lock()
		ch := b.steerConfirmChs[ev.CommandID]
		delete(b.steerConfirmChs, ev.CommandID)
		b.mu.Unlock()
		if ch != nil {
			if ev.Error != "" || (ev.Accepted != nil && !*ev.Accepted) {
				ch <- fmt.Errorf("child rejected steer %s: %s", ev.CommandID, ev.Error)
			} else {
				ch <- nil
			}
		}
		return true

	default:
		return false
	}
}

func (b *supervisedTurnBridge) bridgeApprovalDecision(
	ctx context.Context,
	controlApprovalID string,
	nativePromptID string,
	decisionCh <-chan string,
	ackCh chan<- error,
	confirmCh <-chan error,
) {
	defer b.sink.UnregisterPendingApproval(b.runID, controlApprovalID)
	select {
	case decision := <-decisionCh:
		if err := b.writeControlFrame(map[string]any{
			"symmetry_control":    "approve_tool",
			"approval_request_id": nativePromptID,
			"control_approval_id": controlApprovalID,
			"decision":            decision,
		}); err != nil {
			ackCh <- err
			return
		}
		select {
		case err := <-confirmCh:
			ackCh <- err
		case <-ctx.Done():
			ackCh <- ctx.Err()
		}
	case <-ctx.Done():
		ackCh <- ctx.Err()
	}
}

// DeliverSteer writes one steer frame over the child's stdin control pipe and awaits
// the child's explicit `steer_ack` confirmation before allowing Relay to mark `applied` (P1-03).
func (b *supervisedTurnBridge) DeliverSteer(ctx context.Context, cmd workroom.Command) error {
	confirmCh := make(chan error, 1)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("supervised turn bridge closed")
	}
	b.steerConfirmChs[cmd.ID] = confirmCh
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.steerConfirmChs, cmd.ID)
		b.mu.Unlock()
	}()
	if err := b.writeControlFrame(map[string]any{
		"symmetry_control": "steer",
		"command_id":       cmd.ID,
		"command_seq":      cmd.CommandSeq,
		"payload":          json.RawMessage(cmd.Payload),
	}); err != nil {
		return err
	}
	select {
	case err := <-confirmCh:
		return err
	case <-ctx.Done():
		return fmt.Errorf("%w: %v", workroom.ErrTransportUncertain, ctx.Err())
	}
}

func (b *supervisedTurnBridge) writeControlFrame(frame map[string]any) error {
	if b.stdin == nil {
		return errors.New("child stdin control pipe is not connected")
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	b.stdinMu.Lock()
	defer b.stdinMu.Unlock()
	_, err = b.stdin.Write(encoded)
	return err
}

func (b *supervisedTurnBridge) failPendingConfirmations(err error) {
	b.mu.Lock()
	b.closed = true
	for id, ch := range b.approvalConfirmChs {
		select {
		case ch <- err:
		default:
		}
		delete(b.approvalConfirmChs, id)
	}
	for id, ch := range b.steerConfirmChs {
		select {
		case ch <- err:
		default:
		}
		delete(b.steerConfirmChs, id)
	}
	b.mu.Unlock()
}

// ObservedToolEvidence returns daemon-observed mutating tools strictly from the supervised
// adapter event stream. Returns `(&[]string{}, "observed")` ONLY when the daemon observed
// a complete adapter-identified turn lifecycle (`turn_stream_ready` with adapter + clean
// `turn_complete` on stdout); any unrecognized/incomplete stream returns `(nil, "unknown")` (P1-11).
func (b *supervisedTurnBridge) ObservedToolEvidence() (*[]string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.adapterIdentified || !b.streamStarted || !b.streamCompleted {
		return nil, "unknown"
	}
	out := append([]string{}, b.mutatingTools...)
	return &out, "observed"
}

// ObservedNativeSessionID returns the adapter-observed native session ID from the turn stream (P2-05).
func (b *supervisedTurnBridge) ObservedNativeSessionID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.adapterIdentified || !b.streamStarted || !b.streamCompleted {
		return ""
	}
	return b.observedSessionID
}

func (b *supervisedTurnBridge) FinishOutput() ([]byte, error) {
	return b.scrubWriter.Finish()
}
