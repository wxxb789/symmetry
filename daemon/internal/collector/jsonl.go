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
	maxHeaderVerifyBytes = 1 << 20
	MaxLocalReadBytes    = 64 << 20
	maxDeltaBytes        = MaxLocalReadBytes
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
	Line         []byte
	RowKey       string
	RowDigest    string
}

// MalformedRecord describes a record the scanner could not accept.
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
	// OversizedSingleLine is true when the single record returned exceeded the
	// local 64 MiB batch threshold and was read as an unconstrained single-line
	// batch (Rule 2). If processing/encoding/uploading that line fails, Engine
	// reports the error and advances the cursor past this line (Rule 3).
	OversizedSingleLine bool
	// LocalBudgetStopped is true when ScanJSONL stopped at the local byte
	// threshold (Rule 1) or isolated an oversized single line (Rule 2).
	LocalBudgetStopped bool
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

// ScanJSONL reads complete valid JSONL records at or beyond cur.CommittedOffset
// using the 64 MiB local batch threshold and default line limit.
func ScanJSONL(ctx context.Context, path string, cur SourceCursor) (ScanResult, error) {
	return ScanJSONLBounded(ctx, path, cur, maxDeltaBytes, maxDeltaLines)
}

// ScanJSONLVerified scans path like ScanJSONL after verifying on the exact
// opened file handle that its OS file identity and first non-empty header line
// still match the discovery-time values recorded in ref. If the pathname was
// replaced or its header rewritten after discovery, it aborts with
// ErrSourceIdentityMismatch so the engine never emits turns from an unenrolled
// checkout under a stale repository authorization.
func ScanJSONLVerified(ctx context.Context, ref SourceRef, cur SourceCursor) (ScanResult, error) {
	return scanJSONLBoundedVerified(ctx, ref.Path, ref.DiscoveryFileID, ref.DiscoveryHeaderSHA256, cur, maxDeltaBytes, maxDeltaLines)
}

// ScanJSONLBounded reads complete valid JSONL records at or beyond
// cur.CommittedOffset using the 4-rule threshold algorithm:
//  1. Threshold check: if adding the next line would exceed maxBytes (and the
//     current batch already has >= 1 record), stop and leave it for the next
//     poll (More = true).
//  2. Single line > maxBytes when the batch is empty: do NOT pre-skip; read
//     and return it as an unconstrained single-line batch (OversizedSingleLine
//     = true) so downstream per-field truncation (32 KB / 16 KB) can still
//     process and upload it.
//  3. Error handling: if that single oversized line is malformed (e.g. invalid
//     JSON), report Malformed AND advance NextOffset past the line so the
//     collector never deadlocks on one bad oversized line. Normal malformed
//     lines (<= maxBytes) stop before the line so an in-place fix can be
//     revisited.
//  4. Normal lines <= maxBytes follow the standard maxBytes / maxLines batch
//     threshold.
//
// The read is bounded to the file size captured before it starts, and stable
// size/mtime is verified AFTER the final required read.
func ScanJSONLBounded(ctx context.Context, path string, cur SourceCursor, maxBytes int64, maxLines int) (ScanResult, error) {
	return scanJSONLBoundedVerified(ctx, path, "", "", cur, maxBytes, maxLines)
}

