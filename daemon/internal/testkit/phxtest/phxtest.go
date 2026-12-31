// Package phxtest provides a scripted phx.Socket for tests. Join handling,
// replies and payload contract checks are those of contractfake.Phoenix; this
// package adds server pushes, waiting for client frames and write faults. It is
// test infrastructure and must not be imported by production code.
package phxtest

import (
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

// waitLimit bounds Next so a missing frame fails instead of hanging.
const waitLimit = 5 * time.Second

// Socket is one fake Phoenix socket for a single topic. Use it for one dial.
type Socket struct {
	*contractfake.Phoenix

	// OnWrite, when set before dialing, runs before each client frame reaches
	// the server. An error fails that write; blocking stalls the writer.
	OnWrite func(phx.Frame) error

	topic    string
	inbound  queue[[]byte]
	outbound queue[phx.Frame]
	closed   chan struct{}
	close    sync.Once

	mu      sync.Mutex
	joinRef string
}

// New returns a socket serving topic that is closed with the test.
func New(t testing.TB, topic string) *Socket {
	t.Helper()
	server, err := contractfake.NewPhoenix(topic)
	if err != nil {
		t.Fatalf("start phoenix fake: %v", err)
	}
	socket := &Socket{Phoenix: server, topic: topic, closed: make(chan struct{})}
	t.Cleanup(func() { _ = socket.Close() })
	return socket
}

// Dialer returns a phx.Dialer that connects to this socket.
func (s *Socket) Dialer() phx.Dialer {
	return func(context.Context, string, []string, http.Header) (phx.Socket, error) {
		return s, nil
	}
}

// Push delivers one server-initiated event to the client.
func (s *Socket) Push(t testing.TB, event string, payload any) {
	t.Helper()
	s.mu.Lock()
	joinRef := s.joinRef
	s.mu.Unlock()
	raw, err := phx.Encode(joinRef, "", s.topic, event, payload)
	if err != nil {
		t.Fatalf("encode %s: %v", event, err)
	}
	s.inbound.put(raw)
}

// Next returns the next client frame with event, discarding earlier frames of
// other events. Heartbeats and the join are observable like any other frame.
func (s *Socket) Next(t testing.TB, event string) phx.Frame {
	t.Helper()
	deadline := time.NewTimer(waitLimit)
	defer deadline.Stop()
	for {
		if frame, ok := s.outbound.take(); ok {
			if frame.Event == event {
				return frame
			}
			continue
		}
		select {
		case <-s.outbound.ready():
		case <-deadline.C:
			t.Fatalf("no %q frame from the client within %s", event, waitLimit)
		}
	}
}

// WriteText implements phx.Socket.
func (s *Socket) WriteText(raw []byte) error {
	frame, err := phx.Decode(raw)
	if err != nil {
		return err
	}
	if s.OnWrite != nil {
		if err := s.OnWrite(frame); err != nil {
			return err
		}
	}
	if err := s.Phoenix.WriteText(raw); err != nil {
		return err
	}
	if frame.Event == "phx_join" {
		s.mu.Lock()
		s.joinRef = frame.JoinRef
		s.mu.Unlock()
	}
	// The server queues exactly one reply for every frame but a heartbeat.
	// Moving it now keeps replies and later pushes in order.
	if frame.Event != "heartbeat" {
		_, reply, err := s.Phoenix.ReadMessage()
		if err != nil {
			return err
		}
		s.inbound.put(reply)
	}
	s.outbound.put(frame)
	return nil
}

// ReadMessage implements phx.Socket.
func (s *Socket) ReadMessage() (int, []byte, error) {
	for {
		select {
		case <-s.closed:
			return 0, nil, io.EOF
		default:
		}
		if raw, ok := s.inbound.take(); ok {
			return 1, raw, nil
		}
		select {
		case <-s.inbound.ready():
		case <-s.closed:
		}
	}
}

// Close implements phx.Socket and unblocks ReadMessage.
func (s *Socket) Close() error {
	s.close.Do(func() { close(s.closed) })
	return s.Phoenix.Close()
}

// queue is an unbounded FIFO with a wake-up channel for one consumer.
type queue[T any] struct {
	mu     sync.Mutex
	items  []T
	signal chan struct{}
}

func (q *queue[T]) ready() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.wake()
}

func (q *queue[T]) wake() chan struct{} {
	if q.signal == nil {
		q.signal = make(chan struct{}, 1)
	}
	return q.signal
}

func (q *queue[T]) put(item T) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, item)
	select {
	case q.wake() <- struct{}{}:
	default:
	}
}

func (q *queue[T]) take() (item T, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return item, false
	}
	item, q.items = q.items[0], q.items[1:]
	return item, true
}
