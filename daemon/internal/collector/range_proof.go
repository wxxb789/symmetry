package collector

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
)

// VerifyFileWindow checks that the opened file still has the expected FileID
// and exact [0, min(offset, 64KiB)) / [max(0, offset-64KiB), offset) digests.
// Returns ok=false on any truncation, rewrite, or file replacement.
func VerifyFileWindow(
	path, expectedFileID string,
	offset int64,
	expectedPrefixSHA, expectedTailSHA string,
) (bool, error) {
	if path == "" || offset <= 0 {
		return false, nil
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return false, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	if offset > size {
		return false, nil
	}
	probeCur := SourceCursor{
		IncarnationState: IncarnationState{
			FileID:          expectedFileID,
			IncarnationSeq:  1,
			CommittedOffset: offset,
			PrefixSHA256:    expectedPrefixSHA,
			TailSHA256:      expectedTailSHA,
		},
	}
	_, _, _, rewritten := verifyPrefixAndSeedState(file, probeCur, fileID, size)
	if rewritten {
		return false, nil
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return false, err
	}
	return true, nil
}

// HashFileRangeChunk computes the exact SHA-256 hex digest of bytes
// [start, end) from path while verifying FileID and read stability
// (ensureUnchanged), capping the range at maxBytes when maxBytes > 0 (returning
// actualEnd = min(end, start+maxBytes)).
// Returns ok=false if the file was replaced, truncated, or smaller than end.
func HashFileRangeChunk(path, expectedFileID string, start, end, maxBytes int64) (digest string, actualEnd int64, ok bool, err error) {
	if path == "" || start < 0 || end < start {
		return "", 0, false, nil
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return "", 0, false, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return "", 0, false, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	if end > size {
		return "", 0, false, nil
	}
	actualEnd = end
	if maxBytes > 0 && actualEnd-start > maxBytes {
		actualEnd = start + maxBytes
	}
	h := sha256.New()
	if actualEnd > start {
		section := io.NewSectionReader(file, start, actualEnd-start)
		n, copyErr := io.Copy(h, section)
		if copyErr != nil {
			return "", 0, false, copyErr
		}
		if n != actualEnd-start {
			return "", 0, false, ErrSourceChangedDuringRead
		}
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return "", 0, false, err
	}
	return hex.EncodeToString(h.Sum(nil)), actualEnd, true, nil
}

// HashFileRange computes the exact SHA-256 hex digest of bytes [start, end).
func HashFileRange(path, expectedFileID string, start, end int64) (digest string, ok bool, err error) {
	digest, _, ok, err = HashFileRangeChunk(path, expectedFileID, start, end, 0)
	return digest, ok, err
}

// VerifyFileRangeChunks opens path ONCE, verifies FileID and size, sequentially
// hashes each consecutive chunk [start, chunkEnds[0]), [chunkEnds[0],
// chunkEnds[1]), ..., comparing against chunkSHAs, and finishes with
// ensureUnchanged. Returns ok=false on any mismatch, truncation, or replacement.
func VerifyFileRangeChunks(path, expectedFileID string, start int64, chunkEnds []int64, chunkSHAs []string) (bool, error) {
	if path == "" || len(chunkEnds) == 0 {
		return true, nil
	}
	if len(chunkEnds) != len(chunkSHAs) || start < 0 {
		return false, nil
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	if expectedFileID != "" && fileID != "" && fileID != expectedFileID {
		return false, nil
	}
	size := info.Size()
	modTime := info.ModTime()
	lastEnd := chunkEnds[len(chunkEnds)-1]
	if lastEnd < start || lastEnd > size {
		return false, nil
	}
	cur := start
	buf := make([]byte, 32<<10)
	for i, end := range chunkEnds {
		if end < cur {
			return false, nil
		}
		h := sha256.New()
		if end > cur {
			section := io.NewSectionReader(file, cur, end-cur)
			n, copyErr := io.CopyBuffer(h, section, buf)
			if copyErr != nil {
				return false, copyErr
			}
			if n != end-cur {
				return false, ErrSourceChangedDuringRead
			}
		}
		if hex.EncodeToString(h.Sum(nil)) != chunkSHAs[i] {
			return false, nil
		}
		cur = end
	}
	if err := ensureUnchanged(file, fileID, size, modTime); err != nil {
		return false, err
	}
	return true, nil
}

// rollingDigestTracker computes exact [0, min(end, 64KiB)) prefix SHA-256 and
// [max(0, end-64KiB), end) rolling tail SHA-256 directly from the exact raw
// bytes consumed by the parser (including delimiters and skipped whitespace).
// It never performs a second ReadAt pass over parsed bytes.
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

// feed updates the rolling prefix and tail windows with raw bytes consumed by
// the parser. Must be called in exact file order for every consumed byte.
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
