package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// P1-R6a: Appending a valid >=64 KiB (70 KiB) record after a short committed
// prefix (200 bytes) MUST NOT panic on tailWindowBytes slicing and must produce
// exact head/tail digests matching committedDigests on the full file.
func TestScanJSONLLargeAppendAfterShortCommittedPrefixDoesNotPanic(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "short-then-large.jsonl")

	// Build a ~200-byte committed prefix.
	prefixLine := fmt.Sprintf(`{"n":1,"pad":"%s"}`+"\n", strings.Repeat("a", 180))
	if len(prefixLine) < 190 || len(prefixLine) > 220 {
		t.Fatalf("unexpected prefix length: %d", len(prefixLine))
	}
	if err := os.WriteFile(path, []byte(prefixLine), 0o600); err != nil {
		t.Fatal(err)
	}
	scan1, err := ScanJSONL(ctx, path, SourceCursor{SourceID: "r6a"})
	if err != nil {
		t.Fatalf("initial scan failed: %v", err)
	}
	if len(scan1.Records) != 1 {
		t.Fatalf("initial records = %d, want 1", len(scan1.Records))
	}
	cur1 := cursorFromScan("r6a", scan1, 1)

	// Append a valid 70 KiB record (well above tailWindowBytes=65536, well under maxLineBytes).
	largeLine := fmt.Sprintf(`{"n":2,"body":"%s"}`+"\n", strings.Repeat("b", 70*1024))
	fullContent := prefixLine + largeLine
	if err := os.WriteFile(path, []byte(fullContent), 0o600); err != nil {
		t.Fatal(err)
	}

	scan2, err := ScanJSONL(ctx, path, cur1)
	if err != nil {
		t.Fatalf("large append scan failed: %v", err)
	}
	if scan2.Rewritten || scan2.IncarnationSeq != 1 {
		t.Fatalf("large append triggered rewrite: %#v", scan2)
	}
	if len(scan2.Records) != 1 {
		t.Fatalf("large append records = %d, want 1", len(scan2.Records))
	}
	wantPrefix := hashHex([]byte(fullContent[:prefixWindowBytes]))
	wantTail := hashHex([]byte(fullContent[len(fullContent)-tailWindowBytes:]))
	if scan2.PrefixSHA256 != wantPrefix || scan2.TailSHA256 != wantTail {
		t.Fatalf("scan2 digests mismatch: got (%s,%s) want (%s,%s)",
			scan2.PrefixSHA256, scan2.TailSHA256, wantPrefix, wantTail)
	}
	if scan2.Records[0].PrefixSHA256 != wantPrefix || scan2.Records[0].TailSHA256 != wantTail {
		t.Fatalf("record digests mismatch: got (%s,%s) want (%s,%s)",
			scan2.Records[0].PrefixSHA256, scan2.Records[0].TailSHA256, wantPrefix, wantTail)
	}
}

// P1-4c (parser-owned raw bytes): readRecordsWithDigests MUST compute every
// record's PrefixSHA256 and TailSHA256 directly from the exact raw bytes
// consumed by the parser (including delimiters and skipped whitespace) without
// performing a second ReadAt pass over parsed bytes. A controlled ReaderAt that
// mutates the underlying bytes immediately after the first read of each region
// proves that digests certify ONLY the parsed bytes, never a post-read mutation.
type mutatingAfterFirstRead struct {
	data         []byte
	mutated      []byte
	readsPerByte []int
}

func (m *mutatingAfterFirstRead) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := len(p)
	if int(off)+n > len(m.data) {
		n = len(m.data) - int(off)
	}
	for i := range n {
		idx := int(off) + i
		if m.readsPerByte[idx] == 0 {
			p[i] = m.data[idx]
		} else {
			p[i] = m.mutated[idx]
		}
		m.readsPerByte[idx]++
	}
	if int(off)+n >= len(m.data) {
		return n, io.EOF
	}
	return n, nil
}

