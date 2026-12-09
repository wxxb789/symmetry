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

func cursorWindowBytesNeeded(cur SourceCursor, fileID string, size int64) int64 {
	if cur.IncarnationSeq <= 0 || cur.CommittedOffset <= 0 {
		return 0
	}
	if size < cur.CommittedOffset {
		return 0
	}
	if cur.FileID != "" && fileID != "" && cur.FileID != fileID {
		return 0
	}
	prefixLen := min(cur.CommittedOffset, int64(prefixWindowBytes))
	tailStart := max(int64(0), cur.CommittedOffset-int64(tailWindowBytes))
	tailLen := cur.CommittedOffset - tailStart
	if tailStart == 0 && tailLen == prefixLen {
		return prefixLen
	}
	return prefixLen + tailLen
}

func verifyPrefixAndSeedStateBudgeted(file io.ReaderAt, cur SourceCursor, fileID string, size, maxBytes int64) (initPrefix, initTail []byte, rawRead int64, rewritten, hitBudget bool) {
	if need := cursorWindowBytesNeeded(cur, fileID, size); maxBytes > 0 && need > maxBytes {
		return nil, nil, 0, false, true
	}
	initPrefix, initTail, rawRead, rewritten = verifyPrefixAndSeedState(file, cur, fileID, size)
	return initPrefix, initTail, rawRead, rewritten, false
}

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
	consumed  *int64
	hitBudget bool
	strictCap bool
}

