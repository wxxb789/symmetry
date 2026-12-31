package workroom

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

const (
	roomID  = "0193ad10-0000-7000-8000-000000000001"
	runID   = "0193ad10-0000-7000-8000-0000000000aa"
	claimID = "0193ad10-0000-7000-8000-0000000000cc"
	userID  = "0193ad10-0000-7000-8000-000000000044"
	topic   = "workroom:" + roomID
	baseURL = "https://control.example"
)

func eventUUID(seq int64) string { return fmt.Sprintf("0193ad11-0000-7000-8000-%012d", seq) }
func commandUUID(n int64) string { return fmt.Sprintf("0193ad12-0000-7000-8000-%012d", n) }

func marshal(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func messageEvent(seq int64) map[string]any {
	return roomEvent(seq, "message", map[string]any{"body": "hi"})
}

func roomEvent(seq int64, kind string, payload map[string]any) map[string]any {
	return map[string]any{
		"schema_version": "symmetry.v2.room_event",
		"workroom_id":    roomID,
		"seq":            seq,
		"id":             eventUUID(seq),
		"kind":           kind,
		"author_kind":    "user",
		"payload":        payload,
		"occurred_at":    "2026-12-10T10:00:00Z",
	}
}

func tombstoneEvent(seq int64) map[string]any {
	return map[string]any{
		"seq":               seq,
		"id":                eventUUID(seq),
		"kind":              "quarantined_tombstone",
		"redacted_event_id": eventUUID(seq),
		"occurred_at":       "2026-12-10T10:00:00Z",
	}
}

func redactionEvent(seq, targetSeq, version int64) map[string]any {
	return roomEvent(seq, "redaction_applied", map[string]any{
		"target_event_id":   eventUUID(targetSeq),
		"target_seq":        targetSeq,
		"redaction_version": version,
	})
}

func snapshotJoin(cut, version int64, active []Turn, recent ...map[string]any) map[string]any {
	return map[string]any{
		"schema_version":    "symmetry.v2.workroom_join",
		"mode":              "snapshot",
		"workroom_id":       roomID,
		"room_seq":          cut,
		"state_version":     cut,
		"redaction_version": version,
		"active_turns":      append([]Turn{}, active...),
		"snapshot": map[string]any{
			"driver": nil, "worktree_claim": nil, "contract_revision": nil, "gdd_stage": nil,
			"diff": nil, "latest_switch": nil, "plan": []any{}, "active_runs": []any{},
			"pending_approvals": []any{}, "artifacts": []any{}, "finalized_turns": []any{},
			"recent_events": append([]map[string]any{}, recent...),
		},
	}
}

func deltaJoin(cut, version int64, active []Turn, events ...map[string]any) map[string]any {
	return map[string]any{
		"schema_version":    "symmetry.v2.workroom_join",
		"mode":              "delta",
		"workroom_id":       roomID,
		"room_seq":          cut,
		"state_version":     cut,
		"redaction_version": version,
		"active_turns":      append([]Turn{}, active...),
		"events":            append([]map[string]any{}, events...),
		"projection": map[string]any{
			"state_version": cut, "driver": nil, "worktree_claim": nil, "gdd_stage": nil, "diff": nil,
			"latest_switch": nil, "active_runs": []any{}, "plan": []any{}, "pending_approvals": []any{},
		},
	}
}

// The command execution guard is process-wide, so tests that execute commands
// must use distinct command numbers to run in parallel.
func abortCommand(n int64) map[string]any {
	return map[string]any{
		"id": commandUUID(n), "run_id": runID, "command_seq": n, "kind": "abort",
		"payload": map[string]any{"reason": "stop"},
	}
}

func steerCommand(n, coveredSeq int64, body string) map[string]any {
	return map[string]any{
		"id": commandUUID(n), "run_id": runID, "command_seq": n, "kind": "steer",
		"covered_room_seq": coveredSeq,
		"payload": map[string]any{
			"body": body, "target_agent_profile": "default", "target_turn_id": "turn-target",
			"source_event_seq": 1, "relayed_by_user_id": userID,
		},
	}
}

// sinkLog records every sink call as one line.
type sinkLog struct {
	mu      sync.Mutex
	entries []string
	notify  chan string
}

func newSink() *sinkLog { return &sinkLog{notify: make(chan string, 64)} }

func (s *sinkLog) add(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.entries = append(s.entries, line)
	s.mu.Unlock()
	select {
	case s.notify <- line:
	default:
	}
}

// take returns the calls recorded since the previous take.
func (s *sinkLog) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := s.entries
	s.entries = nil
	return entries
}

