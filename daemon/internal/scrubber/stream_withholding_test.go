package scrubber_test

import (
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestShutdownFlushWithholdsAnOpenCandidate(t *testing.T) {
	t.Parallel()
	const credential = "OPAQUE-TEAM-SECRET-PREFIX-99887766"
	cases := map[string]string{
		"URI authority":           "https://deploy:SuperSecretPass",
		"exact credential prefix": credential[:18],
		"PEM block":               "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA",
	}
	for name, open := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stream := scrubber.NewStreamScrubber(registryOf(t, credential))
			emitted, _ := stream.Feed([]byte("see " + open))
			if string(emitted) != "see " || stream.PendingBytes() != len(open) {
				t.Fatalf("Feed = %q with %d pending, want the candidate held", emitted, stream.PendingBytes())
			}
			tail, stats := stream.FlushOnShutdown()
			if string(tail) != withheld || stats.WithheldSpans != 1 {
				t.Fatalf("FlushOnShutdown = %q %+v", tail, stats)
			}
		})
	}
}

func TestOversizedCandidateBecomesOnePlaceholderAndScanningResumesAtItsEnd(t *testing.T) {
	t.Parallel()
	// Punctuation inside an exact credential must not be taken for its end.
	punctuated := "Cred" + strings.Repeat("a!Z9 ", 1600)
	alpha, beta := overflow+"ALPHA-TAIL SECRET", overflow+"BETA-TAIL SECRET"
	cases := []struct {
		name, secret string
		credentials  []string
	}{
		{"token", "sk-ant-" + overflow + overflow, nil},
		{"punctuated credential", punctuated, []string{punctuated}},
		{"first of two credentials sharing a prefix", alpha, []string{alpha, beta}},
		{"second of two credentials sharing a prefix", beta, []string{alpha, beta}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registry := registryOf(t, tc.credentials...)
			text := "pre " + tc.secret + "\nok"
			for _, size := range []int{137, len(text)} {
				got, stats := feed(scrubber.NewStreamScrubber(registry), chunked(text, size)...)
				if want := "pre " + withheld + "\nok"; got != want || stats.WithheldSpans != 1 {
					t.Fatalf("chunk size %d: got %q %+v, want %q", size, got, stats, want)
				}
			}
		})
	}
}
