//go:build windows

package localipc

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"golang.org/x/sys/windows"
)

func windowsLeader(t *testing.T, dir string) *oslock.Lock {
	t.Helper()
	lock, err := oslock.Acquire(filepath.Join(dir, "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatalf("acquire leader lock: %v", err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	return lock
}

func TestPipeSDDLAllowsOnlyCurrentUserAndSystem(t *testing.T) {
	sid, err := currentUserSID()
	if err != nil {
		t.Fatalf("current user SID: %v", err)
	}
	sddl := pipeSDDL(sid.String())
	if !strings.HasPrefix(sddl, "D:P") {
		t.Fatalf("DACL is not protected: %q", sddl)
	}
	if !strings.Contains(sddl, "(A;;GA;;;"+sid.String()+")") {
		t.Fatalf("current user ACE missing: %q", sddl)
	}
	for _, forbidden := range []string{";WD)", ";AU)", ";BU)", ";;;AN)"} {
		if strings.Contains(sddl, forbidden) {
			t.Fatalf("SDDL %q grants %s", sddl, forbidden)
		}
	}
}

func TestPipeHandleDACLContainsOnlyOwnerAndSystem(t *testing.T) {
	attributes, err := pipeSecurityAttributes()
	if err != nil {
		t.Fatalf("security attributes: %v", err)
	}
	name := `\\.\pipe\` + pipeNamePrefix + "dacl-test-" + t.Name()
	handle, err := createPipeInstance(name, attributes, true)
	if err != nil {
		t.Fatalf("create pipe: %v", err)
	}
	defer windows.CloseHandle(handle)

	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("read pipe DACL: %v", err)
	}
	control, _, err := descriptor.Control()
	if err != nil {
		t.Fatalf("read DACL control: %v", err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatal("pipe DACL is not protected against inherited ACEs")
	}
	dacl, defaulted, err := descriptor.DACL()
	if err != nil {
		t.Fatalf("read DACL: %v", err)
	}
	if defaulted || dacl == nil {
		t.Fatal("pipe has no explicit DACL")
	}
	current, err := currentUserSID()
	if err != nil {
		t.Fatalf("current user SID: %v", err)
	}
	system, err := windows.StringToSid("S-1-5-18")
	if err != nil {
		t.Fatalf("system SID: %v", err)
	}
	everyone, _ := windows.StringToSid("S-1-1-0")
	authenticated, _ := windows.StringToSid("S-1-5-11")

	sawOwner := false
	for index := uint16(0); index < dacl.AceCount; index++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(index), &ace); err != nil {
			t.Fatalf("enumerate ACE %d: %v", index, err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case windows.EqualSid(sid, current):
			sawOwner = true
		case windows.EqualSid(sid, system):
		case windows.EqualSid(sid, everyone), windows.EqualSid(sid, authenticated):
			t.Fatalf("pipe DACL grants %s", sid.String())
		default:
			t.Fatalf("pipe DACL grants unexpected principal %s", sid.String())
		}
	}
	if !sawOwner {
		t.Fatal("pipe DACL has no current-user ACE")
	}
}

func TestPipeRejectsDuplicateAndSquattedNames(t *testing.T) {
	dir := t.TempDir()
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	listener, err := endpoint.Listen(windowsLeader(t, dir))
	if err != nil {
		t.Fatalf("first listen: %v", err)
	}
	defer listener.Close()

	second, err := endpoint.Listen(windowsLeader(t, t.TempDir()))
	if !errors.Is(err, ErrInUse) {
		t.Fatalf("duplicate listen error = %v, want ErrInUse", err)
	}
	_ = second

	squatName := `\\.\pipe\` + pipeNamePrefix + "squat-" + t.Name()
	squatter, err := createPipeInstance(squatName, nil, false)
	if err != nil {
		t.Fatalf("pre-create squatter pipe: %v", err)
	}
	defer windows.CloseHandle(squatter)
	attributes, err := pipeSecurityAttributes()
	if err != nil {
		t.Fatalf("security attributes: %v", err)
	}
	if _, err := newPipeListener(squatName, attributes); !errors.Is(err, ErrInUse) {
		t.Fatalf("squatted pipe error = %v, want ErrInUse", err)
	}
}

func TestPipeRejectsRemoteClients(t *testing.T) {
	attributes, err := pipeSecurityAttributes()
	if err != nil {
		t.Fatalf("security attributes: %v", err)
	}
	name := `\\.\pipe\` + pipeNamePrefix + "remote-" + t.Name()
	handle, err := createPipeInstance(name, attributes, true)
	if err != nil {
		t.Fatalf("create pipe: %v", err)
	}
	defer windows.CloseHandle(handle)
	var flags, outSize, inSize, maxInstances uint32
	if err := windows.GetNamedPipeInfo(handle, &flags, &outSize, &inSize, &maxInstances); err != nil {
		t.Fatalf("read pipe info: %v", err)
	}
	if flags&windows.PIPE_REJECT_REMOTE_CLIENTS == 0 {
		t.Fatalf("pipe flags %#x do not reject remote clients", flags)
	}
}

func TestRequireSameUserAcceptsSelfAndFailsClosed(t *testing.T) {
	if err := requireSameUser(uint32(os.Getpid())); err != nil {
		t.Fatalf("current process was rejected: %v", err)
	}
	if err := requireSameUser(0xfffffff0); err == nil {
		t.Fatal("an unresolvable process was accepted")
	} else if !errors.Is(err, ErrPeerIdentity) {
		t.Fatalf("error = %v, want ErrPeerIdentity", err)
	}
}

func TestPipeServeStreamsFramesAndDrainsOnCancel(t *testing.T) {
	dir := t.TempDir()
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	leader := windowsLeader(t, dir)
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		writer := NewFrameWriter(w, func() error {
			w.(http.Flusher).Flush()
			return nil
		})
		_, _ = writer.Write("stdout", []byte("first"))
		<-release
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, endpoint, leader, handler, 2*time.Second, nil)
	}()
	waitPipeHealth(t, endpoint)

	response, err := endpoint.Client().Get("http://symmetryd/stream")
	if err != nil {
		t.Fatalf("get stream: %v", err)
	}
	defer response.Body.Close()
	frame, err := NewFrameReader(response.Body).Next()
	if err != nil {
		t.Fatalf("first frame: %v", err)
	}
	if string(frame.Data) != "first" {
		t.Fatalf("first frame = %+v", frame)
	}
	close(release)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not drain")
	}
}

func TestDialWithoutOwnerReportsNotRunning(t *testing.T) {
	endpoint, err := Resolve(filepath.Join(t.TempDir(), "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := endpoint.Dial(ctx); !NotRunning(err) {
		t.Fatalf("dial error = %v, want ErrNotRunning", err)
	}
}

func TestPipeConnCloseUnblocksPendingReadAndReadDeadline(t *testing.T) {
	dir := t.TempDir()
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	listener, err := endpoint.Listen(windowsLeader(t, dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		conn, err := listener.Accept()
		accepted <- acceptResult{conn: conn, err: err}
	}()

	clientConn, err := endpoint.Dial(context.Background())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer clientConn.Close()

	result := <-accepted
	if result.err != nil {
		t.Fatalf("accept: %v", result.err)
	}
	serverConn := result.conn
	defer serverConn.Close()

	if err := serverConn.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 16)
	if _, err := serverConn.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after deadline = %v, want ErrDeadlineExceeded", err)
	}

	if err := serverConn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear read deadline: %v", err)
	}
	readDone := make(chan error, 1)
	go func() {
		_, err := serverConn.Read(buf)
		readDone <- err
	}()
	time.Sleep(25 * time.Millisecond)
	if err := serverConn.Close(); err != nil {
		t.Fatalf("close during read: %v", err)
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("read succeeded after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read did not unblock after Close")
	}
}

func waitPipeHealth(t *testing.T, endpoint Endpoint) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		response, err := endpoint.Client().Get("http://symmetryd/healthz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("pipe endpoint did not become ready")
}

// Concurrent deadline updates and Close must never race a timer callback
// against CloseHandle: every callback re-checks closed under deadlineMu, and
// Close waits for in-flight I/O before closing the handle. Run with -race.
func TestPipeConnConcurrentDeadlinesAndCloseAreRaceFree(t *testing.T) {
	dir := t.TempDir()
	endpoint, err := Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	listener, err := endpoint.Listen(windowsLeader(t, dir))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	clientConn, err := endpoint.Dial(context.Background())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	serverConn := <-accepted
	if serverConn == nil {
		t.Fatal("accept failed")
	}

	conns := []net.Conn{clientConn, serverConn}
	var wait sync.WaitGroup
	for _, conn := range conns {
		wait.Add(5)
		go func() {
			defer wait.Done()
			for index := 0; index < 200; index++ {
				_ = conn.SetReadDeadline(time.Now().Add(time.Duration(index%4) * time.Millisecond))
				_ = conn.SetReadDeadline(time.Now().Add(-time.Millisecond))
			}
		}()
		go func() {
			defer wait.Done()
			for index := 0; index < 200; index++ {
				_ = conn.SetWriteDeadline(time.Now().Add(time.Duration(index%3) * time.Millisecond))
				_ = conn.SetWriteDeadline(time.Time{})
			}
		}()
		go func() {
			defer wait.Done()
			buf := make([]byte, 64)
			for {
				if _, err := conn.Read(buf); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wait.Done()
			for {
				if _, err := conn.Write([]byte("frame")); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wait.Done()
			time.Sleep(time.Duration(5+len(conns)) * time.Millisecond)
			_ = conn.Close()
			_ = conn.SetReadDeadline(time.Now())
			_ = conn.SetWriteDeadline(time.Now())
		}()
	}
	wait.Wait()
}
