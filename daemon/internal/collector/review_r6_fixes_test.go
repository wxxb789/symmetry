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

// P3: DecodeBoundedArchiveIngestRequest MUST reject malformed raw UTF-8 (e.g.
// 0xff inside content_text) and explicitly present empty optional pattern
// strings ("batch_id": "", "head_oid": "", "occurred_at": ""), while keeping
// the archive's 2 MiB decompressed cap (not a 1 MiB generic scanner cap).
func TestR6StrictArchiveDecodeUTF8AndEmptyOptionalPatterns(t *testing.T) {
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

	validHash := strings.Repeat("d", 64)
	makePayload := func(topExtra, sessExtra, turnExtra string) []byte {
		if topExtra != "" {
			topExtra += ","
		}
		if sessExtra != "" {
			sessExtra += ","
		}
		if turnExtra != "" {
			turnExtra += ","
		}
		return []byte(fmt.Sprintf(`{
			"schema_version": %q,
			%s
			"instance_id": "11111111-2222-3333-4444-555555555555",
			"sessions": [{
				"native_session_id": "sess-r6-p3",
				"harness_kind": "claude",
				"origin": "symmetry_run",
				%s
				"started_at": "2026-06-15T00:00:00Z",
				"last_activity_at": "2026-06-15T00:00:00Z",
				"turns": [{
					"incarnation_seq": 1,
					"turn_seq": 1,
					"role": "user",
					%s
					"content_text": "hello",
					"content_sha256": %q
				}]
			}]
		}`, ArchiveIngestSchemaVersion, topExtra, sessExtra, turnExtra, validHash))
	}

	t.Run("raw_0xff_utf8_rejected", func(t *testing.T) {
		raw := makePayload("", "", "")
		raw = bytes.Replace(raw, []byte(`"hello"`), []byte("\"he\xfflo\""), 1)
		comp, err := compressPayload(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(comp)); err == nil || !errors.Is(err, ErrInvalidBatch) {
			t.Fatalf("DecodeBoundedArchiveIngestRequest accepted raw 0xff UTF-8: err=%v", err)
		}
	})

	for _, tc := range []struct {
		name      string
		topExtra  string
		sessExtra string
		turnExtra string
	}{
		{name: "empty_batch_id", topExtra: `"batch_id":""`},
		{name: "empty_head_oid", sessExtra: `"head_oid":""`},
		{name: "empty_occurred_at", turnExtra: `"occurred_at":""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := makePayload(tc.topExtra, tc.sessExtra, tc.turnExtra)
			comp, err := compressPayload(raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(comp)); err == nil || !errors.Is(err, ErrInvalidBatch) {
				t.Fatalf("DecodeBoundedArchiveIngestRequest accepted %s: err=%v", tc.name, err)
			}
			var doc any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(doc); err == nil {
				t.Fatalf("expected Draft 7 schema to reject %s", tc.name)
			}
		})
	}

	// Confirm the 2 MiB decompressed archive cap is preserved (>1 MiB valid
	// payload with 40 x 30 KiB turns decodes cleanly).
	t.Run("over_1mib_under_2mib_payload_accepted", func(t *testing.T) {
		turnText := strings.Repeat("a", 30*1024)
		turns := make([]ArchiveIngestTurn, 40)
		for i := range turns {
			turns[i] = ArchiveIngestTurn{
				IncarnationSeq: 1,
				TurnSeq:        i + 1,
				Role:           RoleUser,
				ContentText:    turnText,
				ContentSHA256:  validHash,
			}
		}
		req := ArchiveIngestRequest{
			SchemaVersion: ArchiveIngestSchemaVersion,
			InstanceID:    "11111111-2222-3333-4444-555555555555",
			Sessions: []ArchiveIngestSession{{
				NativeSessionID: "sess-r6-large",
				HarnessKind:     "claude",
				Origin:          OriginSymmetryRun,
				StartedAt:       "2026-06-15T00:00:00Z",
				LastActivityAt:  "2026-06-15T00:00:00Z",
				Turns:           turns,
			}},
		}
		sessionsBytes, err := encodeJSON(req.Sessions)
		if err != nil {
			t.Fatal(err)
		}
		req.BatchID = computeBatchUUID(req.InstanceID, sessionsBytes)
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) <= 1<<20 || len(raw) > MaxBatchDecompressedBytes {
			t.Fatalf("unexpected test payload size %d", len(raw))
		}
		comp, err := compressPayload(raw)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(comp))
		if err != nil {
			t.Fatalf("DecodeBoundedArchiveIngestRequest rejected valid >1 MiB payload (%d bytes): %v", len(raw), err)
		}
		if len(got.Sessions) != 1 || len(got.Sessions[0].Turns) != 40 {
			t.Fatalf("unexpected decoded turns: %d", len(got.Sessions[0].Turns))
		}
	})
}
