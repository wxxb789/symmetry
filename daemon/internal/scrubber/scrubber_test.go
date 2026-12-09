package scrubber

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
)

type canary struct {
	name    string
	kind    string
	value   string
	markers []string
}

func canaries() []canary {
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	pemBody := "MIIEowIBAAKCAQEA7CanaryPemBodyThatMustNeverLeak"
	return []canary{
		{name: "anthropic", kind: kindAnthropic, value: "sk-ant-api03-" + strings.Repeat("Q7x", 12)},
		{name: "openai", kind: kindOpenAI, value: "sk-proj-" + strings.Repeat("Kp9", 12)},
		{name: "github", kind: kindGitHub, value: "ghp_" + strings.Repeat("aB3", 12)},
		{name: "github_pat", kind: kindGitHub, value: "github_pat_" + strings.Repeat("cD4", 10)},
		{name: "gitlab", kind: kindGitLab, value: "glpat-" + strings.Repeat("eF5", 8)},
		{name: "slack", kind: kindSlack, value: "xoxb-" + strings.Repeat("9gH6", 5)},
		{name: "aws", kind: kindAWS, value: "AKIA" + strings.Repeat("Q7RT", 4)},
		{name: "azure_sas", kind: kindAzureSAS, value: "sig=" + strings.Repeat("Az9%2F", 8)},
		{name: "jwt", kind: kindJWT, value: jwt, markers: []string{jwt, "eyJzdWIiOiIxMjM0NTY3ODkwIn0"}},
		{
			name:    "pem",
			kind:    kindPEM,
			value:   "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "\n-----END RSA PRIVATE KEY-----",
			markers: []string{pemBody},
		},
		{
			name:    "uri_userinfo",
			kind:    kindURI,
			value:   "https://deploy:SuperSecretPass@example.test/repo?x=1",
			markers: []string{"SuperSecretPass", "deploy:SuperSecretPass"},
		},
	}
}

func collectStream(t *testing.T, scrubber *StreamScrubber, chunks [][]byte, markers []string) (string, ScrubStats) {
	t.Helper()
	var output []byte
	var total ScrubStats
	assertNoMarker := func(context string) {
		t.Helper()
		for _, marker := range markers {
			if bytes.Contains(output, []byte(marker)) {
				t.Fatalf("canary marker %q leaked %s: %q", marker, context, output)
			}
		}
	}
	for _, chunk := range chunks {
		emitted, stats := scrubber.Feed(chunk)
		total.Add(stats)
		output = append(output, emitted...)
		assertNoMarker("after Feed")
	}
	tail, stats := scrubber.FlushIncomplete()
	total.Add(stats)
	output = append(output, tail...)
	assertNoMarker("after FlushIncomplete")
	return string(output), total
}

func splitAt(value string, offset int) [][]byte {
	return [][]byte{[]byte(value[:offset]), []byte(value[offset:])}
}

func windowMarkers(value string, size int) []string {
	if len(value) <= size {
		return []string{value}
	}
	windows := make([]string, 0, len(value)-size+1)
	for start := range len(value) - size + 1 {
		windows = append(windows, value[start:start+size])
	}
	return windows
}

func splitEvery(value string, size int) [][]byte {
	var chunks [][]byte
	for start := 0; start < len(value); start += size {
		end := start + size
		if end > len(value) {
			end = len(value)
		}
		chunks = append(chunks, []byte(value[start:end]))
	}
	return chunks
}

