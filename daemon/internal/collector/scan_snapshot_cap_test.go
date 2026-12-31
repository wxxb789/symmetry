package collector

import (
	"context"
	"errors"
	"testing"
)

func ledger(n int) map[string]RowDigest {
	out := make(map[string]RowDigest, n)
	for i := range n {
		out[snapshotRowKey("old"+itoa(i))] = RowDigest{Digest: "d"}
	}
	return out
}

func TestSnapshotRowLedgerIsCappedAfterPruning(t *testing.T) {
	t.Parallel()
	full := ledger(maxSnapshotRowBudget)
	cursor := SourceCursor{RowDigests: full}
	for name, tc := range map[string]struct {
		rows int
		cur  SourceCursor
		ok   bool
	}{
		"vanished rows are pruned first": {rows: 1, cur: cursor, ok: true},
		"an unfinished page cannot grow": {rows: maxSnapshotPageRows + 1, cur: cursor},
		"too many active rows":           {rows: maxSnapshotRowBudget + 1},
	} {
		path := jsonlFile(t, numbered(t, tc.rows))
		result, err := scanSnapshotVerified(context.Background(), path, "", "", tc.cur, rowIdentity)
		if tc.ok {
			if err != nil || len(result.RowDigests) != tc.rows {
				t.Errorf("%s: %d rows, %v", name, len(result.RowDigests), err)
			}
		} else if !errors.Is(err, ErrSnapshotBudgetExceeded) || result.RowDigests != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(full) != maxSnapshotRowBudget {
		t.Fatal("the committed ledger was evicted")
	}

	// Partial-batch watermarks apply the same pruning and cap.
	turns := []CollectedTurn{{TurnSeq: 1}, {TurnSeq: 2}}
	marks := []turnSourceMark{{rowKey: "new", rowDigest: "d"}, {rowKey: "new2", rowDigest: "d"}}
	batches := []EncodedBatch{{FirstTurnSeq: 1, LastTurnSeq: 1}, {FirstTurnSeq: 2, LastTurnSeq: 2}}
	next := SourceCursor{RowDigests: map[string]RowDigest{"new": {}, "new2": {}}}
	pruned := snapshotRowKey("old0")
	got, err := computeBatchWatermarks(cursor, next, turns, marks, batches, []string{pruned}, SourceRef{}, identityScrubber{})
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := got[0].RowDigests[pruned]; kept || got[0].RowDigests["new"].Digest != "d" || len(got[0].RowDigests) != maxSnapshotRowBudget {
		t.Fatalf("partial watermark rows: %d", len(got[0].RowDigests))
	}
	if _, err := computeBatchWatermarks(cursor, next, turns, marks, batches, nil, SourceRef{}, identityScrubber{}); !errors.Is(err, ErrSnapshotBudgetExceeded) {
		t.Fatalf("over-cap partial watermark: %v", err)
	}
}
