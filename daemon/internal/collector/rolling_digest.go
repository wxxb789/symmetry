package collector

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
)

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
