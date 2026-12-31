package egress_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestEnvelopeKeepsALargeHeartbeatAValidWireObject(t *testing.T) {
	t.Parallel()
	const credential = "team-credential-value-123"
	entry := map[string]any{
		"artifact_id":        "skill-large",
		"kind":               "skill",
		"scope":              "team",
		"target_path":        "~/.agents/skills/team--large",
		"bundle_revision_id": "0193ac10-1234-7abc-8def-0123456789ab",
		"content_sha256":     strings.Repeat("a", 64),
		"received_at":        "2026-12-09T10:00:00.123456789Z",
		"summary":            strings.Repeat("x", 160) + " " + credential,
	}
	provenance := make([]any, 120)
	for i := range provenance {
		provenance[i] = entry
	}
	raw, err := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.worktree_heartbeat",
		"instance_id":    "0193ac10-1234-7abc-8def-0123456789ab",
		"generated_at":   "2026-12-09T10:00:00.123456789Z",
		"worktrees":      []any{},
		"harnesses":      []any{},
		"harness": map[string]any{
			"drift":                   map[string]any{"missing": []any{}, "modified": []any{}, "untracked": []any{}, "pending_approval": []any{}, "merge_required": []any{}},
			"pending_merge_proposals": 0,
			"provenance":              provenance,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= scrubber.MaxStructuredFieldBytes {
		t.Fatalf("envelope is only %d bytes", len(raw))
	}

	got, stats, err := newBoundary(t, credential).Envelope(raw)
	if err != nil {
		t.Fatalf("Envelope: %v", err)
	}
	if strings.Contains(string(got), credential) || stats.RedactedCount != len(provenance) || stats.OmittedFields != 0 {
		t.Fatalf("stats = %+v, want every summary redacted and nothing omitted", stats)
	}
	validator, err := contracts.Shared()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := contracts.Decode(validator, "worktree-heartbeat", got)
	if err != nil {
		t.Fatalf("scrubbed envelope violates the heartbeat schema: %v", err)
	}
	if decoded["schema_version"] != "symmetry.v2.worktree_heartbeat" {
		t.Fatalf("schema_version = %v", decoded["schema_version"])
	}
}

// The strict parsing rules are tabled with the scrubber; the boundary must not
// turn a rejection into output.
func TestEnvelopeReturnsNoBytesForRejectedInput(t *testing.T) {
	t.Parallel()
	got, _, err := newBoundary(t).Envelope([]byte(`["` + awsKey + `"]`))
	if err == nil || got != nil {
		t.Fatalf("Envelope = %q, %v, want an error and no bytes", got, err)
	}
}
