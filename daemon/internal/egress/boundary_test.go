package egress_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

const awsKey = "AKIAIOSFODNN7EXAMPLE"

func newBoundary(t *testing.T, credentials ...string) *egress.Boundary {
	t.Helper()
	boundary := egress.New(scrubber.NewRegistry())
	if err := boundary.Register(credentials); err != nil {
		t.Fatalf("register: %v", err)
	}
	return boundary
}

func TestStructuredPayloadRedactsNestedSecretsAndOmitsOversizedContent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload string
		want    string
		stats   scrubber.ScrubStats
	}{
		{
			name:    "nested secret with an empty registry",
			payload: `{"tool":{"out":["key ` + awsKey + `"]},"ok":true}`,
			want:    `{"ok":true,"tool":{"out":["key [REDACTED:AWS_ACCESS_KEY]"]}}`,
			stats:   scrubber.ScrubStats{RedactedCount: 1},
		},
		{
			name:    "oversized content",
			payload: `{"a":"` + strings.Repeat("a", 9000) + `","b":"` + strings.Repeat("b", 9000) + `"}`,
			want:    `"` + scrubber.OmittedFieldPlaceholder + `"`,
			stats:   scrubber.ScrubStats{OmittedFields: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, stats, err := newBoundary(t).StructuredPayload([]byte(tc.payload))
			if err != nil {
				t.Fatalf("StructuredPayload: %v", err)
			}
			if !json.Valid(got) || string(got) != tc.want || stats != tc.stats {
				t.Fatalf("got %s %+v, want %s %+v", got, stats, tc.want, tc.stats)
			}
		})
	}
}

func TestTextRedactsARegisteredCredential(t *testing.T) {
	t.Parallel()
	got, stats, err := newBoundary(t, "team-credential-value-123").Text([]byte("using team-credential-value-123\n"))
	if err != nil {
		t.Fatalf("Text: %v", err)
	}
	if string(got) != "using [REDACTED:TEAM_CREDENTIAL]\n" || stats.RedactedCount != 1 {
		t.Fatalf("got %q %+v", got, stats)
	}
}

func TestMissingBoundaryOrStreamFailsClosed(t *testing.T) {
	t.Parallel()
	var boundary *egress.Boundary
	var stream *egress.Stream
	raw := []byte(`{"key":"` + awsKey + `"}`)
	calls := map[string]func() ([]byte, error){
		"New(nil).Text": func() ([]byte, error) { out, _, err := egress.New(nil).Text(raw); return out, err },
		"Register":      func() ([]byte, error) { return nil, boundary.Register([]string{"value"}) },
		"StructuredPayload": func() ([]byte, error) {
			out, _, err := boundary.StructuredPayload(raw)
			return out, err
		},
		"Envelope":  func() ([]byte, error) { out, _, err := boundary.Envelope(raw); return out, err },
		"Text":      func() ([]byte, error) { out, _, err := boundary.Text(raw); return out, err },
		"NewStream": func() ([]byte, error) { _, err := boundary.NewStream(); return nil, err },
		"Delta":     func() ([]byte, error) { out, _, err := stream.Delta(raw); return out, err },
		"Close":     func() ([]byte, error) { out, _, err := stream.Close(false); return out, err },
	}
	for name, call := range calls {
		if out, err := call(); !errors.Is(err, egress.ErrUnavailable) || out != nil {
			t.Errorf("%s = %q, %v, want no bytes and ErrUnavailable", name, out, err)
		}
	}
}
