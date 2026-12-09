package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

type fakeSocket struct {
	mu       sync.Mutex
	messages [][]byte
	index    int
	writes   [][]byte
}

func (s *fakeSocket) WriteText(payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, append([]byte(nil), payload...))
	return nil
}

func (s *fakeSocket) ReadMessage() (int, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index >= len(s.messages) {
		return 0, nil, io.EOF
	}
	payload := s.messages[s.index]
	s.index++
	return 1, payload, nil
}

func (s *fakeSocket) Close() error                      { return nil }
func (s *fakeSocket) SetReadDeadline(_ time.Time) error { return nil }

func TestClientJoinsFromPersistedCursorAndAppliesSnapshot(t *testing.T) {
	sink := &fakeSink{}
	store := &fakeCursorStore{}
	relay := NewRelay("room-1", store, sink)
	relay.Restore(7, 2)

	joinReply := []byte(`["1","1","workroom:room-1","phx_reply",{"status":"ok","response":{"schema_version":"symmetry.v2.workroom_join","mode":"snapshot","workroom_id":"0193ad10-0000-7000-8000-000000000001","cut_seq":9,"redaction_version":3,"active_turns":[],"snapshot":{"driver":null,"worktree_claim":null,"contract_revision":null,"plan":[],"gdd_stage":null,"recent_events":[],"finalized_turns":[]}}}]`)
	liveEvent := []byte(`["1",null,"workroom:room-1","room:event",{"schema_version":"symmetry.v2.room_event","workroom_id":"0193ad10-0000-7000-8000-000000000001","seq":10,"id":"0193ad11-0000-7000-8000-000000000010","kind":"message","author_kind":"user","payload":{"body":"hello"},"occurred_at":"2026-12-10T10:00:00Z"}]`)
	socket := &fakeSocket{messages: [][]byte{joinReply, liveEvent}}

	var dialedURL string
	var dialedProtocols []string
	client := NewClient("http://127.0.0.1:4000", "sym_inst_test", "room-1", relay, func(_ context.Context, rawURL string, protocols []string, _ http.Header) (Socket, error) {
		dialedURL = rawURL
		dialedProtocols = protocols
		return socket, nil
	})

	err := client.session(context.Background())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("session err = %v", err)
	}
	if dialedURL != "ws://127.0.0.1:4000/socket/websocket?vsn=2.0.0" {
		t.Fatalf("dialedURL = %q", dialedURL)
	}
	if len(dialedProtocols) != 2 || dialedProtocols[0] != "phoenix" || dialedProtocols[1] != AuthSubprotocol("sym_inst_test") {
		t.Fatalf("dialedProtocols = %v", dialedProtocols)
	}
	if len(socket.writes) == 0 {
		t.Fatal("client did not send a join frame")
	}

	var frame []any
	if err := json.Unmarshal(socket.writes[0], &frame); err != nil {
		t.Fatalf("decode join frame: %v", err)
	}
	if frame[3] != "phx_join" {
		t.Fatalf("event = %v", frame[3])
	}
	payload, ok := frame[4].(map[string]any)
	if !ok {
		t.Fatalf("join payload = %T", frame[4])
	}
	if payload["after_seq"].(float64) != 7 || payload["redaction_version"].(float64) != 2 {
		t.Fatalf("join payload = %v", payload)
	}
	if relay.Cursor() != 10 || relay.RedactionVersion() != 3 {
		t.Fatalf("cursor=%d version=%d", relay.Cursor(), relay.RedactionVersion())
	}
	if store.cursor != 10 || store.version != 3 {
		t.Fatalf("stored cursor=%d version=%d", store.cursor, store.version)
	}
	if len(sink.events) != 1 || sink.events[0].Seq != 10 {
		t.Fatalf("live events = %+v", sink.events)
	}
}

