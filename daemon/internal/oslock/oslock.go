// Package oslock owns the daemon's OS-kernel advisory file locks.
package oslock

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrHeld reports that another live owner holds the requested lock.
var ErrHeld = errors.New("oslock: exclusive lock already held by live owner")

// Mode selects whether Acquire waits for a live owner or fails immediately.
type Mode int

const (
	// Blocking waits until the OS kernel grants the lock.
	Blocking Mode = iota
	// NonBlocking returns ErrHeld instead of waiting.
	NonBlocking
)

// Lock is one held exclusive OS file lock. The OS kernel releases it on process
// exit or crash, so a recycled PID can never inherit stale ownership.
type Lock struct {
	path string
	file *os.File
}

// KeyPath derives the stable lock path for one namespaced key:
// `<dir>/<namespace>/<sha256(key)[:16]>.lock`.
func KeyPath(dir, namespace, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, namespace, hex.EncodeToString(sum[:16])+".lock")
}

// Acquire takes an exclusive lock on path, creating the parent directory and the
// lock file with owner-only permissions. A non-blocking acquisition returns
// ErrHeld when another live owner holds the lock.
func Acquire(path string, mode Mode) (*Lock, error) {
	if path == "" {
		return nil, errors.New("oslock: lock path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("oslock: create lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("oslock: open lock file: %w", err)
	}
	if err := tryLock(file, mode); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &Lock{path: path, file: file}, nil
}

// ProbeHeld reports whether another live owner currently holds the OS lock at
// path WITHOUT creating the lock file or its parent directories. When the lock
// file does not exist, no resident owner holds it.
func ProbeHeld(path string) (bool, error) {
	if path == "" {
		return false, errors.New("oslock: lock path is required")
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("oslock: probe lock file: %w", err)
	}
	defer func() { _ = file.Close() }()
	if err := tryLock(file, NonBlocking); err != nil {
		if errors.Is(err, ErrHeld) {
			return true, nil
		}
		return false, err
	}
	_ = unlock(file)
	return false, nil
}

// Release unlocks and closes the lock. It is idempotent.
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	return errors.Join(unlock(file), file.Close())
}

// Path returns the lock file path, or "" for a nil lock.
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}
