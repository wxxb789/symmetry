package agentswitch

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestAbortedCompletionSendsNullSeededSessionAndTheError(t *testing.T) {
	t.Parallel()
	result := Result{StopProof: StopProof{RunId: "run-a", ClaimId: "claim-a", OsMechanism: "linux_process_group", WaitStopped: true}}
	body, err := BuildCompletionBody("switch-1", result, "aborted", errors.New("conversion failed"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Outcome  string                     `json:"outcome"`
		Error    string                     `json:"error"`
		Fidelity map[string]json.RawMessage `json:"fidelity"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	seeded, present := decoded.Fidelity["seeded_target_session_id"]
	if !present || string(seeded) != "null" || decoded.Outcome != "aborted" || decoded.Error != "conversion failed" {
		t.Fatalf("body = %s", body)
	}
}
