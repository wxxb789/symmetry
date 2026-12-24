package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// P3: Case-folded seed properties (with null or integer values) and explicit
// null on lower-case optional seed fields MUST be rejected by
// DecodeBoundedArchiveIngestRequest, matching Draft 2020-12 additionalProperties:false
// in contracts/generated/schemas/archive-ingest-request.schema.json while still allowing
// omitted lower-case optional fields.
func TestR5ExplicitNullSeedCaseFold(t *testing.T) {
	schema := generatedSchema(t, "archive-ingest-request")

	validHash := strings.Repeat("c", 64)
	validBaseSessions, err := encodeJSON([]ArchiveIngestSession{{
		NativeSessionID:     "sess-seed-casefold",
		HarnessKind:         "claude_code",
		Origin:              OriginSymmetryRun,
		StartedAt:           "2026-06-15T00:00:00Z",
		LastActivityAt:      "2026-06-15T00:00:00Z",
		SeededFromSessionID: "src-0",
		Turns: []ArchiveIngestTurn{{
			IncarnationSeq: 1,
			TurnSeq:        1,
			Role:           RoleUser,
			ContentText:    "hello",
			ContentSHA256:  validHash,
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	validBatchID := computeBatchUUID("11111111-2222-3333-4444-555555555555", validBaseSessions)
	makePayload := func(extraField string) string {
		extra := ""
		if extraField != "" {
			extra = extraField + ","
		}
		return fmt.Sprintf(`{
			"schema_version": %q,
			"batch_id": %q,
			"instance_id": "11111111-2222-3333-4444-555555555555",
			"sessions": [{
				"native_session_id": "sess-seed-casefold",
				"harness_kind": "claude_code",
				"origin": "symmetry_run",
				"started_at": "2026-06-15T00:00:00Z",
				"last_activity_at": "2026-06-15T00:00:00Z",
				"seeded_from_session_id": "src-0",
				%s
				"turns": [{
					"incarnation_seq": 1,
					"turn_seq": 1,
					"role": "user",
					"content_text": "hello",
					"content_sha256": %q
				}]
			}]
		}`, ArchiveIngestSchemaVersion, validBatchID, extra, validHash)
	}

	for _, tc := range []struct {
		name  string
		field string
	}{
		{name: "casefold_incarnation_null", field: `"Seeded_From_Incarnation_Seq":null`},
		{name: "casefold_turn_null", field: `"Seeded_Up_To_Turn_Seq":null`},
		{name: "casefold_incarnation_int", field: `"Seeded_From_Incarnation_Seq":1`},
		{name: "casefold_turn_int", field: `"Seeded_Up_To_Turn_Seq":1`},
		{name: "canonical_incarnation_null", field: `"seeded_from_incarnation_seq":null`},
		{name: "canonical_turn_null", field: `"seeded_up_to_turn_seq":null`},
		{name: "casefold_top_level_key", field: `"Git_Branch":"main"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := makePayload(tc.field)
			comp, err := compressPayload([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(comp)); err == nil || !errors.Is(err, ErrInvalidBatch) {
				t.Fatalf("DecodeBoundedArchiveIngestRequest accepted %s: err=%v", tc.field, err)
			}
			var doc any
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(doc); err == nil {
				t.Fatalf("expected protocol schema to reject %s", tc.field)
			}
		})
	}

	// Omitted optional lower-case seed fields MUST still be accepted by both
	// DecodeBoundedArchiveIngestRequest and the protocol schema.
	t.Run("omitted_optional_fields_accepted", func(t *testing.T) {
		raw := makePayload("")
		comp, err := compressPayload([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		req, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(comp))
		if err != nil {
			t.Fatalf("omitted optional fields rejected: %v", err)
		}
		if req.Sessions[0].SeededFromIncarnationSeq != nil || req.Sessions[0].SeededUpToTurnSeq != nil {
			t.Fatalf("expected nil optional seed fields, got %+v", req.Sessions[0])
		}
		var doc any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(doc); err != nil {
			t.Fatalf("protocol schema rejected valid omitted payload: %v", err)
		}
	})
}
