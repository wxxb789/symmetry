package scrubber_test

import (
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

// While a span is withheld, each open detector keeps its own end boundary.
func TestWithheldSpanWaitsForEveryOpenDetector(t *testing.T) {
	t.Parallel()
	exact := "EXACT_OVERLAP_CRED_" + strings.Repeat("Q", 40)
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{
			name:   "semicolon in userinfo before @",
			chunks: []string{"https://user:" + overflow, ";secret@db.example.test/app; ok"},
			want:   withheld + "; ok",
		},
		{
			name:   "PEM block outlives an exact credential",
			chunks: []string{rsaBegin + overflow + exact[:20], exact[20:] + "\nsecret\n" + rsaEnd + " ok"},
			want:   withheld + " ok",
		},
		{
			name:   "URI userinfo outlives an exact credential",
			chunks: []string{"https://user:" + overflow + exact[:20], exact[20:] + ";secret@host.example.test/db ok"},
			want:   withheld + " ok",
		},
		{
			name:   "outer URI path outlives an inner authority",
			chunks: []string{"https://u:p@outer.example.test/" + overflow + "http://inner:pass", "/secret ok"},
			want:   withheld + " ok",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stream := scrubber.NewStreamScrubber(registryOf(t, exact))
			if got, _ := feed(stream, tc.chunks...); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
