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
	maxRowDigests        = 8192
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
// only rows that must be emitted: one canonical row per identity, and only
// when that row is new or changed.
type SnapshotResult struct {
	Records        []Record
	NextOffset     int64
	PageOffset     int64
	More           bool
	IncarnationSeq int
	Rewritten      bool
	PrefixSHA256   string
	TailSHA256     string
	FileID         string
	RowDigests     map[string]RowDigest
	Malformed      *MalformedRecord
}

// ScanJSONL reads only complete accepted records at or beyond the committed
// offset. The read is bounded to the file size captured before it starts, so a
// concurrent append can never move the cursor past a record the parser did not
// return. A shrink, a new file identity, or a changed committed head/tail
// digest opens a new incarnation and replays from offset zero; a same-size
// rewrite outside both digest windows is not detected by design.
func ScanJSONL(ctx context.Context, path string, cur SourceCursor) (ScanResult, error) {
	file, info, err := openRegularFile(path)
	if err != nil {
		return ScanResult{}, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	size := info.Size()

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
	if err := ensureUnchanged(file, size, info.ModTime()); err != nil {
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

// ScanSnapshot reads one bounded page of a mutable-record container, resolves
// each native row identity to its canonical version by (version, digest), and
// returns only new or changed rows. Rows are paged so a growing snapshot is
// never an uncollectable file, and the ledger is a bounded overlap window.
func ScanSnapshot(
	ctx context.Context,
	path string,
	cur SourceCursor,
	identity func(Record) (id, version string, ok bool),
) (SnapshotResult, error) {
	file, info, err := openRegularFile(path)
	if err != nil {
		return SnapshotResult{}, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	size := info.Size()

	rewritten := isRewritten(file, cur, fileID, size, false)
	pageStart := cur.PageOffset
	if rewritten || pageStart < 0 || pageStart > size {
		pageStart = 0
	}
	records, consumed, more, malformed, err := readRecords(
		ctx, file, pageStart, size, maxSnapshotPageBytes, maxSnapshotPageRows,
	)
	if err != nil {
		return SnapshotResult{}, err
	}
	if err := ensureUnchanged(file, size, info.ModTime()); err != nil {
		return SnapshotResult{}, err
	}
	pageEnd := pageStart + consumed
	if pageEnd > size {
		return SnapshotResult{}, ErrSourceChangedDuringRead
	}

	type rowState struct {
		digest  string
		version string
		record  Record
	}
	rows := make(map[string]rowState, len(records))
	order := make([]string, 0, len(records))
	for _, record := range records {
		id, version, ok := identity(record)
		if !ok || id == "" {
			continue
		}
		digest := hashHex(record.Line)
		current, seen := rows[id]
		if !seen {
			order = append(order, id)
			rows[id] = rowState{digest: digest, version: version, record: record}
			continue
		}
		if canonicalBetter(version, digest, current.version, current.digest) {
			rows[id] = rowState{digest: digest, version: version, record: record}
		}
	}

	ledger := make(map[string]RowDigest, len(rows))
	if !rewritten {
		ledger = maps.Clone(cur.RowDigests)
		if ledger == nil {
			ledger = make(map[string]RowDigest, len(rows))
		}
	}
	for _, id := range order {
		ledger[id] = RowDigest{Digest: rows[id].digest, Version: rows[id].version}
	}
	if len(ledger) > maxRowDigests {
		for id := range ledger {
			if _, keep := rows[id]; !keep {
				delete(ledger, id)
			}
		}
		if len(ledger) > maxRowDigests {
			for _, id := range slices.Sorted(maps.Keys(ledger))[maxRowDigests:] {
				delete(ledger, id)
			}
		}
	}

	emit := make([]Record, 0, len(order))
	for _, id := range order {
		row := rows[id]
		previous, seen := cur.RowDigests[id]
		if rewritten || !seen || previous.Digest != row.digest {
			emit = append(emit, row.record)
		}
	}

	incarnation := cur.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}
	if rewritten {
		incarnation = cur.IncarnationSeq + 1
	}
	prefix, tail, err := committedDigests(file, pageEnd)
	if err != nil {
		return SnapshotResult{}, err
	}
	nextPage := int64(0)
	if pageEnd < size && malformed == nil {
		nextPage = pageEnd
		more = true
	} else {
		more = false
	}
	result := SnapshotResult{
		Records:        emit,
		NextOffset:     pageEnd,
		PageOffset:     nextPage,
		More:           more,
		IncarnationSeq: incarnation,
		Rewritten:      rewritten,
		PrefixSHA256:   prefix,
		TailSHA256:     tail,
		FileID:         fileID,
		RowDigests:     ledger,
		Malformed:      malformed,
	}
	return result, nil
}

func canonicalBetter(version, digest, otherVersion, otherDigest string) bool {
	if version != otherVersion {
		return version > otherVersion
	}
	return digest > otherDigest
}

func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", ErrSourceNotRegular, path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() {
		file.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrSourceNotRegular, path)
	}
	return file, opened, nil
}

func ensureUnchanged(file *os.File, captured int64, modTime time.Time) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() < captured || !info.ModTime().Equal(modTime) {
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
	read, err := file.ReadAt(buffer, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return hashHex(buffer[:read]), nil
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
