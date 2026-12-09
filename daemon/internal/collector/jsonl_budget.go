package collector

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
)

var errReadBudgetExceeded = errors.New("read byte budget exceeded")

// budgetedSectionReader wraps an io.ReaderAt over [start, captured) and
// enforces a strict pre-I/O byte budget on actual bytes read from source
// (P2-R14c). While visited == 0 and !strictCap, it permits reading up to
// maxLineBytes+1 so a single valid large record (<= maxLineBytes) never stalls
// and an oversized first record (> maxLineBytes) still reports
// ErrMalformedRecord. Once at least one record has been visited (visited > 0)
// or strictCap is set, actual ReadAt calls are strictly capped at maxBytes
// total bytes read (never reading ahead into an uncharged multi-megabyte next
// record).
type budgetedSectionReader struct {
	source    io.ReaderAt
	start     int64
	offset    int64
	captured  int64
	maxBytes  int64
	bytesRead int64
	visited   *int
	hitBudget bool
	strictCap bool
}

func newBudgetedSectionReader(
	source io.ReaderAt,
	start, captured, maxBytes int64,
	visited *int,
	strictCap bool,
) *budgetedSectionReader {
	return &budgetedSectionReader{
		source:    source,
		start:     start,
		offset:    start,
		captured:  captured,
		maxBytes:  maxBytes,
		visited:   visited,
		strictCap: strictCap,
	}
}

func (r *budgetedSectionReader) Read(p []byte) (int, error) {
	if r.offset >= r.captured {
		return 0, io.EOF
	}
	remainingFile := r.captured - r.offset
	limit := int64(len(p))
	if limit > remainingFile {
		limit = remainingFile
	}
	if r.maxBytes > 0 {
		capLimit := r.maxBytes
		if !r.strictCap && (r.visited == nil || *r.visited == 0) && capLimit < maxLineBytes+1 {
			capLimit = maxLineBytes + 1
		}
		remBudget := capLimit - r.bytesRead
		if remBudget <= 0 {
			r.hitBudget = true
			return 0, errReadBudgetExceeded
		}
		if limit > remBudget {
			limit = remBudget
		}
	}
	n, err := r.source.ReadAt(p[:limit], r.offset)
	if n > 0 {
		r.offset += int64(n)
		r.bytesRead += int64(n)
	}
	if err != nil && errors.Is(err, io.EOF) && n > 0 {
		return n, nil
	}
	return n, err
}