func newBudgetedSectionReader(
	source io.ReaderAt,
	start, captured, maxBytes int64,
	visited *int,
	consumed *int64,
	strictCap bool,
) *budgetedSectionReader {
	return &budgetedSectionReader{
		source:    source,
		start:     start,
		offset:    start,
		captured:  captured,
		maxBytes:  maxBytes,
		visited:   visited,
		consumed:  consumed,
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
		if !r.strictCap && (r.visited == nil || *r.visited == 0) && (r.consumed == nil || *r.consumed == 0) && capLimit < maxLineBytes+1 {
			// Permit reading up to maxLineBytes+1 ONLY while 0 bytes have been
			// consumed or we are still finishing the first non-whitespace
			// record; whitespace-only spans still honor maxBytes in the caller.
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
	bReader := newBudgetedSectionReader(source, start, captured, maxBytes, &visited, &consumed, strictCap)
	reader := bufio.NewReaderSize(bReader, bufSize)
	line := make([]byte, 0, bufSize)
	var lineSize int64

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, bReader.bytesRead, "", "", "", false, false, nil, ctxErr
		}
		// Stop cleanly on byte budget even when visited == 0 if we have already
		// consumed >= maxBytes of whitespace-only lines (P2-R15d: never scan
		// >16 MiB of blank lines in one call; advance NextOffset + digests
		// instead!).
		if maxBytes > 0 && consumed >= maxBytes && (visited > 0 || consumed > 0 || strictCap) {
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
		if maxBytes > 0 && (visited > 0 || consumed > 0 || strictCap) && consumed+lineSize > maxBytes {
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

// VerifiedRangePageResult captures one single-read verified-range drain page
// produced by ProbeJSONLPageVerifiedRange (P2-R15a).
type VerifiedRangePageResult struct {
	NextOffset    int64
	PrefixSHA256  string
	TailSHA256    string
	RangeSHA256   string
	FileSize      int64
	ConsumedBytes int64
	RawBytesRead  int64
	RecordsRead   int
	More          bool
	RangeMismatch bool
	Rewritten     bool
	Stopped       bool
	BudgetHit     bool
}

// ProbeJSONLPageVerifiedRange opens path ONCE, verifies the entire expected
// chunk range [rangeStart, rangeChunkEnds[len-1]) against rangeChunkSHAs AND
// parses records in [startOffset, endOffset) from the EXACT SAME bytes read
// from that single file handle (zero TOCTOU between verification and payload
// consumption, P2-R15a).
//
// Records in [startOffset, endOffset) are buffered strictly within captureCap
// while hashing; visit is invoked ONLY AFTER all chunk hashes in
// [rangeStart, rangeEnd) and ensureUnchanged succeed. If ANY chunk digest does
// not match, visit is NEVER called and RangeMismatch=true is returned.
//
// Pre-I/O byte accounting (P2-R15b): cursor window verification + range bytes
// are counted against maxBytes BEFORE issuing ReadAt when strictCap is true.
//
// Note: when rangeEnd-rangeStart exceeds maxBytes, callers using incremental
// multi-poll verification verify [rangeStart, rangeEnd) across polls first and
// use ProbeJSONLPageVerifiedChunks below on the specific page chunks.
func ProbeJSONLPageVerifiedRange(
	ctx context.Context,
	path string,
	expectedFileID string,
	rangeStart int64,
	rangeChunkEnds []int64,
	rangeChunkSHAs []string,
	startOffset int64,
	endOffset int64,
	expectedPrefixSHA string,
	expectedTailSHA string,
	maxBytes int64,
	maxLines int,
	strictCap bool,
	visit func(Record) bool,
) (VerifiedRangePageResult, error) {
	if path == "" || startOffset < 0 || visit == nil || len(rangeChunkEnds) == 0 || len(rangeChunkEnds) != len(rangeChunkSHAs) {
		return VerifiedRangePageResult{RangeMismatch: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return VerifiedRangePageResult{}, err
	}
	if maxBytes <= 0 && strictCap {
		return VerifiedRangePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			More:         true,
			BudgetHit:    true,
		}, nil
	}
	if maxBytes <= 0 || maxBytes > maxDeltaBytes {
		maxBytes = maxDeltaBytes
	}
	if maxLines <= 0 || maxLines > maxDeltaLines {
		maxLines = maxDeltaLines
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return VerifiedRangePageResult{}, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return VerifiedRangePageResult{Rewritten: true, RangeMismatch: true}, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	rangeEnd := rangeChunkEnds[len(rangeChunkEnds)-1]
	if rangeStart < 0 || rangeEnd < rangeStart || rangeEnd > size || startOffset < rangeStart || startOffset > rangeEnd {
		return VerifiedRangePageResult{Rewritten: true, RangeMismatch: true}, nil
	}
	readLimit := rangeEnd
	if endOffset > 0 && endOffset < readLimit {
		readLimit = endOffset
	}
	var initPrefix, initTail []byte
	var verifyWinBytes int64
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
		needWin := cursorWindowBytesNeeded(probeCur, fileID, size)
		if strictCap && needWin > maxBytes {
			return VerifiedRangePageResult{
				NextOffset:   startOffset,
				PrefixSHA256: expectedPrefixSHA,
				TailSHA256:   expectedTailSHA,
				FileSize:     size,
				More:         startOffset < readLimit,
				BudgetHit:    true,
			}, nil
		}
		var rewritten bool
		initPrefix, initTail, verifyWinBytes, rewritten = verifyPrefixAndSeedState(file, probeCur, fileID, size)
		if rewritten {
			return VerifiedRangePageResult{Rewritten: true, RangeMismatch: true, RawBytesRead: verifyWinBytes}, nil
		}
	}
	totalRangeBytes := rangeEnd - rangeStart
	if strictCap && verifyWinBytes+totalRangeBytes > maxBytes {
		return VerifiedRangePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			FileSize:     size,
			RawBytesRead: verifyWinBytes,
			More:         startOffset < readLimit,
			BudgetHit:    true,
		}, nil
	}
	// Single-pass verified read over [rangeStart, rangeEnd): hash every chunk
	// sequentially from the SAME open handle while capturing ONLY the bytes
	// overlapping [startOffset, captureLimit) so records are parsed
	// exclusively from bytes whose chunk hashes already matched!
	pageCap := maxBytes - verifyWinBytes
	if pageCap <= 0 {
		pageCap = 1
	}
	captureLimit := readLimit
	if !strictCap {
		// Allow buffering up to max(maxBytes, maxLineBytes+1) for the first
		// non-strict progress record, bounded by readLimit.
		maxBuf := maxBytes
		if maxBuf < int64(maxLineBytes+1) {
			maxBuf = int64(maxLineBytes + 1)
		}
		if captureLimit-startOffset > maxBuf {
			captureLimit = startOffset + maxBuf
		}
	} else if captureLimit-startOffset > pageCap {
		captureLimit = startOffset + pageCap
	}
	if captureLimit < startOffset {
		captureLimit = startOffset
	}
	captured := make([]byte, 0, min(captureLimit-startOffset, int64(256<<10)))
	buf := make([]byte, 32<<10)
	cur := rangeStart
	var rangeRead int64
	for i, cEnd := range rangeChunkEnds {
		if cEnd < cur {
			return VerifiedRangePageResult{RangeMismatch: true, RawBytesRead: verifyWinBytes + rangeRead}, nil
		}
		h := sha256.New()
		rem := cEnd - cur
		pos := cur
		for rem > 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, ctxErr
			}
			chunk := min(rem, int64(len(buf)))
			n, rErr := file.ReadAt(buf[:chunk], pos)
			if n > 0 {
				_, _ = h.Write(buf[:n])
				segStart := pos
				segEnd := pos + int64(n)
				ovStart := max(segStart, startOffset)
				ovEnd := min(segEnd, captureLimit)
				if ovEnd > ovStart {
					captured = append(captured, buf[ovStart-segStart:ovEnd-segStart]...)
				}
				pos += int64(n)
				rem -= int64(n)
				rangeRead += int64(n)
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) && rem == 0 {
					break
				}
				return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, ErrSourceChangedDuringRead
			}
			if n == 0 {
				return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, ErrSourceChangedDuringRead
			}
		}
		if hex.EncodeToString(h.Sum(nil)) != rangeChunkSHAs[i] {
			return VerifiedRangePageResult{RangeMismatch: true, RawBytesRead: verifyWinBytes + rangeRead}, nil
		}
		cur = cEnd
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, err
	}
	if startOffset >= readLimit {
		return VerifiedRangePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			FileSize:     size,
			RawBytesRead: verifyWinBytes + rangeRead,
			More:         false,
		}, nil
	}
	// Parse records EXCLUSIVELY from the already-verified in-memory slice!
	memReader := &offsetSliceReaderAt{base: startOffset, data: captured}
	parseCap := pageCap
	if !strictCap && parseCap < maxBytes {
		parseCap = maxBytes
	}
	visited, consumed, _, prefix, tail, rangeSHA, more, stopped, malformed, readErr := streamRecordsWithDigests(
		ctx, memReader, startOffset, startOffset+int64(len(captured)), parseCap, maxLines, true, initPrefix, initTail, strictCap, visit,
	)
	if readErr != nil {
		return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, readErr
	}
	// Check if stream hit captureLimit mid-record on a whitespace/large line.
	if consumed == 0 && len(captured) > 0 && startOffset+int64(len(captured)) < readLimit && !stopped && malformed == nil {
		// Could not finish even one line inside captureLimit.
		more = true
	}
	next := startOffset + consumed
	if next < readLimit && !stopped && malformed == nil {
		more = true
	}
	if malformed != nil {
		more = false
	}
	return VerifiedRangePageResult{
		NextOffset:    next,
		PrefixSHA256:  prefix,
		TailSHA256:    tail,
		RangeSHA256:   rangeSHA,
		FileSize:      size,
		ConsumedBytes: consumed,
		RawBytesRead:  verifyWinBytes + rangeRead,
		RecordsRead:   visited,
		More:          more,
		Stopped:       stopped,
		BudgetHit:     more && !stopped && visited < maxLines && malformed == nil,
	}, nil
}

