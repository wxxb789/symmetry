package scrubber_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

const structural = scrubber.StructuralFieldPlaceholder

func scrubEnvelope(t *testing.T, registry *scrubber.Registry, raw string) (map[string]any, scrubber.ScrubStats) {
	t.Helper()
	encoded, stats, err := scrubber.New(registry).ScrubEnvelopeJSON([]byte(raw))
	if err != nil {
		t.Fatalf("ScrubEnvelopeJSON: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode %s: %v", encoded, err)
	}
	return decoded, stats
}

func TestEnvelopeRedactsSensitiveKeysAndSecretStringsAtAnyDepth(t *testing.T) {
	t.Parallel()
	got, stats := scrubEnvelope(t, registryOf(t, "Zx9Qm2Lp0Vb7Nc4K"), `{
		"safe": "keep me",
		"API_TOKEN": "plain",
		"x-api-key": "header",
		"nested": {
			"Authorization": "Bearer raw",
			"items": [
				"safe item",
				{"client_password": "nested"},
				"sk-ant-api03-Q7xQ7xQ7xQ7xQ7x",
				"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n-----END RSA PRIVATE KEY-----",
				"https://deploy:SuperSecretPass@example.test/repo",
				"token=Zx9Qm2Lp0Vb7Nc4K"
			]
		}
	}`)
	want := map[string]any{
		"safe":      "keep me",
		"API_TOKEN": structural,
		"x-api-key": structural,
		"nested": map[string]any{
			"Authorization": structural,
			"items": []any{
				"safe item",
				map[string]any{"client_password": structural},
				"[REDACTED:ANTHROPIC_KEY]",
				"[REDACTED:PEM_PRIVATE_KEY]",
				uriCred,
				"token=" + teamCred,
			},
		},
	}
	if !reflect.DeepEqual(got, want) || stats.RedactedCount != 8 {
		t.Fatalf("got %#v %+v", got, stats)
	}
}

func TestEnvelopeDropsCredentialKeysAndReplacesCredentialNumbers(t *testing.T) {
	t.Parallel()
	const value, sensitive, number = "Zx9Qm2Lp0Vb7Nc4K", "my_secret_token_Zx9", "9876543210987654321"
	got, stats := scrubEnvelope(t, registryOf(t, value, sensitive, number), `{"`+value+`":"a","x-`+value+`":"b","`+
		sensitive+`":"c","count":`+number+`,"other":12,"safe":"ok"}`)
	want := map[string]any{"count": structural, "other": float64(12), "safe": "ok"}
	if !reflect.DeepEqual(got, want) || stats != (scrubber.ScrubStats{OmittedFields: 3, RedactedCount: 1}) {
		t.Fatalf("got %#v %+v", got, stats)
	}
}

func TestEnvelopeKeepsValidReplacementRunesAndSurrogatePairs(t *testing.T) {
	t.Parallel()
	got, stats := scrubEnvelope(t, nil, `{"literal":"`+"\uFFFD"+`","escaped":"\ufffd","pair":"\ud83d\ude00"}`)
	want := map[string]any{"literal": "\uFFFD", "escaped": "\uFFFD", "pair": "\U0001F600"}
	if !reflect.DeepEqual(got, want) || stats != (scrubber.ScrubStats{}) {
		t.Fatalf("got %#v %+v", got, stats)
	}
}

func TestAmbiguousOrMalformedJSONFailsClosed(t *testing.T) {
	t.Parallel()
	longKey := strings.Repeat("k", scrubber.MaxStructuredFieldBytes+10)
	cases := map[string]string{
		"invalid utf-8":      "{\"a\":\"\xff\"}",
		"unpaired surrogate": `{"a":"\ud800B"}`,
		"duplicate key":      `{"a":1,"a":2}`,
		"nested duplicate":   `{"a":{"b":1,"b":2}}`,
		"escape-equivalent oversized duplicate": `{"` + strings.Repeat(`\u0061`, 3000) + `":1,"` +
			strings.Repeat("a", 3000) + `":2}`,
		"duplicate inside an omitted member": `{"` + longKey + `":{"n":{"d":1,"d":2}},"ok":1}`,
		"truncated":                          `{"a":`,
		"multiple values":                    `{"a":1} {"b":2}`,
		"excess depth":                       `{"a":` + strings.Repeat("[", 200) + strings.Repeat("]", 200) + `}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := scrubber.New(nil)
			if got, _, err := s.ScrubEnvelopeJSON([]byte(raw)); err == nil {
				t.Errorf("ScrubEnvelopeJSON = %s, want an error", got)
			}
			got, stats := s.ScrubStructuredPayload([]byte(raw))
			if string(got) != `"`+omitted+`"` || stats.OmittedFields != 1 {
				t.Errorf("ScrubStructuredPayload = %s %+v, want the omission placeholder", got, stats)
			}
		})
	}
}
