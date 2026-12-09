package collector

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"slices"
	"time"
)

const (
	prefixWindowBytes    = 64 << 10
	tailWindowBytes      = 64 << 10
	maxLineBytes         = 16 << 20
	maxDeltaBytes        = 8 << 20
	maxDeltaLines        = 2048
	maxSnapshotPageBytes = 4 << 20
	maxSnapshotPageRows  = 2048
	maxSnapshotRowBudget = 65536
)

// Record is one complete newline-terminated JSON record.
// EndOffset is the byte offset immediately following the record (including its
// terminating newline) when read from a JSONL stream.
// PrefixSHA256 and TailSHA256 hold the parser-bound head/tail window digests
// computed over [0, EndOffset) from the SAME verified open file descriptor and
// read generation (before ensureUnchanged succeeds) so partial-batch watermarks
// never reopen the file post-parse.
type Record struct {
	Offset       int64
	EndOffset    int64
	PrefixSHA256 string
	TailSHA256   string
	Line         []byte
	RowKey       string
	RowDigest    string
}

// MalformedRecord is the first record the scanner cannot accept. It is never
// committed: the cursor stops before it so a corrected rewrite is revisited,
// and the engine surfaces it instead of dropping it silently.
type MalformedRecord struct {
	Offset int64
	Bytes  int64
	Reason string
}

func (m *MalformedRecord) Error() string {
	return fmt.Sprintf("%v at offset %d (%d bytes): %s", ErrMalformedRecord, m.Offset, m.Bytes, m.Reason)
}

type ScanResult struct {
	Records        []Record
	NextOffset     int64
	PartialBytes   int64
	IncarnationSeq int
	Rewritten      bool
	PrefixSHA256   string
	TailSHA256     string
	FileID         string
	More           bool
	Malformed      *MalformedRecord
}

// SnapshotResult is one bounded page of a mutable-record source. Records holds
// only rows that must be emitted: one canonical winner per logical identity
// across the entire snapshot, and only when that winner is new or changed
// compared to the previously committed RowDigests (keyed by opaque row hashes).
type SnapshotResult struct {
	Records        []Record
	NextOffset     int64
	More           bool
	Incomplete     bool
	IncarnationSeq int
	Rewritten      bool
	PrefixSHA256   string
	TailSHA256     string
	FileID         string
	RowDigests     map[string]RowDigest
	PrunedRowKeys  []string
	Malformed      *MalformedRecord
}

// ScanJSONL reads only complete accepted records at or beyond the committed
// offset. The read is bounded to the file size captured before it starts, and
// stable size/mtime is verified AFTER the final required read (including
// committed head/tail digest reads), rejecting both growth and short reads.
func ScanJSONL(ctx context.Context, path string, cur SourceCursor) (ScanResult, error) {
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return ScanResult{}, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	size := info.Size()
	modTime := info.ModTime()

	incarnation := cur.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}
	start := cur.CommittedOffset
	initPrefix, initTail, rewritten := verifyPrefixAndSeedState(file, cur, fileID, size)
	if rewritten {
		incarnation = cur.IncarnationSeq + 1
		start = 0
		initPrefix = nil
		initTail = nil
	}
	if start < 0 || start > size {
		start = 0
		rewritten = true
		incarnation = cur.IncarnationSeq + 1
		initPrefix = nil
		initTail = nil
	}

	records, consumed, prefix, tail, more, malformed, err := readRecordsWithDigests(
		ctx, file, start, size, maxDeltaBytes, maxDeltaLines, true, initPrefix, initTail,
	)
	if err != nil {
		return ScanResult{}, err
	}
	next := start + consumed
	if next > size {
		return ScanResult{}, ErrSourceChangedDuringRead
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return ScanResult{}, err
	}
	if malformed != nil {
		more = false
	}
	result := ScanResult{
		Records:        records,
		NextOffset:     next,
		IncarnationSeq: incarnation,
		Rewritten:      rewritten,
		PrefixSHA256:   prefix,
		TailSHA256:     tail,
		FileID:         fileID,
		More:           more,
		Malformed:      malformed,
	}
	if !more && next < size {
		result.PartialBytes = size - next
	}
	return result, nil
}

