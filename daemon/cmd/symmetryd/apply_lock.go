package main

import (
	"errors"
	"path/filepath"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type mergeApplyOSLock = oslock.Lock

func mergeApplyLockPath(stateDBPath, proposalID string) string {
	return oslock.KeyPath(filepath.Dir(stateDBPath), "merge-apply-locks", proposalID)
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
