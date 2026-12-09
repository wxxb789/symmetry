package collector

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestScanJSONLIgnoresPartialTrailingRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	first := `{"n":1}` + "\n"
	if err := os.WriteFile(path, []byte(first+`{"n":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scan, err := ScanJSONL(ctx, path, SourceCursor{SourceID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Records) != 1 || string(scan.Records[0].Line) != `{"n":1}` {
		t.Fatalf("expected only the complete record, got %#v", scan.Records)
	}
	if scan.PartialBytes != int64(len(`{"n":2}`)) {
		t.Fatalf("partial bytes = %d", scan.PartialBytes)
	}
	cursor := cursorFromScan("source", scan, 1)
	if err := os.WriteFile(path, []byte(first+`{"n":2}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err = ScanJSONL(ctx, path, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Rewritten || scan.IncarnationSeq != 1 {
		t.Fatalf("append must stay in incarnation 1: %#v", scan)
	}
	if len(scan.Records) != 1 || string(scan.Records[0].Line) != `{"n":2}` {
		t.Fatalf("expected the completed record once, got %#v", scan.Records)
	}
	if scan.PartialBytes != 0 || scan.NextOffset != int64(len(first)+len(`{"n":2}`)+1) {
		t.Fatalf("unexpected offset: %#v", scan)
	}
}

func TestScanJSONLRewriteOpensNewIncarnation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	original := `{"n":1,"text":"alpha"}` + "\n" + `{"n":2,"text":"beta"}` + "\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scan, err := ScanJSONL(ctx, path, SourceCursor{SourceID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	cursor := cursorFromScan("source", scan, 2)

	rewritten := `{"n":1,"text":"gamma"}` + "\n"
	if err := os.WriteFile(path, []byte(rewritten), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err = ScanJSONL(ctx, path, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if !scan.Rewritten || scan.IncarnationSeq != 2 {
		t.Fatalf("expected incarnation 2 rewrite, got %#v", scan)
	}
	if len(scan.Records) != 1 || string(scan.Records[0].Line) != `{"n":1,"text":"gamma"}` {
		t.Fatalf("expected replay from offset zero, got %#v", scan.Records)
	}
}

func TestScanJSONLPrefixChangeSameSizeIsRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	first := `{"n":1,"text":"alpha"}` + "\n"
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scan, err := ScanJSONL(ctx, path, SourceCursor{SourceID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	cursor := cursorFromScan("source", scan, 1)
	replaced := `{"n":1,"text":"omega"}` + "\n"
	if len(replaced) != len(first) {
		t.Fatalf("fixture must keep the same size")
	}
	if err := os.WriteFile(path, []byte(replaced), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err = ScanJSONL(ctx, path, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if !scan.Rewritten || scan.IncarnationSeq != 2 {
		t.Fatalf("same-size prefix change must bump the incarnation: %#v", scan)
	}
}

func TestScanSnapshotDetectsMutableRowRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	rows := `{"id":"m1","data":{"text":"one"}}` + "\n" + `{"id":"m2","data":{"text":"two"}}` + "\n"
	if err := os.WriteFile(path, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	identity := func(record Record) (string, bool) {
		object, ok := decodeTestObject(record.Line)
		if !ok {
			return "", false
		}
		return object, true
	}
	ctx := context.Background()
	first, err := ScanSnapshot(ctx, path, SourceCursor{SourceID: "rows"}, identity)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Records) != 2 || len(first.RowDigests) != 2 {
		t.Fatalf("first scan: %#v", first)
	}
	cursor := SourceCursor{SourceID: "rows", IncarnationState: IncarnationState{
		FileID:          first.FileID,
		IncarnationSeq:  first.IncarnationSeq,
		CommittedOffset: first.NextOffset,
		PrefixSHA256:    first.PrefixSHA256,
	}, RowDigests: first.RowDigests}
	updated := `{"id":"m1","data":{"text":"one"}}` + "\n" + `{"id":"m2","data":{"text":"TWO CHANGED"}}` + "\n"
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := ScanSnapshot(ctx, path, cursor, identity)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Rewritten || second.IncarnationSeq != 2 {
		t.Fatalf("changed row must bump the incarnation: %#v", second)
	}
	if len(second.Records) != 2 {
		t.Fatalf("rewrite must re-emit the whole snapshot: %#v", second.Records)
	}
}

func TestScanSnapshotAppendEmitsOnlyNewRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	rows := `{"id":"m1","data":{}}` + "\n"
	if err := os.WriteFile(path, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	identity := func(record Record) (string, bool) {
		object, ok := decodeTestObject(record.Line)
		if !ok {
			return "", false
		}
		return object, true
	}
	first, err := ScanSnapshot(context.Background(), path, SourceCursor{SourceID: "rows"}, identity)
	if err != nil {
		t.Fatal(err)
	}
	cursor := SourceCursor{SourceID: "rows", IncarnationState: IncarnationState{
		IncarnationSeq: first.IncarnationSeq, CommittedOffset: first.NextOffset, PrefixSHA256: first.PrefixSHA256,
	}, RowDigests: first.RowDigests}
	if err := os.WriteFile(path, []byte(rows+`{"id":"m2","data":{}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := ScanSnapshot(context.Background(), path, cursor, identity)
	if err != nil {
		t.Fatal(err)
	}
	if second.Rewritten {
		t.Fatalf("pure append must not rewrite: %#v", second)
	}
	if len(second.Records) != 1 {
		t.Fatalf("expected only the appended row, got %#v", second.Records)
	}
}

func cursorFromScan(sourceID string, scan ScanResult, lastTurnSeq int) SourceCursor {
	return SourceCursor{
		SourceID: sourceID,
		IncarnationState: IncarnationState{
			FileID:          scan.FileID,
			IncarnationSeq:  scan.IncarnationSeq,
			CommittedOffset: scan.NextOffset,
			PrefixSHA256:    scan.PrefixSHA256,
			LastTurnSeq:     lastTurnSeq,
		},
	}
}

func decodeTestObject(line []byte) (string, bool) {
	var object map[string]any
	if err := json.Unmarshal(line, &object); err != nil {
		return "", false
	}
	id, ok := object["id"].(string)
	return id, ok
}