// ProbePageResult captures one bounded read-only probe step over a JSONL file.
// NextOffset is the verified byte offset immediately after the last inspected
// record, PrefixSHA256 is the [0, min(NextOffset, 64KiB)) digest and
// TailSHA256 is the [max(0, NextOffset-64KiB), NextOffset) digest when
// NextOffset > 0. ConsumedBytes and RecordsRead report exact work performed so
// callers can enforce strict per-poll work budgets. More reports whether
// complete records remain beyond NextOffset.
type ProbePageResult struct {
	NextOffset    int64
	PrefixSHA256  string
	TailSHA256    string
	FileSize      int64
	ConsumedBytes int64
	RecordsRead   int
	More          bool
	Rewritten     bool
	Stopped       bool
}

// ProbeJSONLPageBounded verifies that the file still matches (expectedFileID,
// expectedPrefixSHA, expectedTailSHA) at startOffset, then reads AT MOST
// maxBytes / maxLines of complete valid JSONL records starting at startOffset
// (stopping at endOffset when endOffset > 0), invoking visit for each record
// until visit returns false, endOffset, EOF, malformed line, or budget cap.
// When verification fails, Rewritten=true is returned without invoking visit.
func ProbeJSONLPageBounded(
	ctx context.Context,
	path string,
	expectedFileID string,
	startOffset int64,
	endOffset int64,
	expectedPrefixSHA string,
	expectedTailSHA string,
	maxBytes int64,
	maxLines int,
	visit func(Record) bool,
) (ProbePageResult, error) {
	if path == "" || startOffset < 0 || visit == nil {
		return ProbePageResult{}, nil
	}
	if maxBytes <= 0 || maxBytes > maxDeltaBytes {
		maxBytes = maxDeltaBytes
	}
	if maxLines <= 0 || maxLines > maxDeltaLines {
		maxLines = maxDeltaLines
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return ProbePageResult{}, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return ProbePageResult{Rewritten: true}, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	if startOffset > size || (endOffset > 0 && endOffset > size) {
		return ProbePageResult{Rewritten: true}, nil
	}
	var initPrefix, initTail []byte
	if startOffset > 0 {
		probeCur := SourceCursor{
			IncarnationState: IncarnationState{
				FileID:          expectedFileID,
				IncarnationSeq:  1,
				CommittedOffset: startOffset,
				PrefixSHA256:    expectedPrefixSHA,
				TailSHA256:      expectedTailSHA,
			},
		}
		var rewritten bool
		initPrefix, initTail, rewritten = verifyPrefixAndSeedState(file, probeCur, fileID, size)
		if rewritten {
			return ProbePageResult{Rewritten: true}, nil
		}
	}
	readLimit := size
	if endOffset > 0 && endOffset < readLimit {
		readLimit = endOffset
	}
	if startOffset >= readLimit {
		if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
			return ProbePageResult{}, err
		}
		return ProbePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			FileSize:     size,
			More:         false,
		}, nil
	}
	records, consumed, prefix, tail, more, malformed, readErr := readRecordsWithDigests(
		ctx, file, startOffset, readLimit, maxBytes, maxLines, true, initPrefix, initTail,
	)
	if readErr != nil {
		return ProbePageResult{}, readErr
	}
	next := startOffset + consumed
	if next > readLimit {
		return ProbePageResult{}, ErrSourceChangedDuringRead
	}
	stopped := false
	visited := 0
	for _, rec := range records {
		visited++
		if !visit(rec) {
			stopped = true
			next = rec.EndOffset
			prefix = rec.PrefixSHA256
			tail = rec.TailSHA256
			more = false
			break
		}
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return ProbePageResult{}, err
	}
	if malformed != nil {
		more = false
	}
	return ProbePageResult{
		NextOffset:    next,
		PrefixSHA256:  prefix,
		TailSHA256:    tail,
		FileSize:      size,
		ConsumedBytes: next - startOffset,
		RecordsRead:   visited,
		More:          more,
		Stopped:       stopped,
	}, nil
}

// ProbeJSONLPage reads AT MOST one default bounded page (maxDeltaBytes /
// maxDeltaLines) starting at startOffset.
func ProbeJSONLPage(
	ctx context.Context,
	path string,
	expectedFileID string,
	startOffset int64,
	endOffset int64,
	expectedPrefixSHA string,
	expectedTailSHA string,
	visit func(Record) bool,
) (ProbePageResult, error) {
	return ProbeJSONLPageBounded(ctx, path, expectedFileID, startOffset, endOffset, expectedPrefixSHA, expectedTailSHA, maxDeltaBytes, maxDeltaLines, visit)
}

