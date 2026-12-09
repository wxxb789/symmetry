//go:build !windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

var (
	inProcessApplyLocksMu sync.Mutex
	inProcessApplyLocks   = map[string]struct{}{}
)

type mergeApplyOSLock struct {
	key  string
	file *os.File
}

func mergeApplyLockPath(stateDBPath, proposalID string) string {
	dir := filepath.Join(filepath.Dir(stateDBPath), "merge-apply-locks")
	sum := sha256.Sum256([]byte(proposalID))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".lock")
}

// acquireMergeApplyOSLock acquires a non-blocking exclusive process-local +
// OS kernel advisory lock (`flock`) for one proposal apply. The OS kernel
// automatically releases the lock on process exit or crash (zero PID-reuse
// hazard), while the in-process map serializes concurrent goroutines within the
// same process.
func acquireMergeApplyOSLock(stateDBPath, proposalID string) (*mergeApplyOSLock, error) {
	lockPath := mergeApplyLockPath(stateDBPath, proposalID)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}

	inProcessApplyLocksMu.Lock()
	if _, held := inProcessApplyLocks[lockPath]; held {
		inProcessApplyLocksMu.Unlock()
		return nil, state.ErrMergeApplyInFlight
	}
	inProcessApplyLocks[lockPath] = struct{}{}
	inProcessApplyLocksMu.Unlock()

	releaseMem := func() {
		inProcessApplyLocksMu.Lock()
		delete(inProcessApplyLocks, lockPath)
		inProcessApplyLocksMu.Unlock()
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseMem()
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		releaseMem()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, state.ErrMergeApplyInFlight
		}
		return nil, err
	}
	return &mergeApplyOSLock{key: lockPath, file: f}, nil
}

func (l *mergeApplyOSLock) Release() {
	if l == nil {
		return
	}
	if l.file != nil {
		_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
		_ = l.file.Close()
		l.file = nil
	}
	inProcessApplyLocksMu.Lock()
	delete(inProcessApplyLocks, l.key)
	inProcessApplyLocksMu.Unlock()
}
