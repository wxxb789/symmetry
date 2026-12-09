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
		want := "pre " + placeholder + " post"
		t.Run(item.name, func(t *testing.T) {
			for offset := range len(text) + 1 {
				output, stats := collectStream(t, NewStreamScrubber(nil), splitAt(text, offset), item.markers)
				if stats.RedactedCount == 0 || stats.WithheldSpans != 0 {
					t.Fatalf("offset %d stats = %+v, want one redaction and no withheld span", offset, stats)
				}
				if output != want {
					t.Fatalf("offset %d output = %q, want %q", offset, output, want)
				}
			}
			// Byte-at-a-time streaming must match the exact expected output.
			byteOutput, byteStats := collectStream(t, NewStreamScrubber(nil), splitEvery(text, 1), item.markers)
			if byteOutput != want || byteStats.RedactedCount != 1 || byteStats.WithheldSpans != 0 {
				t.Fatalf("byte-at-a-time output = %q stats = %+v, want %q", byteOutput, byteStats, want)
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
				output, stats := collectStream(t, NewStreamScrubber(nil), chunks, item.markers)
				if output != want || stats.RedactedCount != 1 || stats.WithheldSpans != 0 {
					t.Fatalf("random chunks output = %q stats = %+v, want %q", output, stats, want)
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

// TestStreamScrubberPinsSnapshotAtCreation proves that rotating the registry
// between NewStreamScrubber and the first Feed still redacts the retired secret.
func TestStreamScrubberPinsSnapshotAtCreation(t *testing.T) {
	retired := "OpaqueInFlightSecretBeforeFirstDelta99"
	fresh := "FreshActiveSecretAfterRotation88"
	registry := NewRegistry()
	if err := registry.Replace([]string{retired}); err != nil {
		t.Fatalf("Replace(retired) error = %v", err)
	}
	stream := NewStreamScrubber(registry)
	if err := registry.Replace([]string{fresh}); err != nil {
		t.Fatalf("Replace(fresh) error = %v", err)
	}
	output, stats := collectStream(t, stream, splitEvery("old="+retired+" new="+fresh, 7), []string{retired, fresh})
	want := "old=[REDACTED:TEAM_CREDENTIAL] new=[REDACTED:TEAM_CREDENTIAL]"
	if output != want || stats.RedactedCount != 2 {
		t.Fatalf("output = %q stats = %+v, want %q", output, stats, want)
	}
}

// TestStreamScrubberURIPasswordWithQueryAndHashAndOverlappingExact covers P1-3:
// '?' and '#' inside URI passwords before '@' must not split the candidate, and
// a literal starter must not truncate a longer registered exact credential.
func TestStreamScrubberURIPasswordWithQueryAndHashAndOverlappingExact(t *testing.T) {
	uri := "https://deploy:pass?q=1#frag@example.test/repo"
	markers := []string{"pass?q=1#frag", "deploy:pass"}
	text := "url=" + uri + " done"
	want := "url=[REDACTED:URI_USERINFO] done"
	for offset := range len(text) + 1 {
		output, stats := collectStream(t, NewStreamScrubber(nil), splitAt(text, offset), markers)
		if output != want || stats.RedactedCount != 1 {
			t.Fatalf("offset %d output = %q stats = %+v, want %q", offset, output, stats, want)
		}
	}

	longCred := "sk-ant-prefix1234567890123456 trailing secret tail"
	registry := NewRegistry()
	if err := registry.Replace([]string{longCred}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	streamText := "hdr " + longCred + " end"
	wantCred := "hdr [REDACTED:TEAM_CREDENTIAL] end"
	for offset := range len(streamText) + 1 {
		output, stats := collectStream(t, NewStreamScrubber(registry), splitAt(streamText, offset), []string{"trailing secret tail", "sk-ant-prefix"})
		if output != wantCred || stats.RedactedCount != 1 {
			t.Fatalf("offset %d output = %q stats = %+v, want %q", offset, output, stats, wantCred)
		}
	}
	// Complete JSON string must also redact the full exact credential, not only the prefix.
	rawJSON, _ := json.Marshal(map[string]any{"msg": streamText})
	scrubbedJSON, _ := New(registry).ScrubJSONValue(rawJSON)
	var decoded map[string]any
	if err := json.Unmarshal(scrubbedJSON, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded["msg"] != wantCred {
		t.Fatalf("JSON msg = %q, want %q", decoded["msg"], wantCred)
	}
}

// TestStreamScrubberRound3Regressions covers R3 P1-3:
//  1. Semicolon inside URI password before '@' uses one unified grammar across
//     streaming splits and complete JSON strings.
//  2. Heuristic starter beginning just before a registered whitespace-containing
//     exact credential must coalesce overlaps and never emit the credential tail.
//  3. FlushOnShutdown / FlushIncomplete must withhold open exact-credential
//     prefixes that Feed was holding.
func TestStreamScrubberRound3Regressions(t *testing.T) {
	// 1. Semicolon before '@' in URI password.
	uri := "https://deploy:pa;ss@example.test/repo;next"
	text := "url=" + uri + " end"
	want := "url=[REDACTED:URI_USERINFO];next end"
	markers := []string{"pa;ss", "deploy:pa"}
	for offset := range len(text) + 1 {
		output, stats := collectStream(t, NewStreamScrubber(nil), splitAt(text, offset), markers)
		if output != want || stats.RedactedCount != 1 || stats.WithheldSpans != 0 {
			t.Fatalf("semicolon URI offset %d output = %q stats = %+v, want %q", offset, output, stats, want)
		}
	}
	rawURI, _ := json.Marshal(map[string]any{"u": text})
	scrubbedURI, _ := ScrubJSONValue(rawURI)
	var decURI map[string]any
	if err := json.Unmarshal(scrubbedURI, &decURI); err != nil {
		t.Fatalf("Unmarshal(uri) error = %v", err)
	}
	if decURI["u"] != want {
		t.Fatalf("JSON semicolon URI = %q, want %q", decURI["u"], want)
	}

	// 2. Cross-start overlap: heuristic starts before a whitespace-containing exact credential.
	exactCred := "prefix1234567890123456 secret tail value"
	registry := NewRegistry()
	if err := registry.Replace([]string{exactCred}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	overlapText := "hdr sk-ant-" + exactCred + " end"
	wantOverlap := "hdr [REDACTED:TEAM_CREDENTIAL] end"
	overlapMarkers := []string{"secret tail value", "prefix1234567890123456"}
	for offset := range len(overlapText) + 1 {
		output, stats := collectStream(t, NewStreamScrubber(registry), splitAt(overlapText, offset), overlapMarkers)
		if output != wantOverlap || stats.RedactedCount != 1 {
			t.Fatalf("cross-start overlap offset %d output = %q stats = %+v, want %q", offset, output, stats, wantOverlap)
		}
	}
	rawOverlap, _ := json.Marshal(map[string]any{"msg": overlapText})
	scrubbedOverlap, _ := New(registry).ScrubJSONValue(rawOverlap)
	var decOverlap map[string]any
	if err := json.Unmarshal(scrubbedOverlap, &decOverlap); err != nil {
		t.Fatalf("Unmarshal(overlap) error = %v", err)
	}
	if decOverlap["msg"] != wantOverlap {
		t.Fatalf("JSON cross-start overlap = %q, want %q", decOverlap["msg"], wantOverlap)
	}

	// 3. Shutdown flush withholds an open exact-credential prefix held by Feed.
	opaqueCred := "OPAQUE-TEAM-SECRET-PREFIX-99887766"
	if err := registry.Replace([]string{opaqueCred}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	stream := NewStreamScrubber(registry)
	prefix := opaqueCred[:18]
	emitted, _ := stream.Feed([]byte("pre " + prefix))
	if string(emitted) != "pre " {
		t.Fatalf("Feed(partial exact) emitted = %q, want %q", emitted, "pre ")
	}
	tail, stats := stream.FlushOnShutdown()
	if bytes.Contains(tail, []byte(prefix)) || string(tail) != WithheldSpanPlaceholder || stats.WithheldSpans != 1 {
		t.Fatalf("FlushOnShutdown() = %q stats = %+v, want withheld placeholder", tail, stats)
	}
}

// TestScrubJSONPreDecodeOversizedAndDeepMember covers R3 P2-1:
// an oversized deep envelope member (>maxJSONDepth and >16 KiB) is skipped
// pre-decode so valid sibling fields survive without triggering depth errors.
func TestScrubJSONPreDecodeOversizedAndDeepMember(t *testing.T) {
	const depth = maxJSONDepth + 40
	deep := strings.Repeat("[", depth) + `"` + strings.Repeat("x", MaxStructuredFieldBytes+64) + `"` + strings.Repeat("]", depth)
	raw := []byte(`{"deep_big":` + deep + `,"ok":"keep"}`)
	output, stats := ScrubJSONValue(raw)
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v, output = %s", err, output)
	}
	if decoded["deep_big"] != OmittedFieldPlaceholder || decoded["ok"] != "keep" || stats.OmittedFields != 1 {
		t.Fatalf("decoded = %#v stats = %+v, want deep_big omitted and ok preserved", decoded, stats)
	}
	// Non-envelope oversized deep payload is omitted directly pre-decode.
	outPayload, statsPayload := ScrubStructuredPayload([]byte(deep))
	var placeholder string
	if err := json.Unmarshal(outPayload, &placeholder); err != nil || placeholder != OmittedFieldPlaceholder || statsPayload.OmittedFields != 1 {
		t.Fatalf("ScrubStructuredPayload(deep oversized) = %s stats = %+v, want omitted", outPayload, statsPayload)
	}
}

// TestStreamScrubberOverflowMultiPrefixAndPEMFooterEdgeCases covers P1-4:
// shared >4 KiB credential prefixes, partial matching PEM footer at overflow
// boundary, matching END after unrelated END in same buffer, and single-Feed
// oversized spans.
func TestStreamScrubberOverflowMultiPrefixAndPEMFooterEdgeCases(t *testing.T) {
	shared := strings.Repeat("S", MaxStreamCandidateBytes+64)
	credA := shared + "ALPHA-TAIL-SECRET-AAAA"
	credB := shared + "BETA-TAIL-SECRET-BBBB"
	registry := NewRegistry()
	if err := registry.Replace([]string{credA, credB}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	for name, target := range map[string]string{"credA": credA, "credB": credB} {
		t.Run(name, func(t *testing.T) {
			tailMarker := target[len(shared):]
			output, stats := collectStream(t, NewStreamScrubber(registry), splitEvery("pre "+target+" ok", 512), []string{tailMarker})
			if want := "pre " + WithheldSpanPlaceholder + " ok"; output != want || stats.WithheldSpans != 1 {
				t.Fatalf("output = %q stats = %+v, want %q", output, stats, want)
			}
			// Single-Feed oversized credential must also enter the withholding path.
			singleOut, singleStats := collectStream(t, NewStreamScrubber(registry), [][]byte{[]byte("pre " + target + " ok")}, []string{tailMarker})
			if want := "pre " + WithheldSpanPlaceholder + " ok"; singleOut != want || singleStats.WithheldSpans != 1 {
				t.Fatalf("single-Feed output = %q stats = %+v, want %q", singleOut, singleStats, want)
			}
		})
	}

	// Partial matching PEM footer right at the overflow trigger point.
	header := "-----BEGIN RSA PRIVATE KEY-----\n"
	footer := "-----END RSA PRIVATE KEY-----"
	bodyLen := MaxStreamCandidateBytes - len(header) + 5
	body := strings.Repeat("B", bodyLen)
	// Chunk 1 ends mid-footer after crossing MaxStreamCandidateBytes.
	chunk1 := "pre " + header + body + "\n" + footer[:12]
	chunk2 := footer[12:] + " after"
	output, stats := collectStream(t, NewStreamScrubber(nil), [][]byte{[]byte(chunk1), []byte(chunk2)}, []string{body[:32]})
	if want := "pre " + WithheldSpanPlaceholder + " after"; output != want || stats.WithheldSpans != 1 {
		t.Fatalf("partial-footer overflow output = %q stats = %+v, want %q", output, stats, want)
	}

	// Matching END following an unrelated END in the same single buffer.
	sameBuf := "pre " + header + "BODYSECRET\n-----END EC PRIVATE KEY-----\nMORE\n" + footer + " after"
	outSame, statsSame := collectStream(t, NewStreamScrubber(nil), [][]byte{[]byte(sameBuf)}, []string{"BODYSECRET", "MORE"})
	if want := "pre [REDACTED:PEM_PRIVATE_KEY] after"; outSame != want || statsSame.RedactedCount != 1 {
		t.Fatalf("multi-END same buffer output = %q stats = %+v, want %q", outSame, statsSame, want)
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
	sensitiveSecretKey := "my_secret_token_Zx9Qm2Lp0"
	number := "9876543210987654321"
	registry := NewRegistry()
	if err := registry.Replace([]string{value, sensitiveSecretKey, number}); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	raw := []byte(`{"` + value + `":"opaque identifier","` + sensitiveSecretKey + `":"must omit","count":` + number +
		`,"safe":"ok","token_key":"x"}`)
	output, stats := New(registry).ScrubJSONValue(raw)
	for _, leaked := range []string{value, sensitiveSecretKey, number} {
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
	if _, ok := decoded[sensitiveSecretKey]; ok {
		t.Fatalf("sensitive secret key was re-emitted: %s", output)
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

// TestStreamScrubberOverflowURISemicolonAndOverlappingOpenDetectors covers R4 P1-2:
//  1. After crossing MaxStreamCandidateBytes before '@' in URI userinfo, ';'
//     inside userinfo password must NOT prematurely exit withheld state and
//     leak secret bytes before '@'.
//  2. When an open exact credential overlaps an open PEM private key block or
//     open URI authority across the 4 KiB overflow boundary and the exact
//     credential terminates first, the overlapping PEM/URI detector must still
//     consume its secret tail until its own proven boundary.
func TestStreamScrubberOverflowURISemicolonAndOverlappingOpenDetectors(t *testing.T) {
	// Case 1: URI userinfo overflows 4 KiB before '@', then contains ';tail-secret@host/path;after'.
	t.Run("uri_semicolon_before_at_after_overflow", func(t *testing.T) {
		scrubber := NewStreamScrubber(nil)
		secretTail := "CANARY_AFTER_SEMICOLON_BEFORE_AT"
		prefix := "https://user:" + strings.Repeat("a", MaxStreamCandidateBytes+64)
		rest := ";" + secretTail + "@db.example.test/app; SAFE_AFTER"
		out1, _ := scrubber.Feed([]byte(prefix))
		out2, _ := scrubber.Feed([]byte(rest))
		out3, _ := scrubber.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, secretTail) || strings.Contains(full, "db.example.test") {
			t.Fatalf("URI overflow leaked userinfo/host tail after semicolon: %q", full)
		}
		if !strings.Contains(full, WithheldSpanPlaceholder) {
			t.Fatalf("missing withheld placeholder: %q", full)
		}
		if !strings.Contains(full, "SAFE_AFTER") {
			t.Fatalf("safe text after post-@ semicolon not emitted: %q", full)
		}
	})

	// Case 2: Open PEM block overlaps with an open exact credential at overflow;
	// exact credential ends well before -----END RSA PRIVATE KEY-----.
	t.Run("overlapping_exact_cred_and_open_pem", func(t *testing.T) {
		exactCred := "EXACT_OVERLAP_CRED_" + strings.Repeat("Q", 40)
		reg := NewRegistry()
		if err := reg.Replace([]string{exactCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		scrubber := NewStreamScrubber(reg)
		pemTailCanary := "CANARY_PEM_TAIL_AFTER_EXACT_END"
		// Put first half of exactCred at the end of the 4 KiB PEM body so both
		// PEM and exactCred are open when overflow fires.
		bodyPad := strings.Repeat("A", MaxStreamCandidateBytes+32)
		chunk1 := "-----BEGIN RSA PRIVATE KEY-----\n" + bodyPad + exactCred[:20]
		chunk2 := exactCred[20:] + "\n" + pemTailCanary + "\n-----END RSA PRIVATE KEY----- SAFE_AFTER_PEM"
		out1, _ := scrubber.Feed([]byte(chunk1))
		out2, _ := scrubber.Feed([]byte(chunk2))
		out3, _ := scrubber.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		for _, forbidden := range []string{exactCred, pemTailCanary} {
			if strings.Contains(full, forbidden) {
				t.Fatalf("overlapping PEM+exact overflow leaked %q: %q", forbidden, full)
			}
		}
		if !strings.Contains(full, "SAFE_AFTER_PEM") {
			t.Fatalf("safe text after PEM end not emitted: %q", full)
		}
	})

	// Case 3: Open URI authority overlaps with an open exact credential at overflow;
	// exact credential ends before '@' while URI password tail continues.
	t.Run("overlapping_exact_cred_and_open_uri", func(t *testing.T) {
		exactCred := "EXACT_URI_OVERLAP_" + strings.Repeat("Z", 40)
		reg := NewRegistry()
		if err := reg.Replace([]string{exactCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		scrubber := NewStreamScrubber(reg)
		uriTailCanary := "CANARY_URI_TAIL_AFTER_EXACT"
		chunk1 := "https://user:" + strings.Repeat("p", MaxStreamCandidateBytes+32) + exactCred[:20]
		chunk2 := exactCred[20:] + ";" + uriTailCanary + "@host.example.test/db SAFE_AFTER_URI"
		out1, _ := scrubber.Feed([]byte(chunk1))
		out2, _ := scrubber.Feed([]byte(chunk2))
		out3, _ := scrubber.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		for _, forbidden := range []string{exactCred, uriTailCanary, "host.example.test"} {
			if strings.Contains(full, forbidden) {
				t.Fatalf("overlapping URI+exact overflow leaked %q: %q", forbidden, full)
			}
		}
		if !strings.Contains(full, "SAFE_AFTER_URI") {
			t.Fatalf("safe text after URI end not emitted: %q", full)
		}
	})
}

// TestScrubJSONValueOversizedKeyEscapedDuplicateAndBoundedHash covers R4 P2-2:
// an escaped oversized key and its shorter unescaped equivalent must collide
// via streaming decoded-rune SHA-256 without retaining full raw key copies.
func TestScrubJSONValueOversizedKeyEscapedDuplicateAndBoundedHash(t *testing.T) {
	// 3000 'a' chars: raw unescaped key is 3002 bytes (<16 KiB), escaped key
	// with \u0061 is 18002 bytes (>16 KiB). Both decode to the exact same key.
	plainKey := strings.Repeat("a", 3000)
	escapedKey := strings.Repeat(`\u0061`, 3000)
	raw := []byte(`{"` + escapedKey + `":"first","` + plainKey + `":"second"}`)
	out, stats := ScrubJSONValue(raw)
	var placeholder string
	if err := json.Unmarshal(out, &placeholder); err != nil || placeholder != OmittedFieldPlaceholder || stats.OmittedFields != 1 {
		t.Fatalf("escaped/plain oversized duplicate key was not rejected: out=%s stats=%+v", out, stats)
	}

	// Distinct oversized keys with different tails must NOT collide and both
	// are omitted while valid siblings survive.
	oversizedA := strings.Repeat("x", MaxStructuredFieldBytes+32) + "A"
	oversizedB := strings.Repeat("x", MaxStructuredFieldBytes+32) + "B"
	rawDistinct := []byte(`{"` + oversizedA + `":1,"` + oversizedB + `":2,"ok":"kept"}`)
	out2, stats2 := ScrubJSONValue(rawDistinct)
	var decoded map[string]any
	if err := json.Unmarshal(out2, &decoded); err != nil {
		t.Fatalf("Unmarshal(distinct oversized) error = %v, out=%s", err, out2)
	}
	if decoded["ok"] != "kept" || len(decoded) != 1 || stats2.OmittedFields != 2 {
		t.Fatalf("distinct oversized keys mishandled: decoded=%v stats=%+v", decoded, stats2)
	}
}

// TestScrubJSONValuePermitsValidReplacementRuneAndBoundsOriginalRaw covers P2-1 & P2-2.
func TestScrubJSONValuePermitsValidReplacementRuneAndBoundsOriginalRaw(t *testing.T) {
	// Legitimate U+FFFD (literal UTF-8 and \ufffd) must be preserved, not discarded.
	validFFFD := []byte(`{"literal":"ok ` + "\uFFFD" + ` end","escaped":"ok \ufffd end","pair":"\ud83d\ude00"}`)
	output, stats := ScrubJSONValue(validFFFD)
	if stats.OmittedFields != 0 {
		t.Fatalf("valid U+FFFD was omitted: stats=%+v output=%s", stats, output)
	}
	var decoded map[string]any
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded["literal"] != "ok \uFFFD end" || decoded["escaped"] != "ok \uFFFD end" || decoded["pair"] != "😀" {
		t.Fatalf("decoded = %#v, want valid U+FFFD and surrogate pair preserved", decoded)
	}

	// Heavy \u0061 escaping whose raw JSON field exceeds 16 KiB even though decoded string is < 3 KiB.
	escapedField := `{"heavy":"` + strings.Repeat(`\u0061`, (MaxStructuredFieldBytes/6)+10) + `","ok":"yes"}`
	outHeavy, statsHeavy := ScrubJSONValue([]byte(escapedField))
	var decHeavy map[string]any
	if err := json.Unmarshal(outHeavy, &decHeavy); err != nil {
		t.Fatalf("Unmarshal(heavy) error = %v", err)
	}
	if decHeavy["heavy"] != OmittedFieldPlaceholder || decHeavy["ok"] != "yes" || statsHeavy.OmittedFields != 1 {
		t.Fatalf("heavy escaped field not omitted on raw size: %v stats=%+v", decHeavy, statsHeavy)
	}

	// Nested object > 16 KiB raw whose child is a sensitive key shortened to placeholder must still be omitted.
	bigNested := `{"nested":{"token":"` + strings.Repeat("z", MaxStructuredFieldBytes+100) + `"},"ok":"yes"}`
	outNested, statsNested := ScrubJSONValue([]byte(bigNested))
	var decNested map[string]any
	if err := json.Unmarshal(outNested, &decNested); err != nil {
		t.Fatalf("Unmarshal(nested) error = %v", err)
	}
	if decNested["nested"] != OmittedFieldPlaceholder || decNested["ok"] != "yes" || statsNested.OmittedFields != 1 {
		t.Fatalf("oversized nested object survived via redaction shortening: %v stats=%+v", decNested, statsNested)
	}

	// Unbounded root key (>16 KiB) must be omitted.
	bigKey := strings.Repeat("k", MaxStructuredFieldBytes+10)
	outBigKey, statsBigKey := ScrubJSONValue([]byte(`{"` + bigKey + `":"v","ok":"yes"}`))
	var decBigKey map[string]any
	if err := json.Unmarshal(outBigKey, &decBigKey); err != nil {
		t.Fatalf("Unmarshal(bigKey) error = %v", err)
	}
	if _, exists := decBigKey[bigKey]; exists || decBigKey["ok"] != "yes" || statsBigKey.OmittedFields != 1 {
		t.Fatalf("oversized root key was not omitted: stats=%+v", statsBigKey)
	}

	// HTML escaping of '<', '>', '&' expands 1 byte to 6 bytes in encoding/json.
	htmlExpanded := `{"html":"` + strings.Repeat("<", (MaxStructuredFieldBytes/6)+10) + `","ok":"yes"}`
	outHTML, statsHTML := ScrubJSONValue([]byte(htmlExpanded))
	var decHTML map[string]any
	if err := json.Unmarshal(outHTML, &decHTML); err != nil {
		t.Fatalf("Unmarshal(html) error = %v", err)
	}
	if decHTML["html"] != OmittedFieldPlaceholder || statsHTML.OmittedFields != 1 {
		t.Fatalf("HTML-expanded string not bounded: %v stats=%+v", decHTML, statsHTML)
	}

	// ScrubStructuredPayload bounds the entire payload directly (non-envelope).
	bigPayload := `{"a":"` + strings.Repeat("a", 9000) + `","b":"` + strings.Repeat("b", 9000) + `"}`
	outPayload, statsPayload := ScrubStructuredPayload([]byte(bigPayload))
	var placeholder string
	if err := json.Unmarshal(outPayload, &placeholder); err != nil || placeholder != OmittedFieldPlaceholder || statsPayload.OmittedFields != 1 {
		t.Fatalf("ScrubStructuredPayload(oversized) = %s stats=%+v, want omitted placeholder", outPayload, statsPayload)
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
