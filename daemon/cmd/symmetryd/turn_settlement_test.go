package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

// runTurn admits the fixture's Run and executes argv as its turn.
func (f *writerFixture) runTurn(t testing.TB, argv []string, sink *workroomTimelineSink) (turnExecutionOutcome, error) {
	t.Helper()
	ctx := testContext(t)
	run, err := f.rt.execution().Admit(ctx, f.spec.workroomID, control.AdmitRequest{LocalWorktreeID: f.localID})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if sink == nil {
		sink = newWorkroomTimelineSink(io.Discard)
	}
	return executeAdmittedTurn(ctx, f.rt, run, f.repo.Dir, "", "", argv, sink, nil, &f.stdout)
}

func (f *writerFixture) published(t testing.TB) control.RoomMessageRequest {
	t.Helper()
	calls := f.Calls("/room-messages")
	if len(calls) != 1 {
		t.Fatalf("published %d room messages, want 1", len(calls))
	}
	var message control.RoomMessageRequest
	if err := json.Unmarshal(calls[0].Body, &message); err != nil {
		t.Fatal(err)
	}
	return message
}

func (f *writerFixture) end(t testing.TB) terminalCall {
	t.Helper()
	terminals := f.terminals()
	if len(terminals) != 1 {
		t.Fatalf("sent %d terminals, want exactly 1: %+v", len(terminals), terminals)
	}
	return terminals[0]
}

func TestInteractiveTurnEndStateFollowsProcessAndStreamOutcome(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		argv  agent
		setup func(f *writerFixture)
		state string
		held  bool
	}{
		{"published reply", codexTurn(codexReply("done")), nil, "succeeded", false},
		{"silent reply", codexTurn(codexReply("NO_REPLY")), nil, "succeeded", false},
		{"held stale reply", codexTurn(codexReply("late")), func(f *writerFixture) {
			f.Handle("POST", "/api/v2/runs/"+f.spec.runID+"/room-messages", "",
				controltest.Script(controltest.Error(409, gen.ErrorStaleRoomSeq)))
		}, "succeeded", true},
		{"provider stream failure", agent{
			`out {"type":"thread.started","thread_id":"thread-1"}`, `out {"type":"turn.started"}`,
			`out {"type":"turn.failed"}`,
		}, nil, "failed", false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newRunFixture(t, "writer")
			if test.setup != nil {
				test.setup(f)
			}
			outcome, err := f.runTurn(t, test.argv.codex(), nil)
			if err != nil {
				t.Fatal(err)
			}
			end := f.end(t)
			wantID := "end-" + sha256Hex([]byte(f.spec.runID + "|" + outcome.TurnID))[:32]
			if end.State != test.state || end.TransitionID != wantID {
				t.Fatalf("end = %s %s, want %s %s", end.State, end.TransitionID, test.state, wantID)
			}
			if locks := f.locks(t); len(locks) != 0 {
				t.Fatalf("writer lock retained after a proven stop: %+v", locks)
			}
			wantHeld := 0
			if test.held {
				wantHeld = 1
			}
			if got := len(f.Calls("/room-held-drafts")); got != wantHeld {
				t.Fatalf("held drafts sent = %d, want %d", got, wantHeld)
			}
			if got := strings.Contains(f.stdout.String(), `"held": true`); got != test.held {
				t.Fatalf("output = %s", f.stdout.String())
			}
		})
	}
}

func TestFailedTurnNeverPublishesSilenceOrEvidence(t *testing.T) {
	t.Parallel()
	for _, access := range []string{"writer", "readonly"} {
		t.Run(access, func(t *testing.T) {
			t.Parallel()
			f := newRunFixture(t, access)
			script := append(codexTurn(codexReply("NO_REPLY")), "exit 3")
			argv := script.codex()
			if access == "readonly" {
				argv = []string{"codex", "exec", "--sandbox", "read-only", "--json", "--model", script.encode()}
			}
			if _, err := f.runTurn(t, argv, nil); err != nil {
				t.Fatal(err)
			}
			if state, locks := f.end(t).State, f.locks(t); state != "failed" || len(locks) != 0 {
				t.Fatalf("failed process ended %s holding %+v", state, locks)
			}
			message := f.published(t)
			// The exit error text is platform-specific ("exit status 3" on POSIX,
			// "exited with code 3" on Windows); both end with the code.
			if !strings.HasPrefix(message.Body, "Turn process exited with error:") || !strings.HasSuffix(message.Body, " 3") ||
				message.MutatingTools != nil ||
				message.MutationEvidenceStatus != "unknown" || message.ObservedNativeSession != "" {
				t.Fatalf("failed turn published %+v", message)
			}
			if access == "writer" && !message.SilenceIntent {
				t.Fatal("writer's silence intent was not preserved")
			}
		})
	}
}

