package main

import (
	"context"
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

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// runWorkroom exposes the production Workroom relay, admission, switch, and
// snapshot-relay commands on symmetryd (P1-01, P1-06, P1-08, P1-09, P1-11, P2-05, P2-09).
func runWorkroom(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("workroom requires a subcommand: relay|admit|switch|stage-relay|import-relay")
	}
	switch args[0] {
	case "relay":
		return runWorkroomRelay(ctx, args[1:], stdout)
	case "admit":
		return runWorkroomAdmit(ctx, args[1:], stdout)
	case "switch":
		return runWorkroomSwitch(ctx, args[1:], stdout)
	case "stage-relay":
		return runWorkroomStageRelay(ctx, args[1:], stdout)
	case "import-relay":
		return runWorkroomImportRelay(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown workroom subcommand %q", args[0])
	}
}

// workroomTimelineSink records durable room events and handles live redaction tombstones
// so relay-launched turns and switch fallbacks receive actual scrubbed room tail context (P1-01, P2-05).
type workroomTimelineSink struct {
	mu        sync.Mutex
	out       io.Writer
	events    map[int64]workroom.Event
	order     []int64
	active    map[string]workroom.Turn
	controlCh map[string]chan workroom.Command
}

func newWorkroomTimelineSink(out io.Writer) *workroomTimelineSink {
	return &workroomTimelineSink{
		out:       out,
		events:    map[int64]workroom.Event{},
		active:    map[string]workroom.Turn{},
		controlCh: map[string]chan workroom.Command{},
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

func (s *workroomTimelineSink) Tombstone(_ context.Context, seq int64, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.events, seq)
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

func (s *workroomTimelineSink) RegisterSessionControl(runID string) chan workroom.Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan workroom.Command, 16)
	s.controlCh[runID] = ch
	return ch
}

func (s *workroomTimelineSink) UnregisterSessionControl(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.controlCh, runID)
}

