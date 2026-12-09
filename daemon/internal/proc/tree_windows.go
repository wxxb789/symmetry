//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	waitObject0 = 0x00000000
	waitTimeout = 0x00000102
)

var trees sync.Map

// Tree is a process created inside a retained Job Object with KILL_ON_JOB_CLOSE.
type Tree struct {
	pid     int
	process windows.Handle
	job     windows.Handle
	done    chan struct{}
	closed  sync.Once
	stopped atomic.Bool
	waitErr error
}

// StartTree creates the root suspended, assigns it to a job before it can spawn any
// descendant, and only then resumes it. A failed assignment kills and reaps the child.
func StartTree(spec Spec) (*Tree, error) {
	if spec.Path == "" {
		return nil, errors.New("process path is required")
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}

	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE

	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)),
		uint32(unsafe.Sizeof(limits)),
	); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("configure job object: %w", err)
	}

	commandLine, err := syscall.UTF16PtrFromString(buildCommandLine(spec))
	if err != nil {
		windows.CloseHandle(job)
		return nil, err
	}

	var directory *uint16
	if spec.Dir != "" {
		if directory, err = syscall.UTF16PtrFromString(spec.Dir); err != nil {
			windows.CloseHandle(job)
			return nil, err
		}
	}

	var startup windows.StartupInfo
	startup.Cb = uint32(unsafe.Sizeof(startup))

	var processInfo windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP)

	if err := windows.CreateProcess(
		nil,
		commandLine,
		nil,
		nil,
		false,
		flags,
		nil,
		directory,
		&startup,
		&processInfo,
	); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("create process: %w", err)
	}

	if err := windows.AssignProcessToJobObject(job, processInfo.Process); err != nil {
		_ = windows.TerminateProcess(processInfo.Process, 1)
		_, _ = windows.WaitForSingleObject(processInfo.Process, 5_000)
		windows.CloseHandle(processInfo.Thread)
		windows.CloseHandle(processInfo.Process)
		windows.CloseHandle(job)
		return nil, fmt.Errorf("assign process to job object: %w", err)
	}

	if _, err := windows.ResumeThread(processInfo.Thread); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_, _ = windows.WaitForSingleObject(job, 5_000)
		windows.CloseHandle(processInfo.Thread)
		windows.CloseHandle(processInfo.Process)
		windows.CloseHandle(job)
		return nil, fmt.Errorf("resume process: %w", err)
	}
	windows.CloseHandle(processInfo.Thread)

	tree := &Tree{
		pid:     int(processInfo.ProcessId),
		process: processInfo.Process,
		job:     job,
		done:    make(chan struct{}),
	}

	go func() {
		_, _ = windows.WaitForSingleObject(processInfo.Process, windows.INFINITE)
		close(tree.done)
	}()

	trees.Store(tree.pid, tree)
	return tree, nil
}

// Pid is the root process identifier.
func (t *Tree) Pid() int { return t.pid }

// Wait blocks until the root exits and reports a non-zero exit code.
func (t *Tree) Wait() error {
	<-t.done

	if t.stopped.Load() {
		return nil
	}

	var code uint32
	if err := windows.GetExitCodeProcess(t.process, &code); err != nil {
		return err
	}
	t.close()

	if code != 0 {
		return fmt.Errorf("process %d exited with code %d", t.pid, code)
	}
	return nil
}

// Stop terminates the whole job and verifies both the job and root reached a signaled state.
func (t *Tree) Stop(ctx context.Context, grace time.Duration) error {
	if err := windows.TerminateJobObject(t.job, 1); err != nil {
		return fmt.Errorf("terminate job object: %w", err)
	}

	if err := waitHandle(ctx, t.job, grace); err != nil {
		return fmt.Errorf("%w: job object did not empty: %v", ErrTreeStillRunning, err)
	}
	if err := waitHandle(ctx, t.process, grace); err != nil {
		return fmt.Errorf("%w: root process did not exit: %v", ErrTreeStillRunning, err)
	}

	t.close()
	return nil
}

// Stop terminates the tree rooted at pid. A root that was not created through StartTree
// cannot prove descendant termination, so it fails closed.
func Stop(ctx context.Context, pid int, grace time.Duration) error {
	if pid <= 0 {
		return nil
	}

	value, found := trees.Load(pid)
	if !found {
		return fmt.Errorf("%w: pid %d", ErrUnmanagedProcess, pid)
	}
	return value.(*Tree).Stop(ctx, grace)
}

func waitHandle(ctx context.Context, handle windows.Handle, grace time.Duration) error {
	deadline := time.Now().Add(grace)

	for {
		event, err := windows.WaitForSingleObject(handle, uint32(pollInterval.Milliseconds()))
		if err != nil {
			return err
		}
		switch event {
		case waitObject0:
			return nil
		case waitTimeout:
			if !time.Now().Before(deadline) {
				return ErrTreeStillRunning
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		default:
			return syscall.EINVAL
		}
	}
}

func (t *Tree) close() {
	t.closed.Do(func() {
		t.stopped.Store(true)
		trees.Delete(t.pid)
		windows.CloseHandle(t.job)
		windows.CloseHandle(t.process)
	})
}

func buildCommandLine(spec Spec) string {
	line := windows.EscapeArg(spec.Path)
	for _, argument := range spec.Args {
		line += " " + windows.EscapeArg(argument)
	}
	return line
}
