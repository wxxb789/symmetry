//go:build windows

package localipc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"golang.org/x/sys/windows"
)

const (
	pipePrefix       = `\\.\pipe\`
	pipeNamePrefix   = "symmetryd-"
	pipeBufferBytes  = 64 << 10
	pipeDialInterval = 20 * time.Millisecond
	pipeDialTimeout  = 10 * time.Second
)

// ErrPeerIdentity reports that the process on the other end of a connection is
// not the current user.
var ErrPeerIdentity = errors.New("local ipc: peer process belongs to a different user")

func resolve(statePath, name string) (Endpoint, error) {
	abs, err := filepath.Abs(statePath)
	if err != nil {
		return Endpoint{}, fmt.Errorf("local ipc: resolve state path: %w", err)
	}
	sid, err := currentUserSID()
	if err != nil {
		return Endpoint{}, err
	}
	sum := sha256.Sum256([]byte(strings.ToLower(abs) + "\x00" + name + "\x00" + sid.String()))
	return Endpoint{
		Network: "pipe",
		Address: pipePrefix + pipeNamePrefix + hex.EncodeToString(sum[:16]),
		Dir:     filepath.Dir(abs),
	}, nil
}

// pipeSDDL is the explicit, protected DACL of the resident pipe: only the local
// SYSTEM account and the current user SID. Everyone (WD) and Authenticated
// Users (AU) are absent, and `D:P` prevents inherited ACEs from granting them.
func pipeSDDL(userSID string) string {
	return "D:P(A;;GA;;;SY)(A;;GA;;;" + userSID + ")"
}

// Listen creates the first pipe instance with FILE_FLAG_FIRST_PIPE_INSTANCE and
// PIPE_REJECT_REMOTE_CLIENTS under the explicit owner-only DACL. A pipe with
// this name that already exists (a live daemon or a squatter) is refused.
func (e Endpoint) Listen(leader *oslock.Lock) (net.Listener, error) {
	if leader == nil || leader.Path() == "" {
		return nil, ErrLeaderProof
	}
	attributes, err := pipeSecurityAttributes()
	if err != nil {
		return nil, err
	}
	return newPipeListener(e.Address, attributes)
}

// pipeSecurityAttributes builds the explicit owner-only DACL used by every
// instance of the resident pipe.
func pipeSecurityAttributes() (*windows.SecurityAttributes, error) {
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	sd, err := windows.SecurityDescriptorFromString(pipeSDDL(sid.String()))
	if err != nil {
		return nil, fmt.Errorf("local ipc: build pipe DACL: %w", err)
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

// Dial opens the owner-only pipe and verifies the server process belongs to the
// current user before returning the connection.
func (e Endpoint) Dial(ctx context.Context) (net.Conn, error) {
	deadline := time.Now().Add(pipeDialTimeout)
	for {
		handle, err := windows.CreateFile(
			windows.StringToUTF16Ptr(e.Address),
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED,
			0,
		)
		if err == nil {
			if peerErr := verifyPeerUser(handle, false); peerErr != nil {
				_ = windows.CloseHandle(handle)
				return nil, peerErr
			}
			return newPipeConn(handle)
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, wrapDialError(e.Address, err)
		}
		if ctx.Err() != nil {
			return nil, wrapDialError(e.Address, ctx.Err())
		}
		if time.Now().After(deadline) {
			return nil, wrapDialError(e.Address, err)
		}
		timer := time.NewTimer(pipeDialInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, wrapDialError(e.Address, ctx.Err())
		case <-timer.C:
		}
	}
}

func createPipeInstance(name string, attributes *windows.SecurityAttributes, first bool) (windows.Handle, error) {
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	openMode := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		openMode |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	pipeMode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE |
		windows.PIPE_WAIT | windows.PIPE_REJECT_REMOTE_CLIENTS)
	handle, err := windows.CreateNamedPipe(ptr, openMode, pipeMode,
		windows.PIPE_UNLIMITED_INSTANCES, pipeBufferBytes, pipeBufferBytes, 0, attributes)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return windows.InvalidHandle, fmt.Errorf("%w: %s: %v", ErrInUse, name, err)
		}
		return windows.InvalidHandle, fmt.Errorf("local ipc: create pipe %s: %w", name, err)
	}
	return handle, nil
}

// peerProcessID reads the process id on the other end of a pipe connection.
// The boolean selects the server side (client identity) or client side
// (server identity).
func peerProcessID(handle windows.Handle, serverSide bool) (uint32, error) {
	var pid uint32
	var err error
	if serverSide {
		err = windows.GetNamedPipeClientProcessId(handle, &pid)
	} else {
		err = windows.GetNamedPipeServerProcessId(handle, &pid)
	}
	if err != nil {
		return 0, fmt.Errorf("local ipc: read peer process: %w", err)
	}
	return pid, nil
}

// verifyPeerUser proves the peer process runs as the current user. serverSide
// selects which end identifies the other party.
func verifyPeerUser(handle windows.Handle, serverSide bool) error {
	pid, err := peerProcessID(handle, serverSide)
	if err != nil {
		return err
	}
	return requireSameUser(pid)
}

// requireSameUser fails closed when pid's user SID differs from the current
// user or cannot be read.
func requireSameUser(pid uint32) error {
	peer, err := processUserSID(pid)
	if err != nil {
		return fmt.Errorf("%w: resolve peer user: %v", ErrPeerIdentity, err)
	}
	current, err := currentUserSID()
	if err != nil {
		return err
	}
	if !windows.EqualSid(peer, current) {
		return fmt.Errorf("%w: peer pid %d", ErrPeerIdentity, pid)
	}
	return nil
}

var (
	currentSIDOnce sync.Once
	currentSID     *windows.SID
	currentSIDErr  error
)

func currentUserSID() (*windows.SID, error) {
	currentSIDOnce.Do(func() {
		currentSID, currentSIDErr = tokenUserSID(windows.GetCurrentProcessToken())
		if currentSIDErr != nil {
			currentSIDErr = fmt.Errorf("local ipc: read current user identity: %w", currentSIDErr)
		}
	})
	return currentSID, currentSIDErr
}

func processUserSID(pid uint32) (*windows.SID, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return nil, err
	}
	defer token.Close()
	return tokenUserSID(token)
}

func tokenUserSID(token windows.Token) (*windows.SID, error) {
	var size uint32
	err := windows.GetTokenInformation(token, windows.TokenUser, nil, 0, &size)
	if err != nil && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, err
	}
	if size == 0 {
		return nil, errors.New("token has no user information")
	}
	buffer := make([]byte, size)
	if err := windows.GetTokenInformation(token, windows.TokenUser, &buffer[0], size, &size); err != nil {
		return nil, err
	}
	info := (*windows.Tokenuser)(unsafe.Pointer(&buffer[0]))
	if info.User.Sid == nil {
		return nil, errors.New("token has no user SID")
	}
	return info.User.Sid.Copy()
}

// pipeListener accepts owner-only pipe connections. It keeps exactly one
// unconnected instance armed so a client never finds the pipe missing between
// connections.
type pipeListener struct {
	name      string
	sa        *windows.SecurityAttributes
	conns     chan net.Conn
	done      chan struct{}
	doneOnce  sync.Once
	loopDone  chan struct{}
	ioEvent   windows.Handle
	stop      windows.Handle
	closed    atomic.Bool
	closeOnce sync.Once
	mu        sync.Mutex
	pending   windows.Handle
	fatal     error
}

func newPipeListener(name string, attributes *windows.SecurityAttributes) (net.Listener, error) {
	ioEvent, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("local ipc: create pipe event: %w", err)
	}
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(ioEvent)
		return nil, fmt.Errorf("local ipc: create stop event: %w", err)
	}
	handle, err := createPipeInstance(name, attributes, true)
	if err != nil {
		_ = windows.CloseHandle(stop)
		_ = windows.CloseHandle(ioEvent)
		return nil, err
	}
	listener := &pipeListener{
		name:     name,
		sa:       attributes,
		conns:    make(chan net.Conn),
		done:     make(chan struct{}),
		loopDone: make(chan struct{}),
		ioEvent:  ioEvent,
		stop:     stop,
		pending:  handle,
	}
	go listener.loop()
	return listener, nil
}

func (l *pipeListener) loop() {
	defer close(l.loopDone)
	for {
		handle := l.takePending()
		if handle == 0 {
			return
		}
		if err := l.waitConnect(handle); err != nil {
			_ = windows.CloseHandle(handle)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			l.fail(err)
			return
		}
		if err := l.armNext(); err != nil {
			_ = windows.CloseHandle(handle)
			if !errors.Is(err, net.ErrClosed) {
				l.fail(err)
			}
			return
		}
		if err := verifyPeerUser(handle, true); err != nil {
			_ = windows.CloseHandle(handle)
			continue
		}
		conn, err := newPipeConn(handle)
		if err != nil {
			_ = windows.CloseHandle(handle)
			l.fail(err)
			return
		}
		select {
		case l.conns <- conn:
		case <-l.done:
			_ = conn.Close()
			return
		}
	}
}

func (l *pipeListener) takePending() windows.Handle {
	l.mu.Lock()
	defer l.mu.Unlock()
	handle := l.pending
	l.pending = 0
	return handle
}

func (l *pipeListener) armNext() error {
	if l.closed.Load() {
		return net.ErrClosed
	}
	handle, err := createPipeInstance(l.name, l.sa, false)
	if err != nil {
		return err
	}
	l.mu.Lock()
	if l.closed.Load() {
		l.mu.Unlock()
		_ = windows.CloseHandle(handle)
		return net.ErrClosed
	}
	l.pending = handle
	l.mu.Unlock()
	return nil
}

func (l *pipeListener) waitConnect(handle windows.Handle) error {
	overlapped := &windows.Overlapped{HEvent: l.ioEvent}
	err := windows.ConnectNamedPipe(handle, overlapped)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_PIPE_CONNECTED):
		return nil
	case errors.Is(err, windows.ERROR_IO_PENDING):
	default:
		return fmt.Errorf("local ipc: connect pipe: %w", err)
	}
	event, waitErr := windows.WaitForMultipleObjects([]windows.Handle{l.ioEvent, l.stop},
		false, windows.INFINITE)
	if waitErr != nil {
		if cancelErr := windows.CancelIoEx(handle, overlapped); cancelErr == nil {
			var done uint32
			_ = windows.GetOverlappedResult(handle, overlapped, &done, true)
		}
		return fmt.Errorf("local ipc: wait for pipe connection: %w", waitErr)
	}
	if event == 1 {
		if cancelErr := windows.CancelIoEx(handle, overlapped); cancelErr == nil {
			var done uint32
			_ = windows.GetOverlappedResult(handle, overlapped, &done, true)
		}
		return net.ErrClosed
	}
	if event != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("local ipc: unexpected pipe wait result %d", event)
	}
	var done uint32
	if err := windows.GetOverlappedResult(handle, overlapped, &done, true); err != nil {
		return fmt.Errorf("local ipc: complete pipe connection: %w", err)
	}
	return nil
}

func (l *pipeListener) fail(err error) {
	l.mu.Lock()
	if l.fatal == nil {
		l.fatal = err
	}
	l.mu.Unlock()
	l.doneOnce.Do(func() { close(l.done) })
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		l.mu.Lock()
		fatal := l.fatal
		l.mu.Unlock()
		if fatal != nil {
			return nil, fatal
		}
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		l.doneOnce.Do(func() { close(l.done) })
		_ = windows.SetEvent(l.stop)
		<-l.loopDone
		l.mu.Lock()
		handle := l.pending
		l.pending = 0
		l.mu.Unlock()
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
		_ = windows.CloseHandle(l.stop)
		_ = windows.CloseHandle(l.ioEvent)
	})
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.name) }

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// pipeConn is one overlapped named-pipe connection. Every operation waits for
// its completion before the caller's buffer leaves scope.
type pipeConn struct {
	handle     windows.Handle
	readEvent  windows.Handle
	writeEvent windows.Handle
	readMu     sync.Mutex
	writeMu    sync.Mutex
	readOV     windows.Overlapped
	writeOV    windows.Overlapped
	deadlineMu sync.Mutex
	readUntil  time.Time
	writeUntil time.Time
	readTimer  *time.Timer
	writeTimer *time.Timer
	readBusy   atomic.Bool
	writeBusy  atomic.Bool
	readAbort  atomic.Bool
	writeAbort atomic.Bool
	// closed is guarded by deadlineMu. Close sets it before cancelling or
	// closing the handle, and every timer callback re-checks it under the same
	// lock before calling CancelIoEx, so a callback can never touch a closed or
	// recycled handle.
	closed    bool
	closeOnce sync.Once
	ioWG      sync.WaitGroup
}

func newPipeConn(handle windows.Handle) (net.Conn, error) {
	readEvent, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("local ipc: create read event: %w", err)
	}
	writeEvent, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(readEvent)
		return nil, fmt.Errorf("local ipc: create write event: %w", err)
	}
	return &pipeConn{handle: handle, readEvent: readEvent, writeEvent: writeEvent}, nil
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.transfer(p, false) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.transfer(p, true) }

// transfer runs one overlapped operation and always waits for its completion
// before returning, so the caller's buffer never outlives the kernel's view of
// it. Reads and writes use independent OVERLAPPED events because net/http can
// hold a background read while the handler writes a response.
func (c *pipeConn) transfer(p []byte, write bool) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	lock, event, overlapped, busy, abort := &c.readMu, c.readEvent, &c.readOV, &c.readBusy, &c.readAbort
	if write {
		lock, event, overlapped, busy, abort = &c.writeMu, c.writeEvent, &c.writeOV, &c.writeBusy, &c.writeAbort
	}
	lock.Lock()
	defer lock.Unlock()
	var transferred uint32
	deadline, err := c.issue(write, func() error {
		busy.Store(true)
		abort.Store(false)
		*overlapped = windows.Overlapped{HEvent: event}
		if write {
			return windows.WriteFile(c.handle, p, &transferred, overlapped)
		}
		return windows.ReadFile(c.handle, p, &transferred, overlapped)
	})
	if errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
		return 0, err
	}
	defer c.ioWG.Done()
	defer busy.Store(false)
	if err == nil {
		var done uint32
		if err := windows.GetOverlappedResult(c.handle, overlapped, &done, false); err != nil {
			return 0, c.ioError(err, write, abort)
		}
		return c.finish(int(done), write)
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return 0, c.ioError(err, write, abort)
	}
	wait := uint32(windows.INFINITE)
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			wait = 0
		} else {
			wait = uint32(remaining.Milliseconds()) + 1
		}
	}
	eventCode, waitErr := windows.WaitForSingleObject(event, wait)
	if waitErr != nil {
		c.cancel(overlapped)
		var done uint32
		_ = windows.GetOverlappedResult(c.handle, overlapped, &done, true)
		return 0, waitErr
	}
	if eventCode == uint32(windows.WAIT_TIMEOUT) {
		c.cancel(overlapped)
		var done uint32
		_ = windows.GetOverlappedResult(c.handle, overlapped, &done, true)
		return 0, os.ErrDeadlineExceeded
	}
	var done uint32
	if err := windows.GetOverlappedResult(c.handle, overlapped, &done, true); err != nil {
		if abort.Load() {
			return 0, os.ErrDeadlineExceeded
		}
		return 0, c.ioError(err, write, abort)
	}
	return c.finish(int(done), write)
}

// issue starts one overlapped operation under deadlineMu, so a concurrent Close
// or deadline either refuses it here or finds it pending and cancels it; one
// issued after the cancellation would never be interrupted. Overlapped calls
// return without blocking. A refused operation reports net.ErrClosed or
// os.ErrDeadlineExceeded and is not registered; otherwise the caller owns one
// ioWG.Done and err is the result of start.
func (c *pipeConn) issue(write bool, start func() error) (time.Time, error) {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	if c.closed {
		return time.Time{}, net.ErrClosed
	}
	deadline := c.readUntil
	if write {
		deadline = c.writeUntil
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return deadline, os.ErrDeadlineExceeded
	}
	c.ioWG.Add(1)
	return deadline, start()
}

func (c *pipeConn) cancel(overlapped *windows.Overlapped) {
	_ = windows.CancelIoEx(c.handle, overlapped)
}

func (c *pipeConn) finish(transferred int, write bool) (int, error) {
	if transferred == 0 && !write {
		return 0, io.EOF
	}
	return transferred, nil
}

func (c *pipeConn) ioError(err error, write bool, abort *atomic.Bool) error {
	if abort.Load() || errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
		if abort.Load() {
			return os.ErrDeadlineExceeded
		}
		return net.ErrClosed
	}
	switch {
	case errors.Is(err, windows.ERROR_BROKEN_PIPE),
		errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED),
		errors.Is(err, windows.ERROR_NO_DATA):
		if write {
			return net.ErrClosed
		}
		return io.EOF
	default:
		return err
	}
}

// SetDeadline applies to the next operation and cancels one already in flight
// when the deadline passes, which is how net/http aborts a pending background
// read and enforces idle timeouts on this transport.
func (c *pipeConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

func (c *pipeConn) SetReadDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.readUntil = t
	if c.readTimer != nil {
		c.readTimer.Stop()
		c.readTimer = nil
	}
	if t.IsZero() {
		return nil
	}
	c.readTimer = c.scheduleAbort(t, &c.readOV, &c.readBusy, &c.readAbort)
	return nil
}

func (c *pipeConn) SetWriteDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.writeUntil = t
	if c.writeTimer != nil {
		c.writeTimer.Stop()
		c.writeTimer = nil
	}
	if t.IsZero() {
		return nil
	}
	c.writeTimer = c.scheduleAbort(t, &c.writeOV, &c.writeBusy, &c.writeAbort)
	return nil
}

func (c *pipeConn) scheduleAbort(deadline time.Time, overlapped *windows.Overlapped, busy, abort *atomic.Bool) *time.Timer {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		// The caller holds deadlineMu; abort without re-taking it.
		c.abortPendingLocked(overlapped, busy, abort)
		return nil
	}
	return time.AfterFunc(remaining, func() { c.abortPending(overlapped, busy, abort) })
}

// abortPending cancels the pending overlapped operation for a timer callback.
// deadlineMu stays held across CancelIoEx so Close cannot close the handle
// between the closed check and the cancellation.
func (c *pipeConn) abortPending(overlapped *windows.Overlapped, busy, abort *atomic.Bool) {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	c.abortPendingLocked(overlapped, busy, abort)
}

func (c *pipeConn) abortPendingLocked(overlapped *windows.Overlapped, busy, abort *atomic.Bool) {
	if c.closed || !busy.Load() {
		return
	}
	abort.Store(true)
	_ = windows.CancelIoEx(c.handle, overlapped)
}

func (c *pipeConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.deadlineMu.Lock()
		c.closed = true
		if c.readTimer != nil {
			c.readTimer.Stop()
		}
		if c.writeTimer != nil {
			c.writeTimer.Stop()
		}
		c.deadlineMu.Unlock()
		// Any timer callback still waiting for deadlineMu now observes closed
		// and returns without touching the handle. In-flight I/O observes the
		// cancellation below and finishes before Wait returns.
		_ = windows.CancelIoEx(c.handle, nil)
		c.ioWG.Wait()
		closeErr = windows.CloseHandle(c.handle)
		_ = windows.CloseHandle(c.readEvent)
		_ = windows.CloseHandle(c.writeEvent)
	})
	return closeErr
}

func (c *pipeConn) LocalAddr() net.Addr  { return pipeAddr("pipe:local") }
func (c *pipeConn) RemoteAddr() net.Addr { return pipeAddr("pipe:remote") }