func scanJSONLBoundedVerified(
	ctx context.Context,
	path string,
	expectedFileID string,
	expectedHeaderSHA string,
	cur SourceCursor,
	maxBytes int64,
	maxLines int,
) (ScanResult, error) {
	if maxBytes <= 0 || maxBytes > maxDeltaBytes {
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
	if err := verifyDiscoveryBinding(ctx, file, fileID, size, expectedFileID, expectedHeaderSHA); err != nil {
		return ScanResult{}, err
	}

	incarnation := cur.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}
	start := cur.CommittedOffset
	initPrefix, initTail, rewritten := verifyPrefixAndSeedState(file, cur, fileID, size)
	if rewritten || start < 0 || start > size {
		incarnation = cur.IncarnationSeq + 1
		start = 0
		rewritten = true
		initPrefix = nil
		initTail = nil
	}

	records, consumed, prefix, tail, more, oversized, budgetStopped, malformed, err := readRecordsWithDigests(
		ctx, file, start, size, maxBytes, maxLines, true, initPrefix, initTail,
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
	result := ScanResult{
		Records:             records,
		NextOffset:          next,
		IncarnationSeq:      incarnation,
		Rewritten:           rewritten,
		PrefixSHA256:        prefix,
		TailSHA256:          tail,
		FileID:              fileID,
		More:                more,
		Malformed:           malformed,
		OversizedSingleLine: oversized,
		LocalBudgetStopped:  budgetStopped,
	}
	if !more && next < size && malformed == nil {
		result.PartialBytes = size - next
	}
	return result, nil
}

// verifyDiscoveryBinding proves on the already-opened file descriptor that the
// file matches the exact OS file identity and header-line SHA-256 captured at
// discovery time. Both checks are skipped only when their expected values are
// empty (e.g. direct ScanJSONL calls without discovery metadata).
func verifyDiscoveryBinding(
	ctx context.Context,
	file io.ReaderAt,
	actualFileID string,
	size int64,
	expectedFileID string,
	expectedHeaderSHA string,
) error {
	if expectedFileID != "" && actualFileID != "" && actualFileID != expectedFileID {
		return ErrSourceIdentityMismatch
	}
	if expectedHeaderSHA == "" {
		return nil
	}
	head, err := readFirstNonEmptyLineAt(ctx, file, size, maxHeaderVerifyBytes)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return ErrSourceIdentityMismatch
	}
	if hashHex(head) != expectedHeaderSHA {
		return ErrSourceIdentityMismatch
	}
	return nil
}

// ReadHeaderAndFileID opens path non-blocking, captures its OS file identity,
// reads the first non-empty trimmed header line (bounded to maxBytes), and
// returns the header bytes, file ID, SHA-256 hex digest of the trimmed header,
// and file modification time from the SAME opened handle.
func ReadHeaderAndFileID(ctx context.Context, path string, maxBytes int) (head []byte, fileID, headerSHA string, modTime time.Time, err error) {
	if err := ctx.Err(); err != nil {
		return nil, "", "", time.Time{}, err
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return nil, "", "", time.Time{}, err
	}
	defer file.Close()
	fileID = sourceFileID(file, info)
	size := info.Size()
	modTime = info.ModTime().UTC()
	head, err = readFirstNonEmptyLineAt(ctx, file, size, maxBytes)
	if err != nil {
		return nil, "", "", time.Time{}, err
	}
	if err := ensureUnchanged(file, fileID, size, info.ModTime()); err != nil {
		return nil, "", "", time.Time{}, err
	}
	return head, fileID, hashHex(head), modTime, nil
}

func readFirstNonEmptyLineAt(ctx context.Context, source io.ReaderAt, size int64, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = maxHeaderVerifyBytes
	}
	limit := min(size, int64(maxBytes)+1)
	reader := bufio.NewReaderSize(io.NewSectionReader(source, 0, limit), min(64<<10, max(int(limit), 16)))
	var line []byte
	inspected := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fragment, readErr := reader.ReadSlice('\n')
		inspected += len(fragment)
		if inspected > maxBytes {
			return nil, errors.New("session header exceeds limit")
		}
		line = append(line, fragment...)
		if len(bytes.TrimSpace(line)) == 0 && readErr == nil {
			line = line[:0]
			continue
		}
		if len(line) > maxBytes {
			return nil, errors.New("session header exceeds limit")
		}
		if readErr == nil {
			return bytes.TrimSpace(line), nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				return trimmed, nil
			}
		}
		return nil, readErr
	}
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
	return scanSnapshotVerified(ctx, path, "", "", cur, identity)
}