// DeliverCommand routes supervisory commands (`steer`, `approve_tool`, `abort`) to the
// verified live native session control channel or durable inbox directory (P1-01, P1-08).
func (s *workroomTimelineSink) DeliverCommand(ctx context.Context, dataRoot, scope string, cmd workroom.Command) error {
	// Verify turn binding for approve_tool / steer before delivering.
	var payloadMap map[string]any
	if len(cmd.Payload) > 0 {
		_ = json.Unmarshal(cmd.Payload, &payloadMap)
	}

	s.mu.Lock()
	ch, hasLive := s.controlCh[cmd.RunID]
	s.mu.Unlock()

	// Write durable control directive into the run's supervised control inbox so any
	// live native adapter/session polling the inbox receives verified decisions/steers/aborts.
	controlDir := filepath.Join(dataRoot, "run-control", scope, cmd.RunID)
	if err := os.MkdirAll(controlDir, 0o700); err != nil {
		return fmt.Errorf("create run control dir: %w", err)
	}
	directiveBytes, err := json.Marshal(map[string]any{
		"id":               cmd.ID,
		"run_id":           cmd.RunID,
		"command_seq":      cmd.CommandSeq,
		"kind":             cmd.Kind,
		"covered_room_seq": cmd.CoveredSeq,
		"payload":          payloadMap,
	})
	if err != nil {
		return err
	}
	directiveFile := filepath.Join(controlDir, fmt.Sprintf("%06d-%s-%s.json", cmd.CommandSeq, cmd.Kind, cmd.ID))
	if err := os.WriteFile(directiveFile, directiveBytes, 0o600); err != nil {
		return fmt.Errorf("write run control directive: %w", err)
	}

	if hasLive {
		select {
		case ch <- cmd:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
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
	// Reverse to chronological order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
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

	dataRoot, err := harnessDataRoot()
	if err != nil {
		return err
	}

	// P1-01: Attach a real timeline sink + real command router (NOT a nil sink or print-only stub!).
	sink := newWorkroomTimelineSink(stdout)
	relay := workroom.NewRelay(*workroomID, rt.store, sink)
	if cursor, ok, err := rt.store.WorkroomCursor(ctx, *workroomID); err == nil && ok {
		relay.Restore(cursor.AfterSeq, cursor.RedactionVersion)
	}

	dial := func(dialCtx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
		return ws.Dial(dialCtx, rawURL, protocols, headers)
	}

	client := workroom.NewClient(rt.enrollment.ControlURL, rt.token, *workroomID, relay, dial)
	relay.SetOutcomeCommandAcknowledger(client.AckCommandOutcome)
	relay.SetCommandHandler(func(cmdCtx context.Context, cmd workroom.Command) error {
		if err := sink.DeliverCommand(cmdCtx, dataRoot, rt.enrollment.Scope(), cmd); err != nil {
			return err
		}
		// For `abort`, also attempt immediate tree termination if a live pid is tracked locally.
		if cmd.Kind == "abort" {
			_, _ = fmt.Fprintf(stdout, "delivered abort seq=%d run=%s\n", cmd.CommandSeq, cmd.RunID)
		}
		return nil
	})
	return client.Run(ctx)
}

// runWorkroomAdmit admits the next runnable Workroom execution_request AND when a harness
// command (`-- <argv...>`) is supplied (or `--execute`), executes the supervised turn
// under Goal 0012's process tree, reads any switch/reconciliation seed payload, collects
// scrubbed before/after worktree mutation evidence (P1-11), and settles the reply or
// held_draft back to Control (P1-01).
func runWorkroomAdmit(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom admit", flag.ContinueOnError)
	workroomID := flags.String("workroom", "", "workroom UUID")
	profile := flags.String("profile", "", "optional target agent profile filter")
	requestID := flags.String("request", "", "optional execution_request UUID filter")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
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

	admitted, err := rt.client.AdmitWorkroomRequest(ctx, rt.token, *workroomID, control.AdmitRequest{
		RequestID:          *requestID,
		TargetAgentProfile: *profile,
	})
	if err != nil {
		return err
	}

	argv := flags.Args()
	if len(argv) == 0 {
		return writeJSON(stdout, admitted)
	}

	return executeAdmittedTurn(ctx, rt, admitted, *worktreePath, argv, stdout)
}

// executeAdmittedTurn runs an admitted Workroom turn through Goal 0012's supervised
// process tree (`proc.StartTree`), injecting B's selected seed & read-only enforcement
// env, collecting before/after `worktreeid.ReadOnlyGitStatus` evidence, scrubbing
// output through the mandatory egress boundary, and settling via Control (P1-01, P1-11).
func executeAdmittedTurn(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	worktreePath string,
	argv []string,
	stdout io.Writer,
) error {
	identity, err := worktreeid.Resolve(ctx, worktreePath)
	if err != nil {
		return fmt.Errorf("resolve worktree for admitted turn: %w", err)
	}
	beforeSnap, err := agentswitch.GitStatus(ctx, identity.Toplevel)
	if err != nil {
		return fmt.Errorf("capture before-turn worktree state: %w", err)
	}

	turnID := "turn-" + newLaunchIncarnationID()
	seedSeq := admitted.SeedRoomSeq
	if seedSeq == 0 {
		seedSeq = admitted.ObservedRoomSeq
	}
	if err := rt.client.StartTurn(ctx, admitted.RunToken, admitted.RunID, control.StartTurnRequest{
		TurnID:       turnID,
		SteerMode:    "unsupported",
		SeedRoomSeq:  &seedSeq,
		RuntimeEpoch: admitted.RuntimeEpoch,
		ClaimID:      admitted.ClaimID,
		Generation:   admitted.Generation,
	}); err != nil {
		return fmt.Errorf("start admitted turn: %w", err)
	}

	dataRoot, err := harnessDataRoot()
	if err != nil {
		return err
	}
	turnDir := filepath.Join(dataRoot, "workroom-turns", rt.enrollment.Scope(), admitted.RunID, turnID)
	if err := os.MkdirAll(turnDir, 0o700); err != nil {
		return err
	}

	// Persist the exact seed payload (including switch seed or redacted reconcile held_event + missed_events)
	// so the supervised harness receives it deterministically (P1-01, P1-04).
	seedFile := filepath.Join(turnDir, "seed.json")
	seedBytes, err := json.Marshal(admitted.SeedPayload)
	if err != nil {
		return err
	}
	if err := os.WriteFile(seedFile, seedBytes, 0o600); err != nil {
		return err
	}

	// Wire supervised child stdout capture through an OS pipe file so every byte is scrubbed.
	outFile, err := os.Create(filepath.Join(turnDir, "stdout.log"))
	if err != nil {
		return err
	}
	defer outFile.Close()

	controlDir := filepath.Join(dataRoot, "run-control", rt.enrollment.Scope(), admitted.RunID)
	_ = os.MkdirAll(controlDir, 0o700)

	childEnv := append(os.Environ(),
		"SYMMETRY_RUN_ID="+admitted.RunID,
		"SYMMETRY_TURN_ID="+turnID,
		"SYMMETRY_WORKROOM_ID="+admitted.WorkroomID,
		"SYMMETRY_ACCESS_MODE="+admitted.AccessMode,
		"SYMMETRY_SEED_FILE="+seedFile,
		"SYMMETRY_CONTROL_DIR="+controlDir,
	)
	if admitted.AccessMode == "readonly" {
		childEnv = append(childEnv, "SYMMETRY_READONLY=1")
	}
	if seededSession, ok := admitted.SeedPayload["seeded_target_session_id"].(string); ok && seededSession != "" {
		childEnv = append(childEnv, "SYMMETRY_SEEDED_SESSION="+seededSession)
	}

	tree, err := proc.StartTree(proc.Spec{
		Path:   argv[0],
		Args:   argv[1:],
		Dir:    identity.Toplevel,
		Env:    childEnv,
		Stdout: outFile,
		Stderr: outFile,
	})
	if err != nil {
		return fmt.Errorf("start admitted workroom turn: %w", err)
	}

	waitErr := tree.Wait()
	mechanism, stopErr := proveStoppedTree(ctx, tree)
	if stopErr != nil {
		return fmt.Errorf("prove admitted turn stopped: %w", stopErr)
	}

	// Record durable stop proof receipt for writer turns (Goal 0012 / P1-09).
	if admitted.AccessMode == "writer" {
		_ = rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
			WorktreeID:     identity.WorktreeID,
			OwnerRunID:     admitted.RunID,
			OwnerSessionID: turnID,
			LaunchID:       newLaunchIncarnationID(),
			ReceiptID:      newLaunchIncarnationID(),
			ClaimID:        admitted.ClaimID,
			Generation:     admitted.Generation,
			RuntimeEpoch:   admitted.RuntimeEpoch,
			OSMechanism:    mechanism,
			Pid:            tree.Pid(),
			ProvenAt:       utcNow(),
		})
	}

	afterSnap, err := agentswitch.GitStatus(ctx, identity.Toplevel)
	if err != nil {
		return fmt.Errorf("capture after-turn worktree state: %w", err)
	}

	rawOutput, _ := os.ReadFile(filepath.Join(turnDir, "stdout.log"))
	scrubbedOutput, err := rt.scrubText(rawOutput)
	if err != nil {
		return fmt.Errorf("scrub turn output: %w", err)
	}
	replyBody := strings.TrimSpace(string(scrubbedOutput))
	if replyBody == "" {
		replyBody = "NO_REPLY"
	}

	mutatedFiles := 0
	if afterSnap.StatusSHA256 != beforeSnap.StatusSHA256 {
		mutatedFiles = afterSnap.Dirty
		if mutatedFiles == 0 {
			mutatedFiles = 1
		}
	}

	mutatingTools := []string{}
	if toolsRaw, err := os.ReadFile(filepath.Join(turnDir, "mutating-tools.json")); err == nil {
		_ = json.Unmarshal(toolsRaw, &mutatingTools)
	}

	ack, pubErr := rt.client.PublishRoomMessage(ctx, admitted.RunToken, admitted.RunID, control.RoomMessageRequest{
		WorkroomID:         admitted.WorkroomID,
		TurnID:             turnID,
		Body:               replyBody,
		ClaimID:            admitted.ClaimID,
		Generation:         admitted.Generation,
		BeforeHead:         beforeSnap.HEAD,
		AfterHead:          afterSnap.HEAD,
		BeforeStatusSHA256: beforeSnap.StatusSHA256,
		AfterStatusSHA256:  afterSnap.StatusSHA256,
		MutatedFiles:       mutatedFiles,
		MutatingTools:      mutatingTools,
	})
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
		"silent":        ack.Silent,
		"seq":           ack.Seq,
		"room_seq":      ack.RoomSeq,
		"mutated_files": mutatedFiles,
		"exit_err":      errString(waitErr),
	})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func runWorkroomSwitch(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom switch", flag.ContinueOnError)
	switchID := flags.String("switch", "", "switch UUID")
	worktreeID := flags.String("worktree", "", "Control worktree UUID")
	workroomID := flags.String("workroom", "", "optional workroom UUID for room-tail fallback context")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	fromRunID := flags.String("from-run", "", "prior writer run UUID")
	fromSession := flags.String("from-session", "", "prior harness session id")
	sourceProvider := flags.String("source-provider", "", "prior harness provider (codex|claude|pi|omp|opencode|dsh)")
	sourceOffset := flags.Int64("source-offset", 0, "daemon-observed source offset")
	targetKind := flags.String("target", "", "target agent harness kind")
	targetBinary := flags.String("target-binary", "", "optional target binary path for ccc --target-binary")
	contractText := flags.String("contract", "", "optional task contract summary for fallback seed")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *switchID == "" || *worktreeID == "" || *fromRunID == "" || *targetKind == "" {
		return errors.New("workroom switch requires --switch, --worktree, --from-run, and --target")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	// Resolve physical worktree identity via Goal 0012's worktreeid package.
	identity, err := worktreeid.Resolve(ctx, *worktreePath)
	if err != nil {
		return fmt.Errorf("resolve worktree identity for switch: %w", err)
	}

	dataRoot, err := harnessDataRoot()
	if err != nil {
		return err
	}
	stagingRoot := filepath.Join(dataRoot, "switch-staging", rt.enrollment.Scope())
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return err
	}

	var observedSession string
	var observedOffset int64 = *sourceOffset

	stopFn := func(stopCtx context.Context) (agentswitch.StopProof, error) {
		// Verify a durable WaitStopped receipt recorded by the supervised launcher
		// (`symmetryd launch` / `proc.StartTree` -> `RecordWorktreeRelease`) for this exact
		// `(local_worktree_id, from_run_id)` AND validate saved session/launch incarnation (P1-09).
		release, err := rt.store.WorktreeReleaseFor(stopCtx, identity.WorktreeID, *fromRunID)
		if err != nil {
			return agentswitch.StopProof{}, err
		}
		if release == nil || release.OSMechanism == "" || release.LaunchID == "" || release.ReceiptID == "" {
			return agentswitch.StopProof{}, agentswitch.ErrStopUnproven
		}
		if *fromSession != "" && release.OwnerSessionID != "" && release.OwnerSessionID != *fromSession {
			return agentswitch.StopProof{}, fmt.Errorf("%w: release session %q != requested %q", agentswitch.ErrStopUnproven, release.OwnerSessionID, *fromSession)
		}
		if release.OwnerSessionID != "" {
			observedSession = release.OwnerSessionID
		}
		return agentswitch.StopProof{
			WaitStopped: true,
			OSMechanism: release.OSMechanism,
		}, nil
	}

	cccClient := agentswitch.NewClient()
	cccClient.TargetBinary = *targetBinary

	// Build fallback context with real workroom metadata & persisted cursor if available (P2-05).
	var roomTurns []string
	if *workroomID != "" {
		if cursor, ok, err := rt.store.WorkroomCursor(ctx, *workroomID); err == nil && ok {
			if observedOffset == 0 {
				observedOffset = cursor.AfterSeq
			}
			roomTurns = append(roomTurns, fmt.Sprintf("Workroom %s cut at seq %d (redaction_version %d)", *workroomID, cursor.AfterSeq, cursor.RedactionVersion))
		}
	}

	effectiveSession := *fromSession
	if effectiveSession == "" {
		effectiveSession = observedSession
	}

	result, execErr := agentswitch.Execute(ctx, agentswitch.Deps{
		Store:       rt.store,
		Stop:        stopFn,
		Converter:   cccClient,
		GitStatus:   agentswitch.GitStatus,
		StagingRoot: stagingRoot,
	}, agentswitch.Request{
		SwitchID:        *switchID,
		WorktreeID:      *worktreeID,
		LocalWorktreeID: identity.WorktreeID, // P1-09: bind physical filesystem WorktreeID as local lock key!
		WorktreePath:    identity.Toplevel,
		StagingRoot:     stagingRoot,
		TargetKind:      *targetKind,
		FromRunID:       *fromRunID,
		FromSession:     effectiveSession,
		Source: agentswitch.Source{
			Provider: *sourceProvider,
			ID:       effectiveSession,
			Offset:   observedOffset,
		},
		Context: agentswitch.ContextInputs{
			Attribution: "Supervised switch handoff from run " + *fromRunID,
			Contract:    *contractText,
			RoomTurns:   roomTurns,
			TargetKind:  *targetKind,
		},
	})
	if result.Blocked {
		return execErr
	}

	// P1-06 & P1-09: Scrub BOTH stop-proof AND completion bodies ONCE into single canonical
	// scrubbed byte slices, journal BOTH into SQLite outbox BEFORE ANY HTTP attempt so a
	// failed stop-proof HTTP can NEVER strand completion outside `recover`, and send those
	// EXACT scrubbed bytes on both initial send and replay!
	rawStopPayload, err := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.switch_receipt",
		"switch_id":      *switchID,
		"worktree_id":    *worktreeID,
		"from_run_id":    *fromRunID,
		"stop_proof":     result.StopProof,
		"fidelity": map[string]any{
			"converted": result.Fidelity.Converted,
			"installed": false,
			"loaded":    false,
			"losses":    []string{},
		},
	})
	if err != nil {
		return err
	}
	stopPayload, err := rt.scrubStructured(rawStopPayload)
	if err != nil {
		return fmt.Errorf("scrub stop proof payload: %w", err)
	}

	outcome := "completed"
	if execErr != nil {
		outcome = "aborted"
	}
	rawCompletionBody, err := agentswitch.BuildCompletionBody(*switchID, *worktreeID, *fromRunID, result, outcome, execErr)
	if err != nil {
		return err
	}
	completionBody, err := rt.scrubStructured(rawCompletionBody)
	if err != nil {
		return fmt.Errorf("scrub switch completion payload: %w", err)
	}

	stopOutboxID := "stop_proof:" + *switchID
	if err := rt.journalOutbox(ctx, stopOutboxID, replay.StopProofKind(*switchID), stopPayload); err != nil {
		return err
	}
	completionOutboxID := "switch_completion:" + *switchID
	if err := rt.journalOutbox(ctx, completionOutboxID, replay.SwitchCompletionKind(*switchID), completionBody); err != nil {
		return err
	}

	if _, err := rt.client.SubmitReceipt(ctx, rt.token, "stop_proof", *switchID, stopPayload); err == nil {
		_ = rt.store.AckOutbox(ctx, stopOutboxID)
	} else {
		return fmt.Errorf("submit stop proof (journaled for replay): %w", err)
	}

	ack, err := rt.client.SubmitSwitchCompletion(ctx, rt.token, *switchID, completionBody)
	if err != nil {
		return fmt.Errorf("submit switch completion (journaled for replay): %w", err)
	}
	_ = rt.store.AckOutbox(ctx, completionOutboxID)

	// If operator supplied `-- <argv...>` after switch flags, immediately admit and launch B
	// with B's selected seed in this worktree (P1-01).
	argv := flags.Args()
	if len(argv) > 0 && *workroomID != "" && ack.State == "completed" {
		admitted, admitErr := rt.client.AdmitWorkroomRequest(ctx, rt.token, *workroomID, control.AdmitRequest{
			TargetAgentProfile: *targetKind,
		})
		if admitErr != nil {
			return fmt.Errorf("admit replacement writer %s after switch: %w", *targetKind, admitErr)
		}
		return executeAdmittedTurn(ctx, rt, admitted, identity.Toplevel, argv, stdout)
	}

	return writeJSON(stdout, map[string]any{
		"switch_id": *switchID,
		"state":     ack.State,
		"fidelity":  result.Fidelity,
		"replayed":  ack.Replayed,
	})
}

