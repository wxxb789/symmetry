package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// P3: Case-folded seed properties (with null or integer values) and explicit
// null on lower-case optional seed fields MUST be rejected by
// DecodeBoundedArchiveIngestRequest, matching Draft 7 additionalProperties:false
// in contracts/v2/archive-ingest-request.schema.json while still allowing
// omitted lower-case optional fields.
func TestR5ExplicitNullSeedCaseFold(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "contracts", "v2", "archive-ingest-request.schema.json")
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("archive-ingest-request.schema.json", bytes.NewReader(schemaBytes)); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("archive-ingest-request.schema.json")
	if err != nil {
		t.Fatal(err)
	}

	validHash := strings.Repeat("c", 64)
	validBaseSessions, err := encodeJSON([]ArchiveIngestSession{{
		NativeSessionID:     "sess-seed-casefold",
		HarnessKind:         "claude",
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
				"harness_kind": "claude",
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
				t.Fatalf("expected Draft 7 schema to reject %s", tc.field)
			}
		})
	}

	// Omitted optional lower-case seed fields MUST still be accepted by both
	// DecodeBoundedArchiveIngestRequest and Draft 7 schema.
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
			t.Fatalf("Draft 7 schema rejected valid omitted payload: %v", err)
		}
	})
}