// ScanSnapshotVerified runs ScanSnapshot after verifying on the opened file
// descriptor that its OS file identity and header digest still match ref.
func ScanSnapshotVerified(
	ctx context.Context,
	ref SourceRef,
	cur SourceCursor,
	identity func(Record) (id, version string, ok bool),
) (SnapshotResult, error) {
	return scanSnapshotVerified(ctx, ref.Path, ref.DiscoveryFileID, ref.DiscoveryHeaderSHA256, cur, identity)
}

func scanSnapshotVerified(
	ctx context.Context,
	path string,
	expectedFileID string,
	expectedHeaderSHA string,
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
	if err := verifyDiscoveryBinding(ctx, file, fileID, size, expectedFileID, expectedHeaderSHA); err != nil {
		return SnapshotResult{}, err
	}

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

	prefix, tail, err := committedDigests(file, offset)
	if err != nil {
		return SnapshotResult{}, err
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return SnapshotResult{}, err
	}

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
// seed its rolling digest state without re-reading parsed delta bytes.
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
	prefixLen := min(cur.CommittedOffset, int64(prefixWindowBytes))
	prefixBytes := make([]byte, prefixLen)
	if err := readFullAt(file, prefixBytes, 0); err != nil {
		return nil, nil, true
	}
	tailStart := max(int64(0), cur.CommittedOffset-int64(tailWindowBytes))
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

func committedDigests(file io.ReaderAt, committed int64) (string, string, error) {
	prefix, err := hashWindow(file, 0, committed, prefixWindowBytes)
	if err != nil {
		return "", "", err
	}
	tailStart := max(int64(0), committed-int64(tailWindowBytes))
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

// readRecords reads complete valid JSONL records from [start, captured) without
// computing per-record rolling digests (used by ScanSnapshot).
func readRecords(
	ctx context.Context,
	source io.ReaderAt,
	start, captured, maxBytes int64,
	maxLines int,
) (records []Record, consumed int64, more bool, malformed *MalformedRecord, err error) {
	records, consumed, _, _, more, _, _, malformed, err = readRecordsWithDigests(
		ctx, source, start, captured, maxBytes, maxLines, false, nil, nil,
	)
	return records, consumed, more, malformed, err
}

// readRecordsWithDigests parses complete newline-terminated JSONL records in a
// single streaming pass over [start, captured), implementing the 4-rule
// threshold algorithm:
//  1. If adding the next line would exceed maxBytes AND len(records) > 0, stop
//     before consuming that line and return More = true.
//  2. If len(records) == 0 and the single line exceeds maxBytes, read it in
//     full without pre-skipping and return it as a single-line batch
//     (oversizedSingle = true).
//  3. If an oversized single line (> maxBytes) is invalid JSON, report
//     Malformed AND advance consumed past that line so the collector never
//     deadlocks on one bad oversized line. Normal malformed lines (<= maxBytes)
//     stop before the line without advancing past it.
//  4. Normal lines <= maxBytes accumulate up to maxBytes and maxLines.
func readRecordsWithDigests(
	ctx context.Context,
	source io.ReaderAt,
	start, captured, maxBytes int64,
	maxLines int,
	trackDigests bool,
	initPrefix, initTail []byte,
) (records []Record, consumed int64, prefixSHA, tailSHA string, more bool, oversizedSingle bool, budgetStopped bool, malformed *MalformedRecord, err error) {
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
	if start >= captured {
		p, t := digestsAt(start)
		return nil, 0, p, t, false, false, false, nil, nil
	}
	bufSize := 64 << 10
	if maxBytes > 0 && maxBytes < int64(bufSize) {
		bufSize = max(int(maxBytes), 16)
	}
	section := io.NewSectionReader(source, start, captured-start)
	reader := bufio.NewReaderSize(section, bufSize)
	line := make([]byte, 0, bufSize)
	var lineSize int64

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, "", "", false, false, false, nil, ctxErr
		}
		if maxBytes > 0 && consumed >= maxBytes && (len(records) > 0 || consumed > 0) {
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, start+consumed < captured, false, start+consumed < captured, nil, nil
		}
		fragment, readErr := reader.ReadSlice('\n')
		complete := readErr == nil
		if readErr != nil && !errors.Is(readErr, bufio.ErrBufferFull) && !errors.Is(readErr, io.EOF) {
			return nil, 0, "", "", false, false, false, nil, readErr
		}
		lineSize += int64(len(fragment))
		// Rule 1: If adding this line would exceed maxBytes and we already have
		// >= 1 record in the batch (or already consumed whitespace up to cap),
		// stop BEFORE adding this line and leave it for the next poll.
		if maxBytes > 0 && (len(records) > 0 || consumed > 0) && consumed+lineSize > maxBytes {
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, start+consumed < captured, false, true, nil, nil
		}
		// P1-4: Before growing an oversized (> maxBytes) line slice on an empty
		// batch, scan ahead with a fixed-size 64 KiB buffer to prove a '\n'
		// terminator exists within [start+consumed, captured). An arbitrarily
		// large unterminated tail therefore returns immediately as partial with
		// zero large RAM allocation and cursor unchanged.
		if !complete && maxBytes > 0 && len(records) == 0 && consumed == 0 &&
			(lineSize > maxBytes || (lineSize >= int64(bufSize) && captured-start > maxBytes)) {
			if errors.Is(readErr, io.EOF) {
				p, t := digestsAt(start + consumed)
				return records, consumed, p, t, false, false, false, nil, nil
			}
			recStart := start + consumed
			// Scan ahead from the already-read byte position (recStart+lineSize)
			// with a fixed 64 KiB buffer to check whether '\n' exists at all
			// before allocating more RAM.
			remLen, foundNL, scanErr := findNewlineBounded(ctx, source, recStart+lineSize, captured)
			if scanErr != nil {
				return nil, 0, "", "", false, false, false, nil, scanErr
			}
			if !foundNL {
				p, t := digestsAt(recStart)
				return nil, 0, p, t, false, false, false, nil, nil
			}
			totalLineLen := lineSize + remLen
			isOversized := totalLineLen > maxBytes
			// Complete multi-buffer line verified: assemble once without
			// re-reading bytes already in `line`/`fragment` and without
			// redundant bytes.Clone copies.
			fullLine := make([]byte, totalLineLen)
			nCopied := copy(fullLine, line)
			nCopied += copy(fullLine[nCopied:], fragment)
			line = nil
			if err := readFullAt(source, fullLine[nCopied:], recStart+lineSize); err != nil {
				return nil, 0, "", "", false, false, false, nil, err
			}
			recordLine := fullLine[:len(fullLine)-1]
			nonEmpty := len(bytes.TrimSpace(recordLine)) > 0
			if nonEmpty && !json.Valid(recordLine) {
				mal := &MalformedRecord{
					Offset: recStart,
					Bytes:  totalLineLen,
					Reason: "invalid JSON record",
				}
				if isOversized {
					if tracker != nil {
						tracker.feed(fullLine)
					}
					consumed += totalLineLen
					p, t := digestsAt(start + consumed)
					return nil, consumed, p, t, start+consumed < captured, true, true, mal, nil
				}
				p, t := digestsAt(start + consumed)
				return records, consumed, p, t, false, false, false, mal, nil
			}
			if tracker != nil {
				tracker.feed(fullLine)
			}
			recEnd := recStart + totalLineLen
			consumed += totalLineLen
			if nonEmpty {
				p, t := digestsAt(recEnd)
				records = append(records, Record{
					Offset:       recStart,
					EndOffset:    recEnd,
					PrefixSHA256: p,
					TailSHA256:   t,
					Line:         recordLine,
				})
			}
			if isOversized && len(records) > 0 {
				p, t := digestsAt(start + consumed)
				return records, consumed, p, t, start+consumed < captured, true, true, nil, nil
			}
			if len(records) >= maxLines {
				p, t := digestsAt(start + consumed)
				return records, consumed, p, t, start+consumed < captured, false, false, nil, nil
			}
			// Re-sync the buffered reader after reading through recEnd.
			section = io.NewSectionReader(source, recEnd, captured-recEnd)
			reader.Reset(section)
			line = make([]byte, 0, bufSize)
			lineSize = 0
			continue
		}
		line = append(line, fragment...)
		if !complete {
			if errors.Is(readErr, io.EOF) {
				// Partial trailing line without '\n': hold for the next read.
				p, t := digestsAt(start + consumed)
				return records, consumed, p, t, false, false, false, nil, nil
			}
			continue
		}

		// Complete newline-terminated line.
		recordLine := line[:len(line)-1]
		nonEmpty := len(bytes.TrimSpace(recordLine)) > 0
		isOversized := maxBytes > 0 && lineSize > maxBytes
		if nonEmpty && !json.Valid(recordLine) {
			mal := &MalformedRecord{
				Offset: start + consumed,
				Bytes:  lineSize,
				Reason: "invalid JSON record",
			}
			if isOversized && len(records) == 0 {
				// Rule 3: oversized single line failed validation — report the
				// error and advance past it so the collector never deadlocks.
				if tracker != nil {
					tracker.feed(line)
				}
				consumed += lineSize
				p, t := digestsAt(start + consumed)
				return nil, consumed, p, t, start+consumed < captured, true, true, mal, nil
			}
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, false, false, false, mal, nil
		}

		if tracker != nil {
			tracker.feed(line)
		}
		recStart := start + consumed
		recEnd := recStart + lineSize
		consumed += lineSize
		if nonEmpty {
			p, t := digestsAt(recEnd)
			recCopy := bytes.Clone(recordLine)
			if isOversized {
				// Hand off ownership of line directly without duplicating an
				// oversized buffer.
				recCopy = recordLine
				line = nil
			}
			records = append(records, Record{
				Offset:       recStart,
				EndOffset:    recEnd,
				PrefixSHA256: p,
				TailSHA256:   t,
				Line:         recCopy,
			})
		}
		if line != nil {
			line = line[:0]
		}
		lineSize = 0

		// Rule 2: an oversized single line (> maxBytes) is emitted immediately
		// as its own single-line batch; leave subsequent lines for the next poll.
		if isOversized && len(records) > 0 {
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, start+consumed < captured, true, true, nil, nil
		}
		if len(records) >= maxLines {
			p, t := digestsAt(start + consumed)
			return records, consumed, p, t, start+consumed < captured, false, false, nil, nil
		}
	}
}