// streamRecordsWithDigests parses complete newline-terminated JSON records in
// a single streaming pass over [start, captured) while invoking visit for each
// accepted record and updating rolling prefix, tail, and range SHA-256 digests
// directly from the exact raw bytes consumed (including delimiters and skipped
// whitespace lines). Enforces actual pre-I/O read bounds via
// budgetedSectionReader so multi-record scans never read uncharged bytes past
// maxBytes (P2-R9e, P2-R10b, P2-R14c).
func streamRecordsWithDigests(
	ctx context.Context,
	source io.ReaderAt,
	start, captured, maxBytes int64,
	maxLines int,
	trackDigests bool,
	initPrefix, initTail []byte,
	strictCap bool,
	visit func(Record) bool,
) (visited int, consumed int64, rawBytesRead int64, prefixSHA, tailSHA, rangeSHA string, more bool, stopped bool, malformed *MalformedRecord, err error) {
	var tracker *rollingDigestTracker
	var rangeHasher hash.Hash
	if trackDigests {
		tracker = newRollingDigestTracker(initPrefix, initTail)
		rangeHasher = sha256.New()
	}
	digestsAt := func(endOffset int64) (string, string) {
		if tracker == nil {
			return "", ""
		}
		return tracker.digests(endOffset)
	}
	rangeDigest := func() string {
		if rangeHasher == nil {
			return ""
		}
		return hex.EncodeToString(rangeHasher.Sum(nil))
	}
	// Check initial budget BEFORE issuing any ReadAt when strictCap is set
	// or maxBytes == 0 is impossible (if maxBytes < 0 treat as exhausted).
	if strictCap && maxBytes <= 0 {
		p, t := digestsAt(start)
		return 0, 0, 0, p, t, rangeDigest(), start < captured, false, nil, nil
	}
	bufSize := 64 << 10
	if maxBytes > 0 && maxBytes < int64(bufSize) {
		bufSize = int(maxBytes)
	}
	if bufSize < 16 {
		bufSize = 16
	}
	bReader := newBudgetedSectionReader(source, start, captured, maxBytes, &visited, strictCap)
	reader := bufio.NewReaderSize(bReader, bufSize)
	line := make([]byte, 0, bufSize)
	var lineSize int64

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, bReader.bytesRead, "", "", "", false, false, nil, ctxErr
		}
		if maxBytes > 0 && consumed >= maxBytes && (visited > 0 || strictCap) {
			p, t := digestsAt(start + consumed)
			return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), start+consumed < captured, false, nil, nil
		}
		fragment, readErr := reader.ReadSlice('\n')
		complete := readErr == nil
		if readErr != nil && !errors.Is(readErr, bufio.ErrBufferFull) && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, errReadBudgetExceeded) {
			return 0, 0, bReader.bytesRead, "", "", "", false, false, nil, readErr
		}
		lineSize += int64(len(fragment))
		line = append(line, fragment...)
		if errors.Is(readErr, errReadBudgetExceeded) {
			if lineSize > maxLineBytes && visited == 0 && !strictCap {
				p, t := digestsAt(start + consumed)
				return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), false, false, &MalformedRecord{
					Offset: start + consumed, Bytes: lineSize, Reason: "record exceeds line limit",
				}, nil
			}
			p, t := digestsAt(start + consumed)
			return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), start+consumed < captured, false, nil, nil
		}
		// Check byte budget BEFORE checking maxLineBytes or extending line
		// further so a second record past maxBytes yields on budget instead
		// of reporting ErrMalformedRecord on uncharged bytes (P2-R14c).
		if maxBytes > 0 && (visited > 0 || strictCap) && consumed+lineSize > maxBytes {
			p, t := digestsAt(start + consumed)
			return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), start+consumed < captured, false, nil, nil
		}
		if lineSize > maxLineBytes {
			p, t := digestsAt(start + consumed)
			return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), false, false, &MalformedRecord{
				Offset: start + consumed, Bytes: lineSize, Reason: "record exceeds line limit",
			}, nil
		}
		if !complete {
			if errors.Is(readErr, io.EOF) {
				p, t := digestsAt(start + consumed)
				return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), false, false, nil, nil
			}
			continue
		}
		recordLine := line[:len(line)-1]
		nonEmpty := len(bytes.TrimSpace(recordLine)) > 0
		if nonEmpty {
			if !json.Valid(recordLine) {
				p, t := digestsAt(start + consumed)
				return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), false, false, &MalformedRecord{
					Offset: start + consumed, Bytes: lineSize, Reason: "invalid JSON record",
				}, nil
			}
		}
		// Feed the exact raw consumed line bytes (including trailing '\n' and
		// skipped whitespace-only lines) into the rolling digest tracker.
		if tracker != nil {
			tracker.feed(line)
			_, _ = rangeHasher.Write(line)
		}
		recStart := start + consumed
		recEnd := recStart + lineSize
		consumed += lineSize
		if nonEmpty {
			p, t := digestsAt(recEnd)
			rec := Record{
				Offset:            recStart,
				EndOffset:         recEnd,
				PrefixSHA256:      p,
				TailSHA256:        t,
				PrefixRangeSHA256: rangeDigest(),
				Line:              bytes.Clone(recordLine),
			}
			visited++
			if visit != nil && !visit(rec) {
				return visited, consumed, bReader.bytesRead, p, t, rec.PrefixRangeSHA256, false, true, nil, nil
			}
		}
		line = line[:0]
		lineSize = 0
		if visited >= maxLines {
			p, t := digestsAt(start + consumed)
			return visited, consumed, bReader.bytesRead, p, t, rangeDigest(), start+consumed < captured, false, nil, nil
		}
	}
}
