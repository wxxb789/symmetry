//go:build windows

package collector

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func acquireExclusiveFileLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("collector: open lock file %s: %w", path, err)
	}
	var ol windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, fmt.Errorf("%w: %s", ErrCollectorLockHeld, path)
		}
		return nil, fmt.Errorf("collector: lock file %s: %w", path, err)
	}
	return f, nil
}

func releaseExclusiveFileLock(f *os.File) error {
	if f == nil {
		return nil
	}
	var ol windows.Overlapped
	unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	closeErr := f.Close()
	if unlockErr != nil && !errors.Is(unlockErr, windows.ERROR_NOT_LOCKED) {
		return errors.Join(unlockErr, closeErr)
	}
	return closeErr
}
