package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-R8b: After 512 published fallbacks, appending unmatched #513 followed by
// an unrelated canonical response_item (with no turn boundary) MUST terminate
// the record loop at the fence: 0 turns emitted, cursor stays before #513, and
// NO post-fence canonical record or decoder state leaks before the fence.
func TestCodexUnresolvedOverflowFenceDoesNotExecuteSuffixRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r8-fence-break.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r8-break"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-fence","model":"model-A"}}`,
	)
	for i := 1; i <= maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"pf-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r8-break")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Append unmatched #513 + an unrelated canonical response_item (no boundary).
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"pf-513-unmatched"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"post-fence-canon","content":[{"type":"output_text","text":"post-fence-canonical"}]}}`+"\n",
	)

	poll2 := parseProvider(t, Codex{}, ref, cur1)
	if len(poll2.Turns) != 0 {
		t.Fatalf("poll 2 leaked post-fence turns: %#v", poll2.Turns)
	}
	if poll2.Unsupported != 1 {
		t.Fatalf("poll 2 Unsupported = %d, want 1", poll2.Unsupported)
	}
	if poll2.NextOffset != cur1.CommittedOffset {
		t.Fatalf("poll 2 NextOffset = %d, want %d (before #513)", poll2.NextOffset, cur1.CommittedOffset)
	}

	// Verify decoder state did NOT absorb post-fence-canonical's canonical credit.
	var cont2 codexContinuation
	if err := json.Unmarshal(poll2.Continuation, &cont2); err != nil {
		t.Fatal(err)
	}
	leakedKey := codexMirrorKey(cont2.TurnKey, "assistant", "post-fence-canonical")
	if cont2.Messages != nil && cont2.Messages.Values[leakedKey].Canonical != 0 {
		t.Fatalf("post-fence canonical credit leaked into pre-fence checkpoint: %+v", cont2.Messages.Values[leakedKey])
	}

	// Retry poll with same fenced cursor MUST still emit 0 turns.
	cur2 := advanceCursor(ref, cur1, poll2)
	poll3 := parseProvider(t, Codex{}, ref, cur2)
	if len(poll3.Turns) != 0 || poll3.NextOffset != cur1.CommittedOffset {
		t.Fatalf("retry poll emitted turns or moved cursor: turns=%d offset=%d want 0/%d", len(poll3.Turns), poll3.NextOffset, cur1.CommittedOffset)
	}

	// Append a distinct turn boundary -> both #513 and post-fence-canonical emit exactly once.
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-after","model":"model-B"}}`+"\n",
	)
	poll4 := parseProvider(t, Codex{}, ref, cur2)
	if len(poll4.Turns) != 2 {
		t.Fatalf("poll 4 turns = %d, want 2 (#513 + post-fence-canonical)", len(poll4.Turns))
	}
	gotContents := map[string]int{}
	for _, turn := range poll4.Turns {
		gotContents[turn.Content]++
	}
	if gotContents["pf-513-unmatched"] != 1 || gotContents["post-fence-canonical"] != 1 {
		t.Fatalf("poll 4 contents = [%q, %q], want both pf-513-unmatched and post-fence-canonical once", poll4.Turns[0].Content, poll4.Turns[1].Content)
	}
}

// P1-R8c (case 1): With a full 512-proof ledger, two identical overflow events
// followed by ONE canonical mirror and a new-turn boundary MUST yield TWO turns
// (one paired canonical + one emitted fallback), never collapsing both events
// into the single canonical mirror.
func TestCodexOverflowDuplicateEventsOneCanonicalYieldsTwoTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r8-dup-overflow.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r8-dup"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-dup","model":"gpt-x"}}`,
	)
	for i := 1; i <= maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r8-dup")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Two identical overflow events + ONE canonical mirror + distinct new-turn marker.
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"repeated-text"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"agent_message","message":"repeated-text"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-rep-1","content":[{"type":"output_text","text":"repeated-text"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-next","model":"gpt-x"}}`+"\n",
	)
	poll2 := parseProvider(t, Codex{}, ref, cur1)
	if len(poll2.Turns) != 2 {
		t.Fatalf("poll 2 turns = %d, want 2 (1 fallback + 1 canonical for two events & one mirror): %#v", len(poll2.Turns), poll2.Turns)
	}
	for i, turn := range poll2.Turns {
		if turn.Content != "repeated-text" {
			t.Fatalf("turn[%d].Content = %q, want repeated-text", i, turn.Content)
		}
	}
}

