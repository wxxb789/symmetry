//go:build !windows

package localipc

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

func unixEndpoint(t *testing.T) (Endpoint, *oslock.Lock) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := oslock.Acquire(filepath.Join(dir, "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	return endpoint, lock
}

func requireOwnerOnly(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != mode || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		t.Fatalf("%s: mode %v, want %v owned by this user", path, info.Mode(), mode)
	}
}

func TestSocketIsOwnerOnlyAndRemovedOnClose(t *testing.T) {
	t.Parallel()
	endpoint, lock := unixEndpoint(t)
	listener, err := endpoint.Listen(lock)
	if err != nil {
		t.Fatal(err)
	}
	requireOwnerOnly(t, endpoint.Dir, 0o700)
	requireOwnerOnly(t, endpoint.Address, 0o600)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(endpoint.Address); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket left behind: %v", err)
	}
}

func TestListenRefusesSymlinks(t *testing.T) {
	t.Parallel()
	t.Run("at the socket path", func(t *testing.T) {
		t.Parallel()
		endpoint, lock := unixEndpoint(t)
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(endpoint.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, endpoint.Address); err != nil {
			t.Fatal(err)
		}
		if _, err := endpoint.Listen(lock); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("Listen on a symlinked socket path = %v, want a symlink refusal", err)
		}
		if linked, err := os.Readlink(endpoint.Address); err != nil || linked != target {
			t.Fatalf("link changed: %q, %v", linked, err)
		}
		if content, err := os.ReadFile(target); err != nil || string(content) != "keep" {
			t.Fatalf("target changed: %q, %v", content, err)
		}
	})
	t.Run("as the runtime directory", func(t *testing.T) {
		t.Parallel()
		endpoint, lock := unixEndpoint(t)
		if err := os.Symlink(t.TempDir(), endpoint.Dir); err != nil {
			t.Fatal(err)
		}
		if _, err := endpoint.Listen(lock); err == nil {
			t.Fatal("Listen followed a symlinked runtime directory")
		}
	})
}

func TestADeadOwnersSocketIsReclaimed(t *testing.T) {
	t.Parallel()
	endpoint, lock := unixEndpoint(t)
	if err := os.Mkdir(endpoint.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dead, err := net.ListenUnix("unix", &net.UnixAddr{Name: endpoint.Address, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	dead.SetUnlinkOnClose(false)
	_ = dead.Close()

	listener, err := endpoint.Listen(lock)
	if err != nil {
		t.Fatalf("listen over a stale socket: %v", err)
	}
	_ = listener.Close()
}

func TestBoundSocketVerificationRejectsForeignShapes(t *testing.T) {
	t.Parallel()
	endpoint, lock := unixEndpoint(t)
	listener, err := endpoint.Listen(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(endpoint.Address, 0o666); err != nil {
		t.Fatal(err)
	}
	regular := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(regular, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"widened mode": endpoint.Address, "regular file": regular} {
		if err := verifyBoundSocket(path); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Listen must not touch process-wide state: a directory created by another
// goroutine while sockets are bound keeps its requested mode.
func TestListenLeavesConcurrentFileCreationAlone(t *testing.T) {
	t.Parallel()
	endpoint, lock := unixEndpoint(t)
	done := make(chan error, 1)
	go func() {
		for range 100 {
			listener, err := endpoint.Listen(lock)
			if err != nil {
				done <- err
				return
			}
			_ = listener.Close()
		}
		done <- nil
	}()
	parent := t.TempDir()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
		dir, err := os.MkdirTemp(parent, "d")
		if err == nil {
			var info os.FileInfo
			if info, err = os.Stat(dir); err == nil && info.Mode().Perm() != 0o700 {
				err = errors.New("mode " + info.Mode().String() + ", want drwx------")
			}
		}
		if err != nil {
			<-done
			t.Fatalf("directory created during Listen: %v", err)
		}
	}
}
