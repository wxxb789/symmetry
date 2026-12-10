package workroom

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type fleetTestSocket struct {
	mu     sync.Mutex
	writes [][]byte
	inCh   chan []byte
	closed bool
}

func (s *fleetTestSocket) WriteText(p []byte) error {
	cp := append([]byte(nil), p...)
	s.mu.Lock()
	s.writes = append(s.writes, cp)
	s.mu.Unlock()
	// Auto-ack phx_join for fleet:<team_id>
	var frame []json.RawMessage
	if err := json.Unmarshal(cp, &frame); err == nil && len(frame) >= 4 {
		var ref, topic, event string
		_ = json.Unmarshal(frame[1], &ref)
		_ = json.Unmarshal(frame[2], &topic)
		_ = json.Unmarshal(frame[3], &event)
		if event == "phx_join" && strings.HasPrefix(topic, "fleet:") {
			reply, _ := json.Marshal([]any{ref, ref, topic, "phx_reply", map[string]any{
				"status":   "ok",
				"response": map[string]any{"team_id": strings.TrimPrefix(topic, "fleet:"), "presence_state": map[string]any{}},
			}})
			s.inCh <- reply
		}
	}
	return nil
}

func (s *fleetTestSocket) ReadMessage() (int, []byte, error) {
	msg, ok := <-s.inCh
	if !ok {
		return 0, nil, context.Canceled
	}
	return 1, msg, nil
}

func (s *fleetTestSocket) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.inCh)
	}
	return nil
}

func (s *fleetTestSocket) SetReadDeadline(time.Time) error { return nil }

func TestFleetClientJoinsTeamTopicWithInstanceToken(t *testing.T) {
	teamID := "0193ad10-0000-7000-8000-0000000000aa"
	token := "sym_inst_0123456789abcdef0123456789abcdef"
	sock := &fleetTestSocket{inCh: make(chan []byte, 8)}
	var gotURL string
	var gotProtos []string

	client := NewFleetClient("https://control.example", token, teamID, func(_ context.Context, rawURL string, protocols []string, _ http.Header) (Socket, error) {
		gotURL = rawURL
		gotProtos = append([]string(nil), protocols...)
		return sock, nil
	})
	client.Heartbeat = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	if err := client.WaitInitialJoin(waitCtx); err != nil {
		cancel()
		t.Fatalf("WaitInitialJoin failed: %v", err)
	}
	cancel()
	_ = sock.Close()
	<-done

	if gotURL != "wss://control.example/socket/websocket?vsn=2.0.0" {
		t.Fatalf("unexpected socket URL %q", gotURL)
	}
	expectedProto := AuthSubprotocol(token)
	foundProto := false
	for _, p := range gotProtos {
		if p == expectedProto {
			foundProto = true
		}
	}
	if !foundProto {
		t.Fatalf("expected instance auth subprotocol %q in %v", expectedProto, gotProtos)
	}

	sock.mu.Lock()
	defer sock.mu.Unlock()
	if len(sock.writes) == 0 {
		t.Fatal("expected phx_join frame")
	}
	var first []json.RawMessage
	if err := json.Unmarshal(sock.writes[0], &first); err != nil {
		t.Fatalf("unmarshal join frame: %v", err)
	}
	var topic, event string
	_ = json.Unmarshal(first[2], &topic)
	_ = json.Unmarshal(first[3], &event)
	if topic != "fleet:"+teamID || event != "phx_join" {
		t.Fatalf("expected phx_join on fleet:%s, got topic=%q event=%q", teamID, topic, event)
	}
}

func TestFleetClientClosesSocketPromptlyOnContextCancel(t *testing.T) {
	teamID := "0193ad10-0000-7000-8000-0000000000bb"
	token := "sym_inst_0123456789abcdef0123456789abcdef"
	sock := &fleetTestSocket{inCh: make(chan []byte, 8)}

	client := NewFleetClient("https://control.example", token, teamID, func(_ context.Context, _ string, _ []string, _ http.Header) (Socket, error) {
		return sock, nil
	})
	client.Heartbeat = 20 * time.Millisecond
	client.ReadTimeout = 30 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	if err := client.WaitInitialJoin(waitCtx); err != nil {
		cancel()
		t.Fatalf("WaitInitialJoin failed: %v", err)
	}

	// Cancel ctx without closing sock externally: FleetClient must close the socket
	// and exit promptly rather than blocking on ReadMessage until ReadTimeout.
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(1 * time.Second):
		_ = sock.Close()
		t.Fatal("FleetClient.Run did not exit promptly after context cancellation")
	}

	sock.mu.Lock()
	closed := sock.closed
	sock.mu.Unlock()
	if !closed {
		t.Fatal("expected FleetClient to close websocket on context cancellation")
	}
}