func TestReadRecordsWithDigestsNeverReReadsParsedBytes(t *testing.T) {
	ctx := context.Background()
	// Include a skipped whitespace-only line between two valid JSON records to
	// verify delimiters and skipped whitespace are included in parser-owned digests.
	orig := "{\"n\":1,\"v\":\"AAAA\"}\n   \n{\"n\":2,\"v\":\"BBBB\"}\n"
	mutated := "{\"n\":1,\"v\":\"ZZZZ\"}\n   \n{\"n\":2,\"v\":\"YYYY\"}\n"
	if len(orig) != len(mutated) {
		t.Fatalf("length mismatch: %d vs %d", len(orig), len(mutated))
	}
	reader := &mutatingAfterFirstRead{
		data:         []byte(orig),
		mutated:      []byte(mutated),
		readsPerByte: make([]int, len(orig)),
	}
	recs, consumed, _, finalPrefix, finalTail, _, more, malformed, err := readRecordsWithDigests(
		ctx, reader, 0, int64(len(orig)), maxDeltaBytes, maxDeltaLines, true, nil, nil,
	)
	if err != nil || malformed != nil || more {
		t.Fatalf("readRecordsWithDigests failed: err=%v malformed=%v more=%v", err, malformed, more)
	}
	if len(recs) != 2 || consumed != int64(len(orig)) {
		t.Fatalf("unexpected records/consumed: len=%d consumed=%d", len(recs), consumed)
	}
	// Verify every byte in [0, len(orig)) was read at most ONCE (zero second ReadAt pass).
	for i, cnt := range reader.readsPerByte {
		if cnt != 1 {
			t.Fatalf("byte %d was read %d times (want exactly 1 single pass)", i, cnt)
		}
	}
	// Verify each record's digests match the ORIGINAL parsed bytes, NEVER mutated.
	wantRec1 := hashHex([]byte(orig[:recs[0].EndOffset]))
	if recs[0].PrefixSHA256 != wantRec1 || recs[0].TailSHA256 != wantRec1 {
		t.Fatalf("rec[0] digests certified non-parsed bytes: got (%s,%s) want %s",
			recs[0].PrefixSHA256, recs[0].TailSHA256, wantRec1)
	}
	wantAll := hashHex([]byte(orig))
	if recs[1].PrefixSHA256 != wantAll || recs[1].TailSHA256 != wantAll {
		t.Fatalf("rec[1] digests mismatch: got (%s,%s) want %s",
			recs[1].PrefixSHA256, recs[1].TailSHA256, wantAll)
	}
	if finalPrefix != wantAll || finalTail != wantAll {
		t.Fatalf("final digests mismatch: got (%s,%s) want %s", finalPrefix, finalTail, wantAll)
	}
	if wantMut := hashHex([]byte(mutated)); finalPrefix == wantMut || finalTail == wantMut {
		t.Fatal("final digests certified mutated bytes")
	}
}

