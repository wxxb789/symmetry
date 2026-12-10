//go:build linux || darwin || freebsd || netbsd || openbsd

package collector

import (
	"fmt"
	"os"
	"syscall"
)

// OpenRegularFile opens path without blocking on non-regular files (e.g.
// POSIX FIFOs) and verifies the opened file descriptor is a regular file.
func OpenRegularFile(path string) (*os.File, os.FileInfo, error) {
	return openRegularNonBlocking(path)
}

// openRegularNonBlocking opens path with O_NONBLOCK so a FIFO/device swapped
// into place before open cannot block the collector goroutine, then verifies
// on the opened file descriptor that it is a regular file.
func openRegularNonBlocking(path string) (*os.File, os.FileInfo, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		syscall.Close(fd)
		return nil, nil, fmt.Errorf("%w: %s", ErrSourceNotRegular, path)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrSourceNotRegular, path)
	}
	return file, info, nil
}
