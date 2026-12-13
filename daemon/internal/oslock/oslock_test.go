package oslock

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNonBlockingAcquireRejectsSecondOwnerAndRecoversAfterRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "owner.lock")

	first, err := Acquire(path, NonBlocking)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := Acquire(path, NonBlocking); !errors.Is(err, ErrHeld) {
		t.Fatalf("second acquire = %v, want ErrHeld", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("idempotent release: %v", err)
	}

	second, err := Acquire(path, NonBlocking)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	defer second.Release()
	if second.Path() != path {
		t.Fatalf("path = %q, want %q", second.Path(), path)
	}
}

func TestBlockingAcquireWaitsForHolderWithOwnerOnlyFileMode(t *testing.T) {
	path := KeyPath(t.TempDir(), "scrub", "custody-key")
	first, err := Acquire(path, NonBlocking)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	released := make(chan struct{})
	go func() {
		_ = first.Release()
		close(released)
	}()

	second, err := Acquire(path, Blocking)
	if err != nil {
		t.Fatalf("blocking acquire: %v", err)
	}
	<-released
	defer second.Release()

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat lock: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("lock file mode = %o, want 600", got)
		}
	}
}
