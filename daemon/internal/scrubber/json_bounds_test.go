package scrubber_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestEnvelopeOmitsOnlyTheFieldOverTheSizeBound(t *testing.T) {
	t.Parallel()
	const bound = scrubber.MaxStructuredFieldBytes
	long := strings.Repeat("x", bound+1)
	cases := []struct {
		name string
		// member is one oversized object member; want is its surviving value,
		// or nil when the whole member is dropped.
		member string
		want   any
		fields int
	}{
		{"string", `"f":"` + long + `"`, omitted, 1},
		{"number", `"f":` + strings.Repeat("7", bound+1), omitted, 1},
		{"raw size of escapes", `"f":"` + strings.Repeat(`\u0061`, bound/6+10) + `"`, omitted, 1},
		{"re-encoded size of HTML", `"f":"` + strings.Repeat("<", bound/6+10) + `"`, omitted, 1},
		{"sensitive key over an oversized value", `"token":{"v":"` + long + `"}`, omitted, 1},
		{"key", `"` + long + `":1`, nil, 1},
		{"two keys differing only past the bound", `"` + long + `A":1,"` + long + `B":2`, nil, 2},
		{"deep member under an oversized key", `"` + long + `":` + strings.Repeat("[", 200) + strings.Repeat("]", 200), nil, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, stats := scrubEnvelope(t, nil, `{`+tc.member+`,"ok":"yes"}`)
			want := map[string]any{"ok": "yes"}
			if tc.want != nil {
				key, _, _ := strings.Cut(tc.member[1:], `"`)
				want[key] = tc.want
			}
			if !reflect.DeepEqual(got, want) || stats.OmittedFields != tc.fields {
				t.Fatalf("got %.200v %+v", got, stats)
			}
		})
	}
}

func TestEnvelopeKeepsLargeContainersOfSmallFields(t *testing.T) {
	t.Parallel()
	item := `"` + strings.Repeat("z", 100) + `"`
	got, stats := scrubEnvelope(t, nil, `{"items":[`+strings.Repeat(item+",", 199)+item+`]}`)
	if items, _ := got["items"].([]any); len(items) != 200 || stats != (scrubber.ScrubStats{}) {
		t.Fatalf("got %d items %+v", len(items), stats)
	}
}
