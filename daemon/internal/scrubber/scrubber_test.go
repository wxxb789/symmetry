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
	value   string
	markers []string
}

func canaries() []canary {
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	pemBody := "MIIEowIBAAKCAQEA7CanaryPemBodyThatMustNeverLeak"
	return []canary{
		{name: "anthropic", value: "sk-ant-api03-" + strings.Repeat("Q7x", 12)},
		{name: "openai", value: "sk-proj-" + strings.Repeat("Kp9", 12)},
		{name: "github", value: "ghp_" + strings.Repeat("aB3", 12)},
		{name: "github_pat", value: "github_pat_" + strings.Repeat("cD4", 10)},
		{name: "gitlab", value: "glpat-" + strings.Repeat("eF5", 8)},
		{name: "slack", value: "xoxb-" + strings.Repeat("9gH6", 5)},
		{name: "aws", value: "AKIA" + strings.Repeat("Q7RT", 4)},
		{name: "azure_sas", value: "sig=" + strings.Repeat("Az9%2F", 8)},
		{name: "jwt", value: jwt, markers: []string{jwt, "eyJzdWIiOiIxMjM0NTY3ODkwIn0"}},
		{
			name:    "pem",
			value:   "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "\n-----END RSA PRIVATE KEY-----",
			markers: []string{pemBody},
		},
		{
			name:    "uri_userinfo",
			value:   "https://deploy:SuperSecretPass@example.test/repo?x=1",
			markers: []string{"SuperSecretPass", "deploy:SuperSecretPass"},
		},
	}
}

