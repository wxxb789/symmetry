package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"testing/synctest"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

// liveTurn is a registered bridge whose child is the test: provider lines go in
// through say, control frames the daemon writes come out of next.
type liveTurn struct {
	sink   *workroomTimelineSink
	bridge *supervisedTurnBridge
	stdout *io.PipeWriter
	frames *bufio.Scanner
}

func startLiveTurn(t *testing.T, rt *daemonRuntime, runToken string) *liveTurn {
	t.Helper()
	sink := newWorkroomTimelineSink(io.Discard)
	bridge := newStreamBridge(t, []string{"some-agent"}, sink)
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = read.Close(); _ = write.Close() })
	bridge.stdin, bridge.runToken, bridge.workroomID = write, runToken, newUUID()
	bridge.BindFence(newUUID())
	if rt != nil {
		bridge.rt = rt
	}
	sink.RegisterSessionControlWithSteer(streamRun, streamTurn, nil, bridge.DeliverSteer)
	stdoutRead, stdout := io.Pipe()
	drained := make(chan error, 1)
	go func() { drained <- bridge.Drain(testContext(t), stdoutRead) }()
	t.Cleanup(func() {
		_ = stdout.Close()
		if err := <-drained; err != nil {
			t.Error(err)
		}
	})
	return &liveTurn{sink: sink, bridge: bridge, stdout: stdout, frames: bufio.NewScanner(read)}
}

