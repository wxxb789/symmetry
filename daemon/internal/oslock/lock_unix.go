//go:build !windows

package oslock

import (
	"errors"
	"os"
	"syscall"
)

func tryLock(file *os.File, mode Mode) error {
	flags := syscall.LOCK_EX
	if mode == NonBlocking {
		flags |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(file.Fd()), flags)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case mode == NonBlocking && (errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)):
			return ErrHeld
		default:
			return err
		}
	}
}

func unlock(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}
