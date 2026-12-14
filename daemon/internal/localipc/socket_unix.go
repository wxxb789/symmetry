//go:build !windows

package localipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

const (
	runtimeDirMode  = 0o700
	socketFileMode  = 0o600
	socketStaleDial = 200 * time.Millisecond
)

func resolve(statePath, name string) (Endpoint, error) {
	abs, err := filepath.Abs(statePath)
	if err != nil {
		return Endpoint{}, fmt.Errorf("local ipc: resolve state path: %w", err)
	}
	dir := filepath.Join(filepath.Dir(abs), "run")
	return Endpoint{
		Network: "unix",
		Address: filepath.Join(dir, name+".sock"),
		Dir:     dir,
	}, nil
}

// Listen binds the Unix domain socket. The caller proves resident leadership;
// only then may a leftover socket file be removed, so a live `serve` is never
// raced.
func (e Endpoint) Listen(leader *oslock.Lock) (net.Listener, error) {
	if leader == nil || leader.Path() == "" {
		return nil, ErrLeaderProof
	}
	if err := ensureRuntimeDir(e.Dir); err != nil {
		return nil, err
	}
	if err := clearStaleSocket(e.Address); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", e.Address)
	if err != nil {
		return nil, fmt.Errorf("local ipc: bind %s: %w", e.Address, err)
	}
	if err := os.Chmod(e.Address, socketFileMode); err != nil {
		_ = listener.Close()
		_ = os.Remove(e.Address)
		return nil, fmt.Errorf("local ipc: restrict socket %s: %w", e.Address, err)
	}
	return &socketListener{Listener: listener, path: e.Address}, nil
}

// Dial connects to the owner-only socket.
func (e Endpoint) Dial(ctx context.Context) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", e.Address)
	if err != nil {
		return nil, wrapDialError(e.Address, err)
	}
	return conn, nil
}

// ensureRuntimeDir creates the runtime directory owner-only and refuses a
// symlinked or foreign directory so a shared temp path can never redirect the
// socket.
func ensureRuntimeDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, runtimeDirMode); err != nil {
			return fmt.Errorf("local ipc: create runtime directory: %w", err)
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("local ipc: inspect runtime directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("local ipc: runtime directory %s is a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("local ipc: runtime path %s is not a directory", dir)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("local ipc: runtime directory %s is owned by uid %d, want %d", dir, stat.Uid, os.Geteuid())
	}
	if err := os.Chmod(dir, runtimeDirMode); err != nil {
		return fmt.Errorf("local ipc: restrict runtime directory: %w", err)
	}
	return nil
}

// clearStaleSocket removes a socket file that has no live listener. A
// connectable socket is a live owner and is never removed.
func clearStaleSocket(address string) error {
	info, err := os.Lstat(address)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("local ipc: inspect socket: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%w: %s exists and is not a socket", ErrInUse, address)
	}
	conn, dialErr := net.DialTimeout("unix", address, socketStaleDial)
	if dialErr == nil {
		_ = conn.Close()
		return fmt.Errorf("%w: %s", ErrInUse, address)
	}
	if err := os.Remove(address); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("local ipc: remove stale socket: %w", err)
	}
	return nil
}

type socketListener struct {
	net.Listener
	path string
}

func (l *socketListener) Close() error {
	err := l.Listener.Close()
	if removeErr := os.Remove(l.path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return errors.Join(err, removeErr)
	}
	return err
}
