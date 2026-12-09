//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

type scrubCustodyFileLock struct {
	file *os.File
}

// acquireScrubCustodyLock acquires a blocking Windows kernel lock (`LockFileEx`)
// on a companion lock file beside the encrypted scrub custody snapshot so
// concurrent `symmetryd launch`, `collect`, and `serve` processes serialize
// read/merge/rename cleanly without clobbering each other's credentials.
func acquireScrubCustodyLock(custodyPath string) (*scrubCustodyFileLock, error) {
	lockPath := custodyPath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create scrub custody lock directory: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open scrub custody lock: %w", err)
	}
	var ov windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK,
		0,
		1,
		0,
		&ov,
	)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock scrub custody: %w", err)
	}
	return &scrubCustodyFileLock{file: f}, nil
}

func (l *scrubCustodyFileLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	var ov windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &ov)
	_ = l.file.Close()
	l.file = nil
}
