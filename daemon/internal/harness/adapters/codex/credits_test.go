package codex

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// A carried-over fallback flushed before a later page's ordinary drafts must
// leave a published-event credit in the final continuation so a canonical
// mirror in a subsequent poll is suppressed exactly once.
func TestCarriedFallbackCreditSuppressesLaterCanonicalMirror(t *testing.T) {
	path := t.TempDir() + "/codex-carried-credit.jsonl"
	lines := make([]string, 0, 2052)
	lines = append(lines,
		`{"timestamp":"2026-09-07T20:00:00Z","type":"session_meta","payload":{"id":"codex-credit"}}`,
		`{"timestamp":"2026-09-07T20:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T20:00:01Z","type":"ignored_noise"}`)
	}
	lines = append(lines,
		`{"timestamp":"2026-09-07T20:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"carried-x"}}`,
		`{"timestamp":"2026-09-07T20:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"page2","content":[{"type":"output_text","text":"page2-canonical"}]}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-credit")

	page1 := parseProvider(t, Collector(), ref, collector.SourceCursor{SourceID: ref.SourceID})
	if !page1.More || len(page1.Turns) != 0 {
		t.Fatalf("page 1 = more:%v turns:%d", page1.More, len(page1.Turns))
	}
	page2 := parseProvider(t, Collector(), ref, advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, page1))
	if len(page2.Turns) != 2 || page2.Turns[0].Content != "carried-x" || page2.Turns[1].Content != "page2-canonical" {
		t.Fatalf("page 2 turns = %+v", page2.Turns)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T20:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"mirror","content":[{"type":"output_text","text":"carried-x"}]}}`+"\n",
	)
	page3 := parseProvider(t, Collector(), ref, advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, page2))
	if len(page3.Turns) != 0 {
		t.Fatalf("later canonical mirror re-emitted a published carried fallback: %+v", page3.Turns)
	}
}
