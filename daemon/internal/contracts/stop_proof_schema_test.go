package contracts_test

import (
	"maps"
	"testing"
)

// The corpus fixtures cover an extra field and a missing claim_id; these are the
// remaining required fields.
func TestStopProofRequiresEveryField(t *testing.T) {
	t.Parallel()
	validator := shared(t)
	proof := map[string]any{
		"run_id": "0193ad10-0000-7000-8000-000000000002", "claim_id": "0193ad10-0000-7000-8000-000000000003",
		"os_mechanism": "windows_job_object", "wait_stopped": true,
	}
	if err := validator.Validate("stop-proof", proof); err != nil {
		t.Fatalf("complete proof rejected: %v", err)
	}
	for _, field := range []string{"run_id", "os_mechanism", "wait_stopped"} {
		missing := maps.Clone(proof)
		delete(missing, field)
		if validator.Validate("stop-proof", missing) == nil {
			t.Errorf("proof without %s was accepted", field)
		}
	}
}
