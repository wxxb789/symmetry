package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type fakeSink struct {
	mu         sync.Mutex
	resets     []int64
	events     []Event
	tombstones []int64
	chunks     []int64
	started    []string
	ended      []string
	active     []Turn
}

func (s *fakeSink) Reset(_ context.Context, cutSeq, _ int64, active []Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resets = append(s.resets, cutSeq)
	s.active = active
}

func (s *fakeSink) Event(_ context.Context, event Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

func (s *fakeSink) Tombstone(_ context.Context, seq int64, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tombstones = append(s.tombstones, seq)
}

func (s *fakeSink) Chunk(_ context.Context, _, _ string, chunkSeq int64, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chunks = append(s.chunks, chunkSeq)
}

func (s *fakeSink) TurnStarted(_ context.Context, runID, turnID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, runID+":"+turnID)
}

func (s *fakeSink) TurnEnded(_ context.Context, runID, turnID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = append(s.ended, runID+":"+turnID)
}

func (s *fakeSink) ActiveTurns(_ context.Context, active []Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = active
}

type fakeCursorStore struct {
	mu       sync.Mutex
	cursor   int64
	version  int64
	receipts map[string]string
}

func (s *fakeCursorStore) SaveWorkroomCursor(_ context.Context, _ string, afterSeq, redactionVersion int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if afterSeq >= s.cursor {
		s.cursor = afterSeq
		s.version = redactionVersion
	}
	return nil
}

func (s *fakeCursorStore) RecordCommandReceipt(_ context.Context, runID string, commandSeq int64, commandID, _ string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + itoa(commandSeq)
	if _, ok := s.receipts[key]; ok {
		return false, nil
	}
	s.receipts[key] = commandID
	return true, nil
}

func (s *fakeCursorStore) CommandReceiptDetail(_ context.Context, runID string, commandSeq int64, commandID string) (string, string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + itoa(commandSeq)
	stored, ok := s.receipts[key]
	if !ok || stored != commandID {
		return "", "", false, nil
	}
	return "applied", "", true, nil
}

func (s *fakeCursorStore) AdmitCommandReceipt(_ context.Context, runID string, commandSeq int64, commandID string) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + itoa(commandSeq)
	if _, ok := s.receipts[key]; ok {
		return false, "applied", nil
	}
	s.receipts[key] = commandID
	return true, "", nil
}

func (s *fakeCursorStore) RecordCommandReceiptWithTurn(_ context.Context, runID string, commandSeq int64, commandID, _, _ string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := runID + ":" + itoa(commandSeq)
	s.receipts[key] = commandID
	return true, nil
}

func (s *fakeCursorStore) IsSequenceOrEventQuarantined(context.Context, string, int64, string) (bool, error) {
	return false, nil
}

func (s *fakeCursorStore) ListQuarantinedEventIDs(context.Context, string) ([]string, error) {
	return nil, nil
}

func (s *fakeCursorStore) SaveWorkroomCursorWithTombstones(ctx context.Context, workroomID string, afterSeq, redactionVersion int64, _ []state.QuarantineTombstone) error {
	return s.SaveWorkroomCursor(ctx, workroomID, afterSeq, redactionVersion)
}

func itoa(value int64) string {
	return strconv.FormatInt(value, 10)
}