// TestStreamScrubberRedactsCanariesExactly proves that every byte partition
// of a labeled canary produces the same exact output, not merely a placeholder
// somewhere in the stream.
func TestStreamScrubberRedactsCanariesExactly(t *testing.T) {
	for _, item := range canaries() {
		text := "pre " + item.value + " post"
		placeholder := redactionPlaceholder(item.kind)
		t.Run(item.name, func(t *testing.T) {
			for offset := range len(text) + 1 {
				output, stats := collectStream(t, NewStreamScrubber(nil), splitAt(text, offset), item.markers)
				if stats.RedactedCount == 0 || stats.WithheldSpans != 0 {
					t.Fatalf("offset %d stats = %+v, want one redaction and no withheld span", offset, stats)
				}
				if item.kind == kindURI {
					head, found := strings.CutSuffix(output, placeholder+" post")
					if !found || !strings.HasPrefix("pre https://", head) {
						t.Fatalf("offset %d output = %q, want %q after a retainable prefix", offset, output, placeholder)
					}
					continue
				}
				if want := "pre " + placeholder + " post"; output != want {
					t.Fatalf("offset %d output = %q, want %q", offset, output, want)
				}
			}
			random := rand.New(rand.NewPCG(uint64(len(item.value)), 42))
			for range 8 {
				var chunks [][]byte
				for start := 0; start < len(text); {
					step := 1 + random.IntN(17)
					end := min(start+step, len(text))
					chunks = append(chunks, []byte(text[start:end]))
					start = end
				}
				output, _ := collectStream(t, NewStreamScrubber(nil), chunks, item.markers)
				if !strings.Contains(output, placeholder) {
					t.Fatalf("random chunks output = %q, want %q", output, placeholder)
				}
			}
		})
	}
}

// TestStreamScrubberRedactsWordAdjacentSecret covers a canary glued to a word
// character: the complete detectors accept it, so the candidate scanner must
// retain it as well instead of waiting for a word boundary.
func TestStreamScrubberRedactsWordAdjacentSecret(t *testing.T) {
	text := "xa" + "ghp_" + strings.Repeat("aB3", 12) + "z"
	markers := windowMarkers("ghp_"+strings.Repeat("aB3", 12), 8)
	for offset := range len(text) + 1 {
		output, _ := collectStream(t, NewStreamScrubber(nil), splitAt(text, offset), markers)
		if want := "xa" + redactionPlaceholder(kindGitHub); output != want {
			t.Fatalf("offset %d output = %q, want %q", offset, output, want)
		}
	}
}

