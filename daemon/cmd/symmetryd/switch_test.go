package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/control"
)

// switchFixture is a stopped writer whose Run Control wants handed to another
// harness, with the successor's admission served by the same plane.
type switchFixture struct {
	*writerFixture
	switchID, wakeID, fromRunID, controlWorktreeID string
}

func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	stopped := newStoppedWriter(t)
	f := &switchFixture{writerFixture: stopped, switchID: newUUID(), wakeID: newUUID(),
		fromRunID: stopped.spec.runID, controlWorktreeID: newUUID()}
	claim := f.locks(t)[0].ClaimID
	f.spec = newRunSpec("writer")
	f.serveRun(f.spec)
	f.HandleJSON("GET", "/api/v2/switches/"+f.switchID, "", 200, map[string]any{
		"switch_id": f.switchID, "task_id": f.spec.taskID, "workroom_id": f.spec.workroomID,
		"worktree_id": f.controlWorktreeID, "local_worktree_id": f.localID, "from_run_id": f.fromRunID,
		"from_fence": map[string]any{"claim_id": claim}, "to_agent_profile": "codex", "source_session_id": "source-session",
		"contract": "keep the dirty file", "plan": []string{"finish the switch plan"}, "tail_turns": []string{}, "state": "pending",
	})
	f.HandleJSON("PUT", "/api/v2/receipts/stop-proof/"+f.switchID, "", 200,
		map[string]any{"kind": "stop_proof", "id": f.switchID, "replayed": false, "outcome": "accepted"})
	f.Handle("PUT", "/api/v2/receipts/switch-completion/"+f.switchID, "switch-completion", f.completion)
	f.repo.Write(t, "README.md", "dirty-before-switch\n")
	return f
}

func switchFidelity(converted bool, seeded any, resumed any) map[string]any {
	return map[string]any{"converted": converted, "installed": converted, "loaded": converted, "resumed": resumed,
		"seeded_target_session_id": seeded, "losses": map[string]any{"encrypted_thinking_stripped": 0, "role_flattened": 0,
			"aborted_partial_tool": 0, "truncated_tool_output": 0, "fallback_constructed_context": 0}}
}

// completion accepts the daemon's receipt and wakes the successor.
func (f *switchFixture) completion(request contractfake.Request) (int, []byte) {
	var body struct {
		Fidelity struct {
			Converted bool `json:"converted"`
			Seeded    any  `json:"seeded_target_session_id"`
		} `json:"fidelity"`
	}
	_ = json.Unmarshal(request.Body, &body)
	return reply(map[string]any{"switch_id": f.switchID, "replayed": false, "state": "completed", "wake_request_id": f.wakeID,
		"fidelity": switchFidelity(body.Fidelity.Converted, body.Fidelity.Seeded, nil)})
}

func (f *switchFixture) resumed(request contractfake.Request) (int, []byte) {
	var body map[string]any
	_ = json.Unmarshal(request.Body, &body)
	return reply(map[string]any{"switch_id": f.switchID, "run_id": body["run_id"], "turn_id": body["turn_id"], "resumed": true,
		"replayed": false, "observed_native_session_id": body["native_session_id"],
		"fidelity": switchFidelity(true, fakeCCCSession, true)})
}

func (f *switchFixture) args(extra ...string) []string {
	return append([]string{"--switch", f.switchID, "--worktree", f.controlWorktreeID, "--from-run", f.fromRunID,
		"--target", "codex"}, extra...)
}

func (f *switchFixture) run(t *testing.T, args []string) {
	t.Helper()
	if err := runWorkroomSwitch(withRuntime(testContext(t), f.rt), args, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchWakesTheSuccessorWithTheDirtyDiffAndPlan(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	seen := filepath.Join(t.TempDir(), "seed.md")

	f.run(t, f.args(append([]string{"--"}, agent{"ack-seed", "dump $SYMMETRY_CONSTRUCTED_SEED_FILE " + seen}.argv(t)...)...))

	var order []string
	for _, call := range f.Calls() {
		for _, step := range []string{"/stop-proof/", "/switch-completion/", "/admit", "/turns", "/resumed"} {
			if strings.Contains(call.Path, step) {
				order = append(order, step)
			}
		}
	}
	if strings.Join(order, " ") != "/stop-proof/ /switch-completion/ /admit /turns" {
		t.Fatalf("order = %v (a constructed seed must never report resumed)", order)
	}
	var admit control.AdmitRequest
	var start control.StartTurnRequest
	if err := json.Unmarshal(f.Calls("/admit")[0].Body, &admit); err != nil || admit.RequestID != f.wakeID {
		t.Fatalf("admitted request %q, want the wake request %q (%v)", admit.RequestID, f.wakeID, err)
	}
	if err := json.Unmarshal(f.Calls("/turns")[0].Body, &start); err != nil || start.SeedRoomSeq == nil || *start.SeedRoomSeq != f.spec.seedRoomSeq {
		t.Fatalf("successor StartTurn = %s", f.Calls("/turns")[0].Body)
	}
	seed, err := os.ReadFile(seen)
	if err != nil || !strings.Contains(string(seed), "dirty-before-switch") || !strings.Contains(string(seed), "finish the switch plan") {
		t.Fatalf("successor seed = %q %v", seed, err)
	}
}

func TestConvertedSwitchReportsTheObservedSessionResumedOnce(t *testing.T) {
	t.Parallel()
	f := newSwitchFixture(t)
	f.Handle("PUT", "/api/v2/switches/"+f.switchID+"/resumed", "switch-resumed-request", f.resumed)
	staged := filepath.Join(t.TempDir(), "staged.txt")
	script := codexTurn(`{"type":"item.completed","item":{"type":"agent_message","text":"resumed"}}`)
	script = append(agent{"dump $SYMMETRY_STAGING_HOME/session.txt " + staged}, script...)

	f.run(t, f.args(append([]string{"--source-provider", "claude_code", "--"}, script.codex()...)...))

	if raw, err := os.ReadFile(staged); err != nil || string(raw) != "converted session" {
		t.Fatalf("child read staged home %q %v", raw, err)
	}
	reports := f.Calls("/resumed")
	if len(reports) != 1 {
		t.Fatalf("resumed reports = %d", len(reports))
	}
	var report struct {
		RunID   string `json:"run_id"`
		TurnID  string `json:"turn_id"`
		Session string `json:"native_session_id"`
		Resumed bool   `json:"resumed"`
	}
	var start control.StartTurnRequest
	if err := json.Unmarshal(reports[0].Body, &report); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(f.Calls("/turns")[0].Body, &start); err != nil {
		t.Fatal(err)
	}
	if report.RunID != f.spec.runID || report.TurnID != start.TurnID || report.Session != fakeCCCSession || !report.Resumed {
		t.Fatalf("report = %+v", report)
	}
}

func TestAdmitWithoutAnAgentCommandContactsNothing(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	err := runWorkroomAdmit(withRuntime(testContext(t), p.newRuntime("member")), []string{"--workroom", newUUID()}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "agent command") || len(p.Calls()) != 0 {
		t.Fatalf("err = %v, calls = %v", err, p.Calls())
	}
}