func joinSnapshot(t *testing.T, cut int64, active []Turn, events []map[string]any) json.RawMessage {
	t.Helper()
	if active == nil {
		active = []Turn{}
	}
	if events == nil {
		events = []map[string]any{}
	}
	payload := map[string]any{
		"schema_version":    "symmetry.v2.workroom_join",
		"mode":              "snapshot",
		"workroom_id":       "0193ad10-0000-7000-8000-000000000001",
		"room_seq":          cut,
		"state_version":     cut,
		"redaction_version": 0,
		"active_turns":      active,
		"snapshot": map[string]any{
			"driver":            nil,
			"worktree_claim":    nil,
			"contract_revision": nil,
			"plan":              []any{},
			"gdd_stage":         nil,
			"active_runs":       []any{},
			"pending_approvals": []any{},
			"diff":              nil,
			"artifacts":         []any{},
			"recent_events":     events,
			"finalized_turns":   []any{},
			"latest_switch":     nil,
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	return encoded
}

func TestSnapshotResetsCursorAndAdmitsChunksOnlyForActiveTurns(t *testing.T) {
	sink := &fakeSink{}
	store := &fakeCursorStore{}
	relay := NewRelay("room", store, sink)

	runUUID := "0193ad10-0000-7000-8000-0000000000aa"
	active := []Turn{{RunID: runUUID, TurnID: "turn-1"}}
	if err := relay.ApplyJoin(context.Background(), joinSnapshot(t, 5, active, nil)); err != nil {
		t.Fatalf("apply snapshot: %v", err)
	}
	if relay.Cursor() != 5 || store.cursor != 5 {
		t.Fatalf("cursor = %d store=%d", relay.Cursor(), store.cursor)
	}
	if len(sink.resets) != 1 {
		t.Fatalf("resets = %v", sink.resets)
	}

	chunk := json.RawMessage(`{"run_id":"` + runUUID + `","turn_id":"turn-1","chunk_seq":1,"text":"a"}`)
	if err := relay.ApplyChunk(context.Background(), chunk); err != nil {
		t.Fatalf("apply active chunk: %v", err)
	}
	if err := relay.ApplyChunk(context.Background(), chunk); err != nil {
		t.Fatalf("duplicate chunk: %v", err)
	}
	if len(sink.chunks) != 1 {
		t.Fatalf("chunks = %v", sink.chunks)
	}

	inactive := json.RawMessage(`{"run_id":"` + runUUID + `","turn_id":"settled","chunk_seq":2,"text":"b"}`)
	if err := relay.ApplyChunk(context.Background(), inactive); !errors.Is(err, ErrInactiveTurn) {
		t.Fatalf("inactive chunk err = %v", err)
	}

	gap := json.RawMessage(`{"run_id":"` + runUUID + `","turn_id":"turn-1","chunk_seq":3,"text":"c"}`)
	if err := relay.ApplyChunk(context.Background(), gap); !errors.Is(err, ErrChunkGap) {
		t.Fatalf("chunk gap err = %v", err)
	}
}

func TestLiveEventsBufferOutOfOrderAndRejectOverflow(t *testing.T) {
	sink := &fakeSink{}
	store := &fakeCursorStore{}
	relay := NewRelay("room", store, sink)

	if err := relay.ApplyJoin(context.Background(), joinSnapshot(t, 0, nil, nil)); err != nil {
		t.Fatalf("apply snapshot: %v", err)
	}

	envelope := func(seq int) json.RawMessage {
		return json.RawMessage(`{"schema_version":"symmetry.v2.room_event","workroom_id":"0193ad10-0000-7000-8000-000000000001","seq":` + itoa(int64(seq)) +
			`,"id":"0193ad11-0000-7000-8000-00000000000` + itoa(int64(seq%10)) + `","kind":"message","author_kind":"user","payload":{"body":"hi"},"occurred_at":"2026-12-10T10:00:00Z"}`)
	}

	if err := relay.ApplyRoomEvent(context.Background(), envelope(2)); err != nil {
		t.Fatalf("out of order event: %v", err)
	}
	if len(sink.events) != 0 {
		t.Fatalf("buffered event was applied: %v", sink.events)
	}
	if err := relay.ApplyRoomEvent(context.Background(), envelope(1)); err != nil {
		t.Fatalf("gap fill: %v", err)
	}
	if len(sink.events) != 2 || sink.events[0].Seq != 1 || sink.events[1].Seq != 2 {
		t.Fatalf("events = %+v", sink.events)
	}

	overflowed := false
	for seq := 4; seq <= 70; seq++ {
		err := relay.ApplyRoomEvent(context.Background(), envelope(seq))
		if errors.Is(err, ErrGap) {
			overflowed = true
			break
		}
		if err != nil {
			t.Fatalf("seq %d err = %v", seq, err)
		}
	}
	if !overflowed {
		t.Fatal("out-of-order buffer never overflowed")
	}
}

func TestTombstoneAndActiveTurnReplacement(t *testing.T) {
	sink := &fakeSink{}
	relay := NewRelay("room", &fakeCursorStore{}, sink)
	if err := relay.ApplyJoin(context.Background(), joinSnapshot(t, 3, []Turn{{RunID: "0193ad10-0000-7000-8000-0000000000aa", TurnID: "turn-1"}}, nil)); err != nil {
		t.Fatalf("apply snapshot: %v", err)
	}

	delta := json.RawMessage(`{
		"schema_version":"symmetry.v2.workroom_join",
		"mode":"delta",
		"workroom_id":"0193ad10-0000-7000-8000-000000000001",
		"room_seq":5,
		"state_version":5,
		"redaction_version":1,
		"active_turns":[],
		"events":[
			{"seq":4,"id":"0193ad11-0000-7000-8000-000000000001","kind":"quarantined_tombstone","redacted_event_id":"0193ad11-0000-7000-8000-000000000001","occurred_at":"2026-12-10T10:00:00Z"},
			{"schema_version":"symmetry.v2.room_event","workroom_id":"0193ad10-0000-7000-8000-000000000001","seq":5,"id":"0193ad11-0000-7000-8000-000000000002","kind":"redaction_applied","author_kind":"user","payload":{"target_event_id":"0193ad11-0000-7000-8000-000000000001","target_seq":4,"redaction_version":1},"occurred_at":"2026-12-10T10:00:01Z"}
		],
		"projection":{
			"state_version":5,
			"driver":null,
			"worktree_claim":null,
			"active_runs":[],
			"gdd_stage":null,
			"plan":[],
			"diff":null,
			"pending_approvals":[],
			"latest_switch":null
		}
	}`)
	if err := relay.ApplyJoin(context.Background(), delta); err != nil {
		t.Fatalf("apply delta: %v", err)
	}
	if len(sink.tombstones) < 1 || sink.tombstones[0] != 4 {
		t.Fatalf("tombstones = %v", sink.tombstones)
	}
	if len(sink.events) != 1 || sink.events[0].Seq != 5 {
		t.Fatalf("events = %+v", sink.events)
	}
	if len(sink.active) != 0 {
		t.Fatalf("active turns were not replaced: %+v", sink.active)
	}
	if relay.Cursor() != 5 || relay.RedactionVersion() != 1 {
		t.Fatalf("cursor=%d version=%d", relay.Cursor(), relay.RedactionVersion())
	}
}

func TestCommandExecutionIsExactlyOnce(t *testing.T) {
	store := &fakeCursorStore{receipts: map[string]string{}}
	relay := NewRelay("room", store, &fakeSink{})

	calls := 0
	acks := 0
	relay.SetCommandHandler(func(context.Context, Command) error {
		calls++
		return nil
	})
	relay.SetCommandAcknowledger(func(context.Context, Command) error {
		acks++
		return nil
	})

	command := json.RawMessage(`{"run_id":"0193ad10-0000-7000-8000-0000000000aa","command_seq":1,"id":"0193ad10-0000-7000-8000-0000000000bb","kind":"steer","covered_room_seq":1,"payload":{"body":"steer","target_agent_profile":"default","target_turn_id":"turn-1","source_event_seq":1,"relayed_by_user_id":"0193ad10-0000-7000-8000-000000000044"}}`)
	if err := relay.ApplyCommand(context.Background(), command); err != nil {
		t.Fatalf("apply command: %v", err)
	}
	if err := relay.ApplyCommand(context.Background(), command); err != nil {
		t.Fatalf("replay command: %v", err)
	}
	if calls != 1 || acks != 2 {
		t.Fatalf("calls=%d acks=%d", calls, acks)
	}
}

// P1-07: Concurrent CAS loser MUST NOT overwrite a live winner's `admitted` row to `unknown`!
func TestConcurrentCommandLoserPreservesLiveWinnerAdmittedRow(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	relay := NewRelay("0193ad10-0000-7000-8000-000000000001", store, &fakeSink{})
	started := make(chan struct{})
	release := make(chan struct{})

	var ackMu sync.Mutex
	var outcomes []string
	relay.SetOutcomeCommandAcknowledger(func(_ context.Context, _ Command, outcome string) error {
		ackMu.Lock()
		outcomes = append(outcomes, outcome)
		ackMu.Unlock()
		return nil
	})
	relay.SetCommandHandler(func(_ context.Context, _ Command) error {
		close(started)
		<-release
		return nil
	})

	runID := "0193ad10-0000-7000-8000-0000000000aa"
	cmdID := "0193ad10-0000-7000-8000-0000000000bb"
	raw := json.RawMessage(`{"run_id":"` + runID + `","command_seq":1,"id":"` + cmdID + `","kind":"steer","covered_room_seq":1,"payload":{"body":"steer","target_agent_profile":"default","target_turn_id":"turn-1","source_event_seq":1,"relayed_by_user_id":"0193ad10-0000-7000-8000-000000000044"}}`)

	winnerDone := make(chan error, 1)
	go func() { winnerDone <- relay.ApplyCommand(context.Background(), raw) }()
	<-started

	// Concurrent loser on the same relay AND a second relay sharing SQLite MUST NOT overwrite `admitted` -> `unknown`.
	if err := relay.ApplyCommand(context.Background(), raw); err != nil {
		t.Fatalf("same-relay loser err = %v", err)
	}
	otherRelay := NewRelay("0193ad10-0000-7000-8000-000000000001", store, &fakeSink{})
	var otherOutcomes []string
	otherRelay.SetOutcomeCommandAcknowledger(func(_ context.Context, _ Command, outcome string) error {
		otherOutcomes = append(otherOutcomes, outcome)
		return nil
	})
	if err := otherRelay.ApplyCommand(context.Background(), raw); err != nil {
		t.Fatalf("other-relay loser err = %v", err)
	}
	if len(otherOutcomes) != 0 {
		t.Fatalf("second relay sent false ACK %v while live winner held OS lock!", otherOutcomes)
	}

	// Winner's durable row in SQLite MUST STILL be `admitted` (NOT clobbered to `unknown`)!
	st, found, err := store.CommandReceiptState(context.Background(), runID, 1, cmdID)
	if err != nil || !found || st != "admitted" {
		t.Fatalf("expected live winner row to stay admitted, got found=%v state=%q err=%v", found, st, err)
	}

	close(release)
	if err := <-winnerDone; err != nil {
		t.Fatalf("winner err = %v", err)
	}
	st, found, err = store.CommandReceiptState(context.Background(), runID, 1, cmdID)
	if err != nil || !found || st != "applied" {
		t.Fatalf("expected winner row to settle applied, got found=%v state=%q err=%v", found, st, err)
	}
}

// P2-06: Strict Draft 7 validation rejects extra fields on live commands, tombstones, chunks, and turn starts.
func TestLiveFrameStrictDraft7RejectsExtraAndInvalidFields(t *testing.T) {
	relay := NewRelay("0193ad10-0000-7000-8000-000000000001", &fakeCursorStore{receipts: map[string]string{}}, &fakeSink{})
	if err := relay.ApplyCommand(context.Background(), json.RawMessage(`{"id":"0193ad10-0000-7000-8000-0000000000bb","run_id":"0193ad10-0000-7000-8000-0000000000aa","command_seq":1,"kind":"steer","payload":{},"extra":true}`)); err == nil {
		t.Fatal("expected extra field on run:command to be rejected")
	}
	if err := relay.ApplyRoomEvent(context.Background(), json.RawMessage(`{"seq":1,"id":"0193ad11-0000-7000-8000-000000000001","kind":"quarantined_tombstone","redacted_event_id":"0193ad11-0000-7000-8000-000000000001","occurred_at":"2026-12-10T10:00:00Z","payload":{"secret":1}}`)); err == nil {
		t.Fatal("expected extra payload on quarantined_tombstone to be rejected")
	}
	if err := relay.ApplyChunk(context.Background(), json.RawMessage(`{"run_id":"not-a-uuid","turn_id":"t1","chunk_seq":1,"text":"hi"}`)); err == nil {
		t.Fatal("expected non-uuid run_id on chunk to be rejected")
	}
	if err := relay.TurnStarted(context.Background(), json.RawMessage(`{"run_id":"not-a-uuid","turn_id":"t1"}`)); err == nil {
		t.Fatal("expected non-uuid run_id on turn_started to be rejected")
	}

	// P1-06: Same-version stale pull delta with cut_seq < cursor MUST NOT overwrite active_turns or regress cursor!
	sink := &fakeSink{}
	store := &fakeCursorStore{receipts: map[string]string{}}
	r2 := NewRelay("0193ad10-0000-7000-8000-000000000001", store, sink)
	liveRun := "0193ad10-0000-7000-8000-0000000000cc"
	if err := r2.ApplyJoin(context.Background(), joinSnapshot(t, 5, []Turn{{RunID: liveRun, TurnID: "turn-live"}}, nil)); err != nil {
		t.Fatalf("ApplyJoin: %v", err)
	}
	staleDelta, _ := json.Marshal(map[string]any{
		"schema_version":    "symmetry.v2.workroom_join",
		"mode":              "delta",
		"workroom_id":       "0193ad10-0000-7000-8000-000000000001",
		"room_seq":          3,
		"state_version":     5,
		"redaction_version": 0,
		"active_turns":      []any{},
		"events":            []any{},
		"projection": map[string]any{
			"state_version":     5,
			"driver":            nil,
			"worktree_claim":    nil,
			"active_runs":       []any{},
			"gdd_stage":         nil,
			"plan":              []any{},
			"diff":              nil,
			"pending_approvals": []any{},
			"latest_switch":     nil,
		},
	})
	if err := r2.ApplyPull(context.Background(), staleDelta); err != nil {
		t.Fatalf("ApplyPull stale delta: %v", err)
	}
	if len(sink.active) != 1 || sink.active[0].TurnID != "turn-live" {
		t.Fatalf("stale same-version pull delta clobbered active_turns: %+v", sink.active)
	}
}

// P2-03 & P1-06: Verify receiver honors explicit post-reconnect reset/producer_incarnation
// without dropping chunks, and quarantine purges queued unexecuted commands!
func TestChunkResetMarkerAndQuarantineCommandQueuePurge(t *testing.T) {
	sink := &fakeSink{}
	relay := NewRelay("0193ad10-0000-7000-8000-000000000001", &fakeCursorStore{}, sink)
	runUUID := "0193ad10-0000-7000-8000-0000000000aa"
	if err := relay.ApplyJoin(context.Background(), joinSnapshot(t, 0, []Turn{{RunID: runUUID, TurnID: "turn-1"}}, nil)); err != nil {
		t.Fatalf("apply snapshot: %v", err)
	}
	for seq := 1; seq <= 3; seq++ {
		chunk := json.RawMessage(`{"run_id":"` + runUUID + `","turn_id":"turn-1","chunk_seq":` + itoa(int64(seq)) + `,"text":"p","producer_incarnation":1,"reset":false}`)
		if err := relay.ApplyChunk(context.Background(), chunk); err != nil {
			t.Fatalf("chunk %d: %v", seq, err)
		}
	}
	// Reconnected producer resets at chunk_seq=1 with incarnation=2 & reset=true: MUST be accepted!
	resetChunk := json.RawMessage(`{"run_id":"` + runUUID + `","turn_id":"turn-1","chunk_seq":1,"text":"fresh","producer_incarnation":2,"reset":true}`)
	if err := relay.ApplyChunk(context.Background(), resetChunk); err != nil {
		t.Fatalf("reset chunk err = %v", err)
	}
	if len(sink.chunks) != 4 || sink.chunks[3] != 1 {
		t.Fatalf("expected reset chunk 1 to be delivered, got %v", sink.chunks)
	}
	// Advance incarnation 2 to seq 2, then send stale/duplicate reset with incarnation <= 2:
	// MUST be ignored without resetting the watermark (P2-03)!
	if err := relay.ApplyChunk(context.Background(), json.RawMessage(`{"run_id":"`+runUUID+`","turn_id":"turn-1","chunk_seq":2,"text":"p2","producer_incarnation":2,"reset":false}`)); err != nil {
		t.Fatalf("inc 2 seq 2 err = %v", err)
	}
	if err := relay.ApplyChunk(context.Background(), json.RawMessage(`{"run_id":"`+runUUID+`","turn_id":"turn-1","chunk_seq":1,"text":"stale-reset","producer_incarnation":2,"reset":true}`)); err != nil {
		t.Fatalf("duplicate reset err = %v", err)
	}
	if len(sink.chunks) != 5 {
		t.Fatalf("stale/duplicate reset was delivered: %v", sink.chunks)
	}
	// Next sequential chunk on incarnation 2 (seq 3) MUST still succeed (watermark was not reset)!
	if err := relay.ApplyChunk(context.Background(), json.RawMessage(`{"run_id":"`+runUUID+`","turn_id":"turn-1","chunk_seq":3,"text":"p3","producer_incarnation":2,"reset":false}`)); err != nil {
		t.Fatalf("inc 2 seq 3 after ignored stale reset err = %v", err)
	}

	// P1-03 & P1-06: Verify SQLite store reconciles steer receipts, steer settles over HTTP,
	// lost-ACK replays are idempotent, and durable quarantine tombstones reject dequeued commands!
	dbStore, err := state.Open(filepath.Join(t.TempDir(), "relay-r5.db"))
	if err != nil {
		t.Fatalf("open dbStore: %v", err)
	}
	defer dbStore.Close()
	r5Relay := NewRelay("0193ad10-0000-7000-8000-000000000001", dbStore, &fakeSink{})
	const (
		claimID = "0193ad10-0000-7000-8000-0000000000cc"
		source  = "0193ad10-0000-7000-8000-000000000044"
	)
	r5Relay.SetRunFenceLookup(func(id string) (string, int64, int64, bool) {
		if id == runUUID {
			return claimID, 2, 5, true
		}
		return "", 0, 0, false
	})
	var deliveryAcks []string
	var settlementOutcomes []string
	var settlements []SteerSettlement
	r5Relay.SetCommandResultHandler(func(_ context.Context, _ Command) (string, error) {
		return "turn-verified-99", nil
	})
	r5Relay.SetCommandAcknowledger(func(_ context.Context, command Command) error {
		deliveryAcks = append(deliveryAcks, command.ID)
		return nil
	})
	r5Relay.SetSteerSettler(func(_ context.Context, outcome string, settlement SteerSettlement) error {
		settlementOutcomes = append(settlementOutcomes, outcome)
		settlements = append(settlements, settlement)
		return nil
	})
	steerCmd := json.RawMessage(`{"id":"0193ad10-0000-7000-8000-0000000000c1","run_id":"` + runUUID + `","command_seq":1,"kind":"steer","covered_room_seq":3,"payload":{"body":"steer","target_agent_profile":"default","target_turn_id":"turn-target-1","source_event_seq":1,"relayed_by_user_id":"` + source + `"}}`)
	if err := r5Relay.ApplyCommand(context.Background(), steerCmd); err != nil {
		t.Fatalf("apply steer 1: %v", err)
	}
	if len(deliveryAcks) != 1 || len(settlements) != 1 {
		t.Fatalf("applied steer: acks=%v settlements=%+v", deliveryAcks, settlements)
	}
	if settlementOutcomes[0] != "applied" {
		t.Fatalf("applied wire outcome = %q, want applied", settlementOutcomes[0])
	}
	if settlementOutcomes[0] != SteerOutcomeApplied || settlements[0].RunID != runUUID || settlements[0].CommandID != "0193ad10-0000-7000-8000-0000000000c1" ||
		settlements[0].TurnID != "turn-verified-99" || settlements[0].CoveredRoomSeq != 3 ||
		settlements[0].ClaimID != claimID || settlements[0].Generation != 2 || settlements[0].RuntimeEpoch != 5 {
		t.Fatalf("applied settlement = %+v", settlements[0])
	}
	// Replay the same command (simulating lost ACK reconnect): delivery ack and HTTP applied
	// settlement replay idempotently from the persisted terminal receipt.
	r5Relay.SetCommandOwnershipChecker(func(string) bool { return false })
	if err := r5Relay.ApplyCommand(context.Background(), steerCmd); err != nil {
		t.Fatalf("replay steer 1: %v", err)
	}
	if len(deliveryAcks) != 2 || len(settlements) != 2 || settlements[1] != settlements[0] || settlementOutcomes[1] != SteerOutcomeApplied {
		t.Fatalf("replay did not reproduce applied settlement: acks=%v settlements=%+v", deliveryAcks, settlements)
	}
	r5Relay.SetCommandOwnershipChecker(func(string) bool { return true })

	// P1-03: Transport loss / EOF after writing steer MUST settle unknown, NEVER not_applied_proven!
	r5Relay.SetCommandResultHandler(func(_ context.Context, _ Command) (string, error) {
		return "", ErrTransportUncertain
	})
	uncertainCmd := json.RawMessage(`{"id":"0193ad10-0000-7000-8000-0000000000c9","run_id":"` + runUUID + `","command_seq":9,"kind":"steer","covered_room_seq":3,"payload":{"body":"steer","target_agent_profile":"default","target_turn_id":"turn-target-9","source_event_seq":1,"relayed_by_user_id":"` + source + `"}}`)
	_ = r5Relay.ApplyCommand(context.Background(), uncertainCmd)
	if len(deliveryAcks) != 3 || len(settlements) != 3 {
		t.Fatalf("unknown steer: acks=%v settlements=%+v", deliveryAcks, settlements)
	}
	if settlementOutcomes[2] != "unknown" {
		t.Fatalf("uncertain wire outcome = %q, want unknown", settlementOutcomes[2])
	}
	if settlementOutcomes[2] != SteerOutcomeUnknown || settlements[2].TurnID != "turn-target-9" || settlements[2].CommandID != "0193ad10-0000-7000-8000-0000000000c9" {
		t.Fatalf("unknown settlement = %+v", settlements[2])
	}

	// A definite execution error settles `not_applied_proven` and still sends the delivery ack.
	r5Relay.SetCommandResultHandler(func(_ context.Context, _ Command) (string, error) {
		return "", errors.New("turn does not support steer")
	})
	rejectedCmd := json.RawMessage(`{"id":"0193ad10-0000-7000-8000-0000000000ca","run_id":"` + runUUID + `","command_seq":10,"kind":"steer","covered_room_seq":3,"payload":{"body":"steer","target_agent_profile":"default","target_turn_id":"turn-target-10","source_event_seq":1,"relayed_by_user_id":"` + source + `"}}`)
	if err := r5Relay.ApplyCommand(context.Background(), rejectedCmd); err == nil {
		t.Fatal("expected definite steer execution error")
	}
	if len(deliveryAcks) != 4 || len(settlements) != 4 {
		t.Fatalf("not-applied steer: acks=%v settlements=%+v", deliveryAcks, settlements)
	}
	if settlementOutcomes[3] != "not_applied_proven" {
		t.Fatalf("not-applied wire outcome = %q, want not_applied_proven", settlementOutcomes[3])
	}
	if settlementOutcomes[3] != SteerOutcomeNotApplied || settlements[3].TurnID != "turn-target-10" || settlements[3].CommandID != "0193ad10-0000-7000-8000-0000000000ca" {
		t.Fatalf("not-applied settlement = %+v", settlements[3])
	}

	// Persist a durable quarantine tombstone for seq 12 and verify a dequeued command for seq 12 is rejected!
	if err := dbStore.RecordQuarantineTombstone(context.Background(), "0193ad10-0000-7000-8000-000000000001", 12, "0193ad11-0000-7000-8000-000000000012"); err != nil {
		t.Fatalf("record tombstone: %v", err)
	}
	quarantinedCmd := json.RawMessage(`{"id":"0193ad10-0000-7000-8000-0000000000c2","run_id":"` + runUUID + `","command_seq":2,"kind":"steer","covered_room_seq":12,"payload":{"body":"secret","target_agent_profile":"default","target_turn_id":"turn-target-2","source_event_seq":1,"relayed_by_user_id":"` + source + `"}}`)
	if err := r5Relay.ApplyCommand(context.Background(), quarantinedCmd); err != nil {
		t.Fatalf("apply quarantined cmd: %v", err)
	}
	if len(deliveryAcks) != 4 || len(settlements) != 4 {
		t.Fatalf("quarantined command executed despite durable SQLite tombstone: acks=%v settlements=%+v", deliveryAcks, settlements)
	}

	// P1-06: Quarantine purge drops queued unexecuted commands referencing the redacted seq!
	q := newCommandQueue()
	q.push(json.RawMessage(`{"id":"0193ad10-0000-7000-8000-0000000000b1","run_id":"` + runUUID + `","command_seq":1,"kind":"steer","covered_room_seq":7,"payload":{"body":"secret"}}`))
	q.push(json.RawMessage(`{"id":"0193ad10-0000-7000-8000-0000000000b2","run_id":"` + runUUID + `","command_seq":2,"kind":"steer","covered_room_seq":8,"payload":{"body":"safe"}}`))
	removed := q.purgeQuarantined(7, "0193ad11-0000-7000-8000-000000000007")
	if removed != 1 {
		t.Fatalf("expected 1 purged command, got %d", removed)
	}
	item, ok := q.pop(context.Background())
	if !ok || !json.Valid(item) || string(item) == "" {
		t.Fatalf("expected surviving seq 8 command, got ok=%v item=%s", ok, string(item))
	}
	var surviving Command
	if err := json.Unmarshal(item, &surviving); err != nil {
		t.Fatalf("decode surviving command: %v", err)
	}
	if surviving.ID != "0193ad10-0000-7000-8000-0000000000b2" || surviving.CoveredSeq == nil || *surviving.CoveredSeq != 8 {
		t.Fatalf("incorrect command survived quarantine purge: %s", item)
	}
}

func TestRelayTurnEndedClearsActiveTurnAndChunkMarks(t *testing.T) {
	sink := &fakeSink{}
	relay := NewRelay("room-1", &fakeCursorStore{}, sink)
	started := json.RawMessage(`{"run_id":"0193ad10-0000-7000-8000-0000000000aa","turn_id":"turn-1","room_seq":0,"state_version":0,"redaction_version":0}`)
	if err := relay.TurnStarted(context.Background(), started); err != nil {
		t.Fatalf("turn started: %v", err)
	}
	if len(relay.ActiveTurns()) != 1 {
		t.Fatalf("active turns = %v", relay.ActiveTurns())
	}

	ended := json.RawMessage(`{"run_id":"0193ad10-0000-7000-8000-0000000000aa","turn_id":"turn-1","outcome":"no_reply"}`)
	if err := relay.TurnEnded(context.Background(), ended); err != nil {
		t.Fatalf("turn ended: %v", err)
	}
	if len(relay.ActiveTurns()) != 0 {
		t.Fatalf("active turns after end = %v", relay.ActiveTurns())
	}
	if len(sink.ended) != 1 || sink.ended[0] != "0193ad10-0000-7000-8000-0000000000aa:turn-1" {
		t.Fatalf("sink ended = %v", sink.ended)
	}
	if len(sink.started) != 1 {
		t.Fatalf("sink started = %v", sink.started)
	}

	malformed := json.RawMessage(`{"run_id":"not-a-uuid","turn_id":"turn-1","outcome":"no_reply"}`)
	if err := relay.TurnEnded(context.Background(), malformed); err == nil {
		t.Fatal("expected malformed run:turn_ended to be rejected")
	}
}

func TestRelayPersistsCommandFenceAtomicallyWithAdmission(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	defer store.Close()

	const (
		roomID  = "0193ad10-0000-7000-8000-000000000001"
		runID   = "0193ad10-0000-7000-8000-0000000000aa"
		cmdID   = "0193ad10-0000-7000-8000-0000000000bb"
		claimID = "0193ad10-0000-7000-8000-0000000000cc"
	)
	relay := NewRelay(roomID, store, &fakeSink{})
	relay.SetRunFenceLookup(func(id string) (string, int64, int64, bool) {
		if id == runID {
			return claimID, 3, 7, true
		}
		return "", 0, 0, false
	})
	// Simulate crash before ack callback: command handler returns nil, ack fails.
	relay.SetCommandHandler(func(context.Context, Command) error { return nil })
	relay.SetOutcomeCommandAcknowledger(func(context.Context, Command, string) error {
		return errors.New("simulated crash before ack")
	})

	payload := json.RawMessage(`{"id":"` + cmdID + `","run_id":"` + runID + `","command_seq":1,"kind":"steer","covered_room_seq":1,"payload":{"body":"hi","target_agent_profile":"default","target_turn_id":"turn-1","source_event_seq":1,"relayed_by_user_id":"0193ad10-0000-7000-8000-000000000044"}}`)
	if err := relay.ApplyCommand(context.Background(), payload); err == nil {
		t.Fatal("expected simulated ack error")
	}
	gotClaim, gotGen, gotEpoch, ok := store.CommandReceiptFence(context.Background(), runID)
	if !ok || gotClaim != claimID || gotGen != 3 || gotEpoch != 7 {
		t.Fatalf("CommandReceiptFence = (%q, %d, %d, %v), want (%q, 3, 7, true)", gotClaim, gotGen, gotEpoch, ok, claimID)
	}
}