func (l *liveTurn) say(t *testing.T, frame map[string]any) {
	t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.stdout.Write(append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
}

func (l *liveTurn) next(t *testing.T) map[string]any {
	t.Helper()
	if !l.frames.Scan() {
		t.Fatalf("no control frame: %v", l.frames.Err())
	}
	var frame map[string]any
	if err := json.Unmarshal(l.frames.Bytes(), &frame); err != nil {
		t.Fatal(err)
	}
	return frame
}

type delivered struct {
	turnID string
	err    error
}

func (l *liveTurn) deliver(ctx context.Context, kind string, payload map[string]any) chan delivered {
	raw, _ := json.Marshal(payload)
	result := make(chan delivered, 1)
	go func() {
		turnID, err := l.sink.DeliverCommand(ctx, workroom.Command{ID: "cmd-1", RunID: streamRun, Kind: kind, Payload: raw})
		result <- delivered{turnID, err}
	}()
	return result
}

func TestNativeApprovalIsRegisteredOnceAndItsDecisionReachesTheChild(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	p.Handle("POST", "/api/v2/runs/"+streamRun+"/approvals", "", controltest.Script(
		controltest.Reply{Status: 502},
		controltest.JSON(200, map[string]any{"replayed": true, "approval_id": "", "state": "pending", "status": "pending"}),
	))
	rt := p.newRuntime("member")
	turn := startLiveTurn(t, rt, "run-token")
	turn.bridge.SignalTurnReady()
	turn.say(t, map[string]any{
		"symmetry_event": "approval_request", "approval_request_id": "native-1", "tool": "edit",
		"payload": map[string]any{"tool_name": "Edit", "command": "edit app.txt", "summary": "s", "native_prompt_id": "raw-id", "extra": "drop me"},
	})
	eventually(t, "the retried registration", func() bool { return len(p.Calls("/approvals")) == 2 })

	calls := p.Calls("/approvals")
	var first, second struct {
		ApprovalID string         `json:"approval_id"`
		Payload    map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(calls[0].Body, &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(calls[1].Body, &second); err != nil {
		t.Fatal(err)
	}
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !uuidV4.MatchString(first.ApprovalID) || first.ApprovalID != second.ApprovalID {
		t.Fatalf("approval ids %q and %q, want one retried UUIDv4", first.ApprovalID, second.ApprovalID)
	}
	want := map[string]any{"tool_name": "Edit", "tool": "edit", "command": "edit app.txt", "summary": "s"}
	if got, _ := json.Marshal(first.Payload); string(got) != mustJSON(t, want) {
		t.Fatalf("payload = %s, want only %s", got, mustJSON(t, want))
	}

	ctx := testContext(t)
	unknown := <-turn.deliver(ctx, "approve_tool", map[string]any{"approval_request_id": "nope", "decision": "approved"})
	if unknown.err == nil {
		t.Fatal("decision for an unknown prompt was accepted")
	}
	result := turn.deliver(ctx, "approve_tool", map[string]any{"approval_request_id": first.ApprovalID, "decision": "approved"})
	frame := turn.next(t)
	if frame["symmetry_control"] != "approve_tool" || frame["approval_request_id"] != "native-1" || frame["decision"] != "approved" {
		t.Fatalf("child frame = %v", frame)
	}
	turn.say(t, map[string]any{"symmetry_event": "approval_ack", "approval_request_id": "native-1", "accepted": true})
	if got := <-result; got.err != nil || got.turnID != streamTurn {
		t.Fatalf("delivery = %+v", got)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSteerReachesTheLiveTurnOnlyAndIsConfirmedByTheChild(t *testing.T) {
	t.Parallel()
	turn := startLiveTurn(t, nil, "")
	ctx := testContext(t)
	refused := map[string]struct {
		kind    string
		payload map[string]any
	}{
		"steer without a target turn":   {"steer", map[string]any{}},
		"steer for another turn":        {"steer", map[string]any{"target_turn_id": "turn-2"}},
		"approval for another turn":     {"approve_tool", map[string]any{"turn_id": "turn-2", "approval_request_id": "a", "decision": "approved"}},
		"approval without a decision":   {"approve_tool", map[string]any{"approval_request_id": "a"}},
		"abort without a process tree":  {"abort", nil},
		"unsupported kind of command":   {"reboot", nil},
		"approval never asked for here": {"approve_tool", map[string]any{"approval_request_id": "a", "decision": "rejected"}},
	}
	for name, test := range refused {
		if got := <-turn.deliver(ctx, test.kind, test.payload); got.err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := turn.sink.DeliverCommand(ctx, workroom.Command{RunID: "run-2", Kind: "approve_tool"}); err == nil {
		t.Error("command for an unregistered run accepted")
	}

	result := turn.deliver(ctx, "steer", map[string]any{"target_turn_id": streamTurn})
	frame := turn.next(t)
	if frame["symmetry_control"] != "steer" || frame["command_id"] != "cmd-1" {
		t.Fatalf("child frame = %v", frame)
	}
	select {
	case got := <-result:
		t.Fatalf("steer reported applied before the child confirmed it: %+v", got)
	default:
	}
	turn.say(t, map[string]any{"symmetry_event": "steer_ack", "command_id": "cmd-1", "accepted": true})
	if got := <-result; got.err != nil || got.turnID != streamTurn {
		t.Fatalf("delivery = %+v", got)
	}
}

func TestApprovalWaitingForReadinessIsAbandonedWhenTheStreamEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := newWorkroomTimelineSink(io.Discard)
		sink.RegisterSessionControl(streamRun, streamTurn, nil)
		bridge := newStreamBridge(t, []string{"some-agent"}, sink)
		drainStream(t, bridge, []string{`{"symmetry_event":"approval_request","approval_request_id":"native-1"}`})
		synctest.Wait()
		bridge.SignalTurnReady()
		synctest.Wait()
		if pending := len(sink.consumers[streamRun].pendingApprovals); pending != 0 {
			t.Fatalf("%d approvals registered for a finished stream", pending)
		}
		// The bubble fails the test if the waiting goroutine outlived the stream.
	})
}

func TestQuarantineEvictsCoveredSeedFiles(t *testing.T) {
	t.Parallel()
	sink := newWorkroomTimelineSink(io.Discard)
	dir := t.TempDir()
	track := func(name string, maxSeq int64, eventIDs ...string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("seed"), 0o400); err != nil {
			t.Fatal(err)
		}
		sink.TrackSeedArtifact(path, maxSeq, eventIDs)
		return path
	}
	covered, byID, later := track("covered", 9), track("by-id", 1, "event-7"), track("later", 3)
	sink.Tombstone(context.Background(), 7, "event-7")
	for path, gone := range map[string]bool{covered: true, byID: true, later: false} {
		if _, err := os.Stat(path); os.IsNotExist(err) != gone {
			t.Errorf("%s: removed=%v, want %v", filepath.Base(path), !gone, gone)
		}
	}
	if err := sink.QuarantineEvictionErr(); err != nil {
		t.Fatal(err)
	}
}

func TestAuthoritativeActiveTurnsDropTheChunksOfEndedTurns(t *testing.T) {
	t.Parallel()
	sink := newWorkroomTimelineSink(io.Discard)
	ctx := context.Background()
	sink.TurnStarted(ctx, "run", "live")
	sink.TurnStarted(ctx, "run", "ended")
	sink.Chunk(ctx, "run", "live", 1, "a")
	sink.Chunk(ctx, "run", "ended", 1, "b")
	sink.ActiveTurns(ctx, []workroom.Turn{{RunID: "run", TurnID: "live"}})
	if len(sink.chunks) != 1 || len(sink.chunks["run:live"]) != 1 {
		t.Fatalf("chunks = %v", sink.chunks)
	}
}

func TestApprovalPayloadIsBounded(t *testing.T) {
	t.Parallel()
	long := string(make([]rune, 600))
	got := boundedApprovalPayload(" fallback ", map[string]any{"tool_name": long, "command": long, "summary": long})
	want := control.ApprovalPayload{ToolName: long[:128], Tool: "fallback", Command: long[:512], Summary: long[:512]}
	if got != want {
		t.Fatalf("payload lengths = %d %q %d %d", len(got.ToolName), got.Tool, len(got.Command), len(got.Summary))
	}
}
