package codex_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

// A record over the poll budget (64 MiB by default) is read alone and its text
// truncated. Its event-only fallback publishes in that same scan, whether it ends
// the file or a successor already follows, and collection carries on.
func TestRecordOverPollBudgetIsTruncatedAndFlushed(t *testing.T) {
	t.Parallel()
	// Over the content cap, and so over the small budget set below as well.
	huge := event("assistant", "huge-"+strings.Repeat("z", 64<<10))
	smallBudget := func(options *collector.EngineOptions) { options.PollBytes = 4 << 10 }
	for name, followed := range map[string]bool{"at end of file": false, "before a successor": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lines := []string{meta, turnContext("t1", "gpt-x"), huge}
			if followed {
				lines = append(lines, canonical("assistant", "after", "after"))
			}
			root := t.TempDir()
			path := root + "/rollout.jsonl"
			adaptertest.Write(t, path, lines...)
			engine := adaptertest.NewEngine(t, codex.Collector(), root, smallBudget)
			engine.MustSync() // Stops before the oversized record.
			if len(engine.Turns) != 0 {
				t.Fatalf("read past the budget: %d turns", len(engine.Turns))
			}
			engine.MustSync()
			if len(engine.Turns) != 1 || !engine.Turns[0].ContentTruncated || !strings.HasPrefix(engine.Turns[0].ContentText, "huge-") {
				t.Fatalf("oversized scan uploaded %d turns", len(engine.Turns))
			}
			if !followed {
				adaptertest.Append(t, path, canonical("assistant", "after", "after"))
			}
			engine.MustSync()
			if got := engine.Contents()[1:]; !slices.Equal(got, []string{"after"}) {
				t.Fatalf("later records = %q", got)
			}
		})
	}
}