// VerifyFileWindow checks that the opened file still has the expected FileID
// and exact [0, min(offset, 64KiB)) / [max(0, offset-64KiB), offset) digests.
// Returns ok=false on any truncation, rewrite, or file replacement.
func VerifyFileWindow(
	path, expectedFileID string,
	offset int64,
	expectedPrefixSHA, expectedTailSHA string,
) (bool, error) {
	if path == "" || offset <= 0 {
		return false, nil
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return false, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	if offset > size {
		return false, nil
	}
	probeCur := SourceCursor{
		IncarnationState: IncarnationState{
			FileID:          expectedFileID,
			IncarnationSeq:  1,
			CommittedOffset: offset,
			PrefixSHA256:    expectedPrefixSHA,
			TailSHA256:      expectedTailSHA,
		},
	}
	_, _, rewritten := verifyPrefixAndSeedState(file, probeCur, fileID, size)
	if rewritten {
		return false, nil
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return false, err
	}
	return true, nil
}

// HashFileRangeChunk computes the exact SHA-256 hex digest of bytes
// [start, end) from path while verifying FileID and read stability
// (ensureUnchanged), capping the range at maxBytes when maxBytes > 0 (returning
// actualEnd = min(end, start+maxBytes)).
// Returns ok=false if the file was replaced, truncated, or smaller than end.
func HashFileRangeChunk(path, expectedFileID string, start, end, maxBytes int64) (digest string, actualEnd int64, ok bool, err error) {
	if path == "" || start < 0 || end < start {
		return "", 0, false, nil
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return "", 0, false, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return "", 0, false, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	if end > size {
		return "", 0, false, nil
	}
	actualEnd = end
	if maxBytes > 0 && actualEnd-start > maxBytes {
		actualEnd = start + maxBytes
	}
	h := sha256.New()
	if actualEnd > start {
		section := io.NewSectionReader(file, start, actualEnd-start)
		n, copyErr := io.Copy(h, section)
		if copyErr != nil {
			return "", 0, false, copyErr
		}
		if n != actualEnd-start {
			return "", 0, false, ErrSourceChangedDuringRead
		}
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return "", 0, false, err
	}
	return hex.EncodeToString(h.Sum(nil)), actualEnd, true, nil
}

// HashFileRange computes the exact SHA-256 hex digest of bytes [start, end).
func HashFileRange(path, expectedFileID string, start, end int64) (digest string, ok bool, err error) {
	digest, _, ok, err = HashFileRangeChunk(path, expectedFileID, start, end, 0)
	return digest, ok, err
}

// VerifyFileRangeChunks opens path ONCE, verifies FileID and size, sequentially
// hashes each consecutive chunk [start, chunkEnds[0]), [chunkEnds[0],
// chunkEnds[1]), ..., comparing against chunkSHAs, and finishes with
// ensureUnchanged. Returns ok=false on any mismatch, truncation, or replacement.
func VerifyFileRangeChunks(path, expectedFileID string, start int64, chunkEnds []int64, chunkSHAs []string) (bool, error) {
	if path == "" || len(chunkEnds) == 0 {
		return true, nil
	}
	if len(chunkEnds) != len(chunkSHAs) || start < 0 {
		return false, nil
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return false, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	lastEnd := chunkEnds[len(chunkEnds)-1]
	if lastEnd < start || lastEnd > size {
		return false, nil
	}
	cur := start
	buf := make([]byte, 32<<10)
	for i, end := range chunkEnds {
		if end < cur {
			return false, nil
		}
		h := sha256.New()
		if end > cur {
			section := io.NewSectionReader(file, cur, end-cur)
			n, copyErr := io.CopyBuffer(h, section, buf)
			if copyErr != nil {
				return false, copyErr
			}
			if n != end-cur {
				return false, ErrSourceChangedDuringRead
			}
		}
		if hex.EncodeToString(h.Sum(nil)) != chunkSHAs[i] {
			return false, nil
		}
		cur = end
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return false, err
	}
	return true, nil
}

// ScanSnapshot evaluates one stable snapshot generation per file state, picks
// the single deterministic canonical winner per logical row identity across the
// entire file (never per physical page), and pages changed/new winners in
// deterministic hashed-key order without replaying unchanged rows on
// replacement or reordering.
//
// Invariants:
//   - Row checkpoint keys are opaque SHA-256 hashes of the native row ID so
//     untrusted row IDs never enter cursor state raw.
//   - Over-budget snapshots (> maxSnapshotRowBudget distinct active rows) fail
//     closed with ErrSnapshotBudgetExceeded without advancing the cursor or
//     evicting active rows.
//   - Vanished rows are pruned ONLY when the entire file parsed cleanly to EOF
//     with no malformed or incomplete trailing bytes and no remaining pages, so
//     a partial/malformed tail can never erase valid checkpoints.
func ScanSnapshot(
	ctx context.Context,
	path string,
	cur SourceCursor,
	identity func(Record) (id, version string, ok bool),
) (SnapshotResult, error) {
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return SnapshotResult{}, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	size := info.Size()
	modTime := info.ModTime()

	type winner struct {
		digest  string
		version string
		offset  int64
		length  int64
	}
	winners := make(map[string]winner, 64)
	var malformed *MalformedRecord
	var offset int64
	for offset < size {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SnapshotResult{}, ctxErr
		}
		records, consumed, _, bad, readErr := readRecords(
			ctx, file, offset, size, maxSnapshotPageBytes, maxSnapshotPageRows,
		)
		if readErr != nil {
			return SnapshotResult{}, readErr
		}
		for _, record := range records {
			id, version, ok := identity(record)
			if !ok || id == "" {
				continue
			}
			key := snapshotRowKey(id)
			digest := hashHex(record.Line)
			current, seen := winners[key]
			if !seen && len(winners) >= maxSnapshotRowBudget {
				return SnapshotResult{}, fmt.Errorf("%w: exceeds %d active rows", ErrSnapshotBudgetExceeded, maxSnapshotRowBudget)
			}
			if !seen || canonicalBetter(version, digest, current.version, current.digest) {
				winners[key] = winner{
					digest:  digest,
					version: version,
					offset:  record.Offset,
					length:  int64(len(record.Line)),
				}
			}
		}
		if bad != nil {
			malformed = bad
			offset += consumed
			break
		}
		if consumed == 0 {
			break
		}
		offset += consumed
	}

	// Refuse to publish records or mutate checkpoints when the snapshot read is
	// incomplete (malformed record or partial/unterminated trailing bytes). A
	// partial prefix could contain an older copy of a row whose canonical winner
	// sits past the broken tail; mutating checkpoints from it would overwrite
	// the winner and cause duplicate replay once the tail recovers.
	completeRead := malformed == nil && offset == size
	if !completeRead {
		incarnation := cur.IncarnationSeq
		if incarnation < 1 {
			incarnation = 1
		}
		return SnapshotResult{
			Incomplete:     true,
			IncarnationSeq: incarnation,
			FileID:         cur.FileID,
			NextOffset:     cur.CommittedOffset,
			PrefixSHA256:   cur.PrefixSHA256,
			TailSHA256:     cur.TailSHA256,
			RowDigests:     maps.Clone(cur.RowDigests),
			Malformed:      malformed,
		}, nil
	}

	committed := maps.Clone(cur.RowDigests)
	if committed == nil {
		committed = make(map[string]RowDigest, len(winners))
	}

	// Select changed or new canonical winners in deterministic hashed-key order
	// so pagination across a snapshot is stable and resumable.
	changedKeys := make([]string, 0, len(winners))
	for _, key := range slices.Sorted(maps.Keys(winners)) {
		win := winners[key]
		if prev, seen := committed[key]; seen && prev.Digest == win.digest {
			continue
		}
		changedKeys = append(changedKeys, key)
	}

	emit := make([]Record, 0, min(len(changedKeys), maxSnapshotPageRows))
	var emittedBytes int64
	emittedCount := 0
	for _, key := range changedKeys {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SnapshotResult{}, ctxErr
		}
		win := winners[key]
		if emittedCount > 0 && (emittedCount >= maxSnapshotPageRows || emittedBytes+win.length > maxSnapshotPageBytes) {
			break
		}
		line := make([]byte, win.length)
		if err := readFullAt(file, line, win.offset); err != nil {
			return SnapshotResult{}, err
		}
		if hashHex(line) != win.digest {
			return SnapshotResult{}, ErrSourceChangedDuringRead
		}
		emit = append(emit, Record{
			Offset:    win.offset,
			EndOffset: win.offset + win.length,
			Line:      line,
			RowKey:    key,
			RowDigest: win.digest,
		})
		committed[key] = RowDigest{Digest: win.digest}
		emittedBytes += win.length
		emittedCount++
	}
	more := emittedCount < len(changedKeys)

	// Recompute committed digests before the final file-stability check.
	prefix, tail, err := committedDigests(file, offset)
	if err != nil {
		return SnapshotResult{}, err
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return SnapshotResult{}, err
	}

	// Prune vanished rows ONLY when the entire file parsed cleanly to EOF
	// (no malformed record, no partial trailing bytes) and no pages remain.
	// Enforce maxSnapshotRowBudget AFTER safe final-page pruning (so replacing
	// a row at the 65,536 ceiling succeeds with 65,536 committed rows) AND on
	// every intermediate persisted page (where vanished rows cannot be pruned yet).
	var prunedRowKeys []string
	if !more {
		for key := range committed {
			if _, present := winners[key]; !present {
				delete(committed, key)
				prunedRowKeys = append(prunedRowKeys, key)
			}
		}
		slices.Sort(prunedRowKeys)
	}
	if len(committed) > maxSnapshotRowBudget {
		return SnapshotResult{}, fmt.Errorf("%w: persisted row ledger exceeds %d rows", ErrSnapshotBudgetExceeded, maxSnapshotRowBudget)
	}

	incarnation := cur.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}

	return SnapshotResult{
		Records:        emit,
		NextOffset:     offset,
		More:           more,
		IncarnationSeq: incarnation,
		Rewritten:      false,
		PrefixSHA256:   prefix,
		TailSHA256:     tail,
		FileID:         fileID,
		RowDigests:     committed,
		PrunedRowKeys:  prunedRowKeys,
		Malformed:      malformed,
	}, nil
}

