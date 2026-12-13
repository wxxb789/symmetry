package phx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type scriptedSocket struct {
	mu       sync.Mutex
	writes   [][]byte
	inbox    chan []byte
	closed   bool
	writeErr error
	// autoReply, when set, answers each written frame with its reply.
	autoReply func(Frame) ([]byte, bool)
}

func newScriptedSocket() *scriptedSocket {
	return &scriptedSocket{inbox: make(chan []byte, 32)}
}

func (s *scriptedSocket) WriteText(payload []byte) error {
	frame, err := Decode(payload)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.writeErr != nil {
		err := s.writeErr
		s.mu.Unlock()
		return err
	}
	s.writes = append(s.writes, append([]byte(nil), payload...))
	reply := s.autoReply
	s.mu.Unlock()
	if reply != nil {
		if raw, ok := reply(frame); ok {
			s.inbox <- raw
		}
	}
	return nil
}

func (s *scriptedSocket) ReadMessage() (int, []byte, error) {
	message, ok := <-s.inbox
	if !ok {
		return 0, nil, io.EOF
	}
	return 1, message, nil
}

func (s *scriptedSocket) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.inbox)
	}
	return nil
}

func (s *scriptedSocket) SetReadDeadline(time.Time) error { return nil }

func replyFor(t *testing.T, frame Frame, status string, response any) []byte {
	t.Helper()
	raw, err := Encode(frame.JoinRef, frame.Ref, frame.Topic, "phx_reply", map[string]any{
		"status":   status,
		"response": response,
	})
	if err != nil {
		t.Fatalf("encode reply: %v", err)
	}
	return raw
}

