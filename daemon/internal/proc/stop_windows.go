//go:build windows

// Package proc terminates supervised process trees.
package proc

import (
	"context"
	"errors"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	waitObject0 = 0x00000000
	waitTimeout = 0x00000102
)

// Stop kills the process tree and waits for the root process to exit.
func Stop(ctx context.Context, pid int, grace time.Duration) error {
	process, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_INFORMATION|windows.SYNCHRONIZE,
		false,
		uint32(pid),
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		return err
	}
	defer windows.CloseHandle(process)

	if job, jobErr := windows.CreateJobObject(nil, nil); jobErr == nil {
		defer windows.CloseHandle(job)

		limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE

		if _, err := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&limits)),
			uint32(unsafe.Sizeof(limits)),
		); err == nil {
			if err := windows.AssignProcessToJobObject(job, process); err == nil {
				_ = windows.TerminateJobObject(job, 1)
				return waitForExit(ctx, process, grace)
			}
		}
	}

	_ = windows.TerminateProcess(process, 1)
	return waitForExit(ctx, process, grace)
}

func waitForExit(ctx context.Context, process windows.Handle, grace time.Duration) error {
	timeout := uint32(windows.INFINITE)
	if grace > 0 {
		timeout = uint32(grace.Milliseconds())
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	event, err := windows.WaitForSingleObject(process, timeout)
	if err != nil {
		return err
	}
	switch event {
	case waitObject0:
		return nil
	case waitTimeout:
		_ = windows.TerminateProcess(process, 1)
		_, waitErr := windows.WaitForSingleObject(process, 5_000)
		return waitErr
	default:
		return syscall.EINVAL
	}
}