// snapshotRowKey maps an untrusted native snapshot row identifier to a fixed
// opaque SHA-256 key so raw native IDs are never persisted in cursor state.
func snapshotRowKey(rawID string) string {
	return hashHex([]byte("row\x00" + rawID))
}

// FileID returns the OS-native file identity string for an opened regular file.
func FileID(file *os.File, info os.FileInfo) string {
	return sourceFileID(file, info)
}

func canonicalBetter(version, digest, otherVersion, otherDigest string) bool {
	if version != otherVersion {
		return version > otherVersion
	}
	return digest > otherDigest
}

// ensureUnchanged verifies that the opened file has the exact same file ID,
// byte size (rejecting both shrinkage AND growth even with identical mtime),
// and modification timestamp after all required reads completed.
func ensureUnchanged(file *os.File, fileID string, capturedSize int64, modTime time.Time) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ErrSourceNotRegular
	}
	if fileID != "" {
		if currentID := sourceFileID(file, info); currentID != "" && currentID != fileID {
			return ErrSourceChangedDuringRead
		}
	}
	if info.Size() != capturedSize || !info.ModTime().Equal(modTime) {
		return ErrSourceChangedDuringRead
	}
	return nil
}

// verifyPrefixAndSeedState validates whether an existing cursor's committed
// prefix [0, cur.CommittedOffset) is intact and returns the exact raw prefix
// and tail window bytes read during verification so the streaming parser can
// seed its rolling digest state without ever reading [0, start) twice or
// re-reading parsed delta bytes.
func verifyPrefixAndSeedState(file io.ReaderAt, cur SourceCursor, fileID string, size int64) (initPrefix, initTail []byte, rewritten bool) {
	if cur.IncarnationSeq <= 0 || cur.CommittedOffset <= 0 {
		return nil, nil, false
	}
	if size < cur.CommittedOffset {
		return nil, nil, true
	}
	if cur.FileID != "" && fileID != "" && cur.FileID != fileID {
		return nil, nil, true
	}
	prefixLen := cur.CommittedOffset
	if prefixLen > prefixWindowBytes {
		prefixLen = prefixWindowBytes
	}
	prefixBytes := make([]byte, prefixLen)
	if err := readFullAt(file, prefixBytes, 0); err != nil {
		return nil, nil, true
	}
	tailStart := cur.CommittedOffset - tailWindowBytes
	if tailStart < 0 {
		tailStart = 0
	}
	tailLen := cur.CommittedOffset - tailStart
	var tailBytes []byte
	if tailStart == 0 && tailLen == prefixLen {
		tailBytes = prefixBytes
	} else {
		tailBytes = make([]byte, tailLen)
		if err := readFullAt(file, tailBytes, tailStart); err != nil {
			return nil, nil, true
		}
	}
	if cur.PrefixSHA256 != "" && hashHex(prefixBytes) != cur.PrefixSHA256 {
		return nil, nil, true
	}
	if cur.TailSHA256 != "" && hashHex(tailBytes) != cur.TailSHA256 {
		return nil, nil, true
	}
	return prefixBytes, tailBytes, false
}

