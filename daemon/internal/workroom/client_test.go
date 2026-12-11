package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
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

var errScriptedWrite = errors.New("scripted write failure")

type scriptedSocket struct {
	mu          sync.Mutex
	messages    [][]byte
	writes      [][]byte
	failWriteAt int
	closed      chan struct{}
	closeOnce   sync.Once
}

func newScriptedSocket(messages ...[]byte) *scriptedSocket {
	return &scriptedSocket{messages: messages, closed: make(chan struct{})}
}

func (s *scriptedSocket) WriteText(payload []byte) error {
	s.mu.Lock()
	s.writes = append(s.writes, append([]byte(nil), payload...))
	call := len(s.writes)
	s.mu.Unlock()
	if s.failWriteAt > 0 && call == s.failWriteAt {
		return errScriptedWrite
	}
	return nil
}

func (s *scriptedSocket) ReadMessage() (int, []byte, error) {
	s.mu.Lock()
	if len(s.messages) > 0 {
		payload := s.messages[0]
		s.messages = s.messages[1:]
		s.mu.Unlock()
		return 1, payload, nil
	}
	s.mu.Unlock()
	<-s.closed
	return 0, nil, io.EOF
}

func (s *scriptedSocket) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func (s *scriptedSocket) SetReadDeadline(time.Time) error { return nil }

func (s *scriptedSocket) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.writes)
}

func (s *scriptedSocket) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within timeout")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestNextBackoffDoublesAndCaps(t *testing.T) {
	if got := nextBackoff(5*time.Millisecond, 5*time.Millisecond, 40*time.Millisecond); got != 10*time.Millisecond {
		t.Fatalf("first backoff = %v", got)
	}
	if got := nextBackoff(20*time.Millisecond, 5*time.Millisecond, 40*time.Millisecond); got != 40*time.Millisecond {
		t.Fatalf("capped backoff = %v", got)
	}
	if got := nextBackoff(40*time.Millisecond, 5*time.Millisecond, 40*time.Millisecond); got != 40*time.Millisecond {
		t.Fatalf("upper cap = %v", got)
	}
	if got := nextBackoff(time.Millisecond, 5*time.Millisecond, 40*time.Millisecond); got != 5*time.Millisecond {
		t.Fatalf("lower floor = %v", got)
	}
}

func TestNormalizeBackoffDefaults(t *testing.T) {
	if min, max := normalizeBackoff(0, 0, 200*time.Millisecond, 5*time.Second); min != 200*time.Millisecond || max != 5*time.Second {
		t.Fatalf("zero bounds = %v/%v", min, max)
	}
	if min, max := normalizeBackoff(-time.Second, 10*time.Millisecond, 200*time.Millisecond, 5*time.Second); min != 200*time.Millisecond || max != 5*time.Second {
		t.Fatalf("negative/inverted bounds = %v/%v", min, max)
	}
	if min, max := normalizeBackoff(10*time.Second, 0, 200*time.Millisecond, 5*time.Second); min != 10*time.Second || max != 10*time.Second {
		t.Fatalf("max below min bounds = %v/%v", min, max)
	}
	if min, max := normalizeBackoff(time.Second, 2*time.Second, 200*time.Millisecond, 5*time.Second); min != time.Second || max != 2*time.Second {
		t.Fatalf("valid bounds = %v/%v", min, max)
	}
}

