package scrubber_test

import (
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

const (
	withheld = scrubber.WithheldSpanPlaceholder
	omitted  = scrubber.OmittedFieldPlaceholder
	teamCred = "[REDACTED:TEAM_CREDENTIAL]"
	uriCred  = "[REDACTED:URI_USERINFO]"
)

// overflow is one byte run longer than the stream candidate bound.
var overflow = strings.Repeat("a", scrubber.MaxStreamCandidateBytes+64)

func registryOf(t *testing.T, values ...string) *scrubber.Registry {
	t.Helper()
	registry := scrubber.NewRegistry()
	if err := registry.Replace(values); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	return registry
}

// feed streams chunks and ends the stream, returning everything emitted.
func feed(stream *scrubber.StreamScrubber, chunks ...string) (string, scrubber.ScrubStats) {
	var out strings.Builder
	for _, chunk := range chunks {
		emitted, _ := stream.Feed([]byte(chunk))
		out.Write(emitted)
	}
	tail, _ := stream.FlushIncomplete()
	out.Write(tail)
	return out.String(), stream.Total()
}

func chunked(text string, size int) []string {
	var chunks []string
	for len(text) > size {
		chunks, text = append(chunks, text[:size]), text[size:]
	}
	return append(chunks, text)
}

// assertEverySplit streams text cut in two at every offset and byte by byte.
func assertEverySplit(t *testing.T, registry *scrubber.Registry, text, want string, wantStats scrubber.ScrubStats) {
	t.Helper()
	check := func(partition string, chunks ...string) {
		t.Helper()
		got, stats := feed(scrubber.NewStreamScrubber(registry), chunks...)
		if got != want || stats != wantStats {
			t.Fatalf("%s: got %q %+v, want %q %+v", partition, got, stats, want, wantStats)
		}
	}
	for offset := range len(text) + 1 {
		check("split at "+text[:offset], text[:offset], text[offset:])
	}
	check("byte by byte", chunked(text, 1)...)
}
