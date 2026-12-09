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
type Record struct {
	Offset int64
	Line   []byte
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
// across the entire snapshot generation, and only when that winner is new or
// changed compared to the previously committed RowDigests.
type SnapshotResult struct {
	Records            []Record
	NextOffset         int64
	PageOffset         int64
	More               bool
	IncarnationSeq     int
	Rewritten          bool
	PrefixSHA256       string
	TailSHA256         string
	FileID             string
	SnapshotGeneration string
	RowDigests         map[string]RowDigest
	Malformed          *MalformedRecord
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
// deterministic key order without replaying unchanged rows on replacement,
// reordering, or large row counts.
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

	generation, err := snapshotGeneration(file, fileID, size, modTime)
	if err != nil {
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
			digest := hashHex(record.Line)
			current, seen := winners[id]
			if !seen || canonicalBetter(version, digest, current.version, current.digest) {
				winners[id] = winner{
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

	committed := maps.Clone(cur.RowDigests)
	if committed == nil {
		committed = make(map[string]RowDigest, len(winners))
	}

	// Select changed or new canonical winners in deterministic ID order so
	// pagination across a single snapshot generation is stable and resumable.
	changedIDs := make([]string, 0, len(winners))
	for _, id := range slices.Sorted(maps.Keys(winners)) {
		win := winners[id]
		if prev, seen := committed[id]; seen && prev.Digest == win.digest {
			continue
		}
		changedIDs = append(changedIDs, id)
	}

	emit := make([]Record, 0, min(len(changedIDs), maxSnapshotPageRows))
	var emittedBytes int64
	emittedCount := 0
	for _, id := range changedIDs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return SnapshotResult{}, ctxErr
		}
		win := winners[id]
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
		emit = append(emit, Record{Offset: win.offset, Line: line})
		committed[id] = RowDigest{Digest: win.digest, Version: win.version}
		emittedBytes += win.length
		emittedCount++
	}
	more := emittedCount < len(changedIDs)

	// Recompute committed digests before the final file-stability check.
	prefix, tail, err := committedDigests(file, offset)
	if err != nil {
		return SnapshotResult{}, err
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return SnapshotResult{}, err
	}

	// Only prune vanished rows once the snapshot has finished draining so a
	// still-pending generation keeps its complete committed set; never evict
	// active present rows from the ledger (up to maxSnapshotRowBudget).
	if !more {
		for id := range committed {
			if _, present := winners[id]; !present {
				delete(committed, id)
			}
		}
		if len(committed) > maxSnapshotRowBudget {
			for _, id := range slices.Sorted(maps.Keys(committed))[maxSnapshotRowBudget:] {
				delete(committed, id)
			}
		}
	}

	incarnation := cur.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}
	nextPage := int64(0)
	nextGen := ""
	if more {
		nextPage = int64(emittedCount)
		nextGen = generation
	}

	return SnapshotResult{
		Records:            emit,
		NextOffset:         offset,
		PageOffset:         nextPage,
		More:               more,
		IncarnationSeq:     incarnation,
		Rewritten:          false,
		PrefixSHA256:       prefix,
		TailSHA256:         tail,
		FileID:             fileID,
		SnapshotGeneration: nextGen,
		RowDigests:         committed,
		Malformed:          malformed,
	}, nil
}

// FileID returns the OS-native file identity string for an opened regular file.
func FileID(file *os.File, info os.FileInfo) string {
	return sourceFileID(file, info)
}

func snapshotGeneration(file *os.File, fileID string, size int64, modTime time.Time) (string, error) {
	prefix, tail, err := committedDigests(file, size)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(fileID))
	h.Write([]byte{0})
	h.Write([]byte(fmt.Sprintf("%d:%d", size, modTime.UnixNano())))
	h.Write([]byte{0})
	h.Write([]byte(prefix))
	h.Write([]byte{0})
	h.Write([]byte(tail))
	return hex.EncodeToString(h.Sum(nil)), nil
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
			records = append(records, Record{Offset: start + consumed, Line: bytes.Clone(recordLine)})
		}
		consumed += lineSize
		line = line[:0]
		lineSize = 0
		if len(records) >= maxLines {
			return records, consumed, start+consumed < captured, nil, nil
		}
	}
}
