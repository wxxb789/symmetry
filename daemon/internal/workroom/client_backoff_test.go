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

type autoJoinSocket struct {
	mu       sync.Mutex
	messages [][]byte
	linger   time.Duration
}

func (s *autoJoinSocket) WriteText(payload []byte) error {
	var frame []json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil || len(frame) < 4 {
		return nil
	}
	var event string
	if err := json.Unmarshal(frame[3], &event); err != nil || event != "phx_join" {
		return nil
	}
	var ref string
	if err := json.Unmarshal(frame[1], &ref); err != nil {
		return nil
	}
	reply, err := json.Marshal([]any{ref, ref, "workroom:room-1", "phx_reply", map[string]any{"status": "ok", "response": map[string]any{}}})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.messages = append(s.messages, reply)
	s.mu.Unlock()
	return nil
}

func (s *autoJoinSocket) ReadMessage() (int, []byte, error) {
	s.mu.Lock()
	if len(s.messages) == 0 {
		linger := s.linger
		s.mu.Unlock()
		time.Sleep(linger)
		return 0, nil, io.EOF
	}
	payload := s.messages[0]
	s.messages = s.messages[1:]
	s.mu.Unlock()
	return 1, payload, nil
}

func (s *autoJoinSocket) Close() error                    { return nil }
func (s *autoJoinSocket) SetReadDeadline(time.Time) error { return nil }

func TestClientRunResetsBackoffAfterHealthyJoin(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	var starts []time.Time
	client := NewClient("http://127.0.0.1:4000", "tok", "room-1", nil, func(context.Context, string, []string, http.Header) (Socket, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		starts = append(starts, time.Now())
		if attempts <= 5 {
			return nil, errors.New("dial refused")
		}
		return &autoJoinSocket{linger: 20 * time.Millisecond}, nil
	})
	client.MinBackoff = 5 * time.Millisecond
	client.MaxBackoff = time.Second
	client.HealthyResetAfter = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	waitFor(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return attempts >= 7
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run err = %v", err)
	}

	mu.Lock()
	started := append([]time.Time(nil), starts...)
	mu.Unlock()
	if len(started) < 7 {
		t.Fatalf("attempts = %d", len(started))
	}
	if gap := started[6].Sub(started[5]); gap > 100*time.Millisecond {
		t.Fatalf("healthy join did not reset backoff: attempt gap %v", gap)
	}
}

func TestClientRunKeepsBackingOffForEphemeralJoins(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	var starts []time.Time
	client := NewClient("http://127.0.0.1:4000", "tok", "room-1", nil, func(context.Context, string, []string, http.Header) (Socket, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		starts = append(starts, time.Now())
		if attempts <= 5 {
			return nil, errors.New("dial refused")
		}
		return &autoJoinSocket{}, nil
	})
	client.MinBackoff = 5 * time.Millisecond
	client.MaxBackoff = 200 * time.Millisecond
	client.HealthyResetAfter = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	waitFor(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return attempts >= 7
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run err = %v", err)
	}

	mu.Lock()
	started := append([]time.Time(nil), starts...)
	mu.Unlock()
	if len(started) < 7 {
		t.Fatalf("attempts = %d", len(started))
	}
	if gap := started[6].Sub(started[5]); gap <= 100*time.Millisecond {
		t.Fatalf("ephemeral join reset backoff: attempt gap %v", gap)
	}
}
