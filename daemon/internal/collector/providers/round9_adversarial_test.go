package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-R9a (schedule 1): With 512 published proofs, replaying
// `event(X), canonical(seed-0), canonical(X), event(X), new turn`
// MUST emit exactly 2 turns for X (one paired canonical + one unmatched event),
// never letting 1 canonical cancel 2 events after freeing seed-0.
func TestCodexR9aSchedule1OneCanonicalNeverCancelsTwoEventsAfterSeedRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r9a-s1.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r9a-s1"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9a1","model":"gpt-x"}}`,
	)
	for i := 0; i < maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r9a-s1")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur := advanceCursor(ref, collector.SourceCursor{}, poll1)

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-seed-0","content":[{"type":"output_text","text":"seed-0"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-X","content":[{"type":"output_text","text":"X"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r9a1-next","model":"gpt-x"}}`+"\n",
	)
	poll2 := parseProvider(t, Codex{}, ref, cur)
	xCount := 0
	for _, turn := range poll2.Turns {
		if turn.Content == "X" {
			xCount++
		}
	}
	if xCount != 2 {
		t.Fatalf("P1-R9a schedule 1 emitted %d X turns, want 2: %#v", xCount, poll2.Turns)
	}
}

// P1-R9a (schedule 2): With 512 published proofs, replaying
// `event(unmatched), canonical(seed-0), event(X), canonical(X), event(fill), event(X), new turn`
// MUST emit exactly 2 turns for X (one paired canonical + one unmatched event),
// never letting an already-consumed canonical remain available in lookahead.
func TestCodexR9aSchedule2ConsumedPendingCanonicalNeverDoubleCancels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r9a-s2.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r9a-s2"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9a2","model":"gpt-x"}}`,
	)
	for i := 0; i < maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r9a-s2")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur := advanceCursor(ref, collector.SourceCursor{}, poll1)

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"unmatched"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-seed-0","content":[{"type":"output_text","text":"seed-0"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-X","content":[{"type":"output_text","text":"X"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:07Z","type":"event_msg","payload":{"type":"agent_message","message":"fill"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:08Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:09Z","type":"turn_context","payload":{"turn_id":"turn-r9a2-next","model":"gpt-x"}}`+"\n",
	)
	poll2 := parseProvider(t, Codex{}, ref, cur)
	xCount := 0
	for _, turn := range poll2.Turns {
		if turn.Content == "X" {
			xCount++
		}
	}
	if xCount != 2 {
		t.Fatalf("P1-R9a schedule 2 emitted %d X turns, want 2: %#v", xCount, poll2.Turns)
	}
}

// P1-R9b: After 512 published proofs, appending an overflow event + 2,047
// no-ops + its canonical on page 2 MUST NOT speculatively consume the overflow
// event past the persisted cursor. Truncating the unread suffix at the
// persisted cursor and appending a distinct turn boundary + later message MUST
// NEVER lose the overflow event.
func TestCodexR9bUnreadSuffixTruncationNeverLosesOverflowEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r9b.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r9b"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9b","model":"gpt-x"}}`,
	)
	for i := 0; i < maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r9b")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Append overflow event + 2,047 no-ops + canonical mirror on page 2.
	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"must-not-lose"}}` + "\n")
	for range 2047 {
		sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n")
	}
	// Add a second distinct overflow event before the canonical mirror so this
	// test specifically exercises an UNPAIRED overflow event across suffix
	// truncation (single-event immediate pairing is now resolved eagerly by P2-R11a).
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"agent_message","message":"other-unpaired"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-later","content":[{"type":"output_text","text":"must-not-lose"}]}}` + "\n")
	appendSession(t, path, sb.String())

	poll2 := parseProvider(t, Codex{}, ref, cur1)
	cur2 := advanceCursor(ref, cur1, poll2)
	// Cursor MUST NOT have speculatively advanced past the unemitted overflow event!
	if cur2.CommittedOffset != cur1.CommittedOffset {
		t.Fatalf("P1-R9b: poll 2 speculatively advanced cursor from %d to %d past unemitted overflow event", cur1.CommittedOffset, cur2.CommittedOffset)
	}

	// Now truncate ONLY unread suffix past cur2.CommittedOffset (preserving the
	// overflow event right after cur2) and replace the rest with a distinct
	// turn boundary + later message.
	overflowLine := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"must-not-lose"}}` + "\n"
	if err := os.Truncate(path, cur2.CommittedOffset+int64(len(overflowLine))); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r9b-next","model":"gpt-x"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:07Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"later-msg","content":[{"type":"output_text","text":"after-trunc"}]}}`+"\n",
	)

	var emitted []collector.TurnDraft
	cur := cur2
	for range 8 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	foundLost := false
	foundAfter := false
	for _, turn := range emitted {
		if turn.Content == "must-not-lose" {
			foundLost = true
		}
		if turn.Content == "after-trunc" {
			foundAfter = true
		}
	}
	if !foundLost || !foundAfter {
		t.Fatalf("P1-R9b: lost overflow event after unread suffix truncation: emitted=%#v", emitted)
	}
}

