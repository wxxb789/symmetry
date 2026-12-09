package collector

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type countingReaderAt struct {
	data      []byte
	bytesRead int64
	calls     int
}

func (r *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.calls++
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	r.bytesRead += int64(n)
	if off+int64(n) >= int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

// P2-R14c: Instrumented ReaderAt with a 256-byte cap after a 3-byte record MUST
// keep actual bytes read from ReaderAt strictly bounded (never reading the
// subsequent 1.4 MiB record into bufio!).
func TestR14ReviewActualReadBudget(t *testing.T) {
	first := "{}\n" // 3 bytes
	second := `{"pad":"` + strings.Repeat("a", 1433600) + `"}` + "\n"
	payload := []byte(first + second)
	reader := &countingReaderAt{data: payload}

	const limit = int64(256)
	recs, consumed, rawRead, _, _, _, more, malformed, err := readRecordsWithDigests(
		context.Background(), reader, 0, int64(len(payload)), limit, 2048, true, nil, nil,
	)
	if err != nil {
		t.Fatalf("P2-R14c: unexpected error: %v", err)
	}
	if malformed != nil {
		t.Fatalf("P2-R14c: unexpected malformed: %v", malformed)
	}
	if len(recs) != 1 || consumed != int64(len(first)) || !more {
		t.Fatalf("P2-R14c: expected 1 record consumed=%d more=true, got len=%d consumed=%d more=%v",
			len(first), len(recs), consumed, more)
	}
	if reader.bytesRead > limit || rawRead > limit {
		t.Fatalf("P2-R14c: actual bytes read from ReaderAt=%d (rawRead=%d) exceeded byte cap %d!",
			reader.bytesRead, rawRead, limit)
	}
}

// P2-R14c: File-based witness — a 256-byte cap after a valid 78-byte first
// record MUST NOT read through a subsequent 16+ MiB line and report
// ErrMalformedRecord; it must stop cleanly at the byte cap with More=true!
func TestR14ReviewBudgetReadsUnchargedNextRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r14-p2-r14c-uncharged.jsonl")
	first := `{"type":"event_msg","payload":{"type":"token_count","note":"short-first-rec"}}` + "\n"
	if len(first) != 79 && len(first) < 40 {
		t.Fatalf("unexpected first line length %d", len(first))
	}
	var buf bytes.Buffer
	buf.WriteString(first)
	buf.WriteString(`{"oversized":"`)
	buf.Write(bytes.Repeat([]byte("x"), maxLineBytes+4096))
	buf.WriteString("\"}\n")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	const limit = int64(256)
	scan, err := ScanJSONLBounded(context.Background(), path, SourceCursor{}, limit, 2048)
	if err != nil {
		t.Fatalf("P2-R14c: ScanJSONLBounded failed: %v", err)
	}
	if scan.Malformed != nil {
		t.Fatalf("P2-R14c: scanner read past %d-byte cap into oversized next record and returned Malformed=%v!",
			limit, scan.Malformed)
	}
	if len(scan.Records) != 1 || scan.NextOffset != int64(len(first)) || !scan.More {
		t.Fatalf("P2-R14c: expected 1 record NextOffset=%d More=true, got len=%d NextOffset=%d More=%v",
			len(first), len(scan.Records), scan.NextOffset, scan.More)
	}
	if scan.RawBytesRead > limit {
		t.Fatalf("P2-R14c: ScanJSONLBounded RawBytesRead=%d exceeded byte cap %d!", scan.RawBytesRead, limit)
	}

	// Verify VerifyJSONLCursor reads ONLY cursor verification window and never touches the 16 MiB line.
	cur := SourceCursor{
		IncarnationState: IncarnationState{
			FileID:          scan.FileID,
			IncarnationSeq:  scan.IncarnationSeq,
			CommittedOffset: scan.NextOffset,
			PrefixSHA256:    scan.PrefixSHA256,
			TailSHA256:      scan.TailSHA256,
		},
	}
	vRes, err := VerifyJSONLCursor(context.Background(), path, cur)
	if err != nil {
		t.Fatalf("VerifyJSONLCursor failed: %v", err)
	}
	if vRes.Rewritten || vRes.RawBytesRead > scan.NextOffset {
		t.Fatalf("VerifyJSONLCursor unexpected result: %+v", vRes)
	}

	// Verify first-record oversized line (>maxLineBytes) STILL reports ErrMalformedRecord when visited==0.
	scan2, err := ScanJSONLBounded(context.Background(), path, cur, limit, 2048)
	if err != nil {
		t.Fatalf("ScanJSONLBounded at oversized first record failed: %v", err)
	}
	if scan2.Malformed == nil || scan2.Malformed.Reason != "record exceeds line limit" {
		t.Fatalf("expected ErrMalformedRecord when oversized line is record 0, got %+v", scan2.Malformed)
	}
}