func TestClientAcknowledgesCommandsOverTheSocket(t *testing.T) {
	relay := NewRelay("room-1", &fakeCursorStore{receipts: map[string]string{}}, &fakeSink{})
	socket := &fakeSocket{}
	client := NewClient("http://127.0.0.1:4000", "token", "room-1", relay, func(context.Context, string, []string, http.Header) (Socket, error) {
		return socket, nil
	})
	client.socket = socket
	client.joinRef = "0"

	// Correlated ACK waits for the matching phx_reply frame (P1-07).
	done := make(chan error, 1)
	go func() {
		done <- client.AckCommandOutcome(context.Background(), Command{RunID: "run-1", CommandSeq: 3, ID: "cmd-3"}, "applied")
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		socket.mu.Lock()
		n := len(socket.writes)
		socket.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := client.handleFrame(context.Background(), "0", []byte(`["0","1","workroom:room-1","phx_reply",{"status":"ok","response":{}}]`)); err != nil {
		t.Fatalf("handle ack reply: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("ack: %v", err)
	}
	if len(socket.writes) != 1 {
		t.Fatalf("writes = %d", len(socket.writes))
	}

	var frame []any
	if err := json.Unmarshal(socket.writes[0], &frame); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if frame[3] != "run:command_ack" {
		t.Fatalf("event = %v", frame[3])
	}
	payload := frame[4].(map[string]any)
	if payload["command_id"] != "cmd-3" || payload["command_seq"].(float64) != 3 || payload["outcome"] != "applied" {
		t.Fatalf("payload = %v", payload)
	}
}

// P1-07: Verify that receiving a live `run:command` inside `session()` does NOT deadlock
// the single socket read loop when the command handler sends a correlated `run:command_ack`!
type duplexFakeSocket struct {
	inCh   chan []byte
	outCh  chan []byte
	closed chan struct{}
	once   sync.Once
}

func newDuplexFakeSocket() *duplexFakeSocket {
	return &duplexFakeSocket{
		inCh:   make(chan []byte, 16),
		outCh:  make(chan []byte, 16),
		closed: make(chan struct{}),
	}
}

func (s *duplexFakeSocket) WriteText(payload []byte) error {
	select {
	case s.outCh <- append([]byte(nil), payload...):
		return nil
	case <-s.closed:
		return io.EOF
	}
}

func (s *duplexFakeSocket) ReadMessage() (int, []byte, error) {
	select {
	case msg, ok := <-s.inCh:
		if !ok {
			return 0, nil, io.EOF
		}
		return 1, msg, nil
	case <-s.closed:
		return 0, nil, io.EOF
	}
}

func (s *duplexFakeSocket) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}
func (s *duplexFakeSocket) SetReadDeadline(_ time.Time) error { return nil }

func TestClientSessionDispatchesCommandWithoutDeadlockingAckReadLoop(t *testing.T) {
	sock := newDuplexFakeSocket()
	store := &fakeCursorStore{receipts: map[string]string{}}
	relay := NewRelay("0193ad10-0000-7000-8000-000000000001", store, &fakeSink{})
	client := NewClient("http://127.0.0.1:4000", "tok", "0193ad10-0000-7000-8000-000000000001", relay, func(context.Context, string, []string, http.Header) (Socket, error) {
		return sock, nil
	})
	relay.SetOutcomeCommandAcknowledger(client.AckCommandOutcome)

	executed := make(chan Command, 1)
	relay.SetCommandHandler(func(_ context.Context, cmd Command) error {
		executed <- cmd
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sessionDone := make(chan error, 1)
	go func() { sessionDone <- client.session(ctx) }()

	// Read phx_join and reply OK.
	joinReq := <-sock.outCh
	if len(joinReq) == 0 {
		t.Fatal("empty join")
	}
	sock.inCh <- []byte(`["1","1","workroom:0193ad10-0000-7000-8000-000000000001","phx_reply",{"status":"ok","response":{"schema_version":"symmetry.v2.workroom_join","mode":"snapshot","workroom_id":"0193ad10-0000-7000-8000-000000000001","cut_seq":0,"redaction_version":0,"active_turns":[],"snapshot":{"driver":null,"worktree_claim":null,"contract_revision":null,"plan":[],"gdd_stage":null,"recent_events":[],"finalized_turns":[]}}}]`)

	// Push a live run:command while session's read loop is active.
	sock.inCh <- []byte(`["1",null,"workroom:0193ad10-0000-7000-8000-000000000001","run:command",{"id":"0193ad11-0000-7000-8000-000000000099","run_id":"0193ad11-0000-7000-8000-000000000011","command_seq":1,"kind":"steer","covered_room_seq":1,"payload":{"body":"steer!"}}]`)

	select {
	case cmd := <-executed:
		if cmd.Kind != "steer" || cmd.CommandSeq != 1 {
			t.Fatalf("unexpected cmd: %+v", cmd)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for command execution")
	}

	// Client MUST send correlated run:command_ack and receive its phx_reply without deadlocking!
	var ackFrame []any
	select {
	case raw := <-sock.outCh:
		if err := json.Unmarshal(raw, &ackFrame); err != nil {
			t.Fatalf("decode ack frame: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for run:command_ack frame")
	}
	if ackFrame[3] != "run:command_ack" {
		t.Fatalf("expected run:command_ack, got %v", ackFrame[3])
	}
	ackRef := ackFrame[1].(string)
	sock.inCh <- []byte(`["1","` + ackRef + `","workroom:0193ad10-0000-7000-8000-000000000001","phx_reply",{"status":"ok","response":{}}]`)

	// Verify malformed live tombstone is rejected strictly (P2-06).
	sock.inCh <- []byte(`["1",null,"workroom:0193ad10-0000-7000-8000-000000000001","room:event",{"seq":1,"kind":"quarantined_tombstone"}]`)

	err := <-sessionDone
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("expected strict validation error for malformed tombstone, got %v", err)
	}
}

// P1-07: Saturation test with >128 queued supervisory commands (200 commands) arriving
// in a burst BEFORE any ACK reply is sent. The single socket read loop MUST remain
// non-blocking so correlated `phx_reply` ACKs still drain and all 200 commands complete!
func TestClientSessionHandlesCommandBacklogOver128WithoutDeadlock(t *testing.T) {
	const total = 200
	sock := &duplexFakeSocket{
		inCh:   make(chan []byte, total+64),
		outCh:  make(chan []byte, total+64),
		closed: make(chan struct{}),
	}
	store := &fakeCursorStore{receipts: map[string]string{}}
	roomID := "0193ad10-0000-7000-8000-000000000001"
	runID := "0193ad11-0000-7000-8000-000000000011"
	relay := NewRelay(roomID, store, &fakeSink{})
	client := NewClient("http://127.0.0.1:4000", "tok", roomID, relay, func(context.Context, string, []string, http.Header) (Socket, error) {
		return sock, nil
	})
	relay.SetOutcomeCommandAcknowledger(client.AckCommandOutcome)

	var mu sync.Mutex
	execCount := 0
	relay.SetCommandHandler(func(_ context.Context, _ Command) error {
		mu.Lock()
		execCount++
		mu.Unlock()
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sessionDone := make(chan error, 1)
	go func() { sessionDone <- client.session(ctx) }()

	<-sock.outCh // phx_join
	sock.inCh <- []byte(`["1","1","workroom:` + roomID + `","phx_reply",{"status":"ok","response":{"schema_version":"symmetry.v2.workroom_join","mode":"snapshot","workroom_id":"` + roomID + `","cut_seq":0,"redaction_version":0,"active_turns":[],"snapshot":{"driver":null,"worktree_claim":null,"contract_revision":null,"plan":[],"gdd_stage":null,"recent_events":[],"finalized_turns":[]}}}]`)

	// Flood 200 valid run:command frames in one burst (>128) BEFORE answering a single ACK!
	for i := 1; i <= total; i++ {
		cmdID := fmt.Sprintf("0193ad11-0000-7000-8000-%012d", i)
		sock.inCh <- []byte(fmt.Sprintf(
			`["1",null,"workroom:%s","run:command",{"id":"%s","run_id":"%s","command_seq":%d,"kind":"steer","covered_room_seq":%d,"payload":{"body":"cmd-%d"}}]`,
			roomID, cmdID, runID, i, i, i,
		))
	}

	acked := 0
	for acked < total {
		select {
		case raw := <-sock.outCh:
			var frame []any
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Fatalf("decode outgoing frame: %v", err)
			}
			if frame[3] != "run:command_ack" {
				continue
			}
			ackRef := frame[1].(string)
			sock.inCh <- []byte(`["1","` + ackRef + `","workroom:` + roomID + `","phx_reply",{"status":"ok","response":{}}]`)
			acked++
		case <-ctx.Done():
			t.Fatalf("deadlocked/timed out under >128 backlog after %d/%d ACKs", acked, total)
		}
	}
	close(sock.inCh)
	<-sessionDone

	mu.Lock()
	got := execCount
	mu.Unlock()
	if got != total {
		t.Fatalf("executed=%d want %d", got, total)
	}
}