// findNewlineBounded scans [start, captured) using a fixed 64 KiB buffer to
// check whether a '\n' terminator exists and returns the exact byte length of
// the line including '\n'. It never allocates proportional to line size.
func findNewlineBounded(ctx context.Context, source io.ReaderAt, start, captured int64) (lineLen int64, found bool, err error) {
	var buf [64 << 10]byte
	pos := start
	for pos < captured {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, false, ctxErr
		}
		toRead := min(int64(len(buf)), captured-pos)
		n, readErr := source.ReadAt(buf[:toRead], pos)
		if n > 0 {
			if idx := bytes.IndexByte(buf[:n], '\n'); idx >= 0 {
				return (pos - start) + int64(idx) + 1, true, nil
			}
			pos += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if pos < captured {
					return 0, false, ErrSourceChangedDuringRead
				}
				return 0, false, nil
			}
			return 0, false, readErr
		}
		if n == 0 {
			return 0, false, ErrSourceChangedDuringRead
		}
	}
	return 0, false, nil
}

// rollingDigestTracker computes exact [0, min(end, 64KiB)) prefix SHA-256 and
// [max(0, end-64KiB), end) rolling tail SHA-256 directly from the exact raw
// bytes consumed by the parser (including delimiters and skipped whitespace).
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
		t.tailBuf = append(t.tailBuf[:0], take...)
	}
	return t
}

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
