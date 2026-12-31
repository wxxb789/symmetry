package collector

import "testing"

func TestPollBudgetIsSharedByTheParserPagesOfOneSync(t *testing.T) {
	t.Parallel()
	// Records without turns advance page by page inside one Sync.
	ignored := jsonLine(t, line{})
	lines := make([]any, maxDeltaLines+100)
	for i := range lines {
		lines[i] = ignored
	}
	ref := newSource(t, "s", lines...)
	r := newRig(t, ref)
	r.sync(func(o *EngineOptions) { o.PollBytes = int64((maxDeltaLines + 10) * len(ignored)) })
	if cursor, _ := r.cursor(ref.SourceID); cursor.CommittedOffset != int64((maxDeltaLines+10)*len(ignored)) {
		t.Fatalf("read %d records", cursor.CommittedOffset/int64(len(ignored)))
	}
}

func TestOneSyncReadsAtMostThePollBudgetPerSource(t *testing.T) {
	t.Parallel()
	if got := NewPollBudget(0).Remaining(); got != 64<<20 {
		t.Fatalf("default poll budget = %d", got)
	}
	first := jsonLine(t, user("m1"))
	ref := newSource(t, "s", userLines(5)...)
	r := newRig(t, ref)
	engine := r.engine(func(o *EngineOptions) { o.PollBytes = int64(2*len(first) + 1) })
	for pass, want := range []int{2, 4, 5} {
		if err := engine.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if cursor, _ := r.cursor(ref.SourceID); cursor.LastTurnSeq != want {
			t.Fatalf("after pass %d: turn %d, want %d", pass+1, cursor.LastTurnSeq, want)
		}
	}
}
