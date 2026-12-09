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
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// runWorkroom exposes the production Workroom relay, admission, switch, diff, and
// snapshot-relay commands on symmetryd (P1-01, P1-03, P1-04, P1-06, P1-08, P1-09, P1-11, P2-05, P2-08, P2-09).
func runWorkroom(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("workroom requires a subcommand: relay|admit|switch|diff|stage-relay|import-relay")
	}
	switch args[0] {
	case "relay":
		return runWorkroomRelay(ctx, args[1:], stdout)
	case "admit":
		return runWorkroomAdmit(ctx, args[1:], stdout)
	case "switch":
		return runWorkroomSwitch(ctx, args[1:], stdout)
	case "diff":
		return runWorkroomDiff(ctx, args[1:], stdout)
	case "stage-relay":
		return runWorkroomStageRelay(ctx, args[1:], stdout)
	case "import-relay":
		return runWorkroomImportRelay(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown workroom subcommand %q", args[0])
	}
}

// liveControlConsumer represents one verified live native session receiving
// supervisory commands (`abort`, `steer`, `approve_tool`) in memory (P1-01, P1-08).
type liveControlConsumer struct {
	turnID           string
	tree             *proc.Tree
	ch               chan workroom.Command
	pendingApprovals map[string]chan string // approval_request_id -> response channel (P1-08)
	approvalAcks     map[string]chan error  // approval_request_id -> native delivery ack
}

// trackedSeedArtifact binds a materialized local seed file (`seed.json`, `SYMMETRY_SEED.md`)
// to the room sequence range / event IDs it was built from so live quarantine redaction
// immediately purges/invalidates it on disk (P1-06).
type trackedSeedArtifact struct {
	path     string
	maxSeq   int64
	eventIDs map[string]struct{}
}

// workroomTimelineSink records durable room events, handles live redaction tombstones,
// and routes supervisory commands strictly to registered live control consumers (never
// writing unredacted directives to disk or acknowledging bare JSON files) (P1-01, P1-06, P1-08, P2-05).
type workroomTimelineSink struct {
	mu            sync.Mutex
	out           io.Writer
	events        map[int64]workroom.Event
	order         []int64
	active        map[string]workroom.Turn
	consumers     map[string]*liveControlConsumer
	seedArtifacts map[string]trackedSeedArtifact
}

func newWorkroomTimelineSink(out io.Writer) *workroomTimelineSink {
	return &workroomTimelineSink{
		out:           out,
		events:        map[int64]workroom.Event{},
		active:        map[string]workroom.Turn{},
		consumers:     map[string]*liveControlConsumer{},
		seedArtifacts: map[string]trackedSeedArtifact{},
	}
}

func (s *workroomTimelineSink) Reset(_ context.Context, _ int64, _ int64, active []workroom.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = map[int64]workroom.Event{}
	s.order = nil
	s.active = map[string]workroom.Turn{}
	for _, t := range active {
		s.active[t.RunID+":"+t.TurnID] = t
	}
}

func (s *workroomTimelineSink) Event(_ context.Context, event workroom.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.events[event.Seq]; !exists {
		s.order = append(s.order, event.Seq)
	}
	s.events[event.Seq] = event
}

func (s *workroomTimelineSink) Tombstone(_ context.Context, seq int64, redactedID string) {
	s.mu.Lock()
	delete(s.events, seq)
	s.mu.Unlock()
	s.EvictQuarantinedArtifacts(seq, redactedID)
}