func TestStreamScrubberRedactsActiveCredentialAcrossEverySplit(t *testing.T) {
	value := "Zx9Qm2Lp0Vb7Nc4K"
	registry := NewRegistry()
	if err := registry.Replace([]string{value}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	for offset := range len(value) + 1 {
		scrubber := NewStreamScrubber(registry)
		output, stats := collectStream(t, scrubber, splitAt("token="+value+" end", offset), []string{value})
		if !strings.Contains(output, "[REDACTED:TEAM_CREDENTIAL]") {
			t.Fatalf("offset %d output = %q, want a team credential redaction", offset, output)
		}
		if stats.RedactedCount == 0 {
			t.Fatalf("offset %d stats = %+v, want redactions", offset, stats)
		}
	}
}

// TestStreamScrubberKeepsRetiredCredentialMidStream proves one stream keeps an
// already-observed credential active across an atomic registry reload.
func TestStreamScrubberKeepsRetiredCredentialMidStream(t *testing.T) {
	first := "FirstRotatedSecretValue01"
	second := "SecondRotatedSecretValue02"
	registry := NewRegistry()
	if err := registry.Replace([]string{first}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	scrubber := NewStreamScrubber(registry)
	var output []byte
	var stats ScrubStats
	emitted, current := scrubber.Feed([]byte("a " + first[:6]))
	stats.Add(current)
	output = append(output, emitted...)
	if err := registry.Replace([]string{second}); err != nil {
		t.Fatalf("Replace(second) error = %v", err)
	}
	emitted, current = scrubber.Feed([]byte(first[6:] + " b " + second + " c"))
	stats.Add(current)
	output = append(output, emitted...)
	tail, current := scrubber.FlushIncomplete()
	stats.Add(current)
	output = append(output, tail...)
	for _, marker := range []string{first, second} {
		if bytes.Contains(output, []byte(marker)) {
			t.Fatalf("retired credential %q leaked after reload: %q", marker, output)
		}
	}
	if want := "a [REDACTED:TEAM_CREDENTIAL] b [REDACTED:TEAM_CREDENTIAL] c"; string(output) != want {
		t.Fatalf("output = %q, want %q", output, want)
	}
	if stats.RedactedCount != 2 {
		t.Fatalf("stats = %+v, want both redactions counted", stats)
	}
}

// TestStreamScrubberWithholdsUnterminatedURIAuthority keeps the password of an
// authority that never reaches its userinfo separator off the wire.
func TestStreamScrubberWithholdsUnterminatedURIAuthority(t *testing.T) {
	scrubber := NewStreamScrubber(nil)
	emitted, _ := scrubber.Feed([]byte("see https://deploy:SuperSecretPass"))
	if bytes.Contains(emitted, []byte("SuperSecretPass")) || bytes.Contains(emitted, []byte("deploy")) {
		t.Fatalf("Feed() emitted an unresolved authority: %q", emitted)
	}
	tail, stats := scrubber.FlushOnShutdown()
	if bytes.Contains(tail, []byte("SuperSecretPass")) {
		t.Fatalf("FlushOnShutdown() leaked the password: %q", tail)
	}
	if stats.WithheldSpans != 1 || !strings.Contains(string(tail), WithheldSpanPlaceholder) {
		t.Fatalf("FlushOnShutdown() = %q stats = %+v, want one withheld span", tail, stats)
	}
}

// TestStreamScrubberWithholdsOverflowingCandidate proves an oversized open
// candidate is withheld instead of emitted raw.
func TestStreamScrubberWithholdsOverflowingCandidate(t *testing.T) {
	value := "sk-ant-" + strings.Repeat("A", MaxStreamCandidateBytes*2)
	scrubber := NewStreamScrubber(nil)
	var output []byte
	var stats ScrubStats
	for _, chunk := range splitEvery(value, 100) {
		emitted, current := scrubber.Feed(chunk)
		stats.Add(current)
		output = append(output, emitted...)
		if bytes.Contains(output, bytes.Repeat([]byte("A"), 64)) {
			t.Fatalf("overflow candidate leaked raw bytes: %q", output)
		}
	}
	tail, current := scrubber.FlushIncomplete()
	stats.Add(current)
	output = append(output, tail...)
	if !bytes.Contains(output, []byte(WithheldSpanPlaceholder)) {
		t.Fatalf("output = %q, want %q", output, WithheldSpanPlaceholder)
	}
	if stats.WithheldSpans == 0 {
		t.Fatalf("stats = %+v, want withheld spans", stats)
	}
}

// TestStreamScrubberResumesAfterOversizedCredential proves the withheld
// continuation tracks the exact credential, so scanning resumes at its true
// end instead of at the first punctuation byte inside it.
func TestStreamScrubberResumesAfterOversizedCredential(t *testing.T) {
	value := "Cred" + strings.Repeat("a!Z9-", 1600)
	registry := NewRegistry()
	if err := registry.Replace([]string{value}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	scrubber := NewStreamScrubber(registry)
	markers := windowMarkers(value, 8)
	var output []byte
	var stats ScrubStats
	for _, chunk := range splitEvery("prefix "+value+" ok", 137) {
		emitted, current := scrubber.Feed(chunk)
		stats.Add(current)
		output = append(output, emitted...)
		for _, marker := range markers {
			if bytes.Contains(output, []byte(marker)) {
				t.Fatalf("overflowing credential marker %q leaked: %q", marker, output)
			}
		}
	}
	tail, current := scrubber.FlushIncomplete()
	stats.Add(current)
	output = append(output, tail...)
	if want := "prefix " + WithheldSpanPlaceholder + " ok"; string(output) != want {
		t.Fatalf("output = %q, want %q", output, want)
	}
	if stats.WithheldSpans != 1 {
		t.Fatalf("stats = %+v, want one withheld span", stats)
	}
}

// TestStreamScrubberRequiresExactPEMFooter proves an unrelated END label does
// not end the withheld span and a footer split into small chunks is retained.
func TestStreamScrubberRequiresExactPEMFooter(t *testing.T) {
	body := strings.Repeat("A", MaxStreamCandidateBytes+256)
	scrubber := NewStreamScrubber(nil)
	text := "pre -----BEGIN RSA PRIVATE KEY-----\n" + body +
		"\n-----END OPENSSH PRIVATE KEY-----\nstill secret" +
		"\n-----END RSA PRIVATE KEY-----\ntail"
	var output []byte
	var stats ScrubStats
	for _, chunk := range splitEvery(text, 61) {
		emitted, current := scrubber.Feed(chunk)
		stats.Add(current)
		output = append(output, emitted...)
		if bytes.Contains(output, []byte("still secret")) || bytes.Contains(output, []byte(body[:64])) {
			t.Fatalf("withheld PEM content leaked: %q", output)
		}
	}
	tail, current := scrubber.FlushIncomplete()
	stats.Add(current)
	output = append(output, tail...)
	if want := "pre " + WithheldSpanPlaceholder + "\ntail"; string(output) != want {
		t.Fatalf("output = %q, want %q", output, want)
	}
	if stats.WithheldSpans != 1 {
		t.Fatalf("stats = %+v, want one withheld span", stats)
	}
}

func TestStreamScrubberPassesPlainProse(t *testing.T) {
	scrubber := NewStreamScrubber(nil)
	emitted, _ := scrubber.Feed([]byte("hello world"))
	tail, _ := scrubber.FlushIncomplete()
	if got := string(emitted) + string(tail); got != "hello world" {
		t.Fatalf("plain prose = %q, want unchanged", got)
	}
	if scrubber.PendingBytes() != 0 {
		t.Fatalf("PendingBytes() = %d, want 0", scrubber.PendingBytes())
	}
}

func TestStreamScrubberDoesNotRedactOrdinaryURL(t *testing.T) {
	scrubber := NewStreamScrubber(nil)
	text := "see https://example.test/docs for info"
	output, _ := collectStream(t, scrubber, [][]byte{[]byte(text)}, nil)
	if output != text {
		t.Fatalf("ordinary URL was rewritten: %q", output)
	}
}

func TestRegistryReloadSwapsSnapshotsSafely(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Replace([]string{"first-secret-value"}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	var wait sync.WaitGroup
	wait.Add(2)
	go func() {
		defer wait.Done()
		for range 50 {
			_ = registry.Replace([]string{"first-secret-value", "second-secret-value"})
		}
	}()
	go func() {
		defer wait.Done()
		for range 50 {
			scrubber := NewStreamScrubber(registry)
			_, _ = scratchFeed(scrubber, "second-secret-value")
		}
	}()
	wait.Wait()
	if err := registry.Reload(func() ([]string, error) { return []string{"second-secret-value"}, nil }); err != nil {
		t.Fatalf("Reload() error = %v", err)
	}
	values := registry.Values()
	if len(values) != 1 || values[0] != "second-secret-value" {
		t.Fatalf("Values() = %v, want the reloaded value", values)
	}
	if err := registry.Replace([]string{""}); err == nil {
		t.Fatal("Replace(empty) error = nil, want rejection")
	}
}

func TestRegistryRotationRedactsTheNewActiveValue(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Replace([]string{"AlphaRotatedSecretValue"}); err != nil {
		t.Fatalf("Replace(alpha) error = %v", err)
	}
	output, _ := scratchFeed(NewStreamScrubber(registry), "alpha=AlphaRotatedSecretValue")
	if !strings.Contains(output, "[REDACTED:TEAM_CREDENTIAL]") {
		t.Fatalf("alpha output = %q, want a team credential redaction", output)
	}
	if err := registry.Replace([]string{"BetaRotatedSecretValue"}); err != nil {
		t.Fatalf("Replace(beta) error = %v", err)
	}
	output, _ = scratchFeed(NewStreamScrubber(registry), "beta=BetaRotatedSecretValue")
	if !strings.Contains(output, "[REDACTED:TEAM_CREDENTIAL]") {
		t.Fatalf("beta output = %q, want a team credential redaction", output)
	}
	values := registry.Values()
	if len(values) != 1 || values[0] != "BetaRotatedSecretValue" {
		t.Fatalf("Values() = %v, want only the rotated active value", values)
	}
}

func scratchFeed(scrubber *StreamScrubber, value string) (string, ScrubStats) {
	emitted, stats := scrubber.Feed([]byte(value))
	tail, tailStats := scrubber.FlushIncomplete()
	stats.Add(tailStats)
	return string(emitted) + string(tail), stats
}

func TestScrubJSONValueRedactsNestedStructure(t *testing.T) {
	canaryValue := "sk-ant-api03-" + strings.Repeat("Q7x", 12)
	payload := map[string]any{
		"model":     "test-model",
		"safe":      "keep me",
		"API_TOKEN": "plain-token-value",
		"x-api-key": "header-secret-value",
		"nested": map[string]any{
			"Authorization": "Bearer raw-bearer-value",
			"items": []any{
				"safe item",
				canaryValue,
				map[string]any{"client_password": "nested-password-value"},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	output, stats := ScrubJSONValue(raw)
	leakedValues := []string{"plain-token-value", "header-secret-value", "raw-bearer-value", canaryValue, "nested-password-value"}
	leakedValues = append(leakedValues, windowMarkers(canaryValue, 8)...)
	for _, leaked := range leakedValues {
		if bytes.Contains(output, []byte(leaked)) {
			t.Fatalf("ScrubJSONValue() leaked %q: %s", leaked, output)
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal(scrubbed) error = %v, output = %s", err, output)
	}
	if decoded["safe"] != "keep me" || decoded["model"] != "test-model" {
		t.Fatalf("benign fields changed: %v", decoded)
	}
	if decoded["API_TOKEN"] != StructuralFieldPlaceholder || decoded["x-api-key"] != StructuralFieldPlaceholder {
		t.Fatalf("structural keys not redacted: %v", decoded)
	}
	if stats.RedactedCount < 5 {
		t.Fatalf("stats = %+v, want at least five redactions", stats)
	}
}

func TestScrubJSONValueOmitsOversizedFields(t *testing.T) {
	oversized := strings.Repeat("x", MaxStructuredFieldBytes+1)
	items := make([]any, 0, 200)
	for index := range 200 {
		items = append(items, map[string]any{"index": index, "text": strings.Repeat("z", 100)})
	}
	payload := map[string]any{
		"field":    oversized,
		"items":    items,
		"number":   json.Number(strings.Repeat("7", MaxStructuredFieldBytes+1)),
		"small":    "ok",
		"nested":   map[string]any{"keep": true},
		"list":     []any{1, 2, 3},
		"envelope": "value",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	output, stats := ScrubJSONValue(raw)
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v, output = %s", err, output)
	}
	for _, key := range []string{"field", "items", "number"} {
		if decoded[key] != OmittedFieldPlaceholder {
			t.Fatalf("%s = %#v, want the omission placeholder", key, decoded[key])
		}
	}
	if decoded["small"] != "ok" {
		t.Fatalf("small field = %v, want preserved", decoded["small"])
	}
	if stats.OmittedFields != 3 {
		t.Fatalf("stats = %+v, want three omitted fields", stats)
	}
	if bytes.Contains(output, []byte(oversized)) || bytes.Contains(output, []byte(strings.Repeat("z", 64))) {
		t.Fatalf("oversized content leaked: %s", output)
	}
}

func TestScrubJSONValueRejectsAmbiguousEncodings(t *testing.T) {
	oversizedNumber := strings.Repeat("7", MaxStructuredFieldBytes+1)
	cases := map[string][]byte{
		"invalid utf8":             {'{', '"', 'a', '"', ':', '"', 0xff, 0xfe, '"', '}'},
		"unpaired surrogate":       []byte(`{"a":"\ud800B"}`),
		"duplicate key":            []byte(`{"a":"one","a":"two"}`),
		"nested duplicate":         []byte(`{"a":{"b":1,"b":2}}`),
		"truncated":                []byte(`{"a":`),
		"multiple values":          []byte(`{"a":1} {"b":2}`),
		"oversized number at root": []byte(oversizedNumber),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			output, stats := ScrubJSONValue(raw)
			if stats.OmittedFields != 1 {
				t.Fatalf("stats = %+v, want one omission", stats)
			}
			var placeholder string
			if err := json.Unmarshal(output, &placeholder); err != nil || placeholder != OmittedFieldPlaceholder {
				t.Fatalf("output = %s (err %v), want the omission placeholder", output, err)
			}
		})
	}
}

func TestScrubJSONValueOmitsSecretKeysAndNumbers(t *testing.T) {
	value := "Zx9Qm2Lp0Vb7Nc4K"
	number := "9876543210987654321"
	registry := NewRegistry()
	if err := registry.Replace([]string{value, number}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	raw := []byte(`{"` + value + `":"opaque identifier","count":` + number +
		`,"safe":"ok","token_key":"x"}`)
	output, stats := New(registry).ScrubJSONValue(raw)
	for _, leaked := range []string{value, number} {
		if bytes.Contains(output, []byte(leaked)) {
			t.Fatalf("credential leaked through a key or number: %s", output)
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v, output = %s", err, output)
	}
	if _, ok := decoded[value]; ok {
		t.Fatalf("secret key was re-emitted: %s", output)
	}
	if decoded["count"] != StructuralFieldPlaceholder {
		t.Fatalf("count = %#v, want the structural placeholder", decoded["count"])
	}
	if decoded["safe"] != "ok" {
		t.Fatalf("safe field = %v, want preserved", decoded["safe"])
	}
	if stats.OmittedFields == 0 || stats.RedactedCount == 0 {
		t.Fatalf("stats = %+v, want an omitted entry and a redacted number", stats)
	}
}

func TestScrubJSONValueUsesActiveCredentials(t *testing.T) {
	value := "Zx9Qm2Lp0Vb7Nc4K"
	registry := NewRegistry()
	if err := registry.Replace([]string{value}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	raw := []byte(`{"tool_output":"token=` + value + `","safe":"ok"}`)
	output, stats := New(registry).ScrubJSONValue(raw)
	if bytes.Contains(output, []byte(value)) {
		t.Fatalf("active credential leaked: %s", output)
	}
	if !bytes.Contains(output, []byte(kindTeamCred)) {
		t.Fatalf("output = %s, want %s placeholder", output, kindTeamCred)
	}
	if stats.RedactedCount == 0 {
		t.Fatalf("stats = %+v, want redactions", stats)
	}
}

func TestScrubJSONValueRedactsPEMAndURIStrings(t *testing.T) {
	pemBody := "MIIEowIBAAKCAQEA7CanaryPemBodyThatMustNeverLeak"
	payload := map[string]any{
		"pem": "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "\n-----END RSA PRIVATE KEY-----",
		"url": "https://deploy:SuperSecretPass@example.test/repo",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	output, stats := ScrubJSONValue(raw)
	for _, leaked := range []string{pemBody, "SuperSecretPass"} {
		if bytes.Contains(output, []byte(leaked)) {
			t.Fatalf("leaked %q: %s", leaked, output)
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if stats.RedactedCount == 0 {
		t.Fatalf("stats = %+v, want redactions", stats)
	}
}