func (s *sinkLog) await(t *testing.T, prefix string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line := <-s.notify:
			if strings.HasPrefix(line, prefix) {
				return
			}
		case <-deadline:
			t.Fatalf("sink never saw %q", prefix)
		}
	}
}

func turnNames(turns []Turn) []string {
	names := make([]string, 0, len(turns))
	for _, turn := range turns {
		names = append(names, turn.TurnID)
	}
	slices.Sort(names)
	return names
}

func (s *sinkLog) Reset(_ context.Context, cut, version int64, active []Turn) {
	s.add("reset %d v%d %v", cut, version, turnNames(active))
}
func (s *sinkLog) Event(_ context.Context, event Event) {
	s.add("event %d %s", event.Seq, event.Kind)
}
func (s *sinkLog) Tombstone(_ context.Context, seq int64, _ string) { s.add("tombstone %d", seq) }
func (s *sinkLog) Chunk(_ context.Context, _, turn string, seq int64, text string) {
	s.add("chunk %s %d %s", turn, seq, text)
}
func (s *sinkLog) TurnStarted(_ context.Context, _, turn string) { s.add("started %s", turn) }
func (s *sinkLog) TurnEnded(_ context.Context, _, turn string)   { s.add("ended %s", turn) }
func (s *sinkLog) ActiveTurns(_ context.Context, active []Turn) {
	s.add("active %v", turnNames(active))
}

// newRelay is a relay over a real state store.
func newRelay(t *testing.T) (*Relay, *sinkLog) {
	t.Helper()
	sink := newSink()
	return NewRelay(roomID, statetest.Open(t), sink), sink
}

// newClient is a client over one scripted socket whose join reply is an empty
// snapshot. Heartbeats are an hour apart unless the test shortens them.
func newClient(t *testing.T, relay *Relay) (*Client, *phxtest.Socket) {
	t.Helper()
	socket := phxtest.New(t, topic)
	socket.SetJoinResponse(snapshotJoin(0, 0, nil))
	client := NewClient(baseURL, "instance-token", roomID, relay, socket.Dialer())
	client.RunFence = func(string) (string, bool) { return claimID, true }
	client.Heartbeat = time.Hour
	return client, socket
}

// startSession runs one client session until the test ends and returns once it
// has joined.
func startSession(t *testing.T, client *Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.session(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	wait, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := client.WaitInitialJoin(wait); err != nil {
		t.Fatalf("session did not join: %v", err)
	}
}

// replyingSocket replaces the fake's reply to chosen client frames, so a test
// can script what Control answers.
type replyingSocket struct {
	*phxtest.Socket
	mu      sync.Mutex
	replies map[string]map[string]any
}

// scriptReplies returns a dialer for socket. When reply returns a non-nil
// phx_reply payload for a client frame, it is delivered instead of the fake's.
func scriptReplies(socket *phxtest.Socket, reply func(phx.Frame) map[string]any) phx.Dialer {
	wrapped := &replyingSocket{Socket: socket, replies: map[string]map[string]any{}}
	before := socket.OnWrite
	socket.OnWrite = func(frame phx.Frame) error {
		if payload := reply(frame); payload != nil {
			wrapped.mu.Lock()
			wrapped.replies[frame.Ref] = payload
			wrapped.mu.Unlock()
		}
		if before != nil {
			return before(frame)
		}
		return nil
	}
	return func(context.Context, string, []string, http.Header) (phx.Socket, error) {
		return wrapped, nil
	}
}

func (s *replyingSocket) ReadMessage() (int, []byte, error) {
	kind, raw, err := s.Socket.ReadMessage()
	if err != nil {
		return kind, raw, err
	}
	frame, err := phx.Decode(raw)
	if err != nil || !frame.IsReply() {
		return kind, raw, err
	}
	s.mu.Lock()
	payload, ok := s.replies[frame.Ref]
	s.mu.Unlock()
	if !ok {
		return kind, raw, nil
	}
	raw, err = phx.Encode(frame.JoinRef, frame.Ref, frame.Topic, frame.Event, payload)
	return kind, raw, err
}
