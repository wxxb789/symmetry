package collector

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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
	rewritten := isRewritten(file, cur, fileID, size, true)
	if rewritten {
		incarnation = cur.IncarnationSeq + 1
		start = 0
	}
	if start < 0 || start > size {
		start = 0
		rewritten = true
		incarnation = cur.IncarnationSeq + 1
	}

	records, consumed, more, malformed, err := readRecords(
		ctx, file, start, size, maxDeltaBytes, maxDeltaLines,
	)
	if err != nil {
		return ScanResult{}, err
	}
	next := start + consumed
	if next > size {
		return ScanResult{}, ErrSourceChangedDuringRead
	}
	if err := computeRecordDigests(file, records); err != nil {
		return ScanResult{}, err
	}
	prefix, tail, err := committedDigests(file, next)
	if err != nil {
		return ScanResult{}, err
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
	if !more {
		for key := range committed {
			if _, present := winners[key]; !present {
				delete(committed, key)
			}
		}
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

func isRewritten(file *os.File, cur SourceCursor, fileID string, size int64, verifyDigests bool) bool {
	if cur.IncarnationSeq <= 0 || cur.CommittedOffset <= 0 {
		return false
	}
	if size < cur.CommittedOffset {
		return true
	}
	if cur.FileID != "" && fileID != "" && cur.FileID != fileID {
		return true
	}
	if !verifyDigests {
		return false
	}
	prefix, tail, err := committedDigests(file, cur.CommittedOffset)
	if err != nil {
		return true
	}
	if cur.PrefixSHA256 != "" && prefix != cur.PrefixSHA256 {
		return true
	}
	return cur.TailSHA256 != "" && tail != cur.TailSHA256
}

// computeRecordDigests populates PrefixSHA256 and TailSHA256 on every record
// from the SAME verified open file descriptor in O(delta_bytes) time using a
// single streaming prefix hash and a rolling 64 KiB tail buffer.
// Must run BEFORE ensureUnchanged so the entire read generation is certified.
func computeRecordDigests(file *os.File, records []Record) error {
	if len(records) == 0 {
		return nil
	}
	var fullPrefixSHA string
	var haveFullPrefix bool
	maxEnd := records[len(records)-1].EndOffset
	if maxEnd >= prefixWindowBytes {
		sha, err := hashWindow(file, 0, prefixWindowBytes, prefixWindowBytes)
		if err != nil {
			return err
		}
		fullPrefixSHA = sha
		haveFullPrefix = true
	}

	startOffset := records[0].Offset
	tailBuf := make([]byte, 0, tailWindowBytes)
	if startOffset > 0 {
		winStart := startOffset - tailWindowBytes
		if winStart < 0 {
			winStart = 0
		}
		tailBuf = make([]byte, startOffset-winStart)
		if err := readFullAt(file, tailBuf, winStart); err != nil {
			return err
		}
	}
	cursor := startOffset
	var gapBuf []byte
	for i := range records {
		rec := &records[i]
		end := rec.EndOffset
		if end <= 0 {
			continue
		}
		if haveFullPrefix && end >= prefixWindowBytes {
			rec.PrefixSHA256 = fullPrefixSHA
		} else {
			sha, err := hashWindow(file, 0, end, prefixWindowBytes)
			if err != nil {
				return err
			}
			rec.PrefixSHA256 = sha
		}
		if end > cursor {
			advance := end - cursor
			if advance >= tailWindowBytes {
				tailBuf = tailBuf[:tailWindowBytes]
				if err := readFullAt(file, tailBuf, end-tailWindowBytes); err != nil {
					return err
				}
			} else {
				if cap(gapBuf) < int(advance) {
					gapBuf = make([]byte, advance)
				} else {
					gapBuf = gapBuf[:advance]
				}
				if err := readFullAt(file, gapBuf, cursor); err != nil {
					return err
				}
				total := len(tailBuf) + len(gapBuf)
				if total <= tailWindowBytes {
					tailBuf = append(tailBuf, gapBuf...)
				} else {
					keep := tailWindowBytes - len(gapBuf)
					if keep > 0 {
						copy(tailBuf[:keep], tailBuf[len(tailBuf)-keep:])
						tailBuf = append(tailBuf[:keep], gapBuf...)
					} else {
						tailBuf = append(tailBuf[:0], gapBuf[len(gapBuf)-tailWindowBytes:]...)
					}
				}
			}
			cursor = end
		}
		rec.TailSHA256 = hashHex(tailBuf)
	}
	return nil
}

func committedDigests(file *os.File, committed int64) (string, string, error) {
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

func hashWindow(file *os.File, start, end, window int64) (string, error) {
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
	section := io.NewSectionReader(source, start, captured-start)
	reader := bufio.NewReaderSize(section, 64<<10)
	line := make([]byte, 0, 64<<10)
	var lineSize int64

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, false, nil, ctxErr
		}
		if consumed >= maxBytes && len(records) > 0 {
			return records, consumed, true, nil, nil
		}
		fragment, readErr := reader.ReadSlice('\n')
		complete := readErr == nil
		if readErr != nil && !errors.Is(readErr, bufio.ErrBufferFull) && !errors.Is(readErr, io.EOF) {
			return nil, 0, false, nil, readErr
		}
		lineSize += int64(len(fragment))
		line = append(line, fragment...)
		if lineSize > maxLineBytes {
			return records, consumed, false, &MalformedRecord{
				Offset: start + consumed, Bytes: lineSize, Reason: "record exceeds line limit",
			}, nil
		}
		if !complete {
			if errors.Is(readErr, io.EOF) {
				return records, consumed, false, nil, nil
			}
			continue
		}
		recordLine := line[:len(line)-1]
		if len(bytes.TrimSpace(recordLine)) > 0 {
			if !json.Valid(recordLine) {
				return records, consumed, false, &MalformedRecord{
					Offset: start + consumed, Bytes: lineSize, Reason: "invalid JSON record",
				}, nil
			}
			records = append(records, Record{
				Offset:    start + consumed,
				EndOffset: start + consumed + lineSize,
				Line:      bytes.Clone(recordLine),
			})
		}
		consumed += lineSize
		line = line[:0]
		lineSize = 0
		if len(records) >= maxLines {
			return records, consumed, start+consumed < captured, nil, nil
		}
	}
}
