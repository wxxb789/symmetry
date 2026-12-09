package collector

import (
	"context"
	"errors"
	"fmt"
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

type Record struct {
	Offset       int64
	EndOffset    int64
	PrefixSHA256 string
	TailSHA256   string
	// PrefixRangeSHA256 is the SHA-256 hex digest of raw stream bytes
	// [scanStartOffset, EndOffset) (including intervening blank lines and
	// delimiters) computed in the single read pass that produced this Record.
	PrefixRangeSHA256 string
	Line              []byte
	RowKey            string
	RowDigest         string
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
	// RangeSHA256 is the SHA-256 hex digest of raw bytes [StartOffset, NextOffset)
	// computed directly from the exact bytes read during this single pass.
	RangeSHA256 string
	StartOffset int64
	// RawBytesRead reports the exact number of raw file bytes read from the
	// underlying file during this scan (including prefix/tail verification).
	RawBytesRead int64
	// RawPrefixBytesRead reports bytes read specifically for cursor prefix/tail
	// window verification.
	RawPrefixBytesRead int64
	// BudgetHit is true when the scan stopped due to byte budget exhaustion.
	BudgetHit bool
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
// offset using default page bounds (maxDeltaBytes / maxDeltaLines).
func ScanJSONL(ctx context.Context, path string, cur SourceCursor) (ScanResult, error) {
	return ScanJSONLBounded(ctx, path, cur, maxDeltaBytes, maxDeltaLines)
}

// ScanJSONLBounded reads at most maxBytes / maxLines of complete accepted
// records at or beyond the committed offset. The read is bounded to the file
// size captured before it starts, and stable size/mtime is verified AFTER the
// final required read, rejecting both growth and short reads.
func ScanJSONLBounded(ctx context.Context, path string, cur SourceCursor, maxBytes int64, maxLines int) (ScanResult, error) {
	return ScanJSONLBoundedStrict(ctx, path, cur, maxBytes, maxLines, false)
}

// ScanJSONLBoundedStrict behaves like ScanJSONLBounded, additionally enforcing
// strictCap pre-I/O across BOTH cursor prefix/tail window verification and
// stream record scanning so total raw bytes read from disk NEVER exceed
// maxBytes when strictCap is true (P2-R15b).
func ScanJSONLBoundedStrict(ctx context.Context, path string, cur SourceCursor, maxBytes int64, maxLines int, strictCap bool) (ScanResult, error) {
	if maxBytes <= 0 {
		if !strictCap {
			maxBytes = maxDeltaBytes
		}
	} else if maxBytes > maxDeltaBytes {
		maxBytes = maxDeltaBytes
	}
	if maxLines <= 0 || maxLines > maxDeltaLines {
		maxLines = maxDeltaLines
	}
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
	if strictCap && maxBytes <= 0 {
		return ScanResult{
			NextOffset:     cur.CommittedOffset,
			StartOffset:    cur.CommittedOffset,
			IncarnationSeq: incarnation,
			PrefixSHA256:   cur.PrefixSHA256,
			TailSHA256:     cur.TailSHA256,
			FileID:         fileID,
			More:           cur.CommittedOffset < size,
			BudgetHit:      true,
		}, nil
	}
	windowNeed := cursorWindowBytesNeeded(cur, fileID, size)
	if strictCap && maxBytes > 0 && windowNeed > maxBytes {
		return ScanResult{
			NextOffset:     cur.CommittedOffset,
			StartOffset:    cur.CommittedOffset,
			IncarnationSeq: incarnation,
			PrefixSHA256:   cur.PrefixSHA256,
			TailSHA256:     cur.TailSHA256,
			FileID:         fileID,
			More:           cur.CommittedOffset < size,
			BudgetHit:      true,
		}, nil
	}
	var verifyBytes int64
	var initPrefix, initTail []byte
	var rewritten bool
	if maxBytes > 0 {
		windowCap := maxBytes
		if !strictCap && windowCap < windowNeed {
			windowCap = windowNeed
		}
		initPrefix, initTail, verifyBytes, rewritten, _ = verifyPrefixAndSeedStateBudgeted(file, cur, fileID, size, windowCap)
	} else {
		initPrefix, initTail, verifyBytes, rewritten = verifyPrefixAndSeedState(file, cur, fileID, size)
	}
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
	streamMaxBytes := maxBytes
	if maxBytes > 0 {
		streamMaxBytes = maxBytes - verifyBytes
		if streamMaxBytes <= 0 {
			if strictCap {
				if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
					return ScanResult{}, err
				}
				return ScanResult{
					NextOffset:         start,
					StartOffset:        start,
					IncarnationSeq:     incarnation,
					Rewritten:          rewritten,
					PrefixSHA256:       cur.PrefixSHA256,
					TailSHA256:         cur.TailSHA256,
					FileID:             fileID,
					More:               start < size,
					RawBytesRead:       verifyBytes,
					RawPrefixBytesRead: verifyBytes,
					BudgetHit:          true,
				}, nil
			}
			streamMaxBytes = 1
		}
	}

	records, consumed, rawRead, prefix, tail, rangeSHA, more, malformed, err := readRecordsWithDigestsStrict(
		ctx, file, start, size, streamMaxBytes, maxLines, true, initPrefix, initTail, strictCap,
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
		Records:            records,
		NextOffset:         next,
		IncarnationSeq:     incarnation,
		Rewritten:          rewritten,
		PrefixSHA256:       prefix,
		TailSHA256:         tail,
		FileID:             fileID,
		More:               more,
		Malformed:          malformed,
		RangeSHA256:        rangeSHA,
		StartOffset:        start,
		RawBytesRead:       verifyBytes + rawRead,
		RawPrefixBytesRead: verifyBytes,
	}
	if !more && next < size {
		result.PartialBytes = size - next
	}
	return result, nil
}

// VerifyJSONLCursor verifies ONLY the existing cursor's file identity, size,
// and prefix/tail digests without reading any record bytes at or beyond
// cur.CommittedOffset. Reports RawBytesRead so callers charge the exact
// verification I/O against their single poll budget (P2-R14c).
func VerifyJSONLCursor(ctx context.Context, path string, cur SourceCursor) (ScanResult, error) {
	return VerifyJSONLCursorBudgeted(ctx, path, cur, 0)
}

// VerifyJSONLCursorBudgeted verifies ONLY the existing cursor's file identity,
// size, and prefix/tail digests, debiting window reads pre-I/O against
// maxBytes when maxBytes > 0 (P2-R15b).
func VerifyJSONLCursorBudgeted(ctx context.Context, path string, cur SourceCursor, maxBytes int64) (ScanResult, error) {
	if err := ctx.Err(); err != nil {
		return ScanResult{}, err
	}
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
	var verifyBytes int64
	var rewritten, hitBudget bool
	if maxBytes > 0 {
		_, _, verifyBytes, rewritten, hitBudget = verifyPrefixAndSeedStateBudgeted(file, cur, fileID, size, maxBytes)
		if hitBudget {
			return ScanResult{
				NextOffset:     cur.CommittedOffset,
				StartOffset:    cur.CommittedOffset,
				IncarnationSeq: incarnation,
				PrefixSHA256:   cur.PrefixSHA256,
				TailSHA256:     cur.TailSHA256,
				FileID:         fileID,
				More:           true,
				BudgetHit:      true,
			}, nil
		}
	} else {
		_, _, verifyBytes, rewritten = verifyPrefixAndSeedState(file, cur, fileID, size)
	}
	if cur.CommittedOffset < 0 || cur.CommittedOffset > size {
		rewritten = true
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return ScanResult{}, err
	}
	if rewritten {
		return ScanResult{
			IncarnationSeq:     cur.IncarnationSeq + 1,
			Rewritten:          true,
			FileID:             fileID,
			More:               size > 0,
			RawBytesRead:       verifyBytes,
			RawPrefixBytesRead: verifyBytes,
		}, nil
	}
	return ScanResult{
		NextOffset:         cur.CommittedOffset,
		StartOffset:        cur.CommittedOffset,
		IncarnationSeq:     incarnation,
		Rewritten:          false,
		PrefixSHA256:       cur.PrefixSHA256,
		TailSHA256:         cur.TailSHA256,
		FileID:             fileID,
		More:               cur.CommittedOffset < size,
		RawBytesRead:       verifyBytes,
		RawPrefixBytesRead: verifyBytes,
	}, nil
}

// ProbePageResult captures one bounded read-only probe step over a JSONL file.
// NextOffset is the verified byte offset immediately after the last inspected
// record, PrefixSHA256 is the [0, min(NextOffset, 64KiB)) digest and
// TailSHA256 is the [max(0, NextOffset-64KiB), NextOffset) digest when
// NextOffset > 0. ConsumedBytes and RecordsRead report exact work performed so
// callers can enforce strict per-poll work budgets. More reports whether
// complete records remain beyond NextOffset.
type ProbePageResult struct {
	NextOffset   int64
	PrefixSHA256 string
	TailSHA256   string
	// RangeSHA256 is the exact SHA-256 hex digest of raw bytes [startOffset, NextOffset)
	// computed directly from the exact bytes read during this single probe pass.
	RangeSHA256   string
	FileSize      int64
	ConsumedBytes int64
	RawBytesRead  int64
	RecordsRead   int
	More          bool
	Rewritten     bool
	Stopped       bool
	BudgetHit     bool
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
	return ProbeJSONLPageStrict(
		ctx, path, expectedFileID,
		startOffset, endOffset, expectedPrefixSHA, expectedTailSHA,
		maxBytes, maxLines, false, visit,
	)
}

// ProbeJSONLPageStrict behaves like ProbeJSONLPageBounded, additionally
// accepting strictCap: when strictCap is true, even the very first record
// cannot read past maxBytes on the underlying file (used when prior I/O in the
// same poll already spent part of the budget, P2-R14c). Cursor window reads
// (prefix/tail verification) are debited pre-I/O against the SAME maxBytes cap
// so total RawBytesRead (windows + stream) never exceeds maxBytes when
// strictCap is true (P2-R15b).
func ProbeJSONLPageStrict(
	ctx context.Context,
	path string,
	expectedFileID string,
	startOffset int64,
	endOffset int64,
	expectedPrefixSHA string,
	expectedTailSHA string,
	maxBytes int64,
	maxLines int,
	strictCap bool,
	visit func(Record) bool,
) (ProbePageResult, error) {
	if path == "" || startOffset < 0 || visit == nil {
		return ProbePageResult{}, nil
	}
	if maxBytes <= 0 {
		if strictCap {
			return ProbePageResult{NextOffset: startOffset, PrefixSHA256: expectedPrefixSHA, TailSHA256: expectedTailSHA, More: true, BudgetHit: true}, nil
		}
		maxBytes = maxDeltaBytes
	}
	if maxBytes > maxDeltaBytes {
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
	var verifyBytes int64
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
		var rewritten, hitWinBudget bool
		if strictCap {
			initPrefix, initTail, verifyBytes, rewritten, hitWinBudget = verifyPrefixAndSeedStateBudgeted(file, probeCur, fileID, size, maxBytes)
		} else {
			winCap := maxBytes
			if need := cursorWindowBytesNeeded(probeCur, fileID, size); winCap < need {
				winCap = need
			}
			initPrefix, initTail, verifyBytes, rewritten, hitWinBudget = verifyPrefixAndSeedStateBudgeted(file, probeCur, fileID, size, winCap)
		}
		if hitWinBudget {
			return ProbePageResult{
				NextOffset:   startOffset,
				PrefixSHA256: expectedPrefixSHA,
				TailSHA256:   expectedTailSHA,
				FileSize:     size,
				More:         startOffset < size,
				BudgetHit:    true,
			}, nil
		}
		if rewritten {
			return ProbePageResult{Rewritten: true, RawBytesRead: verifyBytes}, nil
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
			RawBytesRead: verifyBytes,
		}, nil
	}
	streamMaxBytes := maxBytes - verifyBytes
	if streamMaxBytes <= 0 {
		if strictCap {
			if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
				return ProbePageResult{}, err
			}
			return ProbePageResult{
				NextOffset:   startOffset,
				PrefixSHA256: expectedPrefixSHA,
				TailSHA256:   expectedTailSHA,
				FileSize:     size,
				RawBytesRead: verifyBytes,
				More:         startOffset < readLimit,
				BudgetHit:    true,
			}, nil
		}
		streamMaxBytes = 1
	}
	visited, consumed, rawRead, prefix, tail, rangeSHA, more, stopped, malformed, readErr := streamRecordsWithDigests(
		ctx, file, startOffset, readLimit, streamMaxBytes, maxLines, true, initPrefix, initTail, strictCap, visit,
	)
	if readErr != nil {
		return ProbePageResult{}, readErr
	}
	next := startOffset + consumed
	if next > readLimit {
		return ProbePageResult{}, ErrSourceChangedDuringRead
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
		RangeSHA256:   rangeSHA,
		FileSize:      size,
		ConsumedBytes: consumed,
		RawBytesRead:  verifyBytes + rawRead,
		RecordsRead:   visited,
		More:          more,
		Stopped:       stopped,
		BudgetHit:     more && !stopped && visited < maxLines && malformed == nil,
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
func verifyPrefixAndSeedState(file io.ReaderAt, cur SourceCursor, fileID string, size int64) (initPrefix, initTail []byte, rawRead int64, rewritten bool) {
	if cur.IncarnationSeq <= 0 || cur.CommittedOffset <= 0 {
		return nil, nil, 0, false
	}
	if size < cur.CommittedOffset {
		return nil, nil, 0, true
	}
	if cur.FileID != "" && fileID != "" && cur.FileID != fileID {
		return nil, nil, 0, true
	}
	prefixLen := cur.CommittedOffset
	if prefixLen > prefixWindowBytes {
		prefixLen = prefixWindowBytes
	}
	prefixBytes := make([]byte, prefixLen)
	if err := readFullAt(file, prefixBytes, 0); err != nil {
		return nil, nil, prefixLen, true
	}
	rawRead += prefixLen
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
			return nil, nil, rawRead + tailLen, true
		}
		rawRead += tailLen
	}
	if cur.PrefixSHA256 != "" && hashHex(prefixBytes) != cur.PrefixSHA256 {
		return nil, nil, rawRead, true
	}
	if cur.TailSHA256 != "" && hashHex(tailBytes) != cur.TailSHA256 {
		return nil, nil, rawRead, true
	}
	return prefixBytes, tailBytes, rawRead, false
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
	records, consumed, _, _, _, _, more, malformed, err = readRecordsWithDigests(
		ctx, source, start, captured, maxBytes, maxLines, false, nil, nil,
	)
	return records, consumed, more, malformed, err
}

