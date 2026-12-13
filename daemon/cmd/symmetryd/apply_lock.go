package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type mergeApplyOSLock = oslock.Lock

func mergeApplyLockPath(stateDBPath, proposalID string) string {
	dir := filepath.Join(filepath.Dir(stateDBPath), "merge-apply-locks")
	sum := sha256.Sum256([]byte(proposalID))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".lock")
}

// acquireMergeApplyOSLock serializes one proposal apply across goroutines and processes.
// The OS kernel releases the lock on process exit or crash, so a live owner always
// contradicts a durable `ErrMergeApplyInFlight` attempt.
func acquireMergeApplyOSLock(stateDBPath, proposalID string) (*mergeApplyOSLock, error) {
	lock, err := oslock.Acquire(mergeApplyLockPath(stateDBPath, proposalID), oslock.NonBlocking)
	if errors.Is(err, oslock.ErrHeld) {
		return nil, state.ErrMergeApplyInFlight
	}
	return lock, err
}