// TrackSeedArtifact registers a materialized `seed.json` or `SYMMETRY_SEED.md` file for
// automatic quarantine eviction if any covered room sequence or event ID is redacted (P1-06).
func (s *workroomTimelineSink) TrackSeedArtifact(path string, maxSeq int64, eventIDs []string) {
	if path == "" {
		return
	}
	idSet := make(map[string]struct{}, len(eventIDs))
	for _, id := range eventIDs {
		if id != "" {
			idSet[id] = struct{}{}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seedArtifacts[path] = trackedSeedArtifact{path: path, maxSeq: maxSeq, eventIDs: idSet}
}

// EvictQuarantinedArtifacts removes any tracked materialized seed file (`seed.json`,
// `SYMMETRY_SEED.md`) covering a quarantined sequence or event ID (P1-06).
func (s *workroomTimelineSink) EvictQuarantinedArtifacts(seq int64, redactedID string) {
	s.mu.Lock()
	var toRemove []string
	for path, art := range s.seedArtifacts {
		hitSeq := seq > 0 && (art.maxSeq == 0 || seq <= art.maxSeq)
		_, hitID := art.eventIDs[redactedID]
		if hitSeq || (redactedID != "" && hitID) {
			toRemove = append(toRemove, path)
			delete(s.seedArtifacts, path)
		}
	}
	s.mu.Unlock()
	for _, p := range toRemove {
		_ = os.Chmod(p, 0o600)
		_ = os.Remove(p)
	}
}

func (s *workroomTimelineSink) Chunk(_ context.Context, _, _ string, _ int64, _ string) {}

func (s *workroomTimelineSink) TurnStarted(_ context.Context, runID, turnID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[runID+":"+turnID] = workroom.Turn{RunID: runID, TurnID: turnID}
}

func (s *workroomTimelineSink) ActiveTurns(_ context.Context, active []workroom.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = map[string]workroom.Turn{}
	for _, t := range active {
		s.active[t.RunID+":"+t.TurnID] = t
	}
}

func (s *workroomTimelineSink) RegisterSessionControl(runID, turnID string, tree *proc.Tree) chan workroom.Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan workroom.Command, 16)
	s.consumers[runID] = &liveControlConsumer{
		turnID:           turnID,
		tree:             tree,
		ch:               ch,
		pendingApprovals: map[string]chan string{},
		approvalAcks:     map[string]chan error{},
	}
	return ch
}

// RegisterPendingApproval registers an active native tool approval prompt keyed by exact
// `approval_request_id` and returns `(decisionCh, ackCh)` so `DeliverCommand("approve_tool")`
// matches the exact pending prompt and verifies native response before ACKing Control (P1-08).
func (s *workroomTimelineSink) RegisterPendingApproval(runID, approvalRequestID string) (chan string, chan error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	consumer, ok := s.consumers[runID]
	if !ok || consumer == nil {
		return nil, nil, fmt.Errorf("no live supervised control consumer registered for run %s", runID)
	}
	decisionCh := make(chan string, 1)
	ackCh := make(chan error, 1)
	consumer.pendingApprovals[approvalRequestID] = decisionCh
	consumer.approvalAcks[approvalRequestID] = ackCh
	return decisionCh, ackCh, nil
}

// UnregisterPendingApproval removes a settled/expired pending approval prompt (P1-08).
func (s *workroomTimelineSink) UnregisterPendingApproval(runID, approvalRequestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.consumers[runID]; ok {
		delete(c.pendingApprovals, approvalRequestID)
		delete(c.approvalAcks, approvalRequestID)
	}
}

func (s *workroomTimelineSink) UnregisterSessionControl(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.consumers[runID]; ok {
		for id, ackCh := range c.approvalAcks {
			select {
			case ackCh <- errors.New("session ended before approval prompt answered"):
			default:
			}
			delete(c.approvalAcks, id)
		}
		close(c.ch)
		delete(s.consumers, runID)
	}
}

