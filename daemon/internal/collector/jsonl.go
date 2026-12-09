package collector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
)

const (
	prefixWindowBytes = 64 << 10
	maxLineBytes      = 16 << 20
	maxDeltaBytes     = 8 << 20
	maxDeltaLines     = 2048
	maxSnapshotBytes  = 32 << 20
	maxRowDigests     = 8192
)

// Record is one complete newline-terminated JSONL record. Skipped marks an
// oversized record that was drained and must not be decoded.
type Record struct {
	Offset  int64
	Line    []byte
	Skipped bool
}

type ScanResult struct {
	Records        []Record
	NextOffset     int64
	PartialBytes   int64
	IncarnationSeq int
	Rewritten      bool
	PrefixSHA256   string
	FileID         string
	TotalSize      int64
	More           bool
}

// SnapshotResult is one scan of a mutable-record source. Records contains only
// rows to emit: all rows after a rewrite, otherwise only newly seen row ids.
type SnapshotResult struct {
	Records        []Record
	NextOffset     int64
	PartialBytes   int64
	IncarnationSeq int
	Rewritten      bool
	PrefixSHA256   string
	FileID         string
	TotalSize      int64
	RowDigests     map[string]string
}

// ScanJSONL reads only complete records at or beyond the committed offset.
// A shrink, a changed committed-head digest, or a new file identity opens a
// new incarnation and replays from offset zero.
func ScanJSONL(ctx context.Context, path string, cur SourceCursor) (ScanResult, error) {
	file, err := os.Open(path)
	if err != nil {
		return ScanResult{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return ScanResult{}, err
	}
	fileID := sourceFileID(file, info)
	size := info.Size()

	incarnation := cur.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}
	start := cur.CommittedOffset
	rewritten := false
	if cur.IncarnationSeq > 0 && cur.CommittedOffset > 0 {
		rewritten = size < cur.CommittedOffset ||
			(cur.FileID != "" && fileID != "" && cur.FileID != fileID) ||
			committedHeadChanged(file, cur)
	}
	if rewritten {
		incarnation = cur.IncarnationSeq + 1
		start = 0
	}

	records, consumed, more, err := readRecords(ctx, file, start, maxDeltaBytes, maxDeltaLines)
	if err != nil {
		return ScanResult{}, err
	}
	next := start + consumed
	if next > size {
		next = size
	}
	prefix, err := hashPrefix(file, next)
	if err != nil {
		return ScanResult{}, err
	}
	result := ScanResult{
		Records:        records,
		NextOffset:     next,
		IncarnationSeq: incarnation,
		Rewritten:      rewritten,
		PrefixSHA256:   prefix,
		FileID:         fileID,
		TotalSize:      size,
		More:           more,
	}
	if !more && next < size {
		result.PartialBytes = size - next
	}
	return result, nil
}

// ScanSnapshot reads a bounded mutable-record container, detects in-place row
// revisions by content digest, and returns the rows that must be emitted.
func ScanSnapshot(
	ctx context.Context,
	path string,
	cur SourceCursor,
	identity func(Record) (string, bool),
) (SnapshotResult, error) {
	file, err := os.Open(path)
	if err != nil {
		return SnapshotResult{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return SnapshotResult{}, err
	}
	if info.Size() > maxSnapshotBytes {
		return SnapshotResult{}, ErrSnapshotTooLarge
	}
	fileID := sourceFileID(file, info)
	size := info.Size()

	rewritten := cur.IncarnationSeq > 0 && cur.CommittedOffset > 0 &&
		(size < cur.CommittedOffset ||
			(cur.FileID != "" && fileID != "" && cur.FileID != fileID) ||
			committedHeadChanged(file, cur))

	records, consumed, more, err := readRecords(ctx, file, 0, maxSnapshotBytes, maxRowDigests+1)
	if err != nil {
		return SnapshotResult{}, err
	}
	if more || len(records) > maxRowDigests {
		return SnapshotResult{}, ErrSnapshotTooManyRows
	}
	current := make(map[string]string, len(records))
	for _, record := range records {
		id, ok := identity(record)
		if !ok || id == "" {
			id = "@offset:" + strconv.FormatInt(record.Offset, 10)
		}
		if record.Skipped {
			current[id] = "skipped"
			continue
		}
		current[id] = hashHex(record.Line)
	}
	if !rewritten {
		for id, digest := range cur.RowDigests {
			if currentDigest, ok := current[id]; !ok || currentDigest != digest {
				rewritten = true
				break
			}
		}
	}

	incarnation := cur.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}
	var emit []Record
	if rewritten {
		incarnation = cur.IncarnationSeq + 1
		emit = records
	} else {
		for _, record := range records {
			id, ok := identity(record)
			if !ok || id == "" {
				id = "@offset:" + strconv.FormatInt(record.Offset, 10)
			}
			if _, seen := cur.RowDigests[id]; !seen {
				emit = append(emit, record)
			}
		}
	}
	prefix, err := hashPrefix(file, consumed)
	if err != nil {
		return SnapshotResult{}, err
	}
	result := SnapshotResult{
		Records:        emit,
		NextOffset:     consumed,
		IncarnationSeq: incarnation,
		Rewritten:      rewritten,
		PrefixSHA256:   prefix,
		FileID:         fileID,
		TotalSize:      size,
		RowDigests:     current,
	}
	if consumed < size {
		result.PartialBytes = size - consumed
	}
	return result, nil
}

