package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// queryHeader carries the query string of a recorded call.
const queryHeader = "X-Recorded-Query"

// plane is the controltest Control behind a front that adds what an exact-path
// fake cannot: one ordered call log, terminal transitions whose ids the daemon
// mints, and the Phoenix websocket of the live relay.
type plane struct {
	*controltest.Control
	t        testing.TB
	url      string
	instance string

	mu       sync.Mutex
	calls    []contractfake.Request
	terminal func(contractfake.Request) controltest.Reply
	sockets  []*liveSocket
	joined   chan *liveSocket
}

func newPlane(t testing.TB) *plane {
	t.Helper()
	p := &plane{Control: controltest.New(t), t: t, instance: statetest.InstanceID, joined: make(chan *liveSocket, 8)}
	backend, err := url.Parse(p.Control.URL())
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite:      func(request *httputil.ProxyRequest) { request.SetURL(backend) },
		Transport:    &http.Transport{DisableKeepAlives: true, DisableCompression: true},
		ErrorHandler: func(http.ResponseWriter, *http.Request, error) { panic(http.ErrAbortHandler) },
	}
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			p.serveSocket(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		observed := contractfake.Request{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: body}
		observed.Header.Set(queryHeader, r.URL.RawQuery)
		p.mu.Lock()
		p.calls = append(p.calls, observed)
		p.mu.Unlock()
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/runs/") && strings.Contains(r.URL.Path, "/terminal/") {
			p.serveTerminal(w, observed)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	front.Config.SetKeepAlivesEnabled(false)
	front.Start()
	p.url = front.URL
	t.Cleanup(func() {
		p.mu.Lock()
		sockets := p.sockets
		p.mu.Unlock()
		for _, socket := range sockets {
			_ = socket.conn.Close()
		}
		front.Close()
	})
	return p
}

// URL is the base URL to give the code under test.
func (p *plane) URL() string { return p.url }

// Calls returns every HTTP request in arrival order, optionally filtered by a
// path substring.
func (p *plane) Calls(fragments ...string) []contractfake.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []contractfake.Request
	for _, call := range p.calls {
		if len(fragments) == 0 || strings.Contains(call.Path, fragments[0]) {
			out = append(out, call)
		}
	}
	return out
}

func (p *plane) onTerminal(reply func(contractfake.Request) controltest.Reply) {
	p.mu.Lock()
	p.terminal = reply
	p.mu.Unlock()
}

