package harnesssync

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io/fs"
	"runtime"
)

type contentDigest struct {
	state hash.Hash
}

func newContentDigest() *contentDigest {
	state := sha256.New()
	writeField(state, contentEncoding)
	return &contentDigest{state: state}
}

func (digest *contentDigest) add(path string, mode fs.FileMode, content []byte) {
	writeField(digest.state, path)
	writeField(digest.state, modeKey(mode))
	writeField(digest.state, sha256Hex(content))
}

func (digest *contentDigest) finish() string {
	return hex.EncodeToString(digest.state.Sum(nil))
}

// modeEquivalent compares the permission bits a platform actually enforces:
// Windows exposes only the write bit, so an executable bit is not portable
// evidence there.
func modeEquivalent(expected, actual fs.FileMode) bool {
	if runtime.GOOS == "windows" {
		return expected.Perm()&0o200 == actual.Perm()&0o200
	}
	return expected.Perm() == actual.Perm()
}

// modeKey is the digest form of a mode: the bits the platform actually
// enforces, so an unrepresentable executable bit cannot make a projection look
// permanently stale.
func modeKey(mode fs.FileMode) string {
	if runtime.GOOS == "windows" {
		if mode.Perm()&0o200 != 0 {
			return "write"
		}
		return "read"
	}
	return mode.Perm().String()
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
