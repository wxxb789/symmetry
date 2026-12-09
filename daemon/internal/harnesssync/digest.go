package harnesssync

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
)

type contentDigest struct {
	state hash.Hash
}

func newContentDigest() *contentDigest {
	state := sha256.New()
	writeField(state, "harnesssync/content/v1")
	return &contentDigest{state: state}
}

func (digest *contentDigest) add(path string, content []byte) {
	writeField(digest.state, path)
	writeField(digest.state, sha256Hex(content))
}

func (digest *contentDigest) finish() string {
	return hex.EncodeToString(digest.state.Sum(nil))
}
