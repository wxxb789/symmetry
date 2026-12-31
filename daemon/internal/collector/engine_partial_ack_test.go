package collector

import (
	"context"
	"testing"
)

func TestRevocationAfterPartialAckResumesAfterTheAcknowledgedPrefix(t *testing.T) {
	t.Parallel()
	fanOut := make([]line, 150)
	for i := range fanOut {
		fanOut[i] = user("m" + itoa(i+1))
	}
	for name, lines := range map[string][]any{
		"between records":                 userLines(150),
		"inside an over-100-turn record":  {fanOut},
		"inside a record after a partial": append(userLines(60), fanOut[60:]),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ref := newSource(t, "s", lines...)
			r := newRig(t, ref)
			r.uploader.fail = func(n int, _ EncodedBatch) error {
				if n == 2 {
					return rejected409
				}
				return nil
			}
			if err := r.engine().Sync(context.Background()); err == nil {
				t.Fatal("second batch must fail")
			}
			firstTurns := len(turnsOf(t, r.uploader.acked))
			// The rejected batch is blocked; an explicit flush re-verifies it.
			r.auth.rebind("team/new")
			r.uploader.fail = nil
			if err := r.engine().Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			if cursor, _ := r.cursor(ref.SourceID); cursor.LastTurnSeq != firstTurns {
				t.Fatalf("reconciled LastTurnSeq = %d, want %d", cursor.LastTurnSeq, firstTurns)
			}
			r.sync()

			turns := turnsOf(t, r.uploader.acked)
			if len(turns) != 150 {
				t.Fatalf("uploaded %d turns, want each of 150 once", len(turns))
			}
			for i, turn := range turns {
				if turn.TurnSeq != i+1 || turn.ContentText != "m"+itoa(i+1) {
					t.Fatalf("turn %d = seq %d %q", i+1, turn.TurnSeq, turn.ContentText)
				}
			}
			last := r.uploader.acked[len(r.uploader.acked)-1]
			if got := request(t, last).Sessions[0].RepositorySlug; got != "team/new" {
				t.Fatalf("remainder uploaded under %q", got)
			}
		})
	}
}

func TestPartialWatermarkAdvancesOnlyOnParserBoundDigests(t *testing.T) {
	t.Parallel()
	turns := []CollectedTurn{{TurnSeq: 1}, {TurnSeq: 2}}
	batches := []EncodedBatch{{FirstTurnSeq: 1, LastTurnSeq: 1}, {FirstTurnSeq: 2, LastTurnSeq: 2}}
	for name, tc := range map[string]struct {
		prefix, tail string
		want         int64
	}{
		"bound digests": {"prefix", "tail", 10},
		"no digests":    {"", "", 0},
		"prefix only":   {"prefix", "", 0},
	} {
		marks := []turnSourceMark{{offsetEnd: 10, prefixSHA: tc.prefix, tailSHA: tc.tail}, {offsetEnd: 20}}
		next := SourceCursor{IncarnationState: IncarnationState{CommittedOffset: 20}}
		got, err := computeBatchWatermarks(SourceCursor{}, next, turns, marks, batches, nil, SourceRef{}, identityScrubber{})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Offset != tc.want || got[0].HasOffset != (tc.want != 0) || got[0].PrefixSHA != map[bool]string{true: tc.prefix}[tc.want != 0] {
			t.Errorf("%s: watermark %+v", name, got[0])
		}
	}
}