func TestFrameRoundTripAndStrictScan(t *testing.T) {
	raw, err := Encode("7", "8", "workroom:r", "room:event", map[string]any{"seq": 1})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	frame, err := Decode(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if frame.JoinRef != "7" || frame.Ref != "8" || frame.Topic != "workroom:r" || frame.Event != "room:event" {
		t.Fatalf("unexpected frame: %+v", frame)
	}
	if string(frame.Payload) != `{"seq":1}` {
		t.Fatalf("payload = %s", frame.Payload)
	}

	for _, invalid := range [][]byte{
		[]byte(`{"not":"a tuple"}`),
		[]byte(`[null,null]`),
		[]byte(`[null,null,"topic","event",{"a":1,"a":2}]`),
		[]byte(`["1",null,null,null] trailing`),
	} {
		if _, err := Decode(invalid); err == nil {
			t.Fatalf("expected rejection of %s", invalid)
		}
	}
}

func TestSocketURLAndAuthSubprotocol(t *testing.T) {
	rawURL, err := SocketURL("https://control.example/base/", "run-1")
	if err != nil {
		t.Fatalf("socket url: %v", err)
	}
	if rawURL != "wss://control.example/base/socket/websocket?run_id=run-1&vsn=2.0.0" {
		t.Fatalf("socket url = %q", rawURL)
	}
	if AuthSubprotocol("sym_inst_test") != "base64url.bearer.phx.c3ltX2luc3RfdGVzdA" {
		t.Fatalf("auth subprotocol = %q", AuthSubprotocol("sym_inst_test"))
	}
	if _, err := SocketURL("ftp://control.example", ""); err == nil {
		t.Fatal("expected unsupported scheme rejection")
	}
}

func TestSessionJoinsPushesAndCorrelatesReplies(t *testing.T) {
	socket := newScriptedSocket()
	socket.autoReply = func(frame Frame) ([]byte, bool) {
		switch frame.Event {
		case "phx_join":
			return replyFor(t, frame, "ok", map[string]any{"cut_seq": 4}), true
		case "pull_events":
			return replyFor(t, frame, "ok", map[string]any{"cut_seq": 5}), true
		case "heartbeat":
			return replyFor(t, frame, "ok", map[string]any{}), true
		default:
			return nil, false
		}
	}
	var dialedURL string
	var dialedProtocols []string
	session, err := Dial(context.Background(), Options{
		BaseURL: "http://127.0.0.1:4000",
		Token:   "sym_inst_test",
		Dial: func(_ context.Context, rawURL string, protocols []string, _ http.Header) (Socket, error) {
			dialedURL = rawURL
			dialedProtocols = append([]string(nil), protocols...)
			return socket, nil
		},
		Heartbeat: time.Hour,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer session.Close()
	if dialedURL != "ws://127.0.0.1:4000/socket/websocket?vsn=2.0.0" {
		t.Fatalf("dialed url = %q", dialedURL)
	}
	if len(dialedProtocols) != 2 || dialedProtocols[0] != "phoenix" || dialedProtocols[1] != AuthSubprotocol("sym_inst_test") {
		t.Fatalf("protocols = %v", dialedProtocols)
	}

	channel, err := session.Join(context.Background(), "workroom:room-1", map[string]any{"after_seq": 0})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if channel.JoinRef() == "" {
		t.Fatal("join ref missing")
	}
	response, err := channel.Push(context.Background(), "pull_events", map[string]any{})
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if !strings.Contains(string(response), `"cut_seq":5`) {
		t.Fatalf("response = %s", response)
	}
}

func TestJoinRejectionAndHeartbeatWriteFailureCloseSession(t *testing.T) {
	socket := newScriptedSocket()
	socket.autoReply = func(frame Frame) ([]byte, bool) {
		if frame.Event == "phx_join" {
			return replyFor(t, frame, "error", map[string]any{"error": "unauthorized"}), true
		}
		return nil, false
	}
	session, err := Dial(context.Background(), Options{
		BaseURL: "http://127.0.0.1:4000",
		Dial: func(context.Context, string, []string, http.Header) (Socket, error) {
			return socket, nil
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_, err = session.Join(context.Background(), "workroom:room-1", map[string]any{})
	var replyErr *ReplyError
	if !errors.As(err, &replyErr) || replyErr.Status != "error" {
		t.Fatalf("join error = %v, want ReplyError", err)
	}
	session.Close()

	failing := newScriptedSocket()
	failingSession, err := Dial(context.Background(), Options{
		BaseURL: "http://127.0.0.1:4000",
		Dial: func(context.Context, string, []string, http.Header) (Socket, error) {
			return failing, nil
		},
		Heartbeat: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("dial failing session: %v", err)
	}
	failing.autoReply = func(frame Frame) ([]byte, bool) {
		return replyFor(t, frame, "ok", map[string]any{}), true
	}
	if _, err := failingSession.Join(context.Background(), "fleet:team", map[string]any{}); err != nil {
		t.Fatalf("join failing session: %v", err)
	}
	failing.mu.Lock()
	failing.writeErr = errors.New("write failed")
	failing.mu.Unlock()
	select {
	case <-failingSession.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat write failure did not close the session")
	}
}

func TestBackoffResetsAfterHealthyJoin(t *testing.T) {
	normalizeCases := []struct {
		name    string
		in      Backoff
		wantMin time.Duration
		wantMax time.Duration
	}{
		{name: "zero bounds", in: Backoff{}, wantMin: 200 * time.Millisecond, wantMax: 5 * time.Second},
		{name: "negative and inverted", in: Backoff{Min: -time.Second, Max: 10 * time.Millisecond}, wantMin: 200 * time.Millisecond, wantMax: 5 * time.Second},
		{name: "max below min", in: Backoff{Min: 10 * time.Second}, wantMin: 10 * time.Second, wantMax: 10 * time.Second},
		{name: "valid bounds", in: Backoff{Min: time.Second, Max: 2 * time.Second}, wantMin: time.Second, wantMax: 2 * time.Second},
	}
	for _, tc := range normalizeCases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.in.Normalize(200*time.Millisecond, 5*time.Second)
			if got.Min != tc.wantMin || got.Max != tc.wantMax {
				t.Fatalf("normalize(%+v) = %v/%v, want %v/%v", tc.in, got.Min, got.Max, tc.wantMin, tc.wantMax)
			}
		})
	}

	policy := Backoff{Min: 10 * time.Millisecond, Max: 200 * time.Millisecond, HealthyAfter: time.Second}.Normalize(time.Second, time.Minute)
	if policy.Next(10*time.Millisecond) != 20*time.Millisecond {
		t.Fatalf("next did not double")
	}
	if policy.Next(time.Millisecond) != 10*time.Millisecond {
		t.Fatalf("next did not apply lower floor")
	}
	if policy.Delay(160*time.Millisecond, 2*time.Second) != 10*time.Millisecond {
		t.Fatalf("healthy session did not reset delay")
	}
	if policy.Delay(160*time.Millisecond, 0) != 200*time.Millisecond {
		t.Fatalf("unhealthy session did not cap at max")
	}

	var mu sync.Mutex
	attempts := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := Run(ctx, policy, func(context.Context) (time.Duration, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts == 4 {
			cancel()
		}
		return 0, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4", attempts)
	}
}

func TestFrameReplyDecode(t *testing.T) {
	raw, err := Encode("1", "2", "t", "phx_reply", map[string]any{"status": "ok", "response": map[string]any{}})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	frame, err := Decode(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	reply, err := frame.Reply()
	if err != nil || reply.Status != "ok" {
		t.Fatalf("reply = %+v err=%v", reply, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(reply.Response, &decoded); err != nil {
		t.Fatalf("response: %v", err)
	}
}

func TestSocketURLFailsClosedOnPlaintextOutsideLoopback(t *testing.T) {
	for _, baseURL := range []string{
		"ws://control.example",
		"http://control.example",
		"ws://10.0.0.5:4000",
		"http://internal.example:4000",
	} {
		if got, err := SocketURL(baseURL, ""); err == nil {
			t.Fatalf("SocketURL(%q) = %q, want a fail-closed rejection", baseURL, got)
		}
	}

	for baseURL, want := range map[string]string{
		"ws://localhost:4000":     "ws://localhost:4000/socket/websocket?vsn=2.0.0",
		"http://127.0.0.1:4000":   "ws://127.0.0.1:4000/socket/websocket?vsn=2.0.0",
		"http://[::1]:4000":       "ws://[::1]:4000/socket/websocket?vsn=2.0.0",
		"wss://control.example":   "wss://control.example/socket/websocket?vsn=2.0.0",
		"https://control.example": "wss://control.example/socket/websocket?vsn=2.0.0",
	} {
		got, err := SocketURL(baseURL, "")
		if err != nil {
			t.Fatalf("SocketURL(%q) rejected: %v", baseURL, err)
		}
		if got != want {
			t.Fatalf("SocketURL(%q) = %q, want %q", baseURL, got, want)
		}
	}

	if got, err := SocketURL("ws://LOCALHOST:4000", ""); err != nil || !strings.HasPrefix(got, "ws://") {
		t.Fatalf("loopback hostname matching must be case-insensitive: %q %v", got, err)
	}
}

func TestJoinRejectsDuplicateTopicAndClosedSession(t *testing.T) {
	socket := newScriptedSocket()
	socket.autoReply = func(frame Frame) ([]byte, bool) {
		if frame.Event == "phx_join" {
			return replyFor(t, frame, "ok", map[string]any{}), true
		}
		return nil, false
	}
	session, err := Dial(context.Background(), Options{
		BaseURL:   "http://127.0.0.1:4000",
		Heartbeat: time.Hour,
		Dial: func(context.Context, string, []string, http.Header) (Socket, error) {
			return socket, nil
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	channel, err := session.Join(context.Background(), "workroom:room-1", map[string]any{})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if _, err := session.Join(context.Background(), "workroom:room-1", map[string]any{}); err == nil {
		t.Fatal("duplicate join overwrote an active channel")
	}
	socket.mu.Lock()
	joinFrames := 0
	for _, written := range socket.writes {
		if frame, err := Decode(written); err == nil && frame.Event == "phx_join" {
			joinFrames++
		}
	}
	socket.mu.Unlock()
	if joinFrames != 1 {
		t.Fatalf("join frames = %d, want 1", joinFrames)
	}
	if _, err := channel.Send("room:ack", map[string]any{}); err != nil {
		t.Fatalf("original channel was orphaned by a duplicate join: %v", err)
	}

	session.Close()
	if _, err := session.Join(context.Background(), "workroom:room-2", map[string]any{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("join after close = %v, want ErrClosed", err)
	}
}

func TestPushAndSendFailClosedBeforeJoinAndAfterClose(t *testing.T) {
	socket := newScriptedSocket()
	socket.autoReply = func(frame Frame) ([]byte, bool) {
		if frame.Event == "phx_join" {
			return replyFor(t, frame, "ok", map[string]any{}), true
		}
		return nil, false
	}
	session, err := Dial(context.Background(), Options{
		BaseURL:   "http://127.0.0.1:4000",
		Heartbeat: time.Hour,
		Dial: func(context.Context, string, []string, http.Header) (Socket, error) {
			return socket, nil
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	unjoined := &Channel{session: session, topic: "workroom:room-1", joinRef: "0", frames: make(chan Frame, 1)}
	if _, err := unjoined.Push(context.Background(), "pull_events", map[string]any{}); err == nil {
		t.Fatal("push succeeded on an unjoined channel")
	}
	if _, err := unjoined.Send("pull_events", map[string]any{}); err == nil {
		t.Fatal("send succeeded on an unjoined channel")
	}

	channel, err := session.Join(context.Background(), "workroom:room-1", map[string]any{})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	socket.mu.Lock()
	writesBeforeClose := len(socket.writes)
	socket.mu.Unlock()

	session.Close()
	if _, err := channel.Push(context.Background(), "pull_events", map[string]any{}); err == nil {
		t.Fatal("push succeeded after close")
	}
	if _, err := channel.Send("pull_events", map[string]any{}); err == nil {
		t.Fatal("send succeeded after close")
	}
	socket.mu.Lock()
	writesAfterClose := len(socket.writes)
	socket.mu.Unlock()
	if writesAfterClose != writesBeforeClose {
		t.Fatalf("closed channel wrote %d frame(s) to the socket", writesAfterClose-writesBeforeClose)
	}
}

// blockingJoinSocket blocks the first outbound frame until Close, emulating a
// half-open socket whose WriteText never returns on its own.
type blockingJoinSocket struct {
	started   chan struct{}
	closed    chan struct{}
	startOnce sync.Once
	closeMu   sync.Mutex
	shut      bool
}

func newBlockingJoinSocket() *blockingJoinSocket {
	return &blockingJoinSocket{started: make(chan struct{}), closed: make(chan struct{})}
}

func (s *blockingJoinSocket) WriteText([]byte) error {
	s.startOnce.Do(func() { close(s.started) })
	<-s.closed
	return errors.New("blocking join socket closed")
}

func (s *blockingJoinSocket) ReadMessage() (int, []byte, error) {
	<-s.closed
	return 0, nil, io.EOF
}

func (s *blockingJoinSocket) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if !s.shut {
		s.shut = true
		close(s.closed)
	}
	return nil
}

func (s *blockingJoinSocket) SetReadDeadline(time.Time) error { return nil }

// Canceling the relay context must interrupt a Join blocked in the initial
// socket write instead of waiting for the write deadline to expire.
func TestJoinCancellationInterruptsBlockingInitialWrite(t *testing.T) {
	socket := newBlockingJoinSocket()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	session, err := Dial(ctx, Options{
		BaseURL: "http://127.0.0.1:4000",
		Dial: func(context.Context, string, []string, http.Header) (Socket, error) {
			return socket, nil
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer session.Close()

	joinDone := make(chan error, 1)
	go func() {
		_, joinErr := session.Join(ctx, "workroom:room-1", map[string]any{})
		joinDone <- joinErr
	}()
	select {
	case <-socket.started:
	case <-time.After(time.Second):
		t.Fatal("join never attempted the initial socket write")
	}

	start := time.Now()
	cancel()
	select {
	case joinErr := <-joinDone:
		if joinErr == nil {
			t.Fatal("join succeeded after the relay context was canceled")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("join returned after %s; cancellation did not interrupt the blocked write", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("join stayed blocked after context cancellation")
	}

	select {
	case <-socket.closed:
	default:
		t.Fatal("canceled join left the socket open")
	}
}
