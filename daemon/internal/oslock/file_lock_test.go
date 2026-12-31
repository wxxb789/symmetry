package oslock_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

func acquire(t *testing.T, path string, mode oslock.Mode) *oslock.Lock {
	t.Helper()
	lock, err := oslock.Acquire(path, mode)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	return lock
}

func TestNonBlockingAcquireReportsALiveHolder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing", "parent", "a.lock")
	held := acquire(t, path, oslock.NonBlocking)
	if held.Path() != path {
		t.Fatalf("Path() = %q, want %q", held.Path(), path)
	}
	if _, err := oslock.Acquire(path, oslock.NonBlocking); !errors.Is(err, oslock.ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
	for range 2 {
		if err := held.Release(); err != nil {
			t.Fatalf("Release: %v", err)
		}
	}
	acquire(t, path, oslock.NonBlocking)
}

func TestBlockingAcquireWaitsForTheHolderOfAnOwnerOnlyKeyLock(t *testing.T) {
	t.Parallel()
	path := oslock.KeyPath(t.TempDir(), "worktree", "key")
	held := acquire(t, path, oslock.Blocking)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("lock file mode = %v, want 0600", info.Mode().Perm())
	}

	type result struct {
		lock *oslock.Lock
		err  error
	}
	acquired := make(chan result, 1)
	go func() {
		lock, err := oslock.Acquire(path, oslock.Blocking)
		acquired <- result{lock, err}
	}()
	// An OS lock wait cannot be observed, so give the waiter a short window.
	select {
	case got := <-acquired:
		t.Fatalf("Acquire returned %v while the lock was held", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := held.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	select {
	case got := <-acquired:
		if got.err != nil {
			t.Fatalf("Acquire after release: %v", got.err)
		}
		_ = got.lock.Release()
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never acquired the released lock")
	}
}
