package providers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexPollBudget enforces ONE unified per-poll work budget (bytes + records)
// across boundary discovery, content verification, B1 scanning, B2 chunk
// scanning, and B2 draft reconstruction (P2-R10b). It is NEVER replenished
// mid-poll.
type codexPollBudget struct {
	recordsLeft            int
	bytesLeft              int64
	recordsConsumed        int
	bytesConsumed          int64
	nonCursorBytesConsumed int64
	exhausted              bool
	modelCache             map[int64]string
	prefetchedTools        map[string]toolCallInfo
	prefetchedMeta         map[int64]string
	yieldedDep             *codexPendingDep
}

func newCodexPollBudget() *codexPollBudget {
	return &codexPollBudget{
		recordsLeft: codexDrainPollRecordCap,
		bytesLeft:   codexDrainPollMaxBytes,
	}
}

// allowOversizedFirst is the SINGLE unified pre-I/O freshness predicate across
// scanners, verification, and random reads (P2-R18f): an operation may exceed
// the 2 MiB poll cap ONLY when zero records AND zero non-cursor bytes have been
// consumed so far in this poll (cursor-window verification bytes do not count
// as record/metadata work).
func (b *codexPollBudget) allowOversizedFirst() bool {
	if b == nil {
		return true
	}
	return b.recordsConsumed == 0 && b.nonCursorBytesConsumed == 0 && b.bytesLeft > 0
}

func (b *codexPollBudget) recordYieldDep(dep codexPendingDep) {
	if b == nil || dep.Kind == "" {
		return
	}
	cp := dep
	b.yieldedDep = &cp
}

// spendBytes charges raw file I/O bytes (verification/hashing) BEFORE the I/O
// runs. Returns false when insufficient budget remains (only permitting a
// single >budget operation when zero bytes and zero records have been consumed
// yet in this poll, P2-R10b, P2-R14c).
func (b *codexPollBudget) spendBytes(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	if b.bytesLeft < n {
		if b.allowOversizedFirst() {
			b.bytesLeft -= n
			b.bytesConsumed += n
			b.nonCursorBytesConsumed += n
			if b.bytesLeft <= 0 {
				b.exhausted = true
			}
			return true
		}
		b.exhausted = true
		return false
	}
	if b.bytesLeft <= 0 {
		b.exhausted = true
		return false
	}
	b.bytesLeft -= n
	b.bytesConsumed += n
	b.nonCursorBytesConsumed += n
	if b.bytesLeft <= 0 {
		b.exhausted = true
	}
	return true
}

// chargeCursorBytes records cursor-window verification bytes against the shared
// byte budget WITHOUT marking the poll as having performed non-cursor work, so
// a single oversized first operation on a fresh poll still makes progress
// (P2-R18f).
func (b *codexPollBudget) chargeCursorBytes(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.bytesConsumed += n
	b.bytesLeft -= n
	if b.bytesLeft <= 0 {
		b.bytesLeft = 0
		b.exhausted = true
	}
}

// chargeRawBytes records already-performed non-cursor I/O bytes (e.g., record
// reads, range verification, or bufio read-ahead overhead) against the single
// shared poll budget without ever replenishing it (P2-R14c, P2-R18f).
func (b *codexPollBudget) chargeRawBytes(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.bytesConsumed += n
	b.nonCursorBytesConsumed += n
	b.bytesLeft -= n
	if b.bytesLeft <= 0 {
		b.bytesLeft = 0
		b.exhausted = true
	}
}

// chargeScanResult accounts for raw bytes read by the initial ScanJSONL call
// (including prefix/tail verification and any actual bytes read from disk) so
// subsequent probe/verification/drain work shares the exact same byte budget
// without exceeding it (P2-R10b, P2-R14c).
func (b *codexPollBudget) chargeScanResult(scan collector.ScanResult) {
	if b == nil {
		return
	}
	// Note: do NOT decrement recordsLeft here because the initial ScanJSONL
	// already respected codexDrainPollMaxRecords (2048) and subsequent
	// in-memory/drain steps charge each record via spendRecord/spendRecordLargePermitted!
	// However, track non-cursor bytes consumed accurately: bytes scanned from
	// [StartOffset, NextOffset) are record/content work (non-cursor), whereas
	// cursor-window verification bytes (RawBytesRead - recordBytes) are cursor
	// overhead so EOF polls with 0 new records retain allowOversizedFirst()!
	recordBytes := scan.NextOffset - scan.StartOffset
	if recordBytes > 0 {
		b.chargeRawBytes(recordBytes)
		if extra := scan.RawBytesRead - recordBytes; extra > 0 {
			b.chargeCursorBytes(extra)
		}
	} else if scan.RawBytesRead > 0 {
		b.chargeCursorBytes(scan.RawBytesRead)
	}
}