// rollingDigestTracker computes exact [0, min(end, 64KiB)) prefix SHA-256 and
// [max(0, end-64KiB), end) rolling tail SHA-256 directly from the exact raw
// bytes consumed by the parser (including delimiters and skipped whitespace).
// It never performs a second ReadAt pass over parsed bytes.
type rollingDigestTracker struct {
	prefixHasher hash.Hash
	prefixBytes  int64
	prefixDone   string
	tailBuf      []byte
}

func newRollingDigestTracker(initPrefix, initTail []byte) *rollingDigestTracker {
	t := &rollingDigestTracker{
		prefixHasher: sha256.New(),
		tailBuf:      make([]byte, 0, tailWindowBytes),
	}
	if len(initPrefix) > 0 {
		take := initPrefix
		if len(take) > prefixWindowBytes {
			take = take[:prefixWindowBytes]
		}
		_, _ = t.prefixHasher.Write(take)
		t.prefixBytes = int64(len(take))
		if t.prefixBytes >= prefixWindowBytes {
			t.prefixDone = hex.EncodeToString(t.prefixHasher.Sum(nil))
		}
	}
	if len(initTail) > 0 {
		take := initTail
		if len(take) > tailWindowBytes {
			take = take[len(take)-tailWindowBytes:]
		}
		// Preserve full tailWindowBytes capacity so subsequent >=64 KiB
		// appends never panic when slicing/copying into tailBuf.
		t.tailBuf = append(t.tailBuf[:0], take...)
	}
	return t
}

