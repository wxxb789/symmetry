//go:build windows

package oslock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func tryLock(file *os.File, mode Mode) error {
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if mode == NonBlocking {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	var overlapped windows.Overlapped
	err := windows.LockFileEx(windows.Handle(file.Fd()), uint32(flags), 0, 1, 0, &overlapped)
	switch {
	case err == nil:
		return nil
	case mode == NonBlocking && errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return ErrHeld
	default:
		return err
	}
}

func unlock(file *os.File) error {
	var overlapped windows.Overlapped
	err := windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
	if errors.Is(err, windows.ERROR_NOT_LOCKED) {
		return nil
	}
	return err
}