// canSpendRecord checks BEFORE consuming the next record whether both record
// and byte budgets permit it (permitting a single >budget record only when
// nothing has been consumed yet in this poll so one valid large line never
// stalls, P2-R10b).
func (b *codexPollBudget) canSpendRecord(recBytes int64) bool {
	if b == nil {
		return true
	}
	if b.recordsLeft <= 0 {
		b.exhausted = true
		return false
	}
	if recBytes < 1 {
		recBytes = 1
	}
	if (b.recordsConsumed > 0 || b.bytesConsumed > 0) && recBytes > b.bytesLeft {
		b.exhausted = true
		return false
	}
	if b.bytesLeft <= 0 {
		b.exhausted = true
		return false
	}
	return true
}

func (b *codexPollBudget) spendRecord(recBytes int64) bool {
	if b == nil {
		return true
	}
	if !b.canSpendRecord(recBytes) {
		return false
	}
	if recBytes < 1 {
		recBytes = 1
	}
	b.recordsLeft--
	b.recordsConsumed++
	b.bytesConsumed += recBytes
	b.nonCursorBytesConsumed += recBytes
	b.bytesLeft -= recBytes
	if b.recordsLeft <= 0 || b.bytesLeft <= 0 {
		b.exhausted = true
	}
	return true
}

// spendRecordLargePermitted works like spendRecord, additionally permitting ONE
// single valid record exceeding the 2 MiB byte budget when no records have yet
// been consumed in this poll (even if earlier range verification already spent
// bytes), so an oversized line (>remaining budget, <=16 MiB) never stalls
// forever while still charging its exact bytes against the shared poll budget
// (P2-R10b, P2-R14d).
func (b *codexPollBudget) spendRecordLargePermitted(recBytes int64) bool {
	if b == nil {
		return true
	}
	if b.recordsLeft <= 0 {
		b.exhausted = true
		return false
	}
	if recBytes < 1 {
		recBytes = 1
	}
	if b.recordsConsumed > 0 && recBytes > b.bytesLeft {
		b.exhausted = true
		return false
	}
	if b.recordsConsumed > 0 && b.bytesLeft <= 0 {
		b.exhausted = true
		return false
	}
	b.recordsLeft--
	b.recordsConsumed++
	b.bytesConsumed += recBytes
	b.nonCursorBytesConsumed += recBytes
	b.bytesLeft -= recBytes
	if b.recordsLeft <= 0 || b.bytesLeft <= 0 {
		b.exhausted = true
	}
	return true
}

// codexEncodeTime / codexDecodeTime preserve zero time.Time explicitly so
// untimestamped sessions never serialize zero time through UnixNano() (which
// wraps to year 1754, P2-R10f).
func codexEncodeTime(t time.Time) (int64, bool) {
	if t.IsZero() {
		return 0, false
	}
	return t.UnixNano(), true
}

func codexDecodeTime(nano int64, ok bool) time.Time {
	if !ok {
		return time.Time{}
	}
	return time.Unix(0, nano).UTC()
}

// codexVerifyRangeChunksBounded verifies content digests of [start,
// chunkEnds[len-1]) strictly by content (never mtime), checking and charging
// the shared poll budget BEFORE performing disk I/O (P2-R10b). Returns
// (false, true) when insufficient budget remains so callers yield cleanly with
// More=true instead of mistaking budget exhaustion for a proof mismatch.
func codexVerifyRangeChunksBounded(
	path, expectedFileID string,
	start int64,
	chunkEnds []int64,
	chunkSHAs []string,
	budget *codexPollBudget,
) (ok bool, hitBudget bool) {
	return codexVerifyRangeChunksBoundedMode(path, expectedFileID, start, chunkEnds, chunkSHAs, budget, false)
}