type offsetSliceReaderAt struct {
	base int64
	data []byte
}

func (r *offsetSliceReaderAt) ReadAt(p []byte, off int64) (int, error) {
	rel := off - r.base
	if rel < 0 || rel >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[rel:])
	if rel+int64(n) >= int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

// VerifyFileRangeChunkSlice verifies a contiguous slice of chunks
// [startIdx..endIdxExclusive) from chunkEnds/chunkSHAs starting at sliceStart
// (which is rangeStart if startIdx == 0, else chunkEnds[startIdx-1]) in ONE
// open file handle while enforcing a strict pre-I/O byte cap maxBytes
// (P2-R15b, P2-R15c).
//
// Returns:
//   - nextIdx: index of first chunk NOT yet verified (== len(chunkEnds) when
//     all chunks verified!).
//   - bytesRead: exact bytes read from disk.
//   - ok: false ONLY when a chunk digest mismatched, file was replaced, or
//     truncated (NEVER false on budget exhaustion).
//   - hitBudget: true when stopped early due to maxBytes before reaching
//     len(chunkEnds).
func VerifyFileRangeChunkSlice(
	ctx context.Context,
	path, expectedFileID string,
	rangeStart int64,
	chunkEnds []int64,
	chunkSHAs []string,
	startIdx int,
	maxBytes int64,
	allowOversizedFirst bool,
) (nextIdx int, bytesRead int64, ok bool, hitBudget bool, err error) {
	if path == "" || startIdx >= len(chunkEnds) {
		return len(chunkEnds), 0, true, false, nil
	}
	if startIdx < 0 || len(chunkEnds) != len(chunkSHAs) || rangeStart < 0 {
		return startIdx, 0, false, false, nil
	}
	if err := ctx.Err(); err != nil {
		return startIdx, 0, false, false, err
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return startIdx, 0, false, false, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return startIdx, 0, false, false, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	lastEnd := chunkEnds[len(chunkEnds)-1]
	if lastEnd < rangeStart {
		return startIdx, 0, false, false, nil
	}
	cur := rangeStart
	if startIdx > 0 {
		cur = chunkEnds[startIdx-1]
		if cur > size {
			return startIdx, 0, false, false, nil
		}
	}
	buf := make([]byte, 32<<10)
	nextIdx = startIdx
	for i := startIdx; i < len(chunkEnds); i++ {
		end := chunkEnds[i]
		if end < cur || end > size {
			return nextIdx, bytesRead, false, false, nil
		}
		chunkLen := end - cur
		if maxBytes > 0 && bytesRead+chunkLen > maxBytes {
			if !(allowOversizedFirst && bytesRead == 0 && i == startIdx) {
				hitBudget = true
				break
			}
		}
		h := sha256.New()
		if chunkLen > 0 {
			section := io.NewSectionReader(file, cur, chunkLen)
			n, copyErr := io.CopyBuffer(h, section, buf)
			bytesRead += n
			if copyErr != nil {
				return nextIdx, bytesRead, false, false, copyErr
			}
			if n != chunkLen {
				return nextIdx, bytesRead, false, false, ErrSourceChangedDuringRead
			}
		}
		if hex.EncodeToString(h.Sum(nil)) != chunkSHAs[i] {
			return nextIdx, bytesRead, false, false, nil
		}
		cur = end
		nextIdx = i + 1
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return startIdx, bytesRead, false, false, err
	}
	return nextIdx, bytesRead, true, hitBudget, nil
}

// ProbeJSONLPageVerifiedSlice opens path ONCE, verifies the specific chunk(s)
// covering [startOffset, readLimit) from rangeChunkEnds/rangeChunkSHAs (where
// rangeStart is the start of chunk 0), AND parses records in
// [startOffset, readLimit) exclusively from those exact verified bytes
// (P2-R15a, P2-R15b, P2-R15d).
//
// This is used for oversized multi-MiB verified drains (>2 MiB) where the
// entire turn cannot fit in a single 2 MiB poll budget: each poll verifies and
// consumes ONLY the chunk(s) covering its current cursor [startOffset, ...)
// in ONE single file read without ever splitting verification and payload
// consumption across two opens or exceeding maxBytes!
func ProbeJSONLPageVerifiedSlice(
	ctx context.Context,
	path string,
	expectedFileID string,
	rangeStart int64,
	rangeChunkEnds []int64,
	rangeChunkSHAs []string,
	startOffset int64,
	endOffset int64,
	expectedPrefixSHA string,
	expectedTailSHA string,
	maxBytes int64,
	maxLines int,
	strictCap bool,
	visit func(Record) bool,
) (VerifiedRangePageResult, error) {
	if path == "" || startOffset < 0 || visit == nil || len(rangeChunkEnds) == 0 || len(rangeChunkEnds) != len(rangeChunkSHAs) {
		return VerifiedRangePageResult{RangeMismatch: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return VerifiedRangePageResult{}, err
	}
	if maxBytes <= 0 && strictCap {
		return VerifiedRangePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			More:         true,
			BudgetHit:    true,
		}, nil
	}
	if maxBytes <= 0 || maxBytes > maxDeltaBytes {
		maxBytes = maxDeltaBytes
	}
	if maxLines <= 0 || maxLines > maxDeltaLines {
		maxLines = maxDeltaLines
	}
	rangeEnd := rangeChunkEnds[len(rangeChunkEnds)-1]
	if rangeStart < 0 || rangeEnd < rangeStart || startOffset < rangeStart || startOffset > rangeEnd {
		return VerifiedRangePageResult{Rewritten: true, RangeMismatch: true}, nil
	}
	readLimit := rangeEnd
	if endOffset > 0 && endOffset < readLimit {
		readLimit = endOffset
	}
	if startOffset >= readLimit {
		return VerifiedRangePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			More:         false,
		}, nil
	}
	// Locate the first chunk whose end > startOffset.
	firstIdx := -1
	chunkStart := rangeStart
	for i, cEnd := range rangeChunkEnds {
		if cEnd > startOffset {
			firstIdx = i
			break
		}
		chunkStart = cEnd
	}
	if firstIdx < 0 {
		return VerifiedRangePageResult{RangeMismatch: true}, nil
	}
	// Include as many consecutive chunks starting at firstIdx as fit within
	// maxBytes (always including at least firstIdx when !strictCap so an
	// oversized single chunk up to maxLineBytes+1 makes guaranteed progress).
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return VerifiedRangePageResult{}, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return VerifiedRangePageResult{Rewritten: true, RangeMismatch: true}, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	if rangeEnd > size {
		return VerifiedRangePageResult{Rewritten: true, RangeMismatch: true}, nil
	}
	var initPrefix, initTail []byte
	var verifyWinBytes int64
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
		needWin := cursorWindowBytesNeeded(probeCur, fileID, size)
		if strictCap && needWin > maxBytes {
			return VerifiedRangePageResult{
				NextOffset:   startOffset,
				PrefixSHA256: expectedPrefixSHA,
				TailSHA256:   expectedTailSHA,
				FileSize:     size,
				More:         true,
				BudgetHit:    true,
			}, nil
		}
		var rewritten bool
		initPrefix, initTail, verifyWinBytes, rewritten = verifyPrefixAndSeedState(file, probeCur, fileID, size)
		if rewritten {
			return VerifiedRangePageResult{Rewritten: true, RangeMismatch: true, RawBytesRead: verifyWinBytes}, nil
		}
	}
	remForChunks := maxBytes - verifyWinBytes
	if remForChunks <= 0 && strictCap {
		return VerifiedRangePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			FileSize:     size,
			RawBytesRead: verifyWinBytes,
			More:         true,
			BudgetHit:    true,
		}, nil
	}
	// Pick chunks [firstIdx..lastIdx] covering at least startOffset.
	lastIdx := firstIdx
	sliceBytes := rangeChunkEnds[firstIdx] - chunkStart
	if strictCap && sliceBytes > remForChunks {
		return VerifiedRangePageResult{
			NextOffset:   startOffset,
			PrefixSHA256: expectedPrefixSHA,
			TailSHA256:   expectedTailSHA,
			FileSize:     size,
			RawBytesRead: verifyWinBytes,
			More:         true,
			BudgetHit:    true,
		}, nil
	}
	for next := firstIdx + 1; next < len(rangeChunkEnds); next++ {
		if rangeChunkEnds[next-1] >= readLimit {
			break
		}
		nextBytes := rangeChunkEnds[next] - chunkStart
		if nextBytes > remForChunks {
			break
		}
		lastIdx = next
		sliceBytes = nextBytes
	}
	sliceEnd := rangeChunkEnds[lastIdx]
	captureLimit := min(readLimit, sliceEnd)
	captured := make([]byte, 0, min(captureLimit-startOffset, int64(256<<10)))
	buf := make([]byte, 32<<10)
	cur := chunkStart
	var rangeRead int64
	for i := firstIdx; i <= lastIdx; i++ {
		cEnd := rangeChunkEnds[i]
		if cEnd < cur {
			return VerifiedRangePageResult{RangeMismatch: true, RawBytesRead: verifyWinBytes + rangeRead}, nil
		}
		h := sha256.New()
		rem := cEnd - cur
		pos := cur
		for rem > 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, ctxErr
			}
			chunk := min(rem, int64(len(buf)))
			n, rErr := file.ReadAt(buf[:chunk], pos)
			if n > 0 {
				_, _ = h.Write(buf[:n])
				segStart := pos
				segEnd := pos + int64(n)
				ovStart := max(segStart, startOffset)
				ovEnd := min(segEnd, captureLimit)
				if ovEnd > ovStart {
					captured = append(captured, buf[ovStart-segStart:ovEnd-segStart]...)
				}
				pos += int64(n)
				rem -= int64(n)
				rangeRead += int64(n)
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) && rem == 0 {
					break
				}
				return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, ErrSourceChangedDuringRead
			}
			if n == 0 {
				return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, ErrSourceChangedDuringRead
			}
		}
		if hex.EncodeToString(h.Sum(nil)) != rangeChunkSHAs[i] {
			return VerifiedRangePageResult{RangeMismatch: true, RawBytesRead: verifyWinBytes + rangeRead}, nil
		}
		cur = cEnd
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, err
	}
	memReader := &offsetSliceReaderAt{base: startOffset, data: captured}
	parseCap := remForChunks
	if !strictCap && parseCap < maxBytes {
		parseCap = maxBytes
	}
	if parseCap <= 0 {
		parseCap = 1
	}
	visited, consumed, _, prefix, tail, rangeSHA, more, stopped, malformed, readErr := streamRecordsWithDigests(
		ctx, memReader, startOffset, startOffset+int64(len(captured)), parseCap, maxLines, true, initPrefix, initTail, strictCap, visit,
	)
	if readErr != nil {
		return VerifiedRangePageResult{RawBytesRead: verifyWinBytes + rangeRead}, readErr
	}
	next := startOffset + consumed
	if next < readLimit && !stopped && malformed == nil {
		more = true
	}
	if malformed != nil {
		more = false
	}
	return VerifiedRangePageResult{
		NextOffset:    next,
		PrefixSHA256:  prefix,
		TailSHA256:    tail,
		RangeSHA256:   rangeSHA,
		FileSize:      size,
		ConsumedBytes: consumed,
		RawBytesRead:  verifyWinBytes + rangeRead,
		RecordsRead:   visited,
		More:          more,
		Stopped:       stopped,
		BudgetHit:     more && !stopped && visited < maxLines && malformed == nil,
	}, nil
}

