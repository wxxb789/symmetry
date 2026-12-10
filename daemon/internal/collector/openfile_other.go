//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd

package collector

import (
	"fmt"
	"os"
)

// OpenRegularFile opens path and verifies the opened file descriptor is a
// regular file.
func OpenRegularFile(path string) (*os.File, os.FileInfo, error) {
	return openRegularNonBlocking(path)
}

func openRegularNonBlocking(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", ErrSourceNotRegular, path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() {
		file.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrSourceNotRegular, path)
	}
	return file, opened, nil
}
