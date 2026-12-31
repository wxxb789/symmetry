package collector

import (
	"testing"
	"time"
)

func build(t testing.TB, ref SourceRef, cursor SourceCursor, delta ParseDelta, scrubber Scrubber) ([]CollectedTurn, IncarnationState, []QuarantineReceipt) {
	t.Helper()
	turns, _, state, receipts, err := buildTurnsWithWatermarks(ref, cursor, delta, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	return turns, state, receipts
}

func drafts(contents ...string) []TurnDraft {
	out := make([]TurnDraft, len(contents))
	for i, content := range contents {
		out[i] = TurnDraft{Role: RoleUser, Content: content}
	}
	return out
}

func TestTurnSequenceContinuesUntilTheSourceIsRewritten(t *testing.T) {
	t.Parallel()
	cursor := SourceCursor{IncarnationState: IncarnationState{IncarnationSeq: 2, LastTurnSeq: 5}}
	for name, tc := range map[string]struct {
		delta            ParseDelta
		incarnation, seq int
	}{
		"append":                  {ParseDelta{IncarnationSeq: 2}, 2, 6},
		"rewrite":                 {ParseDelta{Rewritten: true}, 3, 1},
		"rewrite seen by scanner": {ParseDelta{Rewritten: true, IncarnationSeq: 3}, 3, 1},
	} {
		tc.delta.Turns = drafts("a", "b")
		turns, state, _ := build(t, SourceRef{}, cursor, tc.delta, identityScrubber{})
		if turns[0].IncarnationSeq != tc.incarnation || turns[0].TurnSeq != tc.seq || turns[1].TurnSeq != tc.seq+1 ||
			state.IncarnationSeq != tc.incarnation || state.LastTurnSeq != tc.seq+1 {
			t.Errorf("%s: turns %d/%d state %+v", name, turns[0].IncarnationSeq, turns[0].TurnSeq, state)
		}
	}
}

func TestUnusableTimestampsFallBackReplayStably(t *testing.T) {
	t.Parallel()
	bad := time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		draft, fallback, modified, want time.Time
	}{
		"native":          {draft: testTime, want: testTime},
		"session start":   {fallback: testTime, want: testTime},
		"file time":       {draft: bad, fallback: bad, modified: testTime, want: testTime},
		"nothing usable":  {draft: bad, modified: bad, want: time.Unix(0, 0).UTC()},
		"zero everything": {want: time.Unix(0, 0).UTC()},
	} {
		delta := ParseDelta{FallbackTime: tc.fallback, Turns: []TurnDraft{{Role: RoleUser, Content: "x", OccurredAt: tc.draft}}}
		turns, _, _ := build(t, SourceRef{ModifiedAt: tc.modified}, SourceCursor{}, delta, identityScrubber{})
		if !turns[0].OccurredAt.Equal(tc.want) {
			t.Errorf("%s: %v", name, turns[0].OccurredAt)
		}
		if _, err := EncodeIngestBatch(testSource(), 1, turns); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