func readRecordsWithDigests(
	ctx context.Context,
	source io.ReaderAt,
	start, captured, maxBytes int64,
	maxLines int,
	trackDigests bool,
	initPrefix, initTail []byte,
) (records []Record, consumed int64, rawBytesRead int64, prefixSHA, tailSHA, rangeSHA string, more bool, malformed *MalformedRecord, err error) {
	return readRecordsWithDigestsStrict(ctx, source, start, captured, maxBytes, maxLines, trackDigests, initPrefix, initTail, false)
}

func readRecordsWithDigestsStrict(
	ctx context.Context,
	source io.ReaderAt,
	start, captured, maxBytes int64,
	maxLines int,
	trackDigests bool,
	initPrefix, initTail []byte,
	strictCap bool,
) (records []Record, consumed int64, rawBytesRead int64, prefixSHA, tailSHA, rangeSHA string, more bool, malformed *MalformedRecord, err error) {
	_, consumed, rawBytesRead, prefixSHA, tailSHA, rangeSHA, more, _, malformed, err = streamRecordsWithDigests(
		ctx, source, start, captured, maxBytes, maxLines, trackDigests, initPrefix, initTail, strictCap,
		func(rec Record) bool {
			records = append(records, rec)
			return true
		},
	)
	return records, consumed, rawBytesRead, prefixSHA, tailSHA, rangeSHA, more, malformed, err
}