func TestCommandQueueDeduplicatesAndCaps(t *testing.T) {
	q := newCommandQueue()
	defer q.close()
	command := func(id string) json.RawMessage {
		return json.RawMessage(`{"id":"` + id + `"}`)
	}

	if err := q.push(command("a")); err != nil {
		t.Fatalf("push a: %v", err)
	}
	if err := q.push(command("a")); err != nil {
		t.Fatalf("push duplicate a: %v", err)
	}
	q.mu.Lock()
	queued := len(q.items)
	q.mu.Unlock()
	if queued != 1 {
		t.Fatalf("queued after duplicate = %d", queued)
	}

	item, ok := q.pop(context.Background())
	if !ok || !strings.Contains(string(item), `"a"`) {
		t.Fatalf("pop = %s ok=%v", string(item), ok)
	}
	if err := q.push(command("a")); err != nil {
		t.Fatalf("push executing id: %v", err)
	}
	q.mu.Lock()
	queued = len(q.items)
	q.mu.Unlock()
	if queued != 0 {
		t.Fatalf("in-flight id was re-enqueued: %d", queued)
	}
	q.complete("a")
	if err := q.push(command("a")); err != nil {
		t.Fatalf("push completed id: %v", err)
	}

	q.mu.Lock()
	queued = len(q.items)
	q.mu.Unlock()
	for index := queued; index < maxCommandQueueSize; index++ {
		if err := q.push(command(fmt.Sprintf("fill-%d", index))); err != nil {
			t.Fatalf("fill %d: %v", index, err)
		}
	}
	if err := q.push(command("overflow")); err != nil {
		t.Fatalf("deferred push err = %v", err)
	}
	q.mu.Lock()
	queued = len(q.items)
	deferred := q.deferred
	q.mu.Unlock()
	if queued != maxCommandQueueSize {
		t.Fatalf("queued after deferral = %d", queued)
	}
	if !deferred {
		t.Fatal("overflow was not recorded as deferred")
	}
	if q.deferredPullReady() {
		t.Fatal("deferred pull ready while queue is full")
	}

	for queued > maxCommandQueueSize/2+1 {
		item, ok := q.pop(context.Background())
		if !ok {
			t.Fatal("drain pop failed")
		}
		if id, err := queuedCommandID(item); err == nil {
			q.complete(id)
		}
		q.mu.Lock()
		queued = len(q.items)
		q.mu.Unlock()
	}
	if q.deferredPullReady() {
		t.Fatal("deferred pull ready above half capacity")
	}
	if _, ok := q.pop(context.Background()); !ok {
		t.Fatal("half-capacity pop failed")
	}
	if !q.deferredPullReady() {
		t.Fatal("deferred pull not ready at half capacity")
	}
	q.clearDeferred()
	if q.deferredPullReady() {
		t.Fatal("deferred flag survived clear")
	}
}

func TestClientHeartbeatWriteFailureClearsPullRef(t *testing.T) {
	sock := newScriptedSocket()
	sock.failWriteAt = 2
	client := NewClient("http://127.0.0.1:4000", "tok", "room-1", nil, nil)
	client.socket = sock
	client.joinRef = "1"
	client.Heartbeat = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.heartbeat(ctx, sock) }()

	select {
	case err := <-done:
		if !errors.Is(err, errScriptedWrite) {
			t.Fatalf("heartbeat err = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not stop after write failure")
	}

	client.mu.Lock()
	leaked := len(client.pullRef)
	client.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked pullRef entries = %d", leaked)
	}
}

func TestHeartbeatPrunesStalePullRefEntries(t *testing.T) {
	sock := newScriptedSocket()
	client := NewClient("http://127.0.0.1:4000", "tok", "room-1", nil, nil)
	client.socket = sock
	client.joinRef = "1"
	client.Heartbeat = 10 * time.Millisecond
	client.mu.Lock()
	client.pullRef["stale"] = pullRefEntry{kind: "commands", at: time.Now().Add(-time.Hour)}
	client.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.heartbeat(ctx, sock) }()
	waitFor(t, time.Second, func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		_, stale := client.pullRef["stale"]
		return !stale && len(client.pullRef) > 0
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("heartbeat err = %v", err)
	}
}

func TestClientSessionExitsPromptlyOnContextCancel(t *testing.T) {
	sock := newScriptedSocket()
	client := NewClient("http://127.0.0.1:4000", "tok", "room-1", nil, func(context.Context, string, []string, http.Header) (Socket, error) {
		return sock, nil
	})
	client.Heartbeat = 5 * time.Millisecond
	client.ReadTimeout = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.session(ctx) }()
	waitFor(t, time.Second, func() bool { return sock.writeCount() >= 5 })
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("session err = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("session did not exit promptly on context cancellation")
	}
	if !sock.isClosed() {
		t.Fatal("session did not close the socket on context cancellation")
	}
	writes := sock.writeCount()
	time.Sleep(30 * time.Millisecond)
	if got := sock.writeCount(); got != writes {
		t.Fatalf("heartbeat wrote after session returned: %d -> %d", writes, got)
	}
}

