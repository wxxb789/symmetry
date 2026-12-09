package workroom

import (
	"context"
	"encoding/json"
	"errors"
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
