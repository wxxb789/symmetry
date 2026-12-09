package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexPollBudget enforces ONE unified per-poll work budget (bytes + records)
// across boundary discovery, content verification, B1 scanning, B2 chunk
// scanning, and B2 draft reconstruction (P2-R10b). It is NEVER replenished
// mid-poll.
type codexPollBudget struct {
	recordsLeft     int
	bytesLeft       int64
	recordsConsumed int
	bytesConsumed   int64
	exhausted       bool
}

func newCodexPollBudget() *codexPollBudget {
	return &codexPollBudget{
		recordsLeft: codexDrainPollRecordCap,
		bytesLeft:   codexDrainPollMaxBytes,
	}
}

// newCodexDrainPollBudget initializes the per-poll budget for an active
// probe/drain resume where initial ScanJSONL was skipped.
// P2-R10b: Single unified budget; never replenished mid-poll.

// spendBytes charges raw file I/O bytes (verification/hashing) BEFORE the I/O
// runs. Returns false when insufficient budget remains (only permitting a
// single >budget operation when zero bytes and zero records have been consumed
// yet in this poll, P2-R10b).
func (b *codexPollBudget) spendBytes(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	if b.bytesLeft < n && (b.recordsConsumed > 0 || b.bytesConsumed > 0) {
		b.exhausted = true
		return false
	}
	if b.bytesLeft <= 0 {
		b.exhausted = true
		return false
	}
	b.bytesLeft -= n
	b.bytesConsumed += n
	if b.bytesLeft <= 0 {
		b.exhausted = true
	}
	return true
}

// chargeScanResult accounts for raw bytes read by the initial ScanJSONL call
// so subsequent probe/verification/drain work shares the exact same byte
// budget without exceeding it (P2-R10b). Record budget tracks drain/probe
// record work separately from already-buffered in-memory ScanJSONL records
// when they fit inside the 2 MiB byte budget.
func (b *codexPollBudget) chargeScanResult(scan collector.ScanResult) {
	if b == nil {
		return
	}
	consumed := scan.NextOffset - scan.StartOffset
	if consumed > 0 {
		b.bytesConsumed += consumed
		b.bytesLeft -= consumed
		if b.bytesLeft < 0 {
			b.bytesLeft = 0
		}
	}
	if b.bytesLeft <= 0 {
		b.exhausted = true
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
	b.bytesLeft -= recBytes
	if b.recordsLeft <= 0 || b.bytesLeft <= 0 {
		b.exhausted = true
	}
	return true
}

// spendRecordLargePermitted works like spendRecord, additionally permitting ONE
// single valid record exceeding the 2 MiB byte budget when no records have yet
// been consumed in this poll (even if earlier verification/scan already spent
// bytes), so an oversized line (>2 MiB, <=16 MiB) never stalls forever while
// still charging its exact bytes against the shared poll budget (P2-R10b).
func (b *codexPollBudget) spendRecordLargePermitted(recBytes int64) bool {
	if b == nil {
		return true
	}
	if b.recordsLeft <= 0 || b.bytesLeft <= 0 {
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
	b.recordsLeft--
	b.recordsConsumed++
	b.bytesConsumed += recBytes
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
			return false, true
		}
	}
	verified, err := collector.VerifyFileRangeChunks(path, expectedFileID, start, chunkEnds, chunkSHAs)
	return err == nil && verified, false
}

// codexB1PrefixProof maintains a running incremental SHA-256 digest over bytes
// [prevEnd, recEnd) during B1 so EVERY stamped B1 draft receives its own exact
// [FenceOffset, rec.EndOffset) chunk proof without re-hashing the file (P1-R9b,
// P2-R10b).
type codexB1PrefixProof struct {
	chunkEnds []int64
	chunkSHAs []string
	curStart  int64
	curEnd    int64
	hasher    hash.Hash
	broken    bool
}

func newCodexB1PrefixProof(drain *codexClosedTurnDrain) *codexB1PrefixProof {
	p := &codexB1PrefixProof{
		curStart: drain.FenceOffset,
		curEnd:   drain.FenceOffset,
		hasher:   sha256.New(),
	}
	if len(drain.CanonChunkEnds) > 0 && len(drain.CanonChunkEnds) == len(drain.CanonChunkSHAs) &&
		drain.CanonChunkEnds[len(drain.CanonChunkEnds)-1] == drain.SubOffset {
		p.chunkEnds = append([]int64(nil), drain.CanonChunkEnds...)
		p.chunkSHAs = append([]string(nil), drain.CanonChunkSHAs...)
		p.curStart = drain.SubOffset
		p.curEnd = drain.SubOffset
	} else if drain.SubOffset > drain.FenceOffset {
		p.broken = true
	}
	return p
}

func (p *codexB1PrefixProof) feedRecord(rec collector.Record) {
	if p.broken {
		return
	}
	if rec.Offset != p.curEnd || rec.EndOffset-rec.Offset != int64(len(rec.Line))+1 {
		p.broken = true
		return
	}
	_, _ = p.hasher.Write(rec.Line)
	_, _ = p.hasher.Write([]byte{'\n'})
	p.curEnd = rec.EndOffset
}

func (p *codexB1PrefixProof) snapshot() ([]int64, []string, bool) {
	if p.broken || p.curEnd <= p.curStart {
		if !p.broken && len(p.chunkEnds) > 0 {
			return append([]int64(nil), p.chunkEnds...), append([]string(nil), p.chunkSHAs...), true
		}
		return nil, nil, false
	}
	ends := make([]int64, len(p.chunkEnds)+1)
	copy(ends, p.chunkEnds)
	ends[len(p.chunkEnds)] = p.curEnd
	shas := make([]string, len(p.chunkSHAs)+1)
	copy(shas, p.chunkSHAs)
	shas[len(p.chunkSHAs)] = hex.EncodeToString(p.hasher.Sum(nil))
	return ends, shas, true
}
