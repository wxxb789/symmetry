package collector

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func cursorFromScan(sourceID string, scan ScanResult, lastTurnSeq int) SourceCursor {
	return SourceCursor{
		SourceID: sourceID,
		IncarnationState: IncarnationState{
			FileID:          scan.FileID,
			IncarnationSeq:  scan.IncarnationSeq,
			CommittedOffset: scan.NextOffset,
			PrefixSHA256:    scan.PrefixSHA256,
			TailSHA256:      scan.TailSHA256,
			LastTurnSeq:     lastTurnSeq,
		},
	}
}

func testIdentity(record Record) (string, string, bool) {
	object, ok := decodeTestObject(record.Line)
	if !ok {
		return "", "", false
	}
	version, _ := object["updated_at"].(string)
	return object["id"].(string), version, true
}

func decodeTestObject(line []byte) (map[string]any, bool) {
	var object map[string]any
	if err := json.Unmarshal(line, &object); err != nil {
		return nil, false
	}
	if _, ok := object["id"].(string); !ok {
		return nil, false
	}
	return object, true
}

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
	if scan.NextOffset != int64(len(first)) {
		t.Fatalf("offset clamped into the partial record: %d", scan.NextOffset)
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

func TestReadRecordsIsBoundedToCapturedSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte("{\"n\":1}\n{\"n\":2}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	records, consumed, more, malformed, err := readRecords(
		context.Background(), file, 0, int64(len("{\"n\":1}\n")), maxDeltaBytes, maxDeltaLines,
	)
	if err != nil || malformed != nil {
		t.Fatalf("read: %v %v", err, malformed)
	}
	if len(records) != 1 || consumed != int64(len("{\"n\":1}\n")) {
		t.Fatalf("section bound crossed: %#v consumed=%d", records, consumed)
	}
	if more {
		t.Fatal("a captured-size boundary is not a cap stop")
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

func TestScanJSONLTailChangeBeyondHeadWindowIsRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	filler := `{"n":0,"text":"` + strings.Repeat("a", prefixWindowBytes) + `"}` + "\n"
	last := `{"n":1,"text":"tail-A"}` + "\n"
	if err := os.WriteFile(path, []byte(filler+last), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scan, err := ScanJSONL(ctx, path, SourceCursor{SourceID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	cursor := cursorFromScan("source", scan, 2)
	replaced := `{"n":1,"text":"tail-B"}` + "\n"
	if err := os.WriteFile(path, []byte(filler+replaced), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err = ScanJSONL(ctx, path, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if !scan.Rewritten || scan.IncarnationSeq != 2 {
		t.Fatalf("a same-size rewrite past the head window must be detected: %#v", scan)
	}
}

func TestScanJSONLStopsBeforeMalformedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	good := `{"n":1}` + "\n"
	broken := `{"n":2,` + "\n"
	trailing := `{"n":3}` + "\n"
	if err := os.WriteFile(path, []byte(good+broken+trailing), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scan, err := ScanJSONL(ctx, path, SourceCursor{SourceID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Records) != 1 || string(scan.Records[0].Line) != `{"n":1}` {
		t.Fatalf("records = %#v", scan.Records)
	}
	if scan.Malformed == nil || scan.Malformed.Offset != int64(len(good)) {
		t.Fatalf("malformed disposition = %#v", scan.Malformed)
	}
	if scan.NextOffset != int64(len(good)) {
		t.Fatalf("cursor committed past a malformed record: %d", scan.NextOffset)
	}
	cursor := cursorFromScan("source", scan, 1)
	fixed := `{"n":2}` + "\n"
	if err := os.WriteFile(path, []byte(good+fixed+trailing), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err = ScanJSONL(ctx, path, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Malformed != nil || scan.Rewritten {
		t.Fatalf("corrected rewrite must be revisited: %#v", scan)
	}
	if len(scan.Records) != 2 || string(scan.Records[0].Line) != `{"n":2}` || string(scan.Records[1].Line) != `{"n":3}` {
		t.Fatalf("records after the correction = %#v", scan.Records)
	}
}

func TestScanJSONLCommitsValidIgnoredRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	ignored := `{"type":"noise","value":1}` + "\n"
	if err := os.WriteFile(path, []byte(ignored), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err := ScanJSONL(context.Background(), path, SourceCursor{SourceID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Records) != 1 || scan.NextOffset != int64(len(ignored)) || scan.Malformed != nil {
		t.Fatalf("valid unsupported record must still be accepted: %#v", scan)
	}
}

func TestScanJSONLAcceptsCRLFRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"n":1}`+"\r\n"+`{"n":2}`+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err := ScanJSONL(context.Background(), path, SourceCursor{SourceID: "source"})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Records) != 2 || scan.Malformed != nil {
		t.Fatalf("CRLF records = %#v", scan)
	}
	var object map[string]any
	if err := json.Unmarshal(scan.Records[0].Line, &object); err != nil {
		t.Fatalf("CRLF record does not decode: %v", err)
	}
}

func TestScanJSONLRejectsNonRegularSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo.jsonl")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanJSONL(context.Background(), path, SourceCursor{SourceID: "source"}); err == nil {
		t.Fatal("non-regular source accepted")
	}
}

func TestScanSnapshotDeterministicTieBreak(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	first := `{"id":"m1","updated_at":"2026-01-01T00:00:01Z","data":{"text":"one"}}`
	second := `{"id":"m1","updated_at":"2026-01-01T00:00:01Z","data":{"text":"two"}}`
	if err := os.WriteFile(path, []byte(first+"\n"+second+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	scan, err := ScanSnapshot(ctx, path, SourceCursor{SourceID: "rows"}, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Records) != 1 {
		t.Fatalf("duplicate row identity emitted twice: %#v", scan.Records)
	}
	cursor := SourceCursor{SourceID: "rows", IncarnationState: IncarnationState{
		FileID: scan.FileID, IncarnationSeq: scan.IncarnationSeq, CommittedOffset: scan.NextOffset,
		PrefixSHA256: scan.PrefixSHA256, TailSHA256: scan.TailSHA256,
	}, RowDigests: scan.RowDigests}
	if err := os.WriteFile(path, []byte(second+"\n"+first+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := ScanSnapshot(ctx, path, cursor, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Records) != 0 {
		t.Fatalf("reordering rows re-emitted evidence: %#v", again.Records)
	}
	if again.RowDigests["m1"].Digest != scan.RowDigests["m1"].Digest {
		t.Fatalf("tie-break is not deterministic: %q vs %q", again.RowDigests["m1"].Digest, scan.RowDigests["m1"].Digest)
	}
}

func TestScanSnapshotEmitsOnlyChangedRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	rows := `{"id":"m1","updated_at":"2026-01-01T00:00:01Z","data":{"text":"one"}}` + "\n" +
		`{"id":"m2","updated_at":"2026-01-01T00:00:02Z","data":{"text":"two"}}` + "\n"
	if err := os.WriteFile(path, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := ScanSnapshot(ctx, path, SourceCursor{SourceID: "rows"}, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	cursor := SourceCursor{SourceID: "rows", IncarnationState: IncarnationState{
		FileID: first.FileID, IncarnationSeq: first.IncarnationSeq, CommittedOffset: first.NextOffset,
		PrefixSHA256: first.PrefixSHA256, TailSHA256: first.TailSHA256,
	}, RowDigests: first.RowDigests}
	updated := `{"id":"m1","updated_at":"2026-01-01T00:00:01Z","data":{"text":"one"}}` + "\n" +
		`{"id":"m2","updated_at":"2026-01-01T00:00:03Z","data":{"text":"TWO CHANGED"}}` + "\n"
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := ScanSnapshot(ctx, path, cursor, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if second.Rewritten || len(second.Records) != 1 || !strings.Contains(string(second.Records[0].Line), "TWO CHANGED") {
		t.Fatalf("row revision = %#v", second)
	}
}

func TestScanSnapshotPagesLargeSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	var builder strings.Builder
	rowSize := 64 << 10
	for index := range 96 {
		builder.WriteString(`{"id":"m` + strconv.Itoa(index) + `","updated_at":"2026-01-01T00:00:00Z","data":{"text":"`)
		builder.WriteString(strings.Repeat("x", rowSize))
		builder.WriteString(`"}}` + "\n")
	}
	if err := os.WriteFile(path, []byte(builder.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cursor := SourceCursor{SourceID: "rows"}
	emitted := make(map[string]struct{})
	pages := 0
	for {
		scan, err := ScanSnapshot(ctx, path, cursor, testIdentity)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, record := range scan.Records {
			object, ok := decodeTestObject(record.Line)
			if !ok {
				t.Fatalf("page record does not decode: %s", record.Line)
			}
			id := object["id"].(string)
			if _, duplicate := emitted[id]; duplicate {
				t.Fatalf("row %q emitted twice", id)
			}
			emitted[id] = struct{}{}
		}
		cursor = SourceCursor{SourceID: "rows", PageOffset: scan.PageOffset, IncarnationState: IncarnationState{
			FileID: scan.FileID, IncarnationSeq: scan.IncarnationSeq, CommittedOffset: scan.NextOffset,
			PrefixSHA256: scan.PrefixSHA256, TailSHA256: scan.TailSHA256,
		}, RowDigests: scan.RowDigests}
		if !scan.More {
			break
		}
		if pages > 32 {
			t.Fatal("paging did not terminate")
		}
	}
	if pages < 2 {
		t.Fatalf("large snapshot was not paged: %d pages", pages)
	}
	if len(emitted) != 96 {
		t.Fatalf("emitted rows = %d", len(emitted))
	}
}
