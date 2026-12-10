//go:build windows

package state

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

// ErrOSLockHeld reports that another live owner holds the OS-managed advisory lock.
var ErrOSLockHeld = errors.New("state: exclusive OS lock already held by live owner")

var (
	inProcOSLocksMu sync.Mutex
	inProcOSLocks   = map[string]struct{}{}
)

// ExclusiveOSLock represents a process-local + Windows kernel file lock (`LockFileEx`)
// automatically released by the OS kernel on process exit or crash (zero PID-reuse hazard).
type ExclusiveOSLock struct {
	key  string
	file *os.File
}

// AcquireExclusiveOSLock acquires a non-blocking exclusive OS file lock under
// `<lockDir>/<namespace>/<sha256(key)>.lock`. Returns ErrOSLockHeld if a live owner
// in this process or any other process currently holds the lock.
func AcquireExclusiveOSLock(lockDir, namespace, key string) (*ExclusiveOSLock, error) {
	sum := sha256.Sum256([]byte(key))
	lockPath := filepath.Join(lockDir, namespace, hex.EncodeToString(sum[:16])+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}

	inProcOSLocksMu.Lock()
	if _, held := inProcOSLocks[lockPath]; held {
		inProcOSLocksMu.Unlock()
		return nil, ErrOSLockHeld
	}
	inProcOSLocks[lockPath] = struct{}{}
	inProcOSLocksMu.Unlock()

	releaseMem := func() {
		inProcOSLocksMu.Lock()
		delete(inProcOSLocks, lockPath)
		inProcOSLocksMu.Unlock()
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseMem()
		return nil, err
	}
	var ov windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ov,
	)
	if err != nil {
		_ = f.Close()
		releaseMem()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrOSLockHeld
		}
		return nil, err
	}
	return &ExclusiveOSLock{key: lockPath, file: f}, nil
}

// Release releases both the Windows kernel lock and the in-process guard.
func (l *ExclusiveOSLock) Release() {
	if l == nil {
		return
	}
	if l.file != nil {
		var ov windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &ov)
		_ = l.file.Close()
		l.file = nil
	}
	inProcOSLocksMu.Lock()
	delete(inProcOSLocks, l.key)
	inProcOSLocksMu.Unlock()
}
