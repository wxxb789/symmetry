package collector

import (
	"encoding/json"
	"strings"
	"testing"
)

// The cap is what PostgreSQL stores: the byte length of jsonb::text.
func TestStructuredPayloadIsCappedAsJsonbText(t *testing.T) {
	t.Parallel()
	for compact, want := range map[string]int{
		`{}`:                  2,
		`[]`:                  2,
		`{"a":1,"b":[1,2]}`:   len(`{"a": 1, "b": [1, 2]}`),
		`{"a":"<&>"}`:         len(`{"a": "<&>"}`),
		`[true,false,null]`:   len(`[true, false, null]`),
		`[-0]`:                len(`[0]`),
		`[0.0]`:               len(`[0.0]`),
		`[1e1]`:               len(`[10.0]`),
		`[1.2e2]`:             len(`[120.0]`),
		`[1e3]`:               len(`[1000]`),
		`[1.2e3]`:             len(`[1200]`),
		`[12.34]`:             len(`[12.34]`),
		`[1e-3]`:              len(`[0.001]`),
		`[-1e-3]`:             len(`[-0.001]`),
		`[1.2e-4]`:            len(`[0.00012]`),
		`[1e-20]`:             len(`[0.000000000000000000010]`),
		`[1e20]`:              len(`[100000000000000000000]`),
		`[12345678901234567]`: len(`[12345678901234567]`),
	} {
		if got := pgJSONBTextBytes([]byte(compact)); got != want {
			t.Errorf("%s: %d, want %d", compact, got, want)
		}
	}

	// {"a": "..."} costs 9 bytes beyond the string body.
	for size, omitted := range map[int]bool{16383: false, 16384: false, 16385: true} {
		payload := json.RawMessage(`{"a":"` + strings.Repeat("<", size-9) + `"}`)
		turns, _, _ := build(t, SourceRef{}, SourceCursor{},
			ParseDelta{Turns: []TurnDraft{{Role: RoleAssistant, Content: "x", StructuredPayload: payload}}}, identityScrubber{})
		got := turns[0]
		marked := strings.Contains(string(got.StructuredPayload), "OMITTED:OVERSIZED_STRUCTURED_PAYLOAD")
		if got.ContentTruncated != omitted || marked != omitted || (!omitted && string(got.StructuredPayload) != string(payload)) {
			t.Errorf("%d bytes: truncated=%v marked=%v", size, got.ContentTruncated, marked)
		}
		if wire := wireStructuredPayload(payload); (string(wire) == OmittedStructuredPayloadRaw) != omitted {
			t.Errorf("%d bytes: wire = %.60s", size, wire)
		}
	}
}
