package localipc_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

// newEndpoint returns an endpoint no other test shares. The directory is kept
// short because Unix socket paths are limited to about 100 bytes.
func newEndpoint(t *testing.T) (localipc.Endpoint, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint, err := localipc.Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatal(err)
	}
	return endpoint, dir
}

func leader(t *testing.T) *oslock.Lock {
	t.Helper()
	lock, err := oslock.Acquire(filepath.Join(t.TempDir(), "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	return lock
}

func TestResolveIsDeterministicAndRequiresBothParts(t *testing.T) {
	t.Parallel()
	state := filepath.Join(t.TempDir(), "state.db")
	first, err := localipc.Resolve(state, "serve")
	if err != nil {
		t.Fatal(err)
	}
	if second, err := localipc.Resolve(state, "serve"); err != nil || second != first {
		t.Fatalf("second resolve = %+v, %v; want %+v", second, err, first)
	}
	for _, missing := range [][2]string{{"", "serve"}, {state, ""}} {
		if _, err := localipc.Resolve(missing[0], missing[1]); err == nil {
			t.Errorf("Resolve(%q, %q) succeeded", missing[0], missing[1])
		}
	}
}

func TestListenRequiresTheResidentLock(t *testing.T) {
	t.Parallel()
	endpoint, _ := newEndpoint(t)
	for name, lock := range map[string]*oslock.Lock{"nil": nil, "not held": {}} {
		if listener, err := endpoint.Listen(lock); !errors.Is(err, localipc.ErrLeaderProof) {
			t.Errorf("%s: Listen = %v, %v; want ErrLeaderProof", name, listener, err)
		}
	}
}

func TestDialingWithoutAnOwnerReportsNotRunning(t *testing.T) {
	t.Parallel()
	endpoint, _ := newEndpoint(t)
	if _, err := endpoint.Dial(context.Background()); !localipc.NotRunning(err) {
		t.Fatalf("dial = %v, want not running", err)
	}
}
