//go:build !windows

package localipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

const (
	runtimeDirMode  = 0o700
	socketFileMode  = 0o600
	socketStaleDial = 200 * time.Millisecond
	// socketUmask clears every permission bit but owner read/write while the
	// kernel creates the socket, so the file is never briefly owner-writable by
	// another principal.
	socketUmask = 0o177
)

// bindMu serializes socket creation inside the process. Umask is process-wide,
// so two concurrent binds must never interleave their mask changes.
var bindMu sync.Mutex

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
	bindMu.Lock()
	defer bindMu.Unlock()
	if err := ensureRuntimeDir(e.Dir); err != nil {
		return nil, err
	}
	if err := clearStaleSocket(e.Address); err != nil {
		return nil, err
	}
	listener, err := listenOwnerOnly(e.Address)
	if err != nil {
		return nil, fmt.Errorf("local ipc: bind %s: %w", e.Address, err)
	}
	if err := verifyBoundSocket(e.Address); err != nil {
		_ = listener.Close()
		_ = os.Remove(e.Address)
		return nil, err
	}
	return &socketListener{Listener: listener, path: e.Address}, nil
}

// listenOwnerOnly creates the socket under a restrictive umask. The kernel
// applies the mask at creation, so the endpoint is owner-only before the
// listener is returned and never needs a post-bind chmod window.
func listenOwnerOnly(address string) (net.Listener, error) {
	previous := syscall.Umask(socketUmask)
	defer syscall.Umask(previous)
	return net.Listen("unix", address)
}

// verifyBoundSocket proves the bound path is a regular socket owned by this
// user with owner-only permissions. A path swapped for a symlink or a wider
// mode fails closed and the caller removes the endpoint.
func verifyBoundSocket(address string) error {
	info, err := os.Lstat(address)
	if err != nil {
		return fmt.Errorf("local ipc: inspect bound socket %s: %w", address, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("local ipc: bound socket path %s is a symlink", address)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("local ipc: bound path %s is not a socket", address)
	}
	if perm := info.Mode().Perm(); perm != socketFileMode {
		return fmt.Errorf("local ipc: socket %s mode is %o, want %o", address, perm, socketFileMode)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("local ipc: socket %s is owned by uid %d, want %d", address, stat.Uid, os.Geteuid())
	}
	return nil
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
	if err := os.Chmod(dir, runtimeDirMode); err != nil {
		return fmt.Errorf("local ipc: restrict runtime directory: %w", err)
	}
	// Re-read after chmod and prove the resolved directory is the same inode,
	// not a symlink, and owned by this user with exactly 0700.
	info, err = os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("local ipc: inspect runtime directory: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("local ipc: resolve runtime directory: %w", err)
	}
	resolvedInfo, err := os.Lstat(resolved)
	if err != nil {
		return fmt.Errorf("local ipc: inspect resolved runtime directory: %w", err)
	}
	if resolvedInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("local ipc: resolved runtime directory %s is a symlink", resolved)
	}
	if !os.SameFile(info, resolvedInfo) {
		return fmt.Errorf("local ipc: runtime directory %s resolves to a different inode", dir)
	}
	for _, candidate := range []os.FileInfo{info, resolvedInfo} {
		if perm := candidate.Mode().Perm(); perm != runtimeDirMode {
			return fmt.Errorf("local ipc: runtime directory %s mode is %o, want %o", dir, perm, runtimeDirMode)
		}
		if stat, ok := candidate.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
			return fmt.Errorf("local ipc: runtime directory %s is owned by uid %d, want %d", dir, stat.Uid, os.Geteuid())
		}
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
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("local ipc: socket path %s is a symlink", address)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%w: %s exists and is not a socket", ErrInUse, address)
	}
	conn, dialErr := net.DialTimeout("unix", address, socketStaleDial)
	if dialErr == nil {
		_ = conn.Close()
		return fmt.Errorf("%w: %s", ErrInUse, address)
	}
	// Re-inspect immediately before removal so a path swapped mid-probe is
	// never deleted and a symlink is never followed.
	current, err := os.Lstat(address)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("local ipc: re-inspect socket: %w", err)
	}
	if current.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("local ipc: socket path %s became a symlink", address)
	}
	if !os.SameFile(info, current) {
		return fmt.Errorf("local ipc: socket path %s changed while probing", address)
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
