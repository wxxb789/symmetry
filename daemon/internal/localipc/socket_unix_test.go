//go:build !windows

package localipc

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

func testLeader(t *testing.T, dir string) *oslock.Lock {
	t.Helper()
	lock, err := oslock.Acquire(filepath.Join(dir, "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatalf("acquire leader lock: %v", err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	return lock
}

func TestUnixSocketIsOwnerOnlyInsideRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.db")
	endpoint, err := Resolve(statePath, "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	leader := testLeader(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, endpoint, leader, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}), time.Second, nil)
	}()

	waitHealth(t, endpoint)

	dirInfo, err := os.Stat(endpoint.Dir)
	if err != nil {
		t.Fatalf("stat runtime dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("runtime dir mode = %o, want 700", perm)
	}
	socketInfo, err := os.Stat(endpoint.Address)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := socketInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %o, want 600", perm)
	}
	assertOwner(t, "runtime dir", dirInfo)
	assertOwner(t, "socket", socketInfo)

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	if _, err := os.Stat(endpoint.Address); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket survived graceful shutdown: %v", err)
	}
}

func assertOwner(t *testing.T, label string, info os.FileInfo) {
	t.Helper()
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s has no syscall stat", label)
	}
	if int(stat.Uid) != os.Geteuid() {
		t.Fatalf("%s owner uid = %d, want %d", label, stat.Uid, os.Geteuid())
	}
}

func TestUnixListenerRejectsSymlinkAtSocketPath(t *testing.T) {
	dir := t.TempDir()
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if err := os.MkdirAll(endpoint.Dir, 0o700); err != nil {
		t.Fatalf("mkdir runtime dir: %v", err)
	}
	target := filepath.Join(dir, "redirect.sock")
	if err := os.WriteFile(target, []byte("must survive"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, endpoint.Address); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := endpoint.Listen(testLeader(t, dir)); err == nil {
		t.Fatal("bind through a symlinked socket path was accepted")
	} else if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("bind error = %v, want an explicit symlink rejection", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink target was touched: %v", err)
	}
	if info, err := os.Lstat(endpoint.Address); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was removed instead of rejected: info=%v err=%v", info, err)
	}
}

func TestVerifyBoundSocketRejectsWidenedModeAndRegularFiles(t *testing.T) {
	dir := t.TempDir()
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if err := ensureRuntimeDir(endpoint.Dir); err != nil {
		t.Fatalf("runtime dir: %v", err)
	}
	listener, err := net.Listen("unix", endpoint.Address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	if err := os.Chmod(endpoint.Address, 0o600); err != nil {
		t.Fatalf("chmod socket: %v", err)
	}
	if err := verifyBoundSocket(endpoint.Address); err != nil {
		t.Fatalf("owner-only socket was rejected: %v", err)
	}
	if err := os.Chmod(endpoint.Address, 0o666); err != nil {
		t.Fatalf("widen socket: %v", err)
	}
	if err := verifyBoundSocket(endpoint.Address); err == nil {
		t.Fatal("world-writable socket passed verification")
	}

	regular := filepath.Join(dir, "regular")
	if err := os.WriteFile(regular, nil, 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if err := verifyBoundSocket(regular); err == nil {
		t.Fatal("regular file passed socket verification")
	}
}

func TestUnixListenerRefusesLiveEndpointAndRemovesStaleSocket(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.db")
	endpoint, err := Resolve(statePath, "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	leader := testLeader(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, endpoint, leader, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), time.Second, nil)
	}()
	waitHealth(t, endpoint)

	secondLeader := testLeader(t, t.TempDir())
	if _, err := endpoint.Listen(secondLeader); !errors.Is(err, ErrInUse) {
		t.Fatalf("second bind error = %v, want ErrInUse", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}

	// Leave a socket file behind exactly like a crashed owner would.
	raw, err := net.ListenUnix("unix", &net.UnixAddr{Name: endpoint.Address, Net: "unix"})
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	raw.SetUnlinkOnClose(false)
	_ = raw.Close()
	if _, err := os.Stat(endpoint.Address); err != nil {
		t.Fatalf("stale socket was not left behind: %v", err)
	}

	staleCtx, staleCancel := context.WithCancel(context.Background())
	staleDone := make(chan error, 1)
	go func() {
		staleDone <- Serve(staleCtx, endpoint, leader, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), time.Second, nil)
	}()
	waitHealth(t, endpoint)
	staleCancel()
	if err := <-staleDone; err != nil {
		t.Fatalf("serve over stale socket: %v", err)
	}
}

func TestUnixListenerRejectsSymlinkedRuntimeDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real-run")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(dir, "run")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	endpoint := Endpoint{Network: "unix", Address: filepath.Join(link, "serve.sock"), Dir: link}
	if _, err := endpoint.Listen(testLeader(t, dir)); err == nil {
		t.Fatal("bind through a symlinked runtime directory was accepted")
	}
}

func TestUnixServeStreamsFramesAndDrainsOnCancel(t *testing.T) {
	dir := t.TempDir()
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	leader := testLeader(t, dir)

	started := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writer := NewFrameWriter(w, func() error {
			w.(http.Flusher).Flush()
			return nil
		})
		_, _ = writer.Write("stdout", []byte("first"))
		close(started)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, endpoint, leader, handler, time.Second, nil)
	}()
	waitHealth(t, endpoint)

	client := endpoint.Client()
	response, err := client.Get("http://symmetryd/stream")
	if err != nil {
		t.Fatalf("get stream: %v", err)
	}
	defer response.Body.Close()
	reader := NewFrameReader(response.Body)
	frame, err := reader.Next()
	if err != nil {
		t.Fatalf("first frame: %v", err)
	}
	if string(frame.Data) != "first" {
		t.Fatalf("first frame = %+v", frame)
	}
	<-started
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func waitHealth(t *testing.T, endpoint Endpoint) {
	t.Helper()
	waitFor(t, func() bool {
		response, err := endpoint.Client().Get("http://symmetryd/healthz")
		if err != nil {
			return false
		}
		defer response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
}

func waitFor(t *testing.T, probe func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if probe() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("endpoint did not become ready")
}