// codexVerifyRangeChunksBoundedMode behaves like codexVerifyRangeChunksBounded;
// when allowSingleProgress is true and 0 records have been consumed in this
// poll, permits verifying a single range even if small cursor-verification
// bytes were already charged at poll entry so valid multi-MiB ranges make
// guaranteed forward progress (P2-R14d).
func codexVerifyRangeChunksBoundedMode(
	path, expectedFileID string,
	start int64,
	chunkEnds []int64,
	chunkSHAs []string,
	budget *codexPollBudget,
	allowSingleProgress bool,
) (ok bool, hitBudget bool) {
	if path == "" || len(chunkEnds) == 0 {
		return true, false
	}
	if len(chunkEnds) != len(chunkSHAs) || start < 0 {
		return false, false
	}
	totalBytes := chunkEnds[len(chunkEnds)-1] - start
	if totalBytes < 0 {
		return false, false
	}
	if budget != nil && totalBytes > 0 {
		if !budget.spendBytes(totalBytes) {
			if allowSingleProgress && budget.allowOversizedFirst() {
				budget.chargeRawBytes(totalBytes)
			} else {
				return false, true
			}
		}
	}
	verified, err := collector.VerifyFileRangeChunks(path, expectedFileID, start, chunkEnds, chunkSHAs)
	return err == nil && verified, false
}

// codexVerifyRangeChunksIncremental verifies chunkEnds/chunkSHAs starting from
// *verifiedIdx strictly within the shared pollBudget (advancing *verifiedIdx
// across polls without ever re-verifying already-proven chunks or opening a
// bonus 2 MiB page, P2-R15b, P2-R15c).
func codexVerifyRangeChunksIncremental(
	ctx context.Context,
	path, expectedFileID string,
	start int64,
	chunkEnds []int64,
	chunkSHAs []string,
	verifiedIdx *int,
	budget *codexPollBudget,
) (ok bool, hitBudget bool) {
	if path == "" || len(chunkEnds) == 0 || *verifiedIdx >= len(chunkEnds) {
		return true, false
	}
	if len(chunkEnds) != len(chunkSHAs) || start < 0 || *verifiedIdx < 0 {
		return false, false
	}
	maxB := int64(codexDrainPollMaxBytes)
	allowOversizedFirst := true
	if budget != nil {
		if budget.bytesLeft <= 0 {
			budget.exhausted = true
			return false, true
		}
		maxB = budget.bytesLeft
		allowOversizedFirst = budget.allowOversizedFirst()
	}
	matchedIdx, bytesRead, verified, hitBud, err := collector.VerifyFileRangeChunkSlice(
		ctx, path, expectedFileID, start, chunkEnds, chunkSHAs, *verifiedIdx, maxB, allowOversizedFirst,
	)
	if budget != nil && bytesRead > 0 {
		budget.chargeRawBytes(bytesRead)
	}
	if err != nil {
		return false, false
	}
	// P1-R16b: Preserve exact matched chunk count even on mismatch so callers
	// (e.g. codexVerifyB1AckResolution) classify by the actual mismatching chunk
	// index instead of the stale verification cursor at poll entry!
	if matchedIdx > *verifiedIdx {
		*verifiedIdx = matchedIdx
	}
	if !verified {
		return false, false
	}
	if hitBud || matchedIdx < len(chunkEnds) {
		if budget != nil {
			budget.exhausted = true
		}
		return false, true
	}
	return true, false
}

// codexB1PrefixProof maintains a running incremental SHA-256 digest over bytes
// [FenceOffset, rec.EndOffset) during B1 directly from exact scanner-supplied
// chunk digests (Record.PrefixRangeSHA256), including any intervening blank or
// whitespace-only lines and across multi-poll checkpoints (P1-R9b, P1-R14a).
type codexB1PrefixProof struct {
	baseEnds     []int64
	baseSHAs     []string
	baseEnd      int64
	segmentStart int64
	lastEnd      int64
	lastSHA      string
	inlineStart  int64
	inlineEnd    int64
	inlineHasher hash.Hash
	broken       bool
}

func newCodexB1PrefixProof(drain *codexClosedTurnDrain) *codexB1PrefixProof {
	p := &codexB1PrefixProof{
		baseEnd:      drain.FenceOffset,
		segmentStart: drain.FenceOffset,
		lastEnd:      drain.FenceOffset,
		inlineStart:  drain.FenceOffset,
		inlineEnd:    drain.FenceOffset,
	}
	if len(drain.CanonChunkEnds) > 0 && len(drain.CanonChunkEnds) == len(drain.CanonChunkSHAs) &&
		drain.CanonChunkEnds[len(drain.CanonChunkEnds)-1] == drain.SubOffset {
		p.baseEnds = append([]int64(nil), drain.CanonChunkEnds...)
		p.baseSHAs = append([]string(nil), drain.CanonChunkSHAs...)
		p.baseEnd = drain.SubOffset
		p.segmentStart = drain.SubOffset
		p.lastEnd = drain.SubOffset
		p.inlineStart = drain.SubOffset
		p.inlineEnd = drain.SubOffset
	} else if len(drain.B1ProgressEnds) > 0 && len(drain.B1ProgressEnds) == len(drain.B1ProgressSHAs) &&
		drain.B1ProgressEnds[len(drain.B1ProgressEnds)-1] == drain.SubOffset {
		p.baseEnds = append([]int64(nil), drain.B1ProgressEnds...)
		p.baseSHAs = append([]string(nil), drain.B1ProgressSHAs...)
		p.baseEnd = drain.SubOffset
		p.segmentStart = drain.SubOffset
		p.lastEnd = drain.SubOffset
		p.inlineStart = drain.SubOffset
		p.inlineEnd = drain.SubOffset
	} else if drain.SubOffset > drain.FenceOffset {
		p.broken = true
	}
	return p
}

