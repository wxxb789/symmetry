package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

// testCommandAck captures full correlated ACK fields sent by the daemon over WS (P2-08).
type testCommandAck struct {
	RunID         string `json:"run_id"`
	CommandID     string `json:"command_id"`
	CommandSeq    int64  `json:"command_seq"`
	Outcome       string `json:"outcome"`
	AppliedInTurn string `json:"applied_in_turn_id"`
}

var testDroppedFirstCommandAck atomic.Bool

// handleTestPhoenixWS upgrades an HTTP test request to a real RFC 6455 WebSocket speaking
// Phoenix v2 serializer frames (`phx_join`, `run:command`, `run:command_ack`, `phx_reply`)
// so `workroom_test.go` proves live WS command delivery, ACK, and reconnect (P2-08).
func handleTestPhoenixWS(
	w http.ResponseWriter,
	r *http.Request,
	workroomID string,
	sendCmdCh <-chan []byte,
	forceDropCh <-chan struct{},
	onAck func(ack testCommandAck),
	onJoin func(),
) {
	conn, br, err := upgradeTestWS(w, r)
	if err != nil {
		return
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)

	writeCh := make(chan []byte, 16)
	go func() {
		for {
			select {
			case <-done:
				return
			case raw := <-writeCh:
				_ = writeTestWSFrame(conn, 0x1, raw)
			case cmd := <-sendCmdCh:
				frame, _ := json.Marshal([]any{"1", nil, "workroom:" + workroomID, "run:command", json.RawMessage(cmd)})
				_ = writeTestWSFrame(conn, 0x1, frame)
			case <-forceDropCh:
				_ = conn.Close()
				return
			}
		}
	}()

	for {
		opcode, payload, err := readTestWSFrame(br)
		if err != nil || opcode == 0x8 {
			return
		}
		if opcode != 0x1 {
			continue
		}
		var frame []json.RawMessage
		if json.Unmarshal(payload, &frame) != nil || len(frame) < 5 {
			continue
		}
		var joinRef, ref, topic, event string
		_ = json.Unmarshal(frame[0], &joinRef)
		_ = json.Unmarshal(frame[1], &ref)
		_ = json.Unmarshal(frame[2], &topic)
		_ = json.Unmarshal(frame[3], &event)
		switch event {
		case "phx_join":
			onJoin()
			reply, _ := json.Marshal([]any{joinRef, ref, topic, "phx_reply", map[string]any{
				"status": "ok",
				"response": map[string]any{
					"schema_version":    "symmetry.v2.workroom_join",
					"mode":              "snapshot",
					"workroom_id":       workroomID,
					"cut_seq":           5,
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
			writeCh <- reply
			if testDroppedFirstCommandAck.Load() {
				replayCmd, _ := json.Marshal([]any{
					joinRef, nil, topic, "run:command", map[string]any{
						"id":          "0193ad20-0000-7000-8000-0000000000aa",
						"run_id":      "0193ad20-0000-7000-8000-000000000050",
						"command_seq": 1,
						"kind":        "abort",
						"payload":     map[string]any{"reason": "agent_switch"},
					},
				})
				writeCh <- replayCmd
			}
		case "run:command_ack":
			var body testCommandAck
			_ = json.Unmarshal(frame[4], &body)
			if !isValidTestUUID(body.RunID) || !isValidTestUUID(body.CommandID) || body.CommandSeq <= 0 {
				reply, _ := json.Marshal([]any{joinRef, ref, topic, "phx_reply", map[string]any{
					"status":   "error",
					"response": map[string]any{"error": "invalid_command_ack"},
				}})
				writeCh <- reply
				continue
			}
			// P2-08: Drop the socket on the FIRST command ACK after delivery so the daemon's
			// reconnect + `pull_commands` replay of the persisted command receipt is verified!
			if testDroppedFirstCommandAck.CompareAndSwap(false, true) {
				_ = conn.Close()
				return
			}
			onAck(body)
			reply, _ := json.Marshal([]any{joinRef, ref, topic, "phx_reply", map[string]any{
				"status":   "ok",
				"response": map[string]any{},
			}})
			writeCh <- reply
		case "pull_commands":
			var cmds []any
			if testDroppedFirstCommandAck.Load() {
				cmds = []any{
					map[string]any{
						"id":          "0193ad20-0000-7000-8000-0000000000aa",
						"run_id":      "0193ad20-0000-7000-8000-000000000050",
						"command_seq": 1,
						"kind":        "abort",
						"payload":     map[string]any{"reason": "agent_switch"},
					},
				}
			}
			reply, _ := json.Marshal([]any{joinRef, ref, topic, "phx_reply", map[string]any{
				"status": "ok",
				"response": map[string]any{
					"commands": cmds,
				},
			}})
			writeCh <- reply
		case "pull_events":
			reply, _ := json.Marshal([]any{joinRef, ref, topic, "phx_reply", map[string]any{
				"status": "ok",
				"response": map[string]any{
					"schema_version":    "symmetry.v2.workroom_join",
					"mode":              "delta",
					"workroom_id":       workroomID,
					"cut_seq":           5,
					"redaction_version": 0,
					"active_turns":      []any{},
					"events":            []any{},
				},
			}})
			writeCh <- reply
		case "heartbeat":
			reply, _ := json.Marshal([]any{nil, ref, "phoenix", "phx_reply", map[string]any{
				"status":   "ok",
				"response": map[string]any{},
			}})
			writeCh <- reply
		}
	}
}

func upgradeTestWS(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.Reader, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, io.ErrUnexpectedEOF
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	h := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(h[:])
	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ")
	resp.WriteString(accept)
	resp.WriteString("\r\n")
	if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
		first := strings.TrimSpace(strings.Split(proto, ",")[0])
		resp.WriteString("Sec-WebSocket-Protocol: " + first + "\r\n")
	}
	resp.WriteString("\r\n")
	if _, err := rw.WriteString(resp.String()); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, rw.Reader, nil
}

func readTestWSFrame(br *bufio.Reader) (byte, []byte, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext uint16
		if err := binary.Read(br, binary.BigEndian, &ext); err != nil {
			return 0, nil, err
		}
		length = uint64(ext)
	case 127:
		if err := binary.Read(br, binary.BigEndian, &length); err != nil {
			return 0, nil, err
		}
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(br, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

func writeTestWSFrame(conn net.Conn, opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	switch {
	case len(payload) < 126:
		hdr = append(hdr, byte(len(payload)))
	case len(payload) <= 65535:
		hdr = append(hdr, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		hdr = append(hdr, 127, 0, 0, 0, 0, byte(len(payload)>>24), byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload)))
	}
	if _, err := conn.Write(hdr); err != nil {
		return err
	}
	_, err := conn.Write(payload)
	return err
}

func isValidTestUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

// P1-04, P1-01/P1-08, P1-11 & P2-03: Verify shadow-backed readonly snapshot isolation + argv policy,
// real Control approval creation + UUID mapping, daemon-side mutating tool classification,
// and live timeline sink chunk invalidation.
func TestReadOnlyIsolationAndLiveAbortConsumer(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// 1. P1-04: Shadow-backed immutable readonly snapshot isolation + argv policy enforcement!
	_ = writeTestCodexWrapper(t, exe)
	if err := enforceReadOnlyArgv([]string{"codex", "--dangerously-bypass-approvals-and-sandbox"}, repo); err == nil {
		t.Fatal("expected write-capable flag to be rejected on readonly turn")
	}
	if err := enforceReadOnlyArgv([]string{"/custom/untrusted/codex", "--sandbox", "read-only"}, repo); err == nil {
		t.Fatal("expected custom untrusted path with codex basename to be rejected on readonly turn")
	}
	if err := enforceReadOnlyArgv([]string{"pi", "--read-only"}, repo); err == nil {
		t.Fatal("expected harness without documented OS read-only sandbox to be rejected on readonly turn")
	}
	if err := enforceReadOnlyArgv([]string{"codex", repo}, repo); err == nil {
		t.Fatal("expected live checkout path in argv to be rejected on readonly turn")
	}
	if err := enforceReadOnlyArgv([]string{"/bin/sh", "-c", "echo hi"}, repo); err == nil {
		t.Fatal("expected arbitrary unrestricted binary to be rejected on readonly turn")
	}
	if err := enforceReadOnlyArgv([]string{"codex", "--sandbox", "workspace-write"}, repo); err == nil {
		t.Fatal("expected non-read-only --sandbox flag to be rejected on readonly turn")
	}
	if err := enforceReadOnlyArgv([]string{"codex", "--sandbox", "read-only"}, repo); err != nil {
		t.Fatalf("expected known harness with --sandbox read-only to pass: %v", err)
	}
	if err := enforceReadOnlyArgv([]string{"codex", "unknown-subcommand", "--sandbox", "read-only"}, repo); err == nil {
		t.Fatal("expected non-allowlisted subcommand to be rejected on readonly turn")
	}
	if _, args, _, _, _, _, err := prepareNativeHarnessInvocation([]string{"codex", "--sandbox", "read-only"}, "readonly", repo, "/tmp/ro-snap", "/tmp/seed.json", []byte(`{}`)); err != nil {
		t.Fatalf("prepareNativeHarnessInvocation readonly codex: %v", err)
	} else if len(args) < 6 || args[0] != "exec" || args[1] != "--sandbox" || args[2] != "read-only" || args[3] != "--json" || args[4] != "--cd" || args[5] != "/tmp/ro-snap" {
		t.Fatalf("readonly codex invocation not fixed allowlisted shape: %v", args)
	}
	roDir, _, cleanupRO, err := materializeReadOnlySnapshotFromShadow(ctx, repo)
	if err != nil {
		t.Fatalf("materializeReadOnlySnapshotFromShadow: %v", err)
	}
	defer cleanupRO()

	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "attempt_readonly_write")
	cleanEnv := filterNonEmptyEnv(os.Environ())
	tree, err := proc.StartTree(proc.Spec{
		Path: exe,
		Args: []string{"-test.run=TestWorkroomHelperProcess"},
		Dir:  roDir,
		Env:  cleanEnv,
	})
	if err != nil {
		t.Fatalf("start readonly helper: %v", err)
	}
	_ = tree.Wait()
	liveBytes, err := os.ReadFile(filepath.Join(repo, "app.txt"))
	if err != nil || string(liveBytes) != "base\n" {
		t.Fatalf("live worktree modified by readonly turn: %q err=%v", string(liveBytes), err)
	}
	if _, err := os.Stat(filepath.Join(repo, "evil_new.txt")); !os.IsNotExist(err) {
		t.Fatal("readonly turn created file in live worktree")
	}

	// 2. Live control consumer: unregistered run MUST fail closed; registered live process MUST be killed by abort!
	sink := newWorkroomTimelineSink(io.Discard)
	if _, err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000001", RunID: testRunID, CommandSeq: 1, Kind: "approve_tool",
	}); err == nil {
		t.Fatal("expected unregistered consumer to fail closed")
	}

	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "sleep_until_aborted")
	sleepTree, err := proc.StartTree(proc.Spec{
		Path: exe,
		Args: []string{"-test.run=TestWorkroomHelperProcess"},
		Dir:  repo,
		Env:  filterNonEmptyEnv(os.Environ()),
	})
	if err != nil {
		t.Fatalf("start sleep helper: %v", err)
	}
	sink.RegisterSessionControl(testRunID, "turn-live", sleepTree)
	defer sink.UnregisterSessionControl(testRunID)

	if _, err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000003", RunID: testRunID, CommandSeq: 3, Kind: "approve_tool",
		Payload: json.RawMessage(`{"approval_request_id":"unknown-prompt","decision":"approved","turn_id":"turn-live"}`),
	}); err == nil {
		t.Fatal("expected approve_tool for unknown prompt ID to fail closed")
	}
	decCh, ackCh, regErr := sink.RegisterPendingApproval(testRunID, "prompt-42")
	if regErr != nil {
		t.Fatalf("RegisterPendingApproval: %v", regErr)
	}
	go func() {
		dec := <-decCh
		if dec == "approved" {
			ackCh <- nil
		} else {
			ackCh <- fmt.Errorf("unexpected %q", dec)
		}
	}()
	if appliedTurn, err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000004", RunID: testRunID, CommandSeq: 4, Kind: "approve_tool",
		Payload: json.RawMessage(`{"approval_request_id":"prompt-42","decision":"approved","turn_id":"turn-live"}`),
	}); err != nil || appliedTurn != "turn-live" {
		t.Fatalf("approve_tool matched prompt = (%q, %v)", appliedTurn, err)
	}

	// P1-06: Quarantine eviction deletes tracked materialized seed.json / SYMMETRY_SEED.md!
	seedEvict := filepath.Join(t.TempDir(), "seed.json")
	_ = os.WriteFile(seedEvict, []byte(`{"secret":"redacted"}`), 0o400)
	sink.TrackSeedArtifact(seedEvict, 10, []string{"ev-9"})
	sink.Tombstone(ctx, 9, "ev-9")
	if _, statErr := os.Stat(seedEvict); !os.IsNotExist(statErr) {
		t.Fatalf("expected quarantine tombstone to evict tracked seed artifact, statErr=%v", statErr)
	}

	start := time.Now()
	if _, err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000002", RunID: testRunID, CommandSeq: 2, Kind: "abort",
	}); err != nil {
		t.Fatalf("abort live consumer: %v", err)
	}
	_ = sleepTree.Wait()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("abort did not promptly terminate supervised tree (elapsed=%v)", elapsed)
	}

	// 3. P1-03, P1-08 & P1-11: Real Control approval creation + UUID mapping + daemon-side mutating tool classification!
	var approvedIDCh = make(chan string, 1)
	approvalCreated := false
	approvalPostCount := 0
	approvalServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+testRunID+"/approvals" {
			var body control.ApprovalRequestBody
			_ = json.NewDecoder(r.Body).Decode(&body)
			// P1-08 & P2-08: Enforce strict RFC 4122 UUID validation in HTTP test fixture!
			if !isValidTestUUID(body.ApprovalID) || body.ApprovalID[14] != '4' {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_approval_id"})
				return
			}
			approvalPostCount++
			// P1-08: Simulate an ambiguous 502 error on the FIRST approval POST after Control
			// already committed the prompt so the daemon's idempotent POST reconciliation is exercised!
			if approvalPostCount == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			approvalCreated = true
			// Echo back client-generated deterministic approval UUID (P1-08)!
			id := body.ApprovalID
			select {
			case approvedIDCh <- id:
			default:
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(control.ApprovalReceipt{
				ApprovalID: id,
				State:      "pending",
				Replayed:   approvalPostCount > 1,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer approvalServer.Close()
	rt := newTestRuntime(t, approvalServer, "sym_inst_tok")
	emptyBridge, err := newSupervisedTurnBridge(testRunID, "turn-unobserved", "room-1", "sym_run_tok", "codex", false, false, sink, rt, rt.boundary, nil)
	if err != nil {
		t.Fatalf("newSupervisedTurnBridge: %v", err)
	}
	if tools, status := emptyBridge.ObservedToolEvidence(); tools != nil || status != "unknown" {
		t.Fatalf("unobserved bridge = (%v, %q), want (nil, unknown)", tools, status)
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	liveBridge, err := newSupervisedTurnBridge(testRunID, "turn-bridge", "room-1", "sym_run_tok", "codex", true, true, sink, rt, rt.boundary, inW)
	if err != nil {
		t.Fatalf("newSupervisedTurnBridge live: %v", err)
	}
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "native_prompt_bridge")
	t.Setenv("SYMMETRY_RUN_ID", testRunID)
	t.Setenv("SYMMETRY_TURN_ID", "turn-bridge")
	bridgeTree, err := proc.StartTree(proc.Spec{
		Path:   exe,
		Args:   []string{"-test.run=TestWorkroomHelperProcess"},
		Dir:    repo,
		Env:    filterNonEmptyEnv(os.Environ()),
		Stdin:  inR,
		Stdout: outW,
		Stderr: outW,
	})
	_ = inR.Close()
	_ = outW.Close()
	if err != nil {
		t.Fatalf("start bridge child: %v", err)
	}
	sink.RegisterSessionControlWithSteer(testRunID, "turn-bridge", bridgeTree, liveBridge.DeliverSteer)
	liveBridge.SignalTurnReady()
	bridgeDrain := make(chan error, 1)
	go func() {
		defer outR.Close()
		bridgeDrain <- liveBridge.Drain(ctx, outR)
	}()
	var controlApprovalUUID string
	select {
	case controlApprovalUUID = <-approvedIDCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for approval registration")
	}
	approveOK := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if turn, dErr := sink.DeliverCommand(ctx, workroom.Command{
			ID: "0193ad11-0000-7000-8000-000000000009", RunID: testRunID, CommandSeq: 9, Kind: "approve_tool",
			Payload: json.RawMessage(`{"approval_request_id":"` + controlApprovalUUID + `","decision":"approved","turn_id":"turn-bridge"}`),
		}); dErr == nil && turn == "turn-bridge" {
			approveOK = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !approveOK || !approvalCreated {
		t.Fatalf("native prompt bridge approval round-trip failed: approveOK=%v approvalCreated=%v", approveOK, approvalCreated)
	}
	if turn, sErr := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-00000000000a", RunID: testRunID, CommandSeq: 10, Kind: "steer",
		Payload: json.RawMessage(`{"body":"apply steer","turn_id":"turn-bridge"}`),
	}); sErr != nil || turn != "turn-bridge" {
		t.Fatalf("native steer bridge = (%q, %v)", turn, sErr)
	}
	_ = bridgeTree.Wait()
	_ = inW.Close()
	if dErr := <-bridgeDrain; dErr != nil {
		t.Fatalf("bridge drain err: %v", dErr)
	}
	sink.UnregisterSessionControl(testRunID)
	obsTools, obsStatus := liveBridge.ObservedToolEvidence()
	if obsStatus != "observed" || obsTools == nil || len(*obsTools) != 1 || (*obsTools)[0] != "edit" {
		t.Fatalf("observed tools = (%v, %q), want ([edit], observed)", obsTools, obsStatus)
	}
	if liveBridge.ObservedNativeSessionID() != "sess-bridge-1" {
		t.Fatalf("observed native session = %q, want sess-bridge-1", liveBridge.ObservedNativeSessionID())
	}

	// P2-03: Live timeline sink implements InvalidatedChunkSink and purges invalidated chunks!
	sink.ChunkWithMeta(ctx, testRunID, "turn-inv", 1, "partial", 2, false)
	if got := sink.BufferedChunks(testRunID, "turn-inv"); len(got) != 1 {
		t.Fatalf("expected 1 buffered chunk, got %v", got)
	}
	sink.InvalidateTurnChunks(ctx, testRunID, "turn-inv", 1)
	if got := sink.BufferedChunks(testRunID, "turn-inv"); len(got) != 1 {
		t.Fatalf("stale invalidation cleared newer incarnation chunks: %v", got)
	}
	sink.InvalidateTurnChunks(ctx, testRunID, "turn-inv", 2)
	if got := sink.BufferedChunks(testRunID, "turn-inv"); len(got) != 0 {
		t.Fatalf("expected invalidated chunks purged, got %v", got)
	}
	// P2-03: Authoritative ActiveTurns update prunes buffered chunks for silently settled turns!
	sink.ChunkWithMeta(ctx, testRunID, "turn-silent", 1, "tentative", 1, false)
	sink.ActiveTurns(ctx, nil)
	if got := sink.BufferedChunks(testRunID, "turn-silent"); len(got) != 0 {
		t.Fatalf("expected ActiveTurns(nil) to prune silently settled chunks, got %v", got)
	}
	_ = agentswitch.ErrWorktreeBusy
}

func writeTestCodexWrapper(t *testing.T, testExe string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "trusted-bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir trusted-bin: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if os.PathSeparator == '\\' {
		p := filepath.Join(dir, "codex.cmd")
		script := "@echo off\r\n\"" + testExe + "\" -test.run=TestWorkroomHelperProcess\r\n"
		if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
			t.Fatalf("write codex wrapper cmd: %v", err)
		}
		return p
	}
	p := filepath.Join(dir, "codex")
	script := "#!/bin/sh\nexec \"" + testExe + "\" -test.run=TestWorkroomHelperProcess\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatalf("write codex wrapper sh: %v", err)
	}
	return p
}

func writeMockCCCBinary(t *testing.T, testExe string) string {
	t.Helper()
	dir := t.TempDir()
	if os.PathSeparator == '\\' {
		p := filepath.Join(dir, "mock-ccc.cmd")
		script := "@echo off\r\nset SYMMETRY_TEST_HELPER_MODE=mock_ccc\r\n\"" + testExe + "\" -test.run=TestWorkroomHelperProcess -- %*\r\n"
		if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
			t.Fatalf("write mock ccc cmd: %v", err)
		}
		return p
	}
	p := filepath.Join(dir, "mock-ccc")
	script := "#!/bin/sh\nSYMMETRY_TEST_HELPER_MODE=mock_ccc exec \"" + testExe + "\" -test.run=TestWorkroomHelperProcess -- \"$@\"\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatalf("write mock ccc sh: %v", err)
	}
	return p
}

func filterNonEmptyEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			out = append(out, kv)
		}
	}
	return out
}