// P1-R8c (case 2): With a full 512-proof ledger, `overflow event -> same-turn
// turn_context -> matching canonical` MUST yield ONE turn (the canonical), NEVER
// two (must not falsely treat same-turn turn_context as turn closure).
func TestCodexOverflowSameTurnContextThenMatchingCanonicalYieldsOneTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r8-same-turn.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r8-same"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-same","model":"gpt-x"}}`,
	)
	for i := 1; i <= maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r8-same")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Overflow event -> same-turn turn_context (SAME turn_id!) -> matching canonical.
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"mirror-same-turn"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-same","model":"gpt-x"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-same","content":[{"type":"output_text","text":"mirror-same-turn"}]}}`+"\n",
	)
	poll2 := parseProvider(t, Codex{}, ref, cur1)
	if len(poll2.Turns) != 0 || poll2.Unsupported != 1 || poll2.NextOffset != cur1.CommittedOffset {
		t.Fatalf("poll 2 must fence while turn remains open after same-turn turn_context: turns=%d unsup=%d off=%d want 0/1/%d",
			len(poll2.Turns), poll2.Unsupported, poll2.NextOffset, cur1.CommittedOffset)
	}
	// Once a distinct turn closes turn-same, ONLY the single canonical turn emits (zero duplicate).
	cur2 := advanceCursor(ref, cur1, poll2)
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-next","model":"gpt-x"}}`+"\n",
	)
	poll3 := parseProvider(t, Codex{}, ref, cur2)
	if len(poll3.Turns) != 1 {
		t.Fatalf("poll 3 turns = %d, want 1 (same-turn turn_context must not cause duplicate emission): %#v", len(poll3.Turns), poll3.Turns)
	}
	if poll3.Turns[0].NativeEntryID != "canon-same" || poll3.Turns[0].Content != "mirror-same-turn" {
		t.Fatalf("unexpected turn: %+v", poll3.Turns[0])
	}
}

// P2-R8a: After 512 published proofs, appending #513 followed by 2,048 valid
// no-op records and then a distinct turn boundary (on page 2) MUST resolve
// across pages instead of staying permanently stuck before #513.
func TestCodexOverflowFenceResolvesBoundaryAcrossScanPages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r8-cross-page.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r8-xpage"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-page1","model":"gpt-x"}}`,
	)
	for i := 1; i <= maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r8-xpage")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Append #513 + 2,048 valid no-op records + distinct turn boundary + new turn message.
	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"cross-page-513"}}` + "\n")
	for range 2048 {
		sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n")
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-page2","model":"gpt-y"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"after-xpage","content":[{"type":"output_text","text":"after-cross-page"}]}}` + "\n")
	appendSession(t, path, sb.String())

	var emitted []collector.TurnDraft
	for range 4 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}

	if len(emitted) != 2 {
		t.Fatalf("emitted turns across pages = %d, want 2: %#v", len(emitted), emitted)
	}
	if emitted[0].Content != "cross-page-513" || emitted[1].Content != "after-cross-page" {
		t.Fatalf("emitted contents = [%q, %q], want [cross-page-513, after-cross-page]", emitted[0].Content, emitted[1].Content)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("final offset = %d, want EOF %d", cur.CommittedOffset, info.Size())
	}
}

// P3-R8a: pendingFallbackEvent continuation JSON MUST NOT serialize the
// obsolete per-event end-offset / prefix-digest / tail-digest fields ("eo",
// "p", "t"), keeping only start offset + record hash for reconstruction.
func TestCodexPendingFallbackEventOmitsObsoleteCheckpointDigests(t *testing.T) {
	ev := pendingFallbackEvent{
		Key:          "k1",
		Offset:       128,
		RecordSHA256: strings.Repeat("a", 64),
		TurnKey:      "tk1",
		ModelOffset:  64,
		HasModel:     true,
		Foreign:      false,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, obsolete := range []string{"eo", "p", "t"} {
		if _, exists := fields[obsolete]; exists {
			t.Fatalf("obsolete field %q still serialized in pendingFallbackEvent: %s", obsolete, string(raw))
		}
	}
}
