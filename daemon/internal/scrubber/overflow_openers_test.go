package scrubber_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestOpenersAcrossAnOversizedBoundaryAreStillWithheld(t *testing.T) {
	t.Parallel()
	const secret = "BOUNDARY_SECRET"
	const userinfo = "://user:" + secret + "@host.example/path SAFE"
	const keyBody = "\n" + secret + "\n" + rsaEnd + " SAFE"
	token := "sk-ant-" + overflow

	type boundary struct {
		name string
		// credential, when set, is registered: a span that closes exactly there.
		credential string
		chunks     []string
	}
	var cases []boundary
	for _, cut := range []int{1, 3, 5, 8, 9} {
		head, tail := rsaBegin[:cut], rsaBegin[cut:]+secret+"\n"+rsaEnd+" SAFE"
		closed := "cred-" + overflow + head
		cases = append(cases,
			boundary{name: fmt.Sprintf("PEM opener cut at %d after a token", cut), chunks: []string{token + head, tail}},
			boundary{name: fmt.Sprintf("PEM opener cut at %d after a credential", cut), credential: closed, chunks: []string{closed, tail}},
		)
	}
	// A credential still open when the opener starts and closed by the next chunk.
	closesMidOpener := "cred-" + overflow + "-----BEG"
	schemeAtEnd := "cred-" + overflow + " https"
	punctuated := "cred-" + overflow + " +https"
	digitsBefore := "cred-" + overflow + " s" + strings.Repeat("9", 64)
	digitsAfter := "cred-" + overflow + " a"
	cases = append(cases,
		boundary{name: "PEM header cut inside its label", chunks: []string{token + "-----BEGIN RSA", " PRIVATE KEY-----" + keyBody}},
		boundary{name: "credential ending inside a PEM opener", credential: closesMidOpener,
			chunks: []string{closesMidOpener[:len(closesMidOpener)-1], "GIN RSA PRIVATE KEY-----" + keyBody}},
		boundary{name: "PEM opener inside withheld bytes", chunks: []string{token, "more" + rsaBegin + secret + "\n" + rsaEnd + " SAFE"}},
		boundary{name: "URI inside withheld bytes", chunks: []string{token, "https://user:pass;" + secret + "@host.example/p SAFE"}},
		boundary{name: "scheme closing the span", credential: schemeAtEnd, chunks: []string{schemeAtEnd, userinfo}},
		boundary{name: "scheme closing the span one byte late", credential: schemeAtEnd,
			chunks: []string{schemeAtEnd[:len(schemeAtEnd)-1], "s" + userinfo}},
		boundary{name: "punctuated scheme closing the span", credential: punctuated, chunks: []string{punctuated, userinfo}},
		boundary{name: "long scheme before the boundary", credential: digitsBefore, chunks: []string{digitsBefore, userinfo}},
		boundary{name: "long scheme past the probe bound", credential: digitsAfter,
			chunks: []string{digitsAfter, strings.Repeat("7", scrubber.MaxStreamCandidateBytes+64) + userinfo}},
		boundary{name: "scheme alone past the candidate bound", chunks: []string{"a" + strings.Repeat("8", scrubber.MaxStreamCandidateBytes+64), userinfo}},
	)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var credentials []string
			if tc.credential != "" {
				credentials = []string{tc.credential}
			}
			got, _ := feed(scrubber.NewStreamScrubber(registryOf(t, credentials...)), tc.chunks...)
			if strings.Contains(got, secret) || !strings.HasPrefix(got, withheld) || !strings.HasSuffix(got, " SAFE") {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestDisprovenOpenerEmitsEveryHeldByte(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, scheme, after string }{
		{"separator that never completes", "https", ": not a uri SAFE"},
		{"long scheme run within the bound", "a", strings.Repeat("4", 100) + " SAFE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			credential := "cred-" + overflow + " " + tc.scheme
			stream := scrubber.NewStreamScrubber(registryOf(t, credential))
			got, _ := feed(stream, credential, tc.after)
			if want := withheld + tc.after; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestProbePastTheBoundCommitsToWithholding(t *testing.T) {
	t.Parallel()
	credential := "cred-" + overflow + " a"
	stream := scrubber.NewStreamScrubber(registryOf(t, credential))
	got, _ := feed(stream, credential, strings.Repeat("4", scrubber.MaxStreamCandidateBytes+64)+" SAFE")
	if want := withheld + " SAFE"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPendingBytesCountsProbedBytes(t *testing.T) {
	t.Parallel()
	credential := "cred-" + overflow + " https"
	stream := scrubber.NewStreamScrubber(registryOf(t, credential))
	stream.Feed([]byte(credential))
	if out, _ := stream.Feed([]byte(":/")); len(out) != 0 || stream.PendingBytes() != 2 {
		t.Fatalf("Feed = %q with %d pending, want 2 held", out, stream.PendingBytes())
	}
	if out, _ := stream.Feed([]byte(" safe ")); string(out) != ":/ safe " || stream.PendingBytes() != 0 {
		t.Fatalf("Feed = %q with %d pending", out, stream.PendingBytes())
	}
}