func committedHeadChanged(file *os.File, cur SourceCursor) bool {
	if cur.PrefixSHA256 == "" {
		return false
	}
	prefix, err := hashPrefix(file, cur.CommittedOffset)
	return err == nil && prefix != cur.PrefixSHA256
}

func hashPrefix(file *os.File, committed int64) (string, error) {
	if committed <= 0 {
		return "", nil
	}
	length := committed
	if length > prefixWindowBytes {
		length = prefixWindowBytes
	}
	buffer := make([]byte, length)
	n, err := file.ReadAt(buffer, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return hashHex(buffer[:n]), nil
}

func readRecords(
	ctx context.Context,
	file *os.File,
	start, maxBytes int64,
	maxLines int,
) (records []Record, consumed int64, more bool, err error) {
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return nil, 0, false, err
	}
	reader := bufio.NewReaderSize(file, 64<<10)
	var line []byte
	var lineSize int64
	skipping := false
	limitHit := false

	for len(records) < maxLines {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, false, ctxErr
		}
		if consumed >= maxBytes && len(records) > 0 {
			limitHit = true
			break
		}
		fragment, readErr := reader.ReadSlice('\n')
		complete := readErr == nil
		if readErr != nil && !errors.Is(readErr, bufio.ErrBufferFull) && !errors.Is(readErr, io.EOF) {
			return nil, 0, false, readErr
		}
		if skipping {
			lineSize += int64(len(fragment))
			if !complete {
				if errors.Is(readErr, io.EOF) {
					return records, consumed, false, nil
				}
				continue
			}
			consumed += lineSize
			records = append(records, Record{Offset: start + consumed - lineSize, Skipped: true})
			skipping = false
			lineSize = 0
			continue
		}
		if !complete && !errors.Is(readErr, bufio.ErrBufferFull) {
			return records, consumed, false, nil
		}
		lineSize += int64(len(fragment))
		if lineSize > maxLineBytes {
			skipping = true
			line = line[:0]
			if complete {
				consumed += lineSize
				records = append(records, Record{Offset: start + consumed - lineSize, Skipped: true})
				skipping = false
				lineSize = 0
			}
			continue
		}
		line = append(line, fragment...)
		if !complete {
			continue
		}
		recordLine := make([]byte, len(line)-1)
		copy(recordLine, line[:len(line)-1])
		records = append(records, Record{Offset: start + consumed, Line: recordLine})
		consumed += lineSize
		line = line[:0]
		lineSize = 0
	}

	if limitHit {
		if _, peekErr := reader.Peek(1); peekErr == io.EOF {
			limitHit = false
		}
	}
	if len(records) >= maxLines && !limitHit {
		limitHit = true
		if _, peekErr := reader.Peek(1); peekErr == io.EOF {
			limitHit = false
		}
	}
	return records, consumed, limitHit, nil
}