// P2-R9c: Page 1 defers 512 events without timestamps (with More=true); page 2
// begins with a timestamped, unmatched overflow event. Changing ONLY that
// unresolved overflow record's timestamp from 14:00:03Z to 14:00:04Z MUST NOT
// alter the earlier flushed turns' timestamps.
func TestCodexR9cUnresolvedOverflowRecordTimestampDoesNotAffectEarlierFlush(t *testing.T) {
	runOnce := func(overflowTS string) collector.ParseDelta {
		path := filepath.Join(t.TempDir(), "codex-r9c.jsonl")
		lines := make([]string, 0, 2100)
		lines = append(lines,
			`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r9c"}}`,
			`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9c","model":"gpt-x"}}`,
		)
		// 512 events without timestamps + enough no-ops so page 1 ends at 2,048
		// records with More=true (keeping all 512 in PendingQueue).
		for i := 0; i < maxMessageLedger; i++ {
			lines = append(lines, fmt.Sprintf(
				`{"type":"event_msg","payload":{"type":"agent_message","message":"no-ts-%03d"}}`,
				i,
			))
		}
		for range 2048 - 2 - maxMessageLedger {
			lines = append(lines, `{"type":"event_msg","payload":{"type":"token_count"}}`)
		}
		// Page 2 starts with a timestamped unmatched overflow event.
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":%q,"type":"event_msg","payload":{"type":"agent_message","message":"overflow-513"}}`,
			overflowTS,
		))
		writeSession(t, path, lines...)
		ref := refFor(path, "codex-r9c")

		poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
		if !poll1.More {
			t.Fatalf("expected page 1 More=true")
		}
		if len(poll1.Turns) != 0 {
			t.Fatalf("expected 0 turns on page 1 (all 512 deferred), got %d", len(poll1.Turns))
		}
		cur1 := advanceCursor(ref, collector.SourceCursor{}, poll1)
		return parseProvider(t, Codex{}, ref, cur1)
	}

	pollA := runOnce("2026-09-07T14:00:03Z")
	pollB := runOnce("2026-09-07T14:00:04Z")
	if len(pollA.Turns) != maxMessageLedger || len(pollB.Turns) != maxMessageLedger {
		t.Fatalf("flushed turns = (%d, %d), want (%d, %d)", len(pollA.Turns), len(pollB.Turns), maxMessageLedger, maxMessageLedger)
	}
	if !pollA.Turns[0].OccurredAt.Equal(pollB.Turns[0].OccurredAt) {
		t.Fatalf("P2-R9c: unresolved overflow timestamp leaked into pre-fence flush: A=%v B=%v",
			pollA.Turns[0].OccurredAt, pollB.Turns[0].OccurredAt)
	}
}

// P2-R9d: After 512 published proofs, appending 513 distinct overflow events,
// their 513 exact canonical mirrors, and a distinct turn boundary (all within
// one scan page) MUST drain cleanly without stalling and emit exactly 513
// canonical turns (zero duplicates, zero stalls).
func TestCodexR9d513OverflowEventsAnd513CanonicalsWithinOnePageDrainCleanly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r9d.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r9d"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9d","model":"gpt-x"}}`,
	)
	for i := 0; i < maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r9d")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Append 513 distinct overflow events + their 513 exact canonicals + distinct boundary.
	var sb strings.Builder
	for i := 1; i <= 513; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"ov-%03d"}}`+"\n",
			i,
		))
	}
	for i := 1; i <= 513; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-ov-%03d","content":[{"type":"output_text","text":"ov-%03d"}]}}`+"\n",
			i, i,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r9d-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	var emitted []collector.TurnDraft
	for range 8 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	if len(emitted) != 513 {
		t.Fatalf("P2-R9d: emitted turns = %d, want 513", len(emitted))
	}
	seen := make(map[string]int, 513)
	for _, turn := range emitted {
		seen[turn.Content]++
		if turn.NativeEntryID == "" {
			t.Fatalf("P2-R9d: expected canonical NativeEntryID for %q, got empty", turn.Content)
		}
	}
	for i := 1; i <= 513; i++ {
		key := fmt.Sprintf("ov-%03d", i)
		if seen[key] != 1 {
			t.Fatalf("P2-R9d: count[%s] = %d, want 1", key, seen[key])
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R9d: final offset = %d, want EOF %d", cur.CommittedOffset, info.Size())
	}
}

// P2-R9e: After 512 published proofs, appending 1 overflow event followed by
// `2,048 + 65,536` valid no-op records and a distinct turn boundary MUST make
// resumable bounded progress (More=true while probing) and drain cleanly to
// EOF without stalling at a fixed 65,536-record horizon.
func TestCodexR9eResumableResolutionProbeBeyond65536NoOpsDrainsCleanly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r9e.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-r9e"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9e","model":"gpt-x"}}`,
	)
	for i := 0; i < maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r9e")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	cur := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Append 1 overflow event + (2,048 + 65,536) valid no-ops + distinct boundary + post-boundary message.
	var sb strings.Builder
	sb.Grow((2048 + 65536 + 4) * 72)
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"beyond-65k"}}` + "\n")
	const noopLine = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	for range 2048 + 65536 {
		sb.WriteString(noopLine)
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r9e-next","model":"gpt-x"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"after-65k","content":[{"type":"output_text","text":"post-65k-msg"}]}}` + "\n")
	appendSession(t, path, sb.String())

	var emitted []collector.TurnDraft
	steps := 0
	for steps < 200 {
		steps++
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	if len(emitted) != 2 {
		t.Fatalf("P2-R9e: emitted turns = %d after %d steps, want 2: %#v", len(emitted), steps, emitted)
	}
	if emitted[0].Content != "beyond-65k" || emitted[1].Content != "post-65k-msg" {
		t.Fatalf("P2-R9e: emitted contents = [%q, %q], want [beyond-65k, post-65k-msg]", emitted[0].Content, emitted[1].Content)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R9e: final offset = %d, want EOF %d", cur.CommittedOffset, info.Size())
	}
}