// beginSegment notifies the prefix proof that subsequent records delivered to
// feedRecord carry PrefixRangeSHA256 relative to segStart (the exact start
// offset of the underlying scan/probe pass). If segStart advances past
// segmentStart, commits the previous segment's digest into baseEnds/baseSHAs.
func (p *codexB1PrefixProof) beginSegment(segStart int64) {
	if p.broken || segStart == p.segmentStart {
		return
	}
	if segStart == p.lastEnd && p.lastEnd > p.baseEnd && p.lastSHA != "" {
		p.baseEnds = append(p.baseEnds, p.lastEnd)
		p.baseSHAs = append(p.baseSHAs, p.lastSHA)
		p.baseEnd = p.lastEnd
		p.segmentStart = segStart
		p.lastSHA = ""
		return
	}
	if segStart == p.baseEnd {
		p.segmentStart = segStart
		p.lastSHA = ""
		return
	}
	p.broken = true
}

func (p *codexB1PrefixProof) feedRecord(rec collector.Record, segStart int64) {
	if p.broken {
		return
	}
	// Exact stream path: scanner supplied PrefixRangeSHA256 relative to segStart
	// (covering all intervening whitespace/blank lines verbatim!).
	if segStart >= 0 && rec.PrefixRangeSHA256 != "" &&
		(segStart == p.segmentStart || segStart == p.lastEnd || segStart == p.baseEnd) &&
		p.inlineHasher == nil {
		p.beginSegment(segStart)
		if !p.broken && rec.EndOffset >= p.lastEnd {
			p.lastEnd = rec.EndOffset
			p.lastSHA = rec.PrefixRangeSHA256
			return
		}
	}
	// Contiguous in-memory fallback (when the in-memory scan started before
	// FenceOffset so PrefixRangeSHA256 is relative to scanStart < FenceOffset,
	// and there are no whitespace gaps between FenceOffset and rec.EndOffset).
	if p.inlineHasher == nil {
		if p.lastEnd > p.baseEnd && p.lastSHA != "" {
			p.baseEnds = append(p.baseEnds, p.lastEnd)
			p.baseSHAs = append(p.baseSHAs, p.lastSHA)
			p.baseEnd = p.lastEnd
			p.lastSHA = ""
		}
		p.inlineStart = p.baseEnd
		p.inlineEnd = p.baseEnd
		p.inlineHasher = sha256.New()
	}
	if rec.Offset != p.inlineEnd || rec.EndOffset-rec.Offset != int64(len(rec.Line))+1 {
		p.broken = true
		return
	}
	_, _ = p.inlineHasher.Write(rec.Line)
	_, _ = p.inlineHasher.Write([]byte{'\n'})
	p.inlineEnd = rec.EndOffset
	p.lastEnd = rec.EndOffset
}

// feedBlankSpan records a verified whitespace-only byte span [segStart, endOff)
// with exact stream digest rangeSHA (covering all blank lines in the span) so
// B1ProgressEnds/B1ProgressSHAs advance across whitespace-only pages even when
// zero records were emitted (P2-R15d).
func (p *codexB1PrefixProof) feedBlankSpan(segStart, endOff int64, rangeSHA string) {
	if p.broken || endOff <= segStart || rangeSHA == "" {
		return
	}
	if p.inlineHasher != nil {
		if p.inlineEnd > p.inlineStart {
			p.baseEnds = append(p.baseEnds, p.inlineEnd)
			p.baseSHAs = append(p.baseSHAs, hex.EncodeToString(p.inlineHasher.Sum(nil)))
			p.baseEnd = p.inlineEnd
		}
		p.inlineHasher = nil
		p.segmentStart = p.baseEnd
		p.lastEnd = p.baseEnd
		p.lastSHA = ""
	}
	p.beginSegment(segStart)
	if p.broken || endOff < p.lastEnd {
		return
	}
	p.lastEnd = endOff
	p.lastSHA = rangeSHA
}