// P1-4b: A single native record producing >100 drafts (e.g. 101 drafts from
// one JSONL line) MUST be rejected before staging or sending ANY batch of it
// so partial ACK + revocation can never duplicate already-ACKed drafts at new
// sequences.
func TestOversizedSingleRecordRejectedBeforeAnyBatchSent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "oversized-record.jsonl")
	line := `{"id":"huge-1"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{
		Kind: "claude", SourceID: "claude:oversized-rec", Path: path,
		NativeSessionID: "sess-over", ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	provider := &stubProvider{
		ref: ref,
		parse: func(ctx context.Context, ref SourceRef, cursor SourceCursor) (ParseDelta, error) {
			scan, err := ScanJSONL(ctx, ref.Path, cursor)
			if err != nil {
				return ParseDelta{}, err
			}
			drafts := make([]TurnDraft, 0, 101)
			for _, rec := range scan.Records {
				for i := range 101 {
					drafts = append(drafts, TurnDraft{
						NativeEntryID:      fmt.Sprintf("tool-%03d", i),
						Role:               RoleAssistant,
						Content:            fmt.Sprintf("block-%03d", i),
						SourceOffsetEnd:    rec.EndOffset,
						SourcePrefixSHA256: rec.PrefixSHA256,
						SourceTailSHA256:   rec.TailSHA256,
					})
				}
			}
			return DeltaFromScan(scan, drafts), nil
		},
	}

	store := NewMemoryCursorStore()
	uploader := &recordingFailAtUploader{}
	auth := AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
		return Authorization{
			Origin: OriginSymmetryRun, RepositorySlug: "Team/Repo", RunID: "run-1",
			AuthFingerprint: hashHex([]byte("run-1")),
		}, true, nil
	})
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: auth, Uploader: uploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	err = engine.Sync(ctx)
	if !errors.Is(err, ErrRecordExceedsBatchLimits) {
		t.Fatalf("expected ErrRecordExceedsBatchLimits, got %v", err)
	}
	if len(uploader.acked) != 0 {
		t.Fatalf("oversized record uploaded %d batches before rejection", len(uploader.acked))
	}
	if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
		t.Fatal("oversized record left a pending outbox stage")
	}
	if _, exists, _ := store.Load(ctx, ref.SourceID); exists {
		t.Fatal("oversized record advanced cursor")
	}
}

// P1-R6b (confirmed revocation after cold restart): when a fresh authority
// holds a retained unpinned stage, and rediscovery sees the same source whose
// checkout was REPLACED at the same pathname (new physical identity), the
// engine MUST discard the revoked stage and NEVER replay it.
func TestColdRestartUnpinnedReplacedCheckoutRevokedOnRediscovery(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "unpinned-cold-replace")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	auth1, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryCursorStore()
	ref := SourceRef{
		Kind: "claude", SourceID: "claude:cold-replace", NativeSessionID: "s-cr",
		CWD: repoDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	engine1, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "old-checkout"}}}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: auth1, Uploader: &flakyUploader{failures: 1}, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine1.Sync(ctx); err == nil {
		t.Fatal("expected initial upload failure")
	}

	// Replace checkout at the exact same path, then restart with a fresh authority.
	if err := os.RemoveAll(repoDir); err != nil {
		t.Fatal(err)
	}
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	auth2, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	replayUploader := &flakyUploader{}
	// Sync with rediscovery: Authorize(ref) produces a DIFFERENT AuthFingerprint
	// (new physical checkout), so the retained old stage MUST be discarded, NOT replayed.
	engine2, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 10}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: auth2, Uploader: replayUploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine2.Sync(ctx); err != nil {
		t.Fatalf("rediscovery sync err: %v", err)
	}
	if len(replayUploader.attempts) != 0 {
		t.Fatalf("replaced checkout replayed old stage after cold restart: %#v", replayUploader.attempts)
	}
	if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
		t.Fatal("revoked stage was not discarded upon rediscovery of replaced checkout")
	}
}

// P2-2b: Replacing 101 rows in a full 65,536-row snapshot across 2 upload
// batches (batch 1 = 100 turns, batch 2 = 1 turn) MUST carry the verified
// final-page prune into batch 1's partial upload watermark so BOTH the staged
// watermark AND the reconciled cursor on partial-ACK revocation stay strictly
// <= 65,536 rows (never 65,636!).
func TestSnapshotPartialWatermarkRespects65536CapAcrossTwoUploadBatches(t *testing.T) {
	ctx := context.Background()
	existing := make(map[string]RowDigest, maxSnapshotRowBudget)
	path := filepath.Join(t.TempDir(), "replace-101-at-cap.jsonl")

	// Start with 65,536 committed rows: row-0..row-65535.
	// Snapshot replaces row-0..row-100 (101 vanished rows) with rep-0..rep-100
	// (101 brand-new rows), keeping row-101..row-65535 unchanged.
	var buf strings.Builder
	buf.Grow(maxSnapshotRowBudget * 44)
	for i := range 101 {
		existing[snapshotRowKey("row-"+strconv.Itoa(i))] = RowDigest{Digest: "d-vanished"}
	}
	for i := 101; i < maxSnapshotRowBudget; i++ {
		line := fmt.Sprintf(`{"id":"row-%d","updated_at":"1"}`, i)
		existing[snapshotRowKey("row-"+strconv.Itoa(i))] = RowDigest{Digest: hashHex([]byte(line))}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	for i := range 101 {
		fmt.Fprintf(&buf, `{"id":"rep-%03d","updated_at":"2"}`+"\n", i)
	}
	if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	ref := SourceRef{
		Kind: "opencode", SourceID: "opencode:cap-2batch", Path: path,
		NativeSessionID: "oc-cap", ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	store := NewMemoryCursorStore()
	if err := store.Save(ctx, SourceCursor{
		SourceID:         ref.SourceID,
		IncarnationState: IncarnationState{IncarnationSeq: 1, LastTurnSeq: 1000},
		RowDigests:       existing,
	}, 0); err != nil {
		t.Fatal(err)
	}

	provider := &stubProvider{
		ref: ref,
		parse: func(ctx context.Context, ref SourceRef, cursor SourceCursor) (ParseDelta, error) {
			scan, err := ScanSnapshot(ctx, ref.Path, cursor, testIdentity)
			if err != nil {
				return ParseDelta{}, err
			}
			drafts := make([]TurnDraft, 0, len(scan.Records))
			for _, rec := range scan.Records {
				var obj struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(rec.Line, &obj)
				drafts = append(drafts, TurnDraft{
					NativeEntryID:     obj.ID,
					Role:              RoleUser,
					Content:           "msg-" + obj.ID,
					SourceOffsetEnd:   rec.EndOffset,
					SnapshotRowKey:    rec.RowKey,
					SnapshotRowDigest: rec.RowDigest,
				})
			}
			return DeltaFromSnapshot(scan, drafts), nil
		},
	}

	slug := "Team/Old"
	fp := hashHex([]byte("cap-old"))
	auth := AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
		return Authorization{
			Origin: OriginSymmetryRun, RepositorySlug: slug, RunID: "run-" + slug,
			AuthFingerprint: fp,
		}, true, nil
	})
	uploader := &recordingFailAtUploader{failAt: 2}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: auth, Uploader: uploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected batch 2 failure")
	}

	stage, ok, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !ok || len(stage.Batches) != 2 || stage.Acked != 1 {
		t.Fatalf("unexpected stage: batches=%d acked=%d ok=%v err=%v", len(stage.Batches), stage.Acked, ok, err)
	}
	// Batch 0 watermark MUST stay strictly <= 65,536 (65,536 - 101 + 100 = 65,535).
	if len(stage.BatchWatermarks[0].RowDigests) > maxSnapshotRowBudget {
		t.Fatalf("batch 0 watermark exceeded cap: %d > %d",
			len(stage.BatchWatermarks[0].RowDigests), maxSnapshotRowBudget)
	}
	if len(stage.BatchWatermarks[0].RowDigests) != maxSnapshotRowBudget-1 {
		t.Fatalf("batch 0 watermark rows = %d, want %d",
			len(stage.BatchWatermarks[0].RowDigests), maxSnapshotRowBudget-1)
	}

	// Revoke after batch 1 ACK -> reconciled cursor must also stay <= 65,536
	// and rediscovery must emit ONLY the remaining 1 replacement row.
	slug = "Team/New"
	fp = hashHex([]byte("cap-new"))
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}
	if len(uploader.acked) != 2 {
		t.Fatalf("expected 2 total acked batches, got %d", len(uploader.acked))
	}
	b1, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(b1.Turns) != 100 || len(b2.Turns) != 1 {
		t.Fatalf("batch turn counts = (%d, %d), want (100, 1)", len(b1.Turns), len(b2.Turns))
	}
	finalCur, ok, err := store.Load(ctx, ref.SourceID)
	if err != nil || !ok {
		t.Fatalf("final cursor missing: ok=%v err=%v", ok, err)
	}
	if len(finalCur.RowDigests) != maxSnapshotRowBudget {
		t.Fatalf("final cursor row count = %d, want %d", len(finalCur.RowDigests), maxSnapshotRowBudget)
	}
}
