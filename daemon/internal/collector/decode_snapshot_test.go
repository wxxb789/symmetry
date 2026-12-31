package collector

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

type generation struct{ rows []SnapshotRow }

func (g generation) OpenGeneration(context.Context, SourceRef, SourceCursor) (SnapshotGeneration, error) {
	return g, nil
}
func (g generation) Rows(context.Context) ([]SnapshotRow, error) { return g.rows, nil }
func (generation) PageRows() int                                 { return 1 }
func (generation) PageBytes() int64                              { return 0 }
func (generation) Session() *CollectedSession                    { return nil }
func (generation) FileID() string                                { return "db" }
func (generation) Prunable() bool                                { return true }
func (generation) Close() error                                  { return nil }

// Continuation is the newest version among the rows it is told are committed.
func (generation) Continuation(committed []SnapshotRow) json.RawMessage {
	newest := ""
	for _, row := range committed {
		newest = max(newest, row.Version)
	}
	return json.RawMessage(`"` + newest + `"`)
}

func snapshotRow(id, version string) SnapshotRow {
	return SnapshotRow{ID: id, Version: version, Line: []byte(`{"role":"user","content":"` + id + version + `"}`)}
}

func TestSnapshotWatermarkNeverPassesAnUncommittedRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	unchanged := snapshotRow("newest", "9")
	source := generation{rows: []SnapshotRow{unchanged, snapshotRow("b", "2"), snapshotRow("a", "1")}}
	cursor := SourceCursor{RowDigests: map[string]RowDigest{snapshotRowKey("newest"): {Digest: hashHex(unchanged.Line)}}}
	for _, want := range []struct {
		turn, watermark string
		more            bool
	}{{"a1", `"1"`, true}, {"b2", `"9"`, false}} {
		delta, err := DecodeSnapshotSource(ctx, SourceRef{}, cursor, source, lineDecoder{})
		if err != nil {
			t.Fatal(err)
		}
		if len(delta.Turns) != 1 || delta.Turns[0].Content != want.turn || delta.More != want.more ||
			string(delta.Continuation) != want.watermark {
			t.Fatalf("turns %+v watermark %s more %v", delta.Turns, delta.Continuation, delta.More)
		}
		cursor.RowDigests = delta.RowDigests
	}
	full := SourceCursor{RowDigests: ledger(maxSnapshotRowBudget)}
	if _, err := DecodeSnapshotSource(ctx, SourceRef{}, full, source, lineDecoder{}); !errors.Is(err, ErrSnapshotBudgetExceeded) {
		t.Fatalf("cumulative rows over budget: %v", err)
	}
}