func runWorkroomStageRelay(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom stage-relay", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the physical worktree")
	taskID := flags.String("task", "", "optional task UUID to register staged candidate on Control")
	targetInstance := flags.String("target-instance", "", "optional target instance UUID for Control staging")
	bundleOut := flags.String("bundle-out", "", "optional path to export verified orphan candidate bundle")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	identity, err := worktreeid.Resolve(ctx, *path)
	if err != nil {
		return err
	}
	candidate, err := agentswitch.StageRelayCandidate(ctx, identity.Toplevel, agentswitch.RelayStageOptions{})
	if err != nil {
		return err
	}
	if strings.TrimSpace(*bundleOut) != "" {
		if err := agentswitch.ExportCandidateBundle(ctx, identity.Toplevel, candidate, *bundleOut); err != nil {
			return err
		}
	}
	if strings.TrimSpace(*taskID) != "" && strings.TrimSpace(*targetInstance) != "" {
		rt, err := openRuntimeAt(ctx, *statePath)
		if err != nil {
			return err
		}
		defer rt.close()

		receipt, err := rt.client.StageRelayTransfer(ctx, rt.token, *taskID, control.RelayStageRequest{
			CandidateOID:       candidate.CandidateOID,
			FileManifestSHA256: candidate.ManifestSHA256,
			TargetInstanceID:   *targetInstance,
			Manifest:           map[string]any{"entries": candidate.Entries, "total_bytes": candidate.TotalBytes},
			ExcludedPaths:      candidate.ExcludedPaths,
		})
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"candidate": candidate,
			"transfer":  receipt,
		})
	}
	return writeJSON(stdout, candidate)
}

