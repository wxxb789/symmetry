//go:build windows

package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Cancellation must cancel the Windows handle before the file is closed, then wait for the
// operation to return so no I/O goroutine survives the bootstrap failure boundary.
func runContainmentSupervisorIOContext(ctx context.Context, file *os.File, deadline time.Time, operation string, action func() error) error {
	if ctx == nil {
		return errors.New("containment supervisor I/O context is nil")
	}
	if file == nil {
		return errors.New("containment supervisor I/O file is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s cancelled: %w", operation, err)
	}

	done := make(chan error, 1)
	go func() { done <- action() }()

	var timer *time.Timer
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return cancelAndDrainContainmentSupervisorIO(file, done, fmt.Errorf("%s deadline expired: %w", operation, os.ErrDeadlineExceeded))
		}
		timer = time.NewTimer(remaining)
		defer timer.Stop()
		timeout = timer.C
	}

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%s: %w", operation, err)
		}
		return nil
	case <-ctx.Done():
		return cancelAndDrainContainmentSupervisorIO(file, done, fmt.Errorf("%s cancelled: %w", operation, ctx.Err()))
	case <-timeout:
		if err := ctx.Err(); err != nil {
			return cancelAndDrainContainmentSupervisorIO(file, done, fmt.Errorf("%s cancelled: %w", operation, err))
		}
		return cancelAndDrainContainmentSupervisorIO(file, done, fmt.Errorf("%s deadline expired: %w", operation, os.ErrDeadlineExceeded))
	}
}

func writeSupervisorResponse(file *os.File, response containmentSupervisorResponse, deadline time.Time) error {
	encoded, err := json.Marshal(response)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return writeSupervisorLine(file, encoded, deadline)
}

func createContainmentSupervisorPipe(name string) (*os.File, error) {
	securityDescriptor, err := containmentSupervisorSecurityDescriptor()
	if err != nil {
		return nil, fmt.Errorf("build containment supervisor pipe DACL: %w", err)
	}
	securityAttributes := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: securityDescriptor,
	}
	handle, err := windows.CreateNamedPipe(
		windows.StringToUTF16Ptr(name),
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1,
		containmentSupervisorMaxLine,
		containmentSupervisorMaxLine,
		1000,
		&securityAttributes,
	)
	if err != nil {
		return nil, sanitizeContainmentSupervisorPipeError(err)
	}
	return os.NewFile(uintptr(handle), containmentSupervisorPipeFileName), nil
}

// Grants the current Windows account full access to this one pipe and protects the DACL from
// inherited entries; the pipe is also created with PIPE_REJECT_REMOTE_CLIENTS.
func containmentSupervisorSecurityDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("read current account SID: %w", err)
	}
	sid := user.User.Sid.String()
	return windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sid + ")")
}

func connectContainmentSupervisorPipe(pipe *os.File, deadline time.Time) (bool, error) {
	var connected bool
	err := withContainmentSupervisorPipeHandle(pipe, func(handle windows.Handle) error {
		var err error
		connected, err = connectContainmentSupervisorPipeHandle(handle, deadline)
		return err
	})
	return connected, err
}

func connectContainmentSupervisorPipeHandle(handle windows.Handle, deadline time.Time) (bool, error) {
	if supervisorDeadlineExpired(deadline) {
		return false, errContainmentSupervisorConnectionPoll
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return false, fmt.Errorf("create containment supervisor connection event: %w", err)
	}
	defer windows.CloseHandle(event)

	overlapped := windows.Overlapped{HEvent: event | 1}
	var pinner runtime.Pinner
	pinner.Pin(&overlapped)
	defer pinner.Unpin()
	err = windows.ConnectNamedPipe(handle, &overlapped)
	switch {
	case err == nil, errors.Is(err, windows.ERROR_PIPE_CONNECTED):
		return true, nil
	case !errors.Is(err, windows.ERROR_IO_PENDING):
		return false, err
	}
	containmentSupervisorConnectPending()

	waitResult, waitErr := windows.WaitForSingleObject(event, containmentSupervisorWaitMilliseconds(deadline))
	if waitResult == windows.WAIT_OBJECT_0 && waitErr == nil {
		var transferred uint32
		err := windows.GetOverlappedResult(handle, &overlapped, &transferred, false)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
			return false, errors.Join(errContainmentSupervisorConnectionPoll, err)
		}
		return false, err
	}

	if waitResult == uint32(windows.WAIT_TIMEOUT) && waitErr == nil {
		return cancelAndDrainContainmentSupervisorConnect(handle, &overlapped, errContainmentSupervisorConnectionPoll)
	}
	terminationErr := waitErr
	if terminationErr == nil {
		terminationErr = fmt.Errorf("wait for containment supervisor connection returned status 0x%x", waitResult)
	}
	return cancelAndDrainContainmentSupervisorConnect(handle, &overlapped, terminationErr)
}

func containmentSupervisorWaitMilliseconds(deadline time.Time) uint32 {
	if deadline.IsZero() {
		return windows.INFINITE
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	milliseconds := uint64(remaining / time.Millisecond)
	if remaining%time.Millisecond != 0 {
		milliseconds++
	}
	if milliseconds == 0 {
		milliseconds = 1
	}
	if milliseconds >= uint64(windows.INFINITE) {
		return windows.INFINITE - 1
	}
	return uint32(milliseconds)
}

func cancelAndDrainContainmentSupervisorConnect(handle windows.Handle, overlapped *windows.Overlapped, terminationErr error) (bool, error) {
	if terminationErr == nil {
		terminationErr = errContainmentSupervisorConnectionPoll
	}
	cancelErr := windows.CancelIoEx(handle, overlapped)
	if errors.Is(cancelErr, windows.ERROR_NOT_FOUND) {
		cancelErr = nil
	}
	var transferred uint32
	drainErr := windows.GetOverlappedResult(handle, overlapped, &transferred, true)
	return false, joinContainmentSupervisorConnectTermination(terminationErr, cancelErr, drainErr)
}

func joinContainmentSupervisorConnectTermination(terminationErr, cancelErr, drainErr error) error {
	if cancelErr == nil && drainErr == nil {
		return terminationErr
	}
	return errors.Join(terminationErr, cancelErr, drainErr)
}

func terminateAndObserveSupervisorJob(job syscall.Handle) (uint32, error) {
	if err := terminateJobAndProveStop(job, time.Now().Add(containmentCloseDeadline)); err != nil {
		return 0, err
	}
	active, err := queryJobActiveProcesses(job)
	if err != nil {
		return 0, fmt.Errorf("query containment Job after stop: %w", err)
	}
	return active, nil
}

func stopAndReleaseSupervisorJob(job syscall.Handle, release func() error) error {
	active, stopErr := terminateAndObserveSupervisorJob(job)
	if stopErr != nil {
		return stopErr
	}
	if active != 0 {
		return fmt.Errorf("containment supervisor stop did not prove an empty Job: %d active processes remain", active)
	}
	if release == nil {
		return errors.New("containment supervisor release callback is missing")
	}
	return release()
}