// feed updates the rolling prefix and tail windows with raw bytes consumed by
// the parser. Must be called in exact file order for every consumed byte.
func (t *rollingDigestTracker) feed(raw []byte) {
	if len(raw) == 0 {
		return
	}
	if t.prefixBytes < prefixWindowBytes {
		rem := int(prefixWindowBytes - t.prefixBytes)
		take := raw
		if len(take) > rem {
			take = raw[:rem]
		}
		_, _ = t.prefixHasher.Write(take)
		t.prefixBytes += int64(len(take))
		if t.prefixBytes >= prefixWindowBytes {
			t.prefixDone = hex.EncodeToString(t.prefixHasher.Sum(nil))
		}
	}
	if len(raw) >= tailWindowBytes {
		t.tailBuf = append(t.tailBuf[:0], raw[len(raw)-tailWindowBytes:]...)
		return
	}
	total := len(t.tailBuf) + len(raw)
	if total <= tailWindowBytes {
		t.tailBuf = append(t.tailBuf, raw...)
		return
	}
	keep := tailWindowBytes - len(raw)
	if keep > 0 {
		copy(t.tailBuf[:keep], t.tailBuf[len(t.tailBuf)-keep:])
		t.tailBuf = append(t.tailBuf[:keep], raw...)
	} else {
		t.tailBuf = append(t.tailBuf[:0], raw[len(raw)-tailWindowBytes:]...)
	}
}

func (t *rollingDigestTracker) digests(endOffset int64) (prefixSHA, tailSHA string) {
	if endOffset <= 0 {
		return "", ""
	}
	if t.prefixDone != "" {
		prefixSHA = t.prefixDone
	} else if t.prefixBytes > 0 {
		prefixSHA = hex.EncodeToString(t.prefixHasher.Sum(nil))
	}
	if len(t.tailBuf) > 0 {
		tailSHA = hashHex(t.tailBuf)
	}
	return prefixSHA, tailSHA
}

func committedDigests(file io.ReaderAt, committed int64) (string, string, error) {
	prefix, err := hashWindow(file, 0, committed, prefixWindowBytes)
	if err != nil {
		return "", "", err
	}
	tailStart := committed - tailWindowBytes
	if tailStart < 0 {
		tailStart = 0
	}
	tail, err := hashWindow(file, tailStart, committed, tailWindowBytes)
	if err != nil {
		return "", "", err
	}
	return prefix, tail, nil
}

func hashWindow(file io.ReaderAt, start, end, window int64) (string, error) {
	length := end - start
	if length <= 0 {
		return "", nil
	}
	if length > window {
		length = window
	}
	buffer := make([]byte, length)
	if err := readFullAt(file, buffer, start); err != nil {
		return "", err
	}
	return hashHex(buffer), nil
}