// VerifyFileRangeTailChunks verifies all chunks from chunkEnds/chunkSHAs whose
// byte spans overlap [fromOffset, rangeChunkEnds[len-1]) in ONE file open,
// charging exact bytes read and respecting maxBytes (P1-R16a: proves the
// closing boundary record still exists before B2 relies on or commits it!).
func VerifyFileRangeTailChunks(
	ctx context.Context,
	path, expectedFileID string,
	rangeStart int64,
	chunkEnds []int64,
	chunkSHAs []string,
	fromOffset int64,
	maxBytes int64,
	allowOversizedFirst bool,
) (bytesRead int64, ok bool, hitBudget bool, err error) {
	if path == "" || len(chunkEnds) == 0 {
		return 0, true, false, nil
	}
	if len(chunkEnds) != len(chunkSHAs) || rangeStart < 0 {
		return 0, false, false, nil
	}
	firstIdx := len(chunkEnds) - 1
	for i, cEnd := range chunkEnds {
		if cEnd > fromOffset {
			firstIdx = i
			break
		}
	}
	nextIdx, readN, verified, budHit, vErr := VerifyFileRangeChunkSlice(
		ctx, path, expectedFileID, rangeStart, chunkEnds, chunkSHAs,
		firstIdx, maxBytes, allowOversizedFirst,
	)
	if vErr != nil {
		return readN, false, false, vErr
	}
	if !verified {
		return readN, false, false, nil
	}
	if budHit || nextIdx < len(chunkEnds) {
		return readN, false, true, nil
	}
	return readN, true, false, nil
}
