//go:build !windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type scrubCustodyFileLock struct {
	file *os.File
}

// acquireScrubCustodyLock acquires a blocking OS kernel advisory lock (`flock`)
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
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			return &scrubCustodyFileLock{file: f}, nil
		}
		if err == syscall.EINTR {
			continue
		}
		_ = f.Close()
		return nil, fmt.Errorf("lock scrub custody: %w", err)
	}
}

func (l *scrubCustodyFileLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}