// readFullAt reads exactly len(buf) bytes from file at offset; any short read
// (including EOF before len(buf)) returns ErrSourceChangedDuringRead.
func readFullAt(file io.ReaderAt, buf []byte, offset int64) error {
	total := 0
	for total < len(buf) {
		n, err := file.ReadAt(buf[total:], offset+int64(total))
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				if total == len(buf) {
					return nil
				}
				return ErrSourceChangedDuringRead
			}
			return err
		}
		if n == 0 {
			return ErrSourceChangedDuringRead
		}
	}
	return nil
}

// readRecords reads from a section bounded to the captured file size. consumed
// counts only accepted complete records, so the caller's next offset is always
// a record boundary.
func readRecords(
	ctx context.Context,
	source io.ReaderAt,
	start, captured, maxBytes int64,
	maxLines int,
) (records []Record, consumed int64, more bool, malformed *MalformedRecord, err error) {
	records, consumed, _, _, more, malformed, err = readRecordsWithDigests(
		ctx, source, start, captured, maxBytes, maxLines, false, nil, nil,
	)
	return records, consumed, more, malformed, err
}

// readRecordsWithDigests parses complete newline-terminated JSON records in a
// single streaming pass over [start, captured) while updating rolling prefix
// and tail SHA-256 digests directly from the exact raw bytes consumed (including
// delimiters and skipped whitespace lines). It never performs a second ReadAt
// pass over parsed bytes.
func readRecordsWithDigests(
	ctx context.Context,
	source io.ReaderAt,
	start, captured, maxBytes int64,
	maxLines int,
	trackDigests bool,
	initPrefix, initTail []byte,
) (records []Record, consumed int64, prefixSHA, tailSHA string, more bool, malformed *MalformedRecord, err error) {
	var tracker *rollingDigestTracker
	if trackDigests {
		tracker = newRollingDigestTracker(initPrefix, initTail)
	}
	digestsAt := func(endOffset int64) (string, string) {
		if tracker == nil {
			return "", ""
		}
		return tracker.digests(endOffset)
	}
	section := io.NewSectionReader(source, start, captured-start)
	reader := bufio.NewReaderSize(section, 64<<10)
	line := make([]byte, 0, 64<<10)
	var lineSize int64

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, "", "", false, nil, ctxErr
		}
		if consumed >= maxBytes && len(records) > 0 {
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, true, nil, nil
		}
		fragment, readErr := reader.ReadSlice('\n')
		complete := readErr == nil
		if readErr != nil && !errors.Is(readErr, bufio.ErrBufferFull) && !errors.Is(readErr, io.EOF) {
			return nil, 0, "", "", false, nil, readErr
		}
		lineSize += int64(len(fragment))
		line = append(line, fragment...)
		if lineSize > maxLineBytes {
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, false, &MalformedRecord{
				Offset: start + consumed, Bytes: lineSize, Reason: "record exceeds line limit",
			}, nil
		}
		if !complete {
			if errors.Is(readErr, io.EOF) {
				p, t := digestsAt(start + consumed)
				return records, consumed, p, t, false, nil, nil
			}
			continue
		}
		recordLine := line[:len(line)-1]
		nonEmpty := len(bytes.TrimSpace(recordLine)) > 0
		if nonEmpty {
			if !json.Valid(recordLine) {
				p, t := digestsAt(start + consumed)
				return records, consumed, p, t, false, &MalformedRecord{
					Offset: start + consumed, Bytes: lineSize, Reason: "invalid JSON record",
				}, nil
			}
		}
		// Feed the exact raw consumed line bytes (including trailing '\n' and
		// skipped whitespace-only lines) into the rolling digest tracker.
		if tracker != nil {
			tracker.feed(line)
		}
		recStart := start + consumed
		recEnd := recStart + lineSize
		if nonEmpty {
			p, t := digestsAt(recEnd)
			records = append(records, Record{
				Offset:       recStart,
				EndOffset:    recEnd,
				PrefixSHA256: p,
				TailSHA256:   t,
				Line:         bytes.Clone(recordLine),
			})
		}
		consumed += lineSize
		line = line[:0]
		lineSize = 0
		if len(records) >= maxLines {
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, start+consumed < captured, nil, nil
		}
	}
}