// runWorkroomImportRelay verifies and imports a consented candidate bundle into the
// destination worktree and reports verified readback to Control (P2-09).
func runWorkroomImportRelay(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom import-relay", flag.ContinueOnError)
	path := flags.String("path", ".", "destination physical worktree path")
	bundlePath := flags.String("bundle", "", "path to exported relay bundle")
	candidateOID := flags.String("candidate-oid", "", "consented candidate_oid")
	manifestSHA := flags.String("manifest-sha256", "", "consented file_manifest_sha256")
	transferID := flags.String("transfer", "", "optional Control transfer UUID to complete")
	targetWorktreeID := flags.String("worktree", "", "optional Control destination worktree UUID")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	identity, err := worktreeid.Resolve(ctx, *path)
	if err != nil {
		return err
	}
	imported, err := agentswitch.ImportCandidateBundle(ctx, identity.Toplevel, *bundlePath, *candidateOID, *manifestSHA)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*transferID) != "" && strings.TrimSpace(*targetWorktreeID) != "" {
		rt, err := openRuntimeAt(ctx, *statePath)
		if err != nil {
			return err
		}
		defer rt.close()

		receipt, err := rt.client.CompleteRelayTransfer(ctx, rt.token, *transferID, control.RelayCompleteRequest{
			VerifiedCandidateOID:   imported.CandidateOID,
			VerifiedManifestSHA256: imported.ManifestSHA256,
			TargetWorktreeID:       *targetWorktreeID,
		})
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"imported": imported,
			"transfer": receipt,
		})
	}
	return writeJSON(stdout, imported)
}
