package collector

import (
	"crypto/sha256"
	"encoding/hex"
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
