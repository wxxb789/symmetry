package scrubber_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

const (
	rsaBegin = "-----BEGIN RSA PRIVATE KEY-----\n"
	rsaEnd   = "-----END RSA PRIVATE KEY-----"
)

func TestPEMBlockEndsOnlyAtItsOwnCompleteEndLabel(t *testing.T) {
	t.Parallel()
	unrelatedEnd := "\n-----END OPENSSH PRIVATE KEY-----\nstill secret\n"
	// The first chunk crosses the candidate bound in the middle of the footer.
	body := strings.Repeat("B", scrubber.MaxStreamCandidateBytes-len(rsaBegin)+5)
	midFooter := "pre " + rsaBegin + body + "\n" + rsaEnd[:12]
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{
			name:   "other END label in an oversized block, small chunks",
			chunks: chunked("pre "+rsaBegin+overflow+unrelatedEnd+rsaEnd+"\ntail", 61),
			want:   "pre " + withheld + "\ntail",
		},
		{
			name:   "footer partial at overflow",
			chunks: []string{midFooter, rsaEnd[12:] + "\ntail"},
			want:   "pre " + withheld + "\ntail",
		},
		{
			name:   "other END label before the footer in one buffer",
			chunks: []string{"pre " + rsaBegin + "BODY" + unrelatedEnd + rsaEnd + "\ntail"},
			want:   "pre [REDACTED:PEM_PRIVATE_KEY]\ntail",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, _ := feed(scrubber.NewStreamScrubber(nil), tc.chunks...); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRepeatedPEMHeadersOfOneLabelShareOneEndBoundary(t *testing.T) {
	t.Parallel()
	const begin, end = "-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----"
	// A BEGIN header's closing dashes followed by this text must not read as END.
	const falseEnd = "END PRIVATE KEY-----\n"
	open := begin + "\n" + overflow + "\n"
	headerAtOverflow := "cred-" + overflow + begin
	cases := []struct {
		name        string
		credentials []string
		chunks      []string
	}{
		{
			name:   "many headers closed by one END",
			chunks: []string{open, strings.Repeat(begin+"\nBODY\n", 40), end + " SAFE"},
		},
		{
			name:   "second header inside a withheld block",
			chunks: []string{open, begin + falseEnd + "SECRET\n" + end + " SAFE"},
		},
		{
			name:        "header completing exactly at overflow",
			credentials: []string{headerAtOverflow},
			chunks:      []string{headerAtOverflow, falseEnd + "SECRET\n" + end + " SAFE"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stream := scrubber.NewStreamScrubber(registryOf(t, tc.credentials...))
			if got, _ := feed(stream, tc.chunks...); got != withheld+" SAFE" {
				t.Fatalf("got %q, want %q", got, withheld+" SAFE")
			}
		})
	}
}

func TestTooManyOpenPEMLabelsStayWithheldUntilFlush(t *testing.T) {
	t.Parallel()
	var headers, footers strings.Builder
	for i := range 64 {
		fmt.Fprintf(&headers, "-----BEGIN K%02d PRIVATE KEY-----\nBODY\n", i)
		fmt.Fprintf(&footers, "-----END K%02d PRIVATE KEY-----\n", i)
	}
	stream := scrubber.NewStreamScrubber(nil)
	got, _ := feed(stream, "sk-ant-"+overflow, headers.String(), footers.String()+" TAIL")
	if got != withheld {
		t.Fatalf("got %q, want only %q", got, withheld)
	}
}