func (p *plane) serveTerminal(w http.ResponseWriter, request contractfake.Request) {
	validator, err := contracts.Shared()
	if err != nil {
		p.t.Error(err)
		return
	}
	value, err := contracts.DecodeWireValue(request.Body)
	if err == nil {
		err = validator.Validate("terminal-transition", value)
	}
	if err != nil {
		p.t.Errorf("terminal request violates the contract: %v: %s", err, request.Body)
	}
	p.mu.Lock()
	override := p.terminal
	p.mu.Unlock()
	reply := acceptTerminal(request)
	if override != nil {
		reply = override(request)
	}
	if reply.Drop {
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(reply.Status)
	_, _ = w.Write(reply.Body)
}

func acceptTerminal(request contractfake.Request) controltest.Reply {
	parts := strings.Split(request.Path, "/")
	var body struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(request.Body, &body)
	return controltest.JSON(200, map[string]any{
		"run_id": parts[4], "transition_id": parts[6], "state": body.State, "replayed": false, "outcome": "accepted",
	})
}

// terminals returns the decoded terminal bodies in arrival order.
func (p *plane) terminals() []terminalCall {
	var out []terminalCall
	for _, call := range p.Calls("/terminal/") {
		terminal := terminalCall{Path: call.Path, Token: strings.TrimPrefix(call.Header.Get("Authorization"), "Bearer ")}
		if err := json.Unmarshal(call.Body, &terminal); err != nil {
			p.t.Fatal(err)
		}
		out = append(out, terminal)
	}
	return out
}

type terminalCall struct {
	Path, Token  string
	TransitionID string `json:"transition_id"`
	State        string `json:"state"`
}

// newRuntime is an enrolled daemon runtime over a fresh state database, without
// the operating system credential store.
func (p *plane) newRuntime(kind string) *daemonRuntime {
	p.t.Helper()
	store := statetest.Open(p.t)
	enrollment := statetest.Enroll(p.t, store, p.URL())
	enrollment.InstanceKind = kind
	if err := store.SaveEnrollment(context.Background(), enrollment); err != nil {
		p.t.Fatal(err)
	}
	return bindRuntime(p.t, store, &enrollment, statetest.InstanceToken)
}

func bindRuntime(t testing.TB, store *state.Store, enrollment *state.Enrollment, token string) *daemonRuntime {
	t.Helper()
	client, err := control.New(enrollment.ControlURL)
	if err != nil {
		t.Fatal(err)
	}
	boundary := egress.New(scrubber.NewRegistry())
	if err := boundary.Register([]string{token}); err != nil {
		t.Fatal(err)
	}
	rt := &daemonRuntime{
		client: client, store: store, enrollment: enrollment, token: token,
		boundary: boundary, custody: newScrubRegistry(),
	}
	client.SetScrubber(rt.scrubStructured)
	store.SetOutboxScrubber(rt.scrubStructured)
	rt.refs.Store(1)
	return rt
}

// testContext is canceled with the test and bounds anything that could hang.
func testContext(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// eventually polls a condition owned by another process or goroutine.
func eventually(t testing.TB, what string, condition func() bool) {
	t.Helper()
	eventuallyWithin(t, time.Minute, what, condition)
}

func eventuallyWithin(t testing.TB, limit time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func newUUID() string { return uuid.Must(uuid.NewV7()).String() }

// runSpec scripts one admitted Run.
type runSpec struct {
	runID, workroomID, taskID, claimAccess, stage string
	seed                                          string
	seedRoomSeq, redaction                        int64
	payload                                       map[string]any
	token                                         string
}

func newRunSpec(accessMode string) *runSpec {
	return &runSpec{
		runID: newUUID(), workroomID: newUUID(), taskID: newUUID(), claimAccess: accessMode,
		seed: `{"note":"canonical seed"}`, seedRoomSeq: 3, token: "run-token",
		payload: map[string]any{},
	}
}

// serveRun registers every route one supervised Run can call.
func (p *plane) serveRun(spec *runSpec) {
	p.serveAdmit(spec)
	runPath := "/api/v2/runs/" + spec.runID
	p.Handle("POST", runPath+"/turns", "start-turn-request", func(request contractfake.Request) (int, []byte) {
		var start control.StartTurnRequest
		_ = json.Unmarshal(request.Body, &start)
		return reply(p.startReceipt(spec, start.TurnID))
	})
	p.Handle("POST", runPath+"/room-messages", "room-message-request", controltest.Script(controltest.JSON(200, roomMessageAck(spec.workroomID))))
	p.Handle("POST", runPath+"/room-held-drafts", "room-held-draft-request", controltest.Script(controltest.JSON(200, map[string]any{"seq": 11, "state": "held"})))
	p.serveWorktreeClaims(spec.runID)
	p.serveDiff(spec.taskID, spec.workroomID)
}

func (p *plane) serveAdmit(spec *runSpec) {
	p.Handle("POST", "/api/v2/workrooms/"+spec.workroomID+"/admit", "workroom-admit-request", func(request contractfake.Request) (int, []byte) {
		return reply(p.admitReceipt(spec, request))
	})
}

func (p *plane) admitReceipt(spec *runSpec, request contractfake.Request) map[string]any {
	var admit control.AdmitRequest
	_ = json.Unmarshal(request.Body, &admit)
	requestID := admit.RequestID
	if requestID == "" {
		requestID = newUUID()
	}
	profile := admit.TargetAgentProfile
	if profile == "" {
		profile = "codex"
	}
	receipt := map[string]any{
		"kind": "interactive", "run_id": spec.runID, "execution_request_id": requestID,
		"workroom_id": spec.workroomID, "task_id": spec.taskID, "run_token": spec.token,
		"claim_id": admit.ClaimID, "target_agent_profile": profile, "access_mode": spec.claimAccess,
		"epoch_id": 1, "redaction_version": spec.redaction, "seed_room_seq": spec.seedRoomSeq,
		"observed_room_seq": spec.seedRoomSeq, "seed_sha256": sha256Hex([]byte(spec.seed)),
		"canonical_seed_json": `{"admitted":"copy"}`, "seed_payload": spec.payload,
		"lease_expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}
	if admit.LocalWorktreeID != "" && spec.claimAccess == "writer" {
		receipt["local_worktree_id"] = admit.LocalWorktreeID
	}
	if spec.stage != "" {
		receipt["stage"] = spec.stage
	}
	return receipt
}

func (p *plane) startReceipt(spec *runSpec, turnID string) map[string]any {
	return map[string]any{
		"replayed": false, "run_id": spec.runID, "turn_id": turnID, "observed_room_seq": spec.seedRoomSeq,
		"room_seq": spec.seedRoomSeq, "state_version": 1, "redaction_version": spec.redaction,
		"canonical_seed_json": spec.seed, "seed_sha256": sha256Hex([]byte(spec.seed)),
	}
}

func (p *plane) serveWorktreeClaims(runID string) {
	released := func(request contractfake.Request) (int, []byte) {
		var body struct {
			LocalWorktreeID string `json:"local_worktree_id"`
		}
		_ = json.Unmarshal(request.Body, &body)
		return reply(p.worktreeAck(body.LocalWorktreeID, "unclaimed", "released"))
	}
	p.Handle("POST", "/api/v2/instances/"+p.instance+"/worktree-claims/release", "worktree-release", released)
	p.Handle("POST", "/api/v2/instances/"+p.instance+"/worktree-claims/no-launch-stop", "no-launch-stop", released)
}

func (p *plane) worktreeAck(localID, state, outcome string) map[string]any {
	return map[string]any{
		"schema_version": "symmetry.v2.worktree_ack", "instance_id": p.instance, "local_worktree_id": localID,
		"state": state, "lock_version": 1, "outcome": outcome,
	}
}

func (p *plane) serveDiff(taskID, workroomID string) {
	p.HandleJSON("PUT", "/api/v2/tasks/"+taskID+"/diff", "diff-projection-request", 200, map[string]any{
		"task_id": taskID, "workroom_id": workroomID, "worktree_id": newUUID(),
		"diff": map[string]any{
			"branch": "main", "head": strings.Repeat("a", 40), "dirty": false, "changed_paths": 0,
			"run_id": newUUID(), "reported_at": "2026-12-09T14:06:02Z",
		},
	})
}

func roomMessageAck(workroomID string) map[string]any {
	return map[string]any{
		"silent": false, "seq": 10, "room_seq": 10, "wakeups": []any{},
		"event": map[string]any{
			"schema_version": "symmetry.v2.room_event", "workroom_id": workroomID, "seq": 10, "id": newUUID(),
			"kind": "message", "author_kind": "agent", "author_agent_profile": "codex",
			"payload":     map[string]any{"body": "hello", "dispositions": map[string]any{}, "origin": "human"},
			"occurred_at": "2026-12-09T14:06:02Z",
		},
	}
}

func reply(value any) (int, []byte) {
	response := controltest.JSON(200, value)
	return response.Status, response.Body
}

// writerFixture is a runtime with one registered worktree and a scripted Run.
type writerFixture struct {
	*plane
	rt      *daemonRuntime
	repo    gitrepo.Repo
	localID string
	spec    *runSpec
	// stdout is what the turn command printed.
	stdout bytes.Buffer
}

func newRunFixture(t testing.TB, accessMode string) *writerFixture {
	t.Helper()
	gitSlots.Acquire(t)
	p := newPlane(t)
	f := &writerFixture{plane: p, rt: p.newRuntime("member"), repo: gitrepo.New(t), spec: newRunSpec(accessMode)}
	f.localID = statetest.RegisterWorktree(t, f.rt.store, f.repo.Dir).WorktreeID
	p.serveRun(f.spec)
	return f
}

// gitSlots limits the tests that spawn Git in bulk.
var gitSlots = make(gitrepo.Limit, max(2, runtime.NumCPU()/4))

func (f *writerFixture) locks(t testing.TB) []state.WorktreeLock {
	t.Helper()
	locks, err := f.rt.store.WorktreeLocks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return locks
}

// --- Phoenix websocket ----------------------------------------------------

// liveSocket is one relay connection: joins and command acks are answered by
// contractfake.Phoenix, pull_events by an empty delta.
type liveSocket struct {
	conn       net.Conn
	writeMu    sync.Mutex
	joinRef    string
	topic      string
	server     *contractfake.Phoenix
	frames     chan phx.Frame
	workroomID string
}

// push delivers one server-initiated event.
func (s *liveSocket) push(t testing.TB, event string, payload any) {
	t.Helper()
	raw, err := phx.Encode(s.joinRef, "", s.topic, event, payload)
	if err != nil {
		t.Fatal(err)
	}
	s.write(raw)
}

func (s *liveSocket) write(payload []byte) {
	header := []byte{0x81}
	switch {
	case len(payload) < 126:
		header = append(header, byte(len(payload)))
	case len(payload) <= 0xffff:
		header = binary.BigEndian.AppendUint16(append(header, 126), uint16(len(payload)))
	default:
		header = binary.BigEndian.AppendUint64(append(header, 127), uint64(len(payload)))
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.conn.Write(append(header, payload...))
}

func (p *plane) serveSocket(w http.ResponseWriter, r *http.Request) {
	conn, buffered, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	digest := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	response := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		base64.StdEncoding.EncodeToString(digest[:]) + "\r\n"
	if protocol := r.Header.Get("Sec-WebSocket-Protocol"); protocol != "" {
		response += "Sec-WebSocket-Protocol: " + strings.TrimSpace(strings.Split(protocol, ",")[0]) + "\r\n"
	}
	if _, err := conn.Write([]byte(response + "\r\n")); err != nil {
		return
	}
	socket := &liveSocket{conn: conn, frames: make(chan phx.Frame, 64)}
	p.mu.Lock()
	p.sockets = append(p.sockets, socket)
	p.mu.Unlock()
	defer conn.Close()
	for {
		opcode, payload, err := readSocketFrame(buffered.Reader)
		if err != nil || opcode == 0x8 {
			return
		}
		if opcode != 0x1 {
			continue
		}
		frame, err := phx.Decode(payload)
		if err != nil {
			return
		}
		if frame.Event == "phx_join" {
			socket.joinRef, socket.topic = frame.JoinRef, frame.Topic
			socket.workroomID = strings.TrimPrefix(frame.Topic, "workroom:")
			if socket.server, err = contractfake.NewPhoenix(frame.Topic); err != nil {
				p.t.Error(err)
				return
			}
			socket.server.SetJoinResponse(joinSnapshot(socket.workroomID))
		}
		switch {
		case socket.server == nil || frame.Event == "heartbeat":
			raw, _ := phx.Encode("", frame.Ref, frame.Topic, "phx_reply", map[string]any{"status": "ok", "response": map[string]any{}})
			socket.write(raw)
			continue
		case frame.Event == "pull_events":
			raw, _ := phx.Encode(frame.JoinRef, frame.Ref, frame.Topic, "phx_reply", map[string]any{"status": "ok", "response": joinDelta(socket.workroomID)})
			socket.write(raw)
		default:
			if err := socket.server.WriteText(payload); err != nil {
				p.t.Errorf("relay frame %s: %v", frame.Event, err)
				return
			}
			_, raw, err := socket.server.ReadMessage()
			if err != nil {
				return
			}
			socket.write(raw)
		}
		switch frame.Event {
		case "phx_join":
			select {
			case p.joined <- socket:
			default:
			}
		default:
			select {
			case socket.frames <- frame:
			default:
			}
		}
	}
}

func joinSnapshot(workroomID string) map[string]any {
	return map[string]any{
		"schema_version": "symmetry.v2.workroom_join", "mode": "snapshot", "workroom_id": workroomID,
		"room_seq": 0, "state_version": 1, "redaction_version": 0, "active_turns": []any{},
		"snapshot": map[string]any{
			"driver": nil, "worktree_claim": nil, "contract_revision": nil, "plan": []any{}, "gdd_stage": nil,
			"active_runs": []any{}, "pending_approvals": []any{}, "diff": nil, "artifacts": []any{},
			"recent_events": []any{}, "finalized_turns": []any{}, "latest_switch": nil,
		},
	}
}

func joinDelta(workroomID string) map[string]any {
	return map[string]any{
		"schema_version": "symmetry.v2.workroom_join", "mode": "delta", "workroom_id": workroomID,
		"room_seq": 0, "state_version": 1, "redaction_version": 0, "active_turns": []any{}, "events": []any{},
		"projection": map[string]any{
			"state_version": 1, "driver": nil, "worktree_claim": nil, "active_runs": []any{}, "gdd_stage": nil,
			"plan": []any{}, "diff": nil, "pending_approvals": []any{}, "latest_switch": nil,
		},
	}
}

func readSocketFrame(reader *bufio.Reader) (byte, []byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return 0, nil, err
	}
	length := uint64(header[1] & 0x7f)
	switch length {
	case 126:
		var extended [2]byte
		if _, err := io.ReadFull(reader, extended[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(extended[:]))
	case 127:
		var extended [8]byte
		if _, err := io.ReadFull(reader, extended[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(extended[:])
	}
	var mask [4]byte
	if header[1]&0x80 != 0 {
		if _, err := io.ReadFull(reader, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return 0, nil, err
	}
	for index := range payload {
		payload[index] ^= mask[index%4]
	}
	return header[0] & 0x0f, payload, nil
}
