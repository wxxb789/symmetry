package control_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func terminalBody(transitionID string) []byte {
	return []byte(`{"schema_version":"symmetry.v2.terminal_transition","claim_id":"` + claimID +
		`","transition_id":"` + transitionID + `","state":"succeeded"}`)
}

func TestSubmitTerminalSendsTheCallersBytes(t *testing.T) {
	t.Parallel()
	fake := controltest.New(t)
	path := "/api/v2/runs/" + runID + "/terminal/transition-1"
	fake.Handle(http.MethodPut, path, "terminal-transition", controltest.Script(controltest.JSON(200, map[string]any{
		"run_id": runID, "transition_id": "transition-1", "state": "succeeded", "replayed": true, "outcome": "replayed",
	})))
	client, err := control.New(fake.URL())
	must(t, err)
	// Unusual spacing and member order must survive: the journal replays bytes.
	body := []byte("{ \"state\":\"succeeded\",\n\"transition_id\":\"transition-1\", \"claim_id\":\"" + claimID +
		"\",\"schema_version\":\"symmetry.v2.terminal_transition\" }")

	receipt, err := client.SubmitTerminal(ctx, "run-token", runID, "transition-1", body)
	must(t, err)

	sent := fake.Requests()[0]
	if string(sent.Body) != string(body) {
		t.Errorf("body = %s", sent.Body)
	}
	if got := sent.Header.Get("authorization"); got != "Bearer run-token" {
		t.Errorf("authorization = %q", got)
	}
	if got := sent.Header.Get("idempotency-key"); got != "transition-1" {
		t.Errorf("idempotency-key = %q", got)
	}
	if !receipt.Replayed {
		t.Error("replayed was not reported")
	}
}

const (
	stopReceipt = `{"schema_version":"symmetry.v2.switch_receipt","switch_id":"` + switchID + `",` +
		`"stop_proof":{"run_id":"` + runID + `","claim_id":"` + claimID + `","os_mechanism":"windows_job_object","wait_stopped":true},` +
		`"fidelity":{"converted":true,"installed":true,"loaded":true,"losses":[]}}`
	effectReceipt = `{"schema_version":"symmetry.v2.gdd_stage_receipt","task_id":"` + runID + `","stage":"publish",` +
		`"subject_commit_oid":"0123456789012345678901234567890123456789","state":"succeeded","action_key":"action-key-1"}`
)

func TestSubmitReceiptRoutesByKind(t *testing.T) {
	t.Parallel()
	fake := controltest.New(t)
	client, err := control.New(fake.URL())
	must(t, err)
	for _, test := range []struct{ kind, id, path, body string }{
		{"stop_proof", switchID, "/api/v2/receipts/stop-proof/" + switchID, stopReceipt},
		{"external_effect", "action-key-1", "/api/v2/receipts/effects/action-key-1", effectReceipt},
	} {
		fake.Handle(http.MethodPut, test.path, "receipts", controltest.Script(controltest.JSON(200,
			map[string]any{"kind": test.kind, "id": test.id, "replayed": true, "outcome": "replayed"})))

		ack, err := client.SubmitReceipt(ctx, instanceToken, test.kind, test.id, []byte(test.body))

		if err != nil || !ack.Replayed {
			t.Errorf("%s: ack %+v err %v", test.kind, ack, err)
		}
	}
	if _, err := client.SubmitReceipt(ctx, instanceToken, "unknown", "id", []byte(stopReceipt)); err == nil {
		t.Error("unknown receipt kind was sent")
	}
}

func TestInconsistentAcknowledgementsAreErrors(t *testing.T) {
	t.Parallel()
	terminal := func(run, transition, state string, replayed bool, outcome string) string {
		return fmt.Sprintf(`{"run_id":%q,"transition_id":%q,"state":%q,"replayed":%v,"outcome":%q}`, run, transition, state, replayed, outcome)
	}
	for name, body := range map[string]string{
		"another run":            terminal(claimID, "transition-1", "succeeded", false, "accepted"),
		"another transition":     terminal(runID, "transition-2", "succeeded", false, "accepted"),
		"non-terminal state":     terminal(runID, "transition-1", "running", false, "accepted"),
		"accepted but replayed":  terminal(runID, "transition-1", "succeeded", true, "accepted"),
		"replayed but not noted": terminal(runID, "transition-1", "succeeded", false, "replayed"),
	} {
		if _, err := replying(t, 200, body).SubmitTerminal(ctx, "run-token", runID, "transition-1", terminalBody("transition-1")); err == nil {
			t.Errorf("terminal receipt: %s was accepted", name)
		}
	}

	ack := func(kind, id string, replayed bool, outcome string) string {
		return fmt.Sprintf(`{"kind":%q,"id":%q,"replayed":%v,"outcome":%q}`, kind, id, replayed, outcome)
	}
	for name, body := range map[string]string{
		"another kind":           ack("external_effect", switchID, false, "accepted"),
		"another id":             ack("stop_proof", claimID, false, "accepted"),
		"accepted but replayed":  ack("stop_proof", switchID, true, "accepted"),
		"replayed but not noted": ack("stop_proof", switchID, false, "replayed"),
	} {
		if _, err := replying(t, 200, body).SubmitReceipt(ctx, instanceToken, "stop_proof", switchID, []byte(stopReceipt)); err == nil {
			t.Errorf("receipt ack: %s was accepted", name)
		}
	}
}