// DeliverCommand routes supervisory commands (`abort`, `steer`, `approve_tool`) strictly
// to a registered live supervised consumer (P1-01, P1-03, P1-06, P1-08):
//   - `abort` terminates the registered supervised process tree via `tree.Stop`!
//   - `approve_tool` matches the exact `approval_request_id` on an active pending prompt
//     and waits for native prompt delivery/response confirmation before returning nil!
//   - `steer` verifies the active turn matches target_turn_id, delivers to the live consumer
//     channel, and returns the exact verified `applied_in_turn_id` for Control ACK!
//   - Never writes raw/unredacted directive JSON files to disk (zero redaction-eviction leak).
func (s *workroomTimelineSink) DeliverCommand(ctx context.Context, cmd workroom.Command) (string, error) {
	var payloadMap map[string]any
	if len(cmd.Payload) > 0 {
		_ = json.Unmarshal(cmd.Payload, &payloadMap)
	}

	s.mu.Lock()
	consumer, ok := s.consumers[cmd.RunID]
	s.mu.Unlock()
	if !ok || consumer == nil {
		return "", fmt.Errorf("no live supervised control consumer registered for run %s", cmd.RunID)
	}

	switch cmd.Kind {
	case "abort":
		if consumer.tree == nil {
			return "", fmt.Errorf("run %s has no supervised process tree to abort", cmd.RunID)
		}
		if err := consumer.tree.Stop(ctx, launchStopGrace); err != nil {
			return "", fmt.Errorf("terminate supervised process tree for run %s: %w", cmd.RunID, err)
		}
		select {
		case consumer.ch <- cmd:
		default:
		}
		return consumer.turnID, nil

	case "approve_tool":
		if targetTurn, _ := payloadMap["target_turn_id"].(string); targetTurn != "" && targetTurn != consumer.turnID {
			return "", fmt.Errorf("command %s targets turn %q != live turn %q", cmd.ID, targetTurn, consumer.turnID)
		}
		if turnID, _ := payloadMap["turn_id"].(string); turnID != "" && turnID != consumer.turnID {
			return "", fmt.Errorf("command %s targets turn %q != live turn %q", cmd.ID, turnID, consumer.turnID)
		}
		approvalID, _ := payloadMap["approval_request_id"].(string)
		decision, _ := payloadMap["decision"].(string)
		if approvalID == "" || (decision != "approved" && decision != "rejected") {
			return "", fmt.Errorf("approve_tool command %s missing valid approval_request_id or decision", cmd.ID)
		}
		s.mu.Lock()
		decisionCh, hasPrompt := consumer.pendingApprovals[approvalID]
		ackCh := consumer.approvalAcks[approvalID]
		s.mu.Unlock()
		if !hasPrompt || decisionCh == nil || ackCh == nil {
			return "", fmt.Errorf("no active pending approval prompt %q on run %s", approvalID, cmd.RunID)
		}
		select {
		case decisionCh <- decision:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		select {
		case ackErr := <-ackCh:
			if ackErr != nil {
				return "", fmt.Errorf("native approval prompt %q delivery failed: %w", approvalID, ackErr)
			}
			return consumer.turnID, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}

	case "steer":
		if targetTurn, _ := payloadMap["target_turn_id"].(string); targetTurn != "" && targetTurn != consumer.turnID {
			return "", fmt.Errorf("command %s targets turn %q != live turn %q", cmd.ID, targetTurn, consumer.turnID)
		}
		if turnID, _ := payloadMap["turn_id"].(string); turnID != "" && turnID != consumer.turnID {
			return "", fmt.Errorf("command %s targets turn %q != live turn %q", cmd.ID, turnID, consumer.turnID)
		}
		select {
		case consumer.ch <- cmd:
			return consumer.turnID, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}

	default:
		return "", fmt.Errorf("unsupported command kind %q", cmd.Kind)
	}
}

// TailTurns returns the last N scrubbed non-quarantined room turns for switch fallback seeding (P2-05).
func (s *workroomTimelineSink) TailTurns(n int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for i := len(s.order) - 1; i >= 0 && len(out) < n; i-- {
		ev, ok := s.events[s.order[i]]
		if !ok || ev.Kind == "quarantined_tombstone" {
			continue
		}
		var p map[string]any
		_ = json.Unmarshal(ev.Payload, &p)
		if body, ok := p["body"].(string); ok && strings.TrimSpace(body) != "" {
			out = append(out, fmt.Sprintf("[seq %d %s] %s", ev.Seq, ev.Kind, body))
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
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

func runWorkroomRelay(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom relay", flag.ContinueOnError)
	workroomID := flags.String("workroom", "", "workroom UUID")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*workroomID) == "" {
		return errors.New("workroom relay requires --workroom")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	sink := newWorkroomTimelineSink(stdout)
	relay := workroom.NewRelay(*workroomID, rt.store, sink)
	if cursor, ok, err := rt.store.WorkroomCursor(ctx, *workroomID); err == nil && ok {
		relay.Restore(cursor.AfterSeq, cursor.RedactionVersion)
	}

	dial := func(dialCtx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
		return ws.Dial(dialCtx, rawURL, protocols, headers)
	}

	client := workroom.NewClient(rt.enrollment.ControlURL, rt.token, *workroomID, relay, dial)
	relay.SetTurnOutcomeCommandAcknowledger(client.AckCommandOutcomeForTurn)
	relay.SetCommandResultHandler(func(cmdCtx context.Context, cmd workroom.Command) (string, error) {
		return sink.DeliverCommand(cmdCtx, cmd)
	})
	relay.SetQuarantineHook(func(seq int64, redactedID string) {
		client.PurgeQuarantinedCommands(seq, redactedID)
		sink.EvictQuarantinedArtifacts(seq, redactedID)
	})
	return client.Run(ctx)
}

func runWorkroomAdmit(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom admit", flag.ContinueOnError)
	workroomID := flags.String("workroom", "", "workroom UUID")
	profile := flags.String("profile", "", "optional target agent profile filter")
	requestID := flags.String("request", "", "optional execution_request UUID filter")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	seedPath := flags.String("seed-path", "", "optional local switch seed path to materialize into turn")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*workroomID) == "" {
		return errors.New("workroom admit requires --workroom")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	launchID := newLaunchIncarnationID()
	admitted, err := rt.client.AdmitWorkroomRequest(ctx, rt.token, *workroomID, control.AdmitRequest{
		RequestID:          *requestID,
		TargetAgentProfile: *profile,
		LaunchID:           launchID,
	})
	if err != nil {
		return err
	}

	argv := flags.Args()
	if len(argv) == 0 {
		return writeJSON(stdout, admitted)
	}

	// P1-01 & P1-08: Wire a REAL live relay sink & consumer directly into admit (NEVER pass nil!).
	sink := newWorkroomTimelineSink(stdout)
	wsClient, _, stopRelay := startWorkroomLiveRelay(ctx, rt, *workroomID, sink)
	defer stopRelay()

	return executeAdmittedTurn(ctx, rt, admitted, *worktreePath, *seedPath, "", launchID, argv, sink, wsClient, stdout)
}

// executeAdmittedTurn runs an admitted Workroom turn through Goal 0012's supervised
// process tree (`proc.StartTree`) with:
//   - Local physical writer lock acquisition bound to Control's atomic writer admission (P1-01),
//   - Isolated read-only snapshot checkout for readonly/reconciliation turns so mutations
//     can NEVER touch the live writer worktree (P1-04),
//   - Materialized scrubbed seed written & verified BEFORE StartTurn registers the cut (P1-03),
//   - Streaming pre-emission scrubbing (NO raw stdout.log written to disk!) (P1-06),
//   - Real content-digest before/after worktree evidence + scrubbed native tool receipts (P1-11),
//   - Live scrubbed Diff projection pushed to `PUT /api/v2/tasks/:task_id/diff` (P2-08/P2-09).
func executeAdmittedTurn(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	worktreePath string,
	localSeedPath string,
	stagingHome string,
	launchID string,
	argv []string,
	sink *workroomTimelineSink,
	wsClient *workroom.Client,
	stdout io.Writer,
) error {
	identity, err := worktreeid.Resolve(ctx, worktreePath)
	if err != nil {
		return fmt.Errorf("resolve worktree for admitted turn: %w", err)
	}

	// P1-01: Verify resolved `--path` physical WorktreeID matches Control's admitted worktree
	// BEFORE acquiring the local writer lock or starting ANY child process!
	if err := verifyAdmittedWorktreeIdentity(ctx, rt, admitted, identity); err != nil {
		return err
	}

	turnID := "turn-" + newLaunchIncarnationID()
	if launchID == "" {
		launchID = newLaunchIncarnationID()
	}
	receiptID := newLaunchIncarnationID()
	if sink == nil {
		sink = newWorkroomTimelineSink(stdout)
	}

	// P1-01: Writer turns acquire the local physical writer lock in SQLite bound to Control's
	// atomically admitted `(run_id, claim_id, generation, runtime_epoch)` BEFORE launching!
	if admitted.AccessMode == "writer" {
		claimed, err := rt.store.ClaimLocalWorktreeLock(ctx, identity.WorktreeID, admitted.RunID, turnID, "")
		if err != nil {
			return fmt.Errorf("acquire local writer lock: %w", err)
		}
		if !claimed {
			return agentswitch.ErrWorktreeBusy
		}
	}

	// Capture before-turn content-sensitive worktree snapshot (P1-11).
	beforeSnap, err := agentswitch.GitStatus(ctx, identity.Toplevel)
	if err != nil {
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return fmt.Errorf("capture before-turn worktree state: %w", err)
	}

	// Prepare ephemeral turn dir (removed immediately after turn settles; no raw stdout.log ever written!).
	turnDir, err := os.MkdirTemp("", "symmetry-turn-*")
	if err != nil {
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return err
	}
	defer os.RemoveAll(turnDir)

	// P1-03: Materialize & verify the exact scrubbed seed payload BEFORE registering the cut via StartTurn.
	seedPayload := map[string]any{}
	for k, v := range admitted.SeedPayload {
		seedPayload[k] = v
	}
	if localSeedPath != "" {
		if rawLocalSeed, readErr := os.ReadFile(localSeedPath); readErr == nil && len(rawLocalSeed) > 0 {
			scrubbedSeed, scrubErr := rt.scrubText(rawLocalSeed)
			if scrubErr != nil {
				if admitted.AccessMode == "writer" {
					_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
				}
				return fmt.Errorf("scrub local switch seed: %w", scrubErr)
			}
			seedPayload["constructed_seed_markdown"] = string(scrubbedSeed)
		}
	}
	rawSeedBytes, err := json.Marshal(seedPayload)
	if err != nil {
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return err
	}
	scrubbedSeedBytes, err := rt.scrubStructured(rawSeedBytes)
	if err != nil {
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return fmt.Errorf("scrub turn seed payload: %w", err)
	}
	seedFile := filepath.Join(turnDir, "seed.json")
	if err := os.WriteFile(seedFile, scrubbedSeedBytes, 0o400); err != nil {
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return err
	}
	seedSum := sha256.Sum256(scrubbedSeedBytes)
	seedSHA := hex.EncodeToString(seedSum[:])
	sink.TrackSeedArtifact(seedFile, admitted.SeedRoomSeq, nil)
	if localSeedPath != "" {
		sink.TrackSeedArtifact(localSeedPath, admitted.SeedRoomSeq, nil)
	}

	// P1-04: Enforce real read-only isolation for readonly/reconciliation turns by running the
	// child inside a detached Goal 0012 shadow-backed read-only snapshot directory (chmod 0500/0400),
	// scrubbing env vars pointing at the live checkout, and verifying integrity afterward!
	execDir := identity.Toplevel
	var roBeforeDigest string
	if admitted.AccessMode == "readonly" {
		roDir, digest, cleanupRO, roErr := materializeReadOnlySnapshotFromShadow(ctx, identity.Toplevel)
		if roErr != nil {
			return fmt.Errorf("create isolated read-only snapshot: %w", roErr)
		}
		defer cleanupRO()
		execDir = roDir
		roBeforeDigest = digest
	}

	// P1-06: Stream child stdout/stderr strictly through Goal 0012's streaming scrubber in memory
	// via an OS pipe — NEVER writing unscrubbed raw bytes to stdout.log on disk!
	scrubWriter, err := newScrubStreamWriter(rt.boundary)
	if err != nil {
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return err
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return fmt.Errorf("create scrubbed output pipe: %w", err)
	}
	drainDone := make(chan error, 1)
	go func() {
		defer outRead.Close()
		_, copyErr := io.Copy(scrubWriter, outRead)
		drainDone <- copyErr
	}()

	toolReceiptFile := filepath.Join(turnDir, "native-tool-receipt.json")
	seedReceiptFile := filepath.Join(turnDir, "seed-receipt.json")

	extraEnv := []string{
		"SYMMETRY_RUN_ID=" + admitted.RunID,
		"SYMMETRY_TURN_ID=" + turnID,
		"SYMMETRY_WORKROOM_ID=" + admitted.WorkroomID,
		"SYMMETRY_ACCESS_MODE=" + admitted.AccessMode,
		"SYMMETRY_SEED_FILE=" + seedFile,
		"SYMMETRY_SEED_SHA256=" + seedSHA,
		"SYMMETRY_SEED_RECEIPT_FILE=" + seedReceiptFile,
		"SYMMETRY_TOOL_RECEIPT_FILE=" + toolReceiptFile,
		"SYMMETRY_SEED_ROOM_SEQ=" + fmt.Sprintf("%d", admitted.SeedRoomSeq),
	}
	if seededSession, ok := seedPayload["seeded_target_session_id"].(string); ok && seededSession != "" {
		extraEnv = append(extraEnv, "SYMMETRY_SEEDED_SESSION="+seededSession)
	}
	if stagingHome != "" {
		// P2-05: Wire converted session staging home directly into replacement writer B!
		extraEnv = append(extraEnv, "SYMMETRY_STAGING_HOME="+stagingHome, "SYMMETRY_RESUME_SESSION=1")
	}
	childEnv := buildScrubbedChildEnv(admitted.AccessMode, identity.Toplevel, execDir, extraEnv)

	// Start the supervised child process tree with the materialized seed file and piped stdout/stderr.
	tree, err := proc.StartTree(proc.Spec{
		Path:   argv[0],
		Args:   argv[1:],
		Dir:    execDir,
		Env:    childEnv,
		Stdout: outWrite,
		Stderr: outWrite,
	})
	// Close parent's write end of the pipe immediately after child inherits it so
	// io.Copy(scrubWriter, outRead) sees EOF as soon as the supervised tree exits!
	_ = outWrite.Close()
	if err != nil {
		<-drainDone
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return fmt.Errorf("start admitted workroom turn: %w", err)
	}

	sink.RegisterSessionControl(admitted.RunID, turnID, tree)
	defer sink.UnregisterSessionControl(admitted.RunID)

	// P1-03: Read and verify `SYMMETRY_SEED_RECEIPT_FILE` written by the child/adapter after
	// consuming `seed.json` BEFORE calling StartTurn with that verified `seed_receipt`!
	seedReceipt, seedErr := waitAndVerifySeedReceipt(ctx, seedReceiptFile, admitted.RunID, turnID, admitted.SeedRoomSeq, seedSHA, 3*time.Second)
	if seedErr != nil {
		_ = tree.Stop(ctx, launchStopGrace)
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return fmt.Errorf("verify child seed receipt before StartTurn: %w", seedErr)
	}

	startReq := control.StartTurnRequest{
		TurnID:       turnID,
		SteerMode:    "unsupported",
		RuntimeEpoch: admitted.RuntimeEpoch,
		ClaimID:      admitted.ClaimID,
		Generation:   admitted.Generation,
	}
	if seedReceipt != nil {
		seq := seedReceipt.SeedRoomSeq
		startReq.SeedRoomSeq = &seq
		startReq.SeedReceipt = seedReceipt
	}
	if err := rt.client.StartTurn(ctx, admitted.RunToken, admitted.RunID, startReq); err != nil {
		_ = tree.Stop(ctx, launchStopGrace)
		if admitted.AccessMode == "writer" {
			_ = rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, "")
		}
		return fmt.Errorf("start admitted turn: %w", err)
	}

	waitErr := tree.Wait()
	mechanism, stopErr := proveStoppedTree(ctx, tree)
	if stopErr != nil {
		<-drainDone
		return fmt.Errorf("prove admitted turn stopped: %w", stopErr)
	}
	if drainErr := <-drainDone; drainErr != nil {
		return fmt.Errorf("drain scrubbed turn output pipe: %w", drainErr)
	}

	// Record durable stop proof receipt and release local writer lock for writer turns (P1-01, P1-09).
	if admitted.AccessMode == "writer" {
		if relErr := rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
			WorktreeID:     identity.WorktreeID,
			OwnerRunID:     admitted.RunID,
			OwnerSessionID: turnID,
			LaunchID:       launchID,
			ReceiptID:      receiptID,
			ClaimID:        admitted.ClaimID,
			Generation:     admitted.Generation,
			RuntimeEpoch:   admitted.RuntimeEpoch,
			OSMechanism:    mechanism,
			Pid:            tree.Pid(),
			ProvenAt:       utcNow(),
		}); relErr != nil {
			return fmt.Errorf("journal durable writer stop proof: %w", relErr)
		}
		if unlockErr := rt.store.ReleaseLocalWorktreeLock(ctx, identity.WorktreeID, ""); unlockErr != nil {
			return fmt.Errorf("release local writer lock after stop proof: %w", unlockErr)
		}
	}

	afterSnap, err := agentswitch.GitStatus(ctx, identity.Toplevel)
	if err != nil {
		return fmt.Errorf("capture after-turn worktree state: %w", err)
	}

	// P1-04: Fail closed if a readonly/reconciliation turn mutated the live writer checkout
	// OR tampered with its isolated read-only snapshot directory!
	if admitted.AccessMode == "readonly" {
		if afterSnap.HEAD != beforeSnap.HEAD || afterSnap.StatusSHA256 != beforeSnap.StatusSHA256 || afterSnap.ContentSHA256 != beforeSnap.ContentSHA256 {
			return errors.New("readonly boundary violation: live writer checkout mutated during readonly turn")
		}
		if roAfter, hErr := hashTreeReadOnly(execDir); hErr != nil || roAfter != roBeforeDigest {
			return errors.New("readonly boundary violation: isolated read-only snapshot directory mutated")
		}
	}

	// Push scrubbed live Diff projection to Control when a task_id is bound (P2-08/P2-09).
	var diffErrMsg string
	if admitted.TaskID != "" {
		if dErr := reportDiffProjection(ctx, rt, wsClient, admitted.TaskID, afterSnap); dErr != nil {
			diffErrMsg = dErr.Error()
		}
	}

	scrubbedOutput, err := scrubWriter.Finish()
	if err != nil {
		return fmt.Errorf("finish scrubbing turn output: %w", err)
	}
	replyBody := strings.TrimSpace(string(scrubbedOutput))
	if replyBody == "" {
		replyBody = "NO_REPLY"
	}

	mutatedFiles := 0
	if afterSnap.ContentSHA256 != beforeSnap.ContentSHA256 || afterSnap.StatusSHA256 != beforeSnap.StatusSHA256 || afterSnap.HEAD != beforeSnap.HEAD {
		mutatedFiles = afterSnap.Dirty
		if mutatedFiles == 0 {
			mutatedFiles = 1
		}
	}

	// P1-11: Read and scrub native tool receipt; NEVER synthesize an empty `[]` when the
	// receipt is missing, unreadable, invalid, or not bound to exact `(run_id, turn_id)`!
	// Uses `*[]string` so `&[]string{}` serializes explicitly as `"mutating_tools": []`!
	mutatingTools, evidenceStatus := readScrubbedToolReceipt(rt, toolReceiptFile, admitted.RunID, turnID)

	msgReq := control.RoomMessageRequest{
		WorkroomID:             admitted.WorkroomID,
		TurnID:                 turnID,
		Body:                   replyBody,
		ClaimID:                admitted.ClaimID,
		Generation:             admitted.Generation,
		BeforeHead:             beforeSnap.HEAD,
		AfterHead:              afterSnap.HEAD,
		BeforeStatusSHA256:     beforeSnap.StatusSHA256,
		AfterStatusSHA256:      afterSnap.StatusSHA256,
		BeforeContentSHA256:    beforeSnap.ContentSHA256,
		AfterContentSHA256:     afterSnap.ContentSHA256,
		MutatedFiles:           mutatedFiles,
		MutatingTools:          mutatingTools,
		MutationEvidenceStatus: evidenceStatus,
	}

	ack, pubErr := rt.client.PublishRoomMessage(ctx, admitted.RunToken, admitted.RunID, msgReq)
	if pubErr != nil {
		var apiErr *control.APIError
		if errors.As(pubErr, &apiErr) && apiErr.Status == http.StatusConflict && strings.HasPrefix(apiErr.Code, "stale_room_seq") {
			if holdErr := rt.client.HoldStaleReply(ctx, admitted.RunToken, admitted.RunID, control.HeldDraftRequest{
				WorkroomID: admitted.WorkroomID,
				TurnID:     turnID,
				Body:       replyBody,
				ClaimID:    admitted.ClaimID,
				Generation: admitted.Generation,
			}); holdErr != nil {
				return fmt.Errorf("hold stale reply after %v: %w", pubErr, holdErr)
			}
			return writeJSON(stdout, map[string]any{
				"run_id":  admitted.RunID,
				"turn_id": turnID,
				"held":    true,
			})
		}
		return fmt.Errorf("publish admitted turn reply: %w", pubErr)
	}

	return writeJSON(stdout, map[string]any{
		"run_id":        admitted.RunID,
		"turn_id":       turnID,
		"seed_sha256":   seedSHA,
		"silent":        ack.Silent,
		"seq":           ack.Seq,
		"room_seq":      ack.RoomSeq,
		"mutated_files": mutatedFiles,
		"diff_err":      diffErrMsg,
		"exit_err":      errString(waitErr),
	})
}

// readScrubbedToolReceipt parses and scrubs a turn's native tool receipt file.
// Missing, unreadable, malformed, or unbound `(run_id, turn_id)` receipts return
// `(nil, "unknown")`, while a verified empty receipt returns `(&[]string{}, "observed")`
// so JSON serializes `"mutating_tools": []` explicitly on the wire (P1-11).
func readScrubbedToolReceipt(rt *daemonRuntime, path, expectedRunID, expectedTurnID string) (*[]string, string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "unknown"
	}
	var receipt struct {
		RunID         string   `json:"run_id"`
		TurnID        string   `json:"turn_id"`
		Observed      bool     `json:"observed"`
		MutatingTools []string `json:"mutating_tools"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil || !receipt.Observed || receipt.MutatingTools == nil {
		return nil, "unknown"
	}
	if receipt.RunID != expectedRunID || receipt.TurnID != expectedTurnID {
		return nil, "unknown"
	}
	scrubbed := make([]string, 0, len(receipt.MutatingTools))
	for _, tool := range receipt.MutatingTools {
		cleaned, scrubErr := rt.scrubText([]byte(tool))
		if scrubErr != nil {
			return nil, "unknown"
		}
		scrubbed = append(scrubbed, strings.TrimSpace(string(cleaned)))
	}
	return &scrubbed, "observed"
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

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