func TestPublishCarriesDaemonMeasuredWorktreeEvidence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		script  agent
		mutated int
	}{
		{"untouched checkout", codexTurn(codexReply("looked around")), 0},
		{"changed checkout", append(agent{"write new.txt hello"}, codexTurn(codexReply("wrote a file"))...), 1},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newRunFixture(t, "writer")
			if _, err := f.runTurn(t, test.script.codex(), nil); err != nil {
				t.Fatal(err)
			}
			message := f.published(t)
			head := f.repo.Head(t)
			if message.BeforeHead != head || message.AfterHead != head || message.MutatedFiles != test.mutated {
				t.Fatalf("evidence = %+v, want head %s and %d mutated", message, head, test.mutated)
			}
			changed := message.BeforeStatusSHA256 != message.AfterStatusSHA256
			if changed != (test.mutated > 0) || message.BeforeContentSHA256 == "" || message.AfterContentSHA256 == "" {
				t.Fatalf("status/content digests do not reflect the change: %+v", message)
			}
			// Measured "no mutating tools" is explicit, distinct from unknown.
			if !bytes.Contains(f.Calls("/room-messages")[0].Body, []byte(`"mutating_tools":[]`)) {
				t.Fatalf("measured empty tool list not serialized: %s", f.Calls("/room-messages")[0].Body)
			}
		})
	}
}

func TestSecretsPrintedByTheChildNeverReachThePublishedTurn(t *testing.T) {
	t.Parallel()
	const secret = "ghp_123456789012345678901234567890123456"
	f := newRunFixture(t, "writer")
	script := agent{
		`out {"type":"thread.started","thread_id":"` + secret + `"}`,
		`out {"type":"turn.started"}`,
		"out " + codexReply("token "+secret),
		`out {"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`,
		"out plain " + secret,
	}
	if _, err := f.runTurn(t, script.codex(), nil); err != nil {
		t.Fatal(err)
	}
	message := f.published(t)
	if message.Body == "" || strings.Contains(message.Body, secret) {
		t.Fatalf("published body leaks or is empty: %q", message.Body)
	}
	if message.ObservedNativeSession != "" {
		t.Fatalf("secret-like session id published: %q", message.ObservedNativeSession)
	}
}

func TestAbortEndsTheTurnStoppedAndKillsTheTree(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		before    agent // what the child does before it reports itself running
		publishes int
	}{
		{"during a running turn", agent{"ack-seed"}, 1},
		{"while waiting for seed consumption", nil, 0},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newRunFixture(t, "writer")
			sink := newWorkroomTimelineSink(io.Discard)
			delivered := make(chan error, 1)
			ctx := testContext(t)
			running := filepath.Join(t.TempDir(), "running")
			script := append(slices.Clone(test.before), "write "+running+" yes", "hang")
			go func() {
				eventually(t, "a running supervised child", func() bool {
					_, err := os.Stat(running)
					return err == nil && sink.OwnsLiveRun(f.spec.runID)
				})
				_, err := sink.DeliverCommand(ctx, workroom.Command{ID: "abort-1", RunID: f.spec.runID, Kind: "abort"})
				delivered <- err
			}()
			outcome, _ := f.runTurn(t, script.argv(t), sink)
			if err := <-delivered; err != nil {
				t.Fatalf("deliver abort: %v", err)
			}
			end := f.end(t)
			if end.State != "stopped" || end.TransitionID != "end-"+sha256Hex([]byte(f.spec.runID + "|" + outcome.TurnID))[:32] {
				t.Fatalf("end = %+v", end)
			}
			if got := len(f.Calls("/worktree-claims/release")); got != 1 {
				t.Fatalf("release calls = %d, want the journaled stop proof", got)
			}
			if got := len(f.Calls("/room-messages")); got > test.publishes {
				t.Fatalf("publishes = %d, want at most %d", got, test.publishes)
			}
		})
	}
}