func (p *codexB1PrefixProof) snapshot() ([]int64, []string, bool) {
	if p.broken {
		return nil, nil, false
	}
	if p.inlineHasher != nil && p.inlineEnd > p.inlineStart {
		ends := make([]int64, len(p.baseEnds)+1)
		copy(ends, p.baseEnds)
		ends[len(p.baseEnds)] = p.inlineEnd
		shas := make([]string, len(p.baseSHAs)+1)
		copy(shas, p.baseSHAs)
		shas[len(p.baseSHAs)] = hex.EncodeToString(p.inlineHasher.Sum(nil))
		return ends, shas, true
	}
	if p.lastEnd <= p.baseEnd {
		if len(p.baseEnds) > 0 {
			return append([]int64(nil), p.baseEnds...), append([]string(nil), p.baseSHAs...), true
		}
		return nil, nil, false
	}
	if p.lastSHA == "" {
		return nil, nil, false
	}
	ends := make([]int64, len(p.baseEnds)+1)
	copy(ends, p.baseEnds)
	ends[len(p.baseEnds)] = p.lastEnd
	shas := make([]string, len(p.baseSHAs)+1)
	copy(shas, p.baseSHAs)
	shas[len(p.baseSHAs)] = p.lastSHA
	return ends, shas, true
}

func readRecordAt(path string, offset int64, expectedFileID string) ([]byte, error) {
	return readRecordAtBudgeted(path, offset, expectedFileID, nil)
}

var errReadRecordBudgetExhausted = errors.New("read record budget exhausted")

func readRecordAtBudgeted(path string, offset int64, expectedFileID string, budget *codexPollBudget) ([]byte, error) {
	return readRecordAtBudgetedMode(path, offset, expectedFileID, budget, false)
}

func readRecordAtBudgetedMode(path string, offset int64, expectedFileID string, budget *codexPollBudget, allowOversizedFirst bool) ([]byte, error) {
	file, info, err := collector.OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if expectedFileID != "" {
		if actual := collector.FileID(file, info); actual != "" && actual != expectedFileID {
			return nil, collector.ErrSourceChangedDuringRead
		}
	}
	if offset < 0 || offset >= info.Size() {
		return nil, io.EOF
	}
	// P2-R16c: Enforce shared pollBudget strictly pre-I/O (even when 0 records
	// were consumed after byte-only work!) and account for actual reader bytes
	// read (including bufio read-ahead) via a bounded counting section reader.
	var readLimit int64 = info.Size() - offset
	maxRecordBytes := int64(16<<20) + 1
	if readLimit > maxRecordBytes {
		readLimit = maxRecordBytes
	}
	if budget != nil {
		if budget.bytesLeft <= 0 {
			budget.exhausted = true
			return nil, errReadRecordBudgetExhausted
		}
		// P2-R18f: ONE unified pre-I/O freshness rule across scanners,
		// verification, and random reads: permit an oversized record (>budget,
		// <=16 MiB) ONLY when zero records and zero non-cursor bytes have been
		// consumed in this poll.
		canExceed := budget.allowOversizedFirst()
		if !canExceed && readLimit > budget.bytesLeft {
			readLimit = budget.bytesLeft
		}
	}
	cr := &countingReader{r: io.NewSectionReader(file, offset, readLimit)}
	// Use a compact read-ahead buffer (1 KiB) so reading short JSONL
	// lines at random offsets does not pull 64 KiB of unrelated trailing file
	// data per call and burn through the 2 MiB poll budget when reconstructing
	// hundreds of deferred pending fallbacks (P2-R16c).
	bufSz := int(min(readLimit, int64(1<<10)))
	if bufSz < 16 {
		bufSz = 16
	}
	reader := bufio.NewReaderSize(cr, bufSz)
	var line []byte
	for {
		fragment, readErr := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if len(line) > 16<<20 {
			budget.chargeRawBytes(cr.n)
			return nil, errors.New("record exceeds line limit")
		}
		if readErr == nil {
			budget.chargeRawBytes(cr.n)
			return bytes.TrimSuffix(line, []byte("\n")), nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		budget.chargeRawBytes(cr.n)
		if budget != nil && errors.Is(readErr, io.EOF) && offset+readLimit < info.Size() && cr.n >= readLimit {
			budget.exhausted = true
			return nil, errReadRecordBudgetExhausted
		}
		return nil, readErr
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