func TestClientSessionReturnsOnHeartbeatWriteFailure(t *testing.T) {
	joinReply := []byte(`["1","1","workroom:room-1","phx_reply",{"status":"ok","response":{}}]`)
	sock := newScriptedSocket(joinReply)
	sock.failWriteAt = 2
	client := NewClient("http://127.0.0.1:4000", "tok", "room-1", nil, func(context.Context, string, []string, http.Header) (Socket, error) {
		return sock, nil
	})
	client.Heartbeat = 5 * time.Millisecond
	client.ReadTimeout = time.Hour

	start := time.Now()
	err := client.session(context.Background())
	if !errors.Is(err, errScriptedWrite) {
		t.Fatalf("session err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("session took %v to fail", elapsed)
	}
	if !sock.isClosed() {
		t.Fatal("heartbeat failure did not close the socket")
	}
}

func TestClientSessionDefersCommandOverflowAndDrainsBacklog(t *testing.T) {
	const (
		roomID = "0193ad10-0000-7000-8000-000000000001"
		runID  = "0193ad11-0000-7000-8000-000000000011"
		total  = maxCommandQueueSize + 244
	)
	type backlogCommand struct {
		id      string
		frame   []byte
		payload json.RawMessage
	}
	commands := make([]backlogCommand, 0, total)
	for index := 1; index <= total; index++ {
		id := fmt.Sprintf("0193ad11-0000-8000-8000-%012d", index)
		payload := json.RawMessage(fmt.Sprintf(
			`{"id":"%s","run_id":"%s","command_seq":%d,"kind":"steer","covered_room_seq":%d,"payload":{"body":"cmd-%d"}}`,
			id, runID, index, index, index,
		))
		frame := []byte(`["1",null,"workroom:` + roomID + `","run:command",` + string(payload) + `]`)
		commands = append(commands, backlogCommand{id: id, frame: frame, payload: payload})
	}

	sock := &duplexFakeSocket{
		inCh:   make(chan []byte, total+64),
		outCh:  make(chan []byte, 64),
		closed: make(chan struct{}),
	}
	relay := NewRelay(roomID, &fakeCursorStore{receipts: map[string]string{}}, &fakeSink{})
	client := NewClient("http://127.0.0.1:4000", "tok", roomID, relay, func(context.Context, string, []string, http.Header) (Socket, error) {
		return sock, nil
	})
	client.Heartbeat = time.Hour

	var execMu sync.Mutex
	started := map[string]int{}
	completed := map[string]int{}
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAll()
	relay.SetCommandHandler(func(ctx context.Context, cmd Command) error {
		execMu.Lock()
		started[cmd.ID]++
		execMu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
			return nil
		}
		execMu.Lock()
		completed[cmd.ID]++
		execMu.Unlock()
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sessionDone := make(chan error, 1)
	go func() { sessionDone <- client.session(ctx) }()

	joinRequest := <-sock.outCh
	var joinFrame []json.RawMessage
	if err := json.Unmarshal(joinRequest, &joinFrame); err != nil || len(joinFrame) < 4 {
		t.Fatalf("decode join frame: %v", err)
	}
	var joinRef, topic string
	_ = json.Unmarshal(joinFrame[0], &joinRef)
	_ = json.Unmarshal(joinFrame[2], &topic)
	joinReply, err := json.Marshal([]any{joinRef, joinRef, topic, "phx_reply", map[string]any{
		"status": "ok",
		"response": map[string]any{
			"schema_version":    "symmetry.v2.workroom_join",
			"mode":              "snapshot",
			"workroom_id":       roomID,
			"cut_seq":           0,
			"redaction_version": 0,
			"active_turns":      []any{},
			"snapshot": map[string]any{
				"driver":            nil,
				"worktree_claim":    nil,
				"contract_revision": nil,
				"plan":              []any{},
				"gdd_stage":         nil,
				"recent_events":     []any{},
				"finalized_turns":   []any{},
			},
		},
	}})
	if err != nil {
		t.Fatalf("encode join reply: %v", err)
	}
	sock.inCh <- joinReply

	stopOut := make(chan struct{})
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		for {
			select {
			case raw := <-sock.outCh:
				var frame []json.RawMessage
				if err := json.Unmarshal(raw, &frame); err != nil || len(frame) < 4 {
					continue
				}
				var event, ref string
				if err := json.Unmarshal(frame[3], &event); err != nil || event != "pull_commands" {
					continue
				}
				if err := json.Unmarshal(frame[1], &ref); err != nil {
					continue
				}
				execMu.Lock()
				completedIDs := make(map[string]struct{}, len(completed))
				for id := range completed {
					completedIDs[id] = struct{}{}
				}
				execMu.Unlock()
				client.mu.Lock()
				queue := client.cmdQ
				client.mu.Unlock()
				seenIDs := map[string]struct{}{}
				if queue != nil {
					queue.mu.Lock()
					for id := range queue.seen {
						seenIDs[id] = struct{}{}
					}
					queue.mu.Unlock()
				}
				missing := make([]json.RawMessage, 0)
				for _, command := range commands {
					if _, ok := completedIDs[command.id]; ok {
						continue
					}
					if _, ok := seenIDs[command.id]; ok {
						continue
					}
					missing = append(missing, command.payload)
				}
				body, err := json.Marshal(map[string]any{"commands": missing})
				if err != nil {
					continue
				}
				reply, err := json.Marshal([]any{joinRef, ref, topic, "phx_reply", map[string]any{"status": "ok", "response": json.RawMessage(body)}})
				if err != nil {
					continue
				}
				select {
				case sock.inCh <- reply:
				case <-stopOut:
					return
				}
			case <-stopOut:
				return
			}
		}
	}()
	defer func() {
		close(stopOut)
		<-outDone
	}()

	for _, command := range commands {
		sock.inCh <- command.frame
	}

	currentQueue := func() *commandQueue {
		client.mu.Lock()
		defer client.mu.Unlock()
		return client.cmdQ
	}
	waitFor(t, 10*time.Second, func() bool {
		select {
		case err := <-sessionDone:
			t.Fatalf("session ended during deferral: %v", err)
		default:
		}
		select {
		case <-sock.closed:
			t.Fatal("socket closed during deferral")
		default:
		}
		queue := currentQueue()
		if queue == nil {
			return false
		}
		queue.mu.Lock()
		full := len(queue.items) == maxCommandQueueSize
		deferred := queue.deferred
		queue.mu.Unlock()
		execMu.Lock()
		running := len(started)
		execMu.Unlock()
		return full && deferred && running == 1 && len(sock.inCh) == 0
	})
	queue := currentQueue()
	queue.mu.Lock()
	queued := len(queue.items)
	queue.mu.Unlock()
	if queued > maxCommandQueueSize {
		t.Fatalf("queue exceeded bound: %d", queued)
	}
	execMu.Lock()
	running := len(started)
	finished := len(completed)
	execMu.Unlock()
	if running != 1 || finished != 0 {
		t.Fatalf("in-flight state: started=%d completed=%d", running, finished)
	}

	releaseAll()
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case err := <-sessionDone:
			t.Fatalf("session ended while draining: %v", err)
		default:
		}
		execMu.Lock()
		done := len(completed) == total
		completedCount := len(completed)
		startedCount := len(started)
		execMu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			queueState := currentQueue()
			queueState.mu.Lock()
			pending := len(queueState.items)
			deferred := queueState.deferred
			queueState.mu.Unlock()
			t.Fatalf("timeout: completed=%d started=%d queued=%d deferred=%v", completedCount, startedCount, pending, deferred)
		}
		time.Sleep(2 * time.Millisecond)
	}

	execMu.Lock()
	startedCounts := make(map[string]int, len(started))
	for id, count := range started {
		startedCounts[id] = count
	}
	completedCounts := make(map[string]int, len(completed))
	for id, count := range completed {
		completedCounts[id] = count
	}
	execMu.Unlock()
	for id, count := range startedCounts {
		if count != 1 {
			t.Fatalf("command %s started %d times", id, count)
		}
	}
	for id, count := range completedCounts {
		if count != 1 {
			t.Fatalf("command %s completed %d times", id, count)
		}
	}
	if len(startedCounts) != total || len(completedCounts) != total {
		t.Fatalf("processed %d/%d of %d commands", len(completedCounts), len(startedCounts), total)
	}

	cancel()
	select {
	case <-sessionDone:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not exit after cancel")
	}
}
