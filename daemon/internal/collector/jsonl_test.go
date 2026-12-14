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
	key := snapshotRowKey("m1")
	if again.RowDigests[key].Digest != scan.RowDigests[key].Digest {
		t.Fatalf("tie-break is not deterministic: %q vs %q", again.RowDigests[key].Digest, scan.RowDigests[key].Digest)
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
		cursor = SourceCursor{SourceID: "rows", IncarnationState: IncarnationState{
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

// Verify the 4-rule line/threshold algorithm (threshold = 64 MiB default,
// parameterized via ScanJSONLBounded for fast deterministic coverage).
func TestScanJSONLFourRuleThresholdAlgorithm(t *testing.T) {
	if MaxLocalReadBytes != 64*1024*1024 {
		t.Fatalf("MaxLocalReadBytes = %d, want %d", MaxLocalReadBytes, 64*1024*1024)
	}
	ctx := context.Background()

	// Rule 1 & Rule 4: normal lines <= threshold accumulate until adding the
	// next line would exceed threshold (with >= 1 line already in the batch);
	// stop before the next line and leave it for the next poll.
	t.Run("rule1_and_rule4_threshold_stops_before_overflowing_line", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "r14.jsonl")
		l1 := `{"id":"1","text":"` + strings.Repeat("a", 100) + `"}` + "\n"
		l2 := `{"id":"2","text":"` + strings.Repeat("b", 100) + `"}` + "\n"
		l3 := `{"id":"3","text":"` + strings.Repeat("c", 100) + `"}` + "\n"
		if err := os.WriteFile(path, []byte(l1+l2+l3), 0o600); err != nil {
			t.Fatal(err)
		}
		threshold := int64(len(l1) + len(l2) + 10)

		scan1, err := ScanJSONLBounded(ctx, path, SourceCursor{SourceID: "r14"}, threshold, maxDeltaLines)
		if err != nil {
			t.Fatal(err)
		}
		if len(scan1.Records) != 2 || !scan1.More || scan1.OversizedSingleLine {
			t.Fatalf("scan1 = records:%d more:%v oversized:%v, want 2/true/false",
				len(scan1.Records), scan1.More, scan1.OversizedSingleLine)
		}
		if scan1.NextOffset != int64(len(l1)+len(l2)) {
			t.Fatalf("scan1.NextOffset = %d, want %d", scan1.NextOffset, len(l1)+len(l2))
		}

		cur1 := cursorFromScan("r14", scan1, 2)
		scan2, err := ScanJSONLBounded(ctx, path, cur1, threshold, maxDeltaLines)
		if err != nil {
			t.Fatal(err)
		}
		if len(scan2.Records) != 1 || scan2.More || scan2.OversizedSingleLine {
			t.Fatalf("scan2 = records:%d more:%v oversized:%v, want 1/false/false",
				len(scan2.Records), scan2.More, scan2.OversizedSingleLine)
		}
		if scan2.NextOffset != int64(len(l1)+len(l2)+len(l3)) {
			t.Fatalf("scan2.NextOffset = %d, want EOF %d", scan2.NextOffset, len(l1)+len(l2)+len(l3))
		}
	})

	// Rule 2: single line > threshold when batch is empty is NOT pre-skipped;
	// it is returned as an unconstrained single-line batch and followed cleanly
	// by subsequent normal lines on the next poll.
	t.Run("rule2_oversized_single_line_not_preskipped", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "r2.jsonl")
		l1 := `{"id":"1","text":"small"}` + "\n"
		big := `{"id":"2","text":"` + strings.Repeat("x", 1024) + `"}` + "\n"
		l3 := `{"id":"3","text":"after"}` + "\n"
		if err := os.WriteFile(path, []byte(l1+big+l3), 0o600); err != nil {
			t.Fatal(err)
		}
		threshold := int64(256)

		// Poll 1 takes l1 (normal), stops before big because l1+big > threshold.
		scan1, err := ScanJSONLBounded(ctx, path, SourceCursor{SourceID: "r2"}, threshold, maxDeltaLines)
		if err != nil {
			t.Fatal(err)
		}
		if len(scan1.Records) != 1 || !scan1.More || scan1.OversizedSingleLine {
			t.Fatalf("scan1 = records:%d more:%v oversized:%v, want 1/true/false",
				len(scan1.Records), scan1.More, scan1.OversizedSingleLine)
		}

		// Poll 2 starts with empty batch on big (> threshold) -> reads & returns
		// big as a single-line batch with OversizedSingleLine=true, leaving l3.
		cur1 := cursorFromScan("r2", scan1, 1)
		scan2, err := ScanJSONLBounded(ctx, path, cur1, threshold, maxDeltaLines)
		if err != nil {
			t.Fatal(err)
		}
		if len(scan2.Records) != 1 || !scan2.More || !scan2.OversizedSingleLine || scan2.Malformed != nil {
			t.Fatalf("scan2 = records:%d more:%v oversized:%v mal:%v, want 1/true/true/nil",
				len(scan2.Records), scan2.More, scan2.OversizedSingleLine, scan2.Malformed)
		}
		if string(scan2.Records[0].Line) != strings.TrimSuffix(big, "\n") {
			t.Fatalf("scan2 did not return intact oversized line")
		}

		// Poll 3 consumes l3 cleanly.
		cur2 := cursorFromScan("r2", scan2, 2)
		scan3, err := ScanJSONLBounded(ctx, path, cur2, threshold, maxDeltaLines)
		if err != nil {
			t.Fatal(err)
		}
		if len(scan3.Records) != 1 || scan3.More || scan3.OversizedSingleLine {
			t.Fatalf("scan3 = records:%d more:%v oversized:%v, want 1/false/false",
				len(scan3.Records), scan3.More, scan3.OversizedSingleLine)
		}
	})

	// Rule 3 (scanner): an oversized single line (> threshold) that fails JSON
	// validation reports Malformed AND advances NextOffset past that line so the
	// collector never deadlocks on one bad oversized line.
	t.Run("rule3_malformed_oversized_single_line_reports_and_skips", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "r3-mal.jsonl")
		badBig := `{"id":"bad","broken":"` + strings.Repeat("z", 1024) + "\n"
		goodAfter := `{"id":"ok","text":"recovered"}` + "\n"
		if err := os.WriteFile(path, []byte(badBig+goodAfter), 0o600); err != nil {
			t.Fatal(err)
		}
		threshold := int64(256)

		scan1, err := ScanJSONLBounded(ctx, path, SourceCursor{SourceID: "r3"}, threshold, maxDeltaLines)
		if err != nil {
			t.Fatal(err)
		}
		if scan1.Malformed == nil || !scan1.OversizedSingleLine || !scan1.More {
			t.Fatalf("scan1 = mal:%v oversized:%v more:%v, want non-nil/true/true",
				scan1.Malformed, scan1.OversizedSingleLine, scan1.More)
		}
		if scan1.NextOffset != int64(len(badBig)) {
			t.Fatalf("scan1.NextOffset = %d, want %d (past bad oversized line)", scan1.NextOffset, len(badBig))
		}

		// Next poll resumes cleanly on goodAfter without deadlocking.
		cur1 := cursorFromScan("r3", scan1, 0)
		scan2, err := ScanJSONLBounded(ctx, path, cur1, threshold, maxDeltaLines)
		if err != nil {
			t.Fatal(err)
		}
		if len(scan2.Records) != 1 || scan2.Malformed != nil || scan2.More {
			t.Fatalf("scan2 = records:%d mal:%v more:%v, want 1/nil/false",
				len(scan2.Records), scan2.Malformed, scan2.More)
		}
		if !strings.Contains(string(scan2.Records[0].Line), "recovered") {
			t.Fatalf("scan2 line = %q, want recovered", string(scan2.Records[0].Line))
		}
	})

	// Rule 3 (Engine): when an oversized single line (> threshold) is valid JSON
	// but fails downstream batch encoding (e.g. ErrTurnExceedsBatchLimits),
	// Engine reports the error via OnError and advances the cursor past that
	// line so subsequent lines are processed cleanly on the next poll without
	// deadlocking.
	t.Run("rule3_engine_skips_oversized_single_line_on_encode_error", func(t *testing.T) {
		store := NewMemoryCursorStore()
		var reported []error
		uploader := &flakyUploader{}
		ref := SourceRef{
			Kind: "test", SourceID: "test:rule3-eng", NativeSessionID: "s-r3",
			CWD: t.TempDir(),
		}
		calls := 0
		provider := &stubProvider{
			ref: ref,
			parse: func(_ context.Context, _ SourceRef, cur SourceCursor, _ *PollBudget) (ParseDelta, error) {
				calls++
				if cur.CommittedOffset == 0 {
					// Emit a single oversized line whose turn triggers an
					// unrepresentable encoding error (invalid role/envelope via
					// oversized NativeSessionID on delta.Session -> ErrInvalidBatch).
					return ParseDelta{
						IncarnationSeq: 1,
						Session: &CollectedSession{
							HarnessKind: "claude_code",
							HeadOID:     "not-a-valid-oid-triggers-encode-error",
						},
						Turns: []TurnDraft{{
							Role:               RoleUser,
							Content:            "oversized-turn",
							SourceOffsetEnd:    1000,
							SourcePrefixSHA256: strings.Repeat("a", 64),
							SourceTailSHA256:   strings.Repeat("b", 64),
						}},
						NextOffset:          1000,
						PrefixSHA256:        strings.Repeat("a", 64),
						TailSHA256:          strings.Repeat("b", 64),
						More:                true,
						OversizedSingleLine: true,
						LocalBudgetStopped:  true,
					}, nil
				}
				return ParseDelta{
					IncarnationSeq: 1,
					Turns: []TurnDraft{{
						Role:               RoleUser,
						Content:            "after-skipped-oversized",
						SourceOffsetEnd:    1050,
						SourcePrefixSHA256: strings.Repeat("c", 64),
						SourceTailSHA256:   strings.Repeat("d", 64),
					}},
					NextOffset:   1050,
					PrefixSHA256: strings.Repeat("c", 64),
					TailSHA256:   strings.Repeat("d", 64),
					More:         false,
				}, nil
			},
		}
		auth := AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
			return Authorization{Origin: OriginSymmetryRun, RepositorySlug: "team/repo", RunID: "run-1"}, true, nil
		})
		engine, err := NewEngine(EngineOptions{
			Providers: []Provider{provider},
			Authority: auth,
			Scrubber:  ScrubberFunc{},
			Uploader:  uploader,
			Cursors:   store,
			OnError:   func(err error) { reported = append(reported, err) },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("engine.Sync failed instead of skipping bad oversized line: %v", err)
		}
		if len(reported) != 1 || !strings.Contains(reported[0].Error(), "skipping oversized line") {
			t.Fatalf("expected 1 reported error for skipped oversized line, got %#v", reported)
		}
		// P2-1: Oversized line stopped this poll; next Sync poll emits successor.
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("second engine.Sync failed: %v", err)
		}
		if len(uploader.attempts) != 1 {
			t.Fatalf("expected 1 uploaded batch for subsequent line, got %d", len(uploader.attempts))
		}
		cur, ok, err := store.Load(ctx, ref.SourceID)
		if err != nil || !ok || cur.CommittedOffset != 1050 || cur.LastTurnSeq != 1 {
			t.Fatalf("final cursor = %+v (ok=%v err=%v), want offset 1050 LastTurnSeq 1", cur, ok, err)
		}
	})
}