func collectStream(t *testing.T, scrubber *StreamScrubber, chunks [][]byte, markers []string) (string, ScrubStats) {
	t.Helper()
	var output []byte
	var total ScrubStats
	for _, chunk := range chunks {
		emitted, stats := scrubber.Feed(chunk)
		total.Add(stats)
		output = append(output, emitted...)
		for _, marker := range markers {
			if bytes.Contains(output, []byte(marker)) {
				t.Fatalf("canary marker %q leaked after Feed(%q): %q", marker, chunk, output)
			}
		}
	}
	tail, stats := scrubber.FlushIncomplete()
	total.Add(stats)
	output = append(output, tail...)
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

func TestStreamScrubberRedactsCanariesSplitAtEveryOffset(t *testing.T) {
	for _, item := range canaries() {
		markers := append([]string(nil), item.markers...)
		markers = append(markers, windowMarkers(item.value, 8)...)
		t.Run(item.name, func(t *testing.T) {
			whole, stats := collectStream(t, NewStreamScrubber(nil), [][]byte{[]byte(item.value)}, markers)
			if !strings.Contains(whole, "[REDACTED:") {
				t.Fatalf("whole canary output = %q, want a redaction placeholder", whole)
			}
			if stats.RedactedCount == 0 {
				t.Fatalf("whole canary stats = %+v, want redactions", stats)
			}
			for offset := range len(item.value) + 1 {
				output, _ := collectStream(t, NewStreamScrubber(nil), splitAt(item.value, offset), markers)
				if !strings.Contains(output, "[REDACTED:") {
					t.Fatalf("offset %d output = %q, want a redaction placeholder", offset, output)
				}
			}
			for _, size := range []int{2, 7} {
				output, _ := collectStream(t, NewStreamScrubber(nil), splitEvery(item.value, size), markers)
				if !strings.Contains(output, "[REDACTED:") {
					t.Fatalf("chunk size %d output = %q, want a redaction placeholder", size, output)
				}
			}
			random := rand.New(rand.NewPCG(uint64(len(item.value)), 42))
			var chunks [][]byte
			for start := 0; start < len(item.value); {
				step := 1 + random.IntN(13)
				end := start + step
				if end > len(item.value) {
					end = len(item.value)
				}
				chunks = append(chunks, []byte(item.value[start:end]))
				start = end
			}
			output, _ := collectStream(t, NewStreamScrubber(nil), chunks, markers)
			if !strings.Contains(output, "[REDACTED:") {
				t.Fatalf("random chunks output = %q, want a redaction placeholder", output)
			}
		})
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

func TestStreamScrubberWithholdsOverflowingExactCredential(t *testing.T) {
	value := "Cred" + strings.Repeat("a!Z9-", 1600)
	registry := NewRegistry()
	if err := registry.Replace([]string{value}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	scrubber := NewStreamScrubber(registry)
	markers := windowMarkers(value, 8)
	var output []byte
	var stats ScrubStats
	for _, chunk := range splitEvery("prefix "+value+" suffix", 137) {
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
	if !bytes.Contains(output, []byte(WithheldSpanPlaceholder)) {
		t.Fatalf("output = %q, want %q", output, WithheldSpanPlaceholder)
	}
	if stats.WithheldSpans == 0 {
		t.Fatalf("stats = %+v, want withheld spans", stats)
	}
}

func TestStreamScrubberWithholdsOnMidStreamFlush(t *testing.T) {
	scrubber := NewStreamScrubber(nil)
	emitted, stats := scrubber.Feed([]byte("prefix ghp_partial"))
	if bytes.Contains(emitted, []byte("ghp_partial")) {
		t.Fatalf("Feed() emitted an unresolved candidate: %q", emitted)
	}
	if stats.WithheldSpans != 0 {
		t.Fatalf("Feed() stats = %+v, want no premature withholding", stats)
	}
	tail, stats := scrubber.FlushOnShutdown()
	if !strings.Contains(string(tail), WithheldSpanPlaceholder) {
		t.Fatalf("FlushOnShutdown() = %q, want withheld span", tail)
	}
	if strings.Contains(string(tail), "ghp_partial") {
		t.Fatalf("FlushOnShutdown() leaked the candidate: %q", tail)
	}
	if stats.WithheldSpans != 1 {
		t.Fatalf("FlushOnShutdown() stats = %+v, want one withheld span", stats)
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
	output, _ := collectStream(t, scrubber, [][]byte{[]byte("see https://example.test/docs for details")}, nil)
	if !strings.Contains(output, "https://example.test/docs") {
		t.Fatalf("ordinary URL was redacted: %q", output)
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

func TestScrubJSONValueOmittedOversizedAndUnparseable(t *testing.T) {
	oversized := strings.Repeat("x", MaxStructuredFieldBytes+1)
	raw, err := json.Marshal(map[string]any{"field": oversized, "small": "ok"})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	output, stats := ScrubJSONValue(raw)
	if bytes.Contains(output, []byte(oversized)) {
		t.Fatal("oversized field leaked")
	}
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v, output = %s", err, output)
	}
	if decoded["field"] != OmittedFieldPlaceholder {
		t.Fatalf("field = %v, want omission placeholder", decoded["field"])
	}
	if decoded["small"] != "ok" {
		t.Fatalf("small field = %v, want preserved", decoded["small"])
	}
	if stats.OmittedFields != 1 {
		t.Fatalf("stats = %+v, want one omitted field", stats)
	}

	for _, invalid := range []string{"{", "1 2", `{"a":`} {
		output, stats = ScrubJSONValue([]byte(invalid))
		if stats.OmittedFields != 1 {
			t.Fatalf("invalid payload %q stats = %+v, want omission", invalid, stats)
		}
		var placeholder string
		if err := json.Unmarshal(output, &placeholder); err != nil || placeholder != OmittedFieldPlaceholder {
			t.Fatalf("invalid payload %q output = %s (err %v)", invalid, output, err)
		}
	}
}

func TestScrubJSONValueUsesActiveCredentials(t *testing.T) {
	value := "Zx9Qm2Lp0Vb7Nc4K"
	registry := NewRegistry()
	if err := registry.Replace([]string{value}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	raw := []byte(`{"tool_output":"token=` + value + `","safe":"ok"}`)
	output, stats := registryScrub(registry, raw)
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

func registryScrub(registry *Registry, raw []byte) ([]byte, ScrubStats) {
	return New(registry).ScrubJSONValue(raw)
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
	output, _ := ScrubJSONValue(raw)
	for _, leaked := range []string{pemBody, "SuperSecretPass"} {
		if bytes.Contains(output, []byte(leaked)) {
			t.Fatalf("leaked %q: %s", leaked, output)
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
}

func TestScrubJSONValueKeepsLargeNestedObject(t *testing.T) {
	items := make([]any, 0, 200)
	for index := range 200 {
		items = append(items, map[string]any{"index": index, "text": strings.Repeat("z", 100)})
	}
	raw, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if len(raw) <= MaxStructuredFieldBytes {
		t.Fatalf("fixture size = %d, want > %d", len(raw), MaxStructuredFieldBytes)
	}
	output, stats := ScrubJSONValue(raw)
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v, output len %d", err, len(output))
	}
	if stats.OmittedFields != 0 {
		t.Fatalf("stats = %+v, want nested objects recursively scrubbed", stats)
	}
}
