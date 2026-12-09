//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	waitObject0                  = 0x00000000
	waitTimeout                  = 0x00000102
	jobObjectBasicAccountingInfo = 1
)

// jobObjectBasicAccountingInformation matches Windows JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobObjectBasicAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

var trees sync.Map

// Tree is a process created inside a retained Job Object with KILL_ON_JOB_CLOSE.
// The job handle stays open until Stop/Close proves ActiveProcesses == 0 so concurrent
// Wait and Stop never race on handle closure or lose the descendant proof.
type Tree struct {
	pid      int
	mu       sync.Mutex
	stopMu   sync.Mutex
	process  windows.Handle
	job      windows.Handle
	done     chan struct{}
	exitCode uint32
	exitErr  error
	stopped  bool
	closed   bool
}

// StartTree creates the root suspended, assigns it to a job before it can spawn any
// descendant, and only then resumes it. A failed assignment kills and reaps the child.
func StartTree(spec Spec) (*Tree, error) {
	if spec.Path == "" {
		return nil, errors.New("process path is required")
	}
	if spec.StartContext != nil {
		if err := spec.StartContext.Err(); err != nil {
			return nil, err
		}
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
	inheritHandles := spec.Stdin != nil || spec.Stdout != nil || spec.Stderr != nil
	var standardInput *os.File
	if inheritHandles {
		stdinSource := spec.Stdin
		if stdinSource == nil {
			// STARTF_USESTDHANDLES requires three valid inheritable handles; a
			// console-less daemon has no stdin, so it points at the null device.
			standardInput, err = os.Open(os.DevNull)
			if err != nil {
				windows.CloseHandle(job)
				return nil, fmt.Errorf("open null stdin: %w", err)
			}
			defer standardInput.Close()
			stdinSource = standardInput
		}
		startup.Flags |= windows.STARTF_USESTDHANDLES
		if stdInput, handleErr := inheritableHandle(stdinSource); handleErr != nil {
			windows.CloseHandle(job)
			return nil, handleErr
		} else {
			startup.StdInput = stdInput
		}
		if spec.Stdout != nil {
			handle, handleErr := inheritableHandle(spec.Stdout)
			if handleErr != nil {
				windows.CloseHandle(job)
				return nil, handleErr
			}
			startup.StdOutput = handle
		}
		if spec.Stderr != nil {
			handle, handleErr := inheritableHandle(spec.Stderr)
			if handleErr != nil {
				windows.CloseHandle(job)
				return nil, handleErr
			}
			startup.StdErr = handle
		}
	}

	var environment *uint16
	if spec.Env != nil {
		environment, err = environmentBlock(spec.Env)
		if err != nil {
			windows.CloseHandle(job)
			return nil, err
		}
	}

	var processInfo windows.ProcessInformation
	// CREATE_BREAKAWAY_FROM_JOB is omitted so child processes cannot break away unless permitted,
	// and we keep the job without JOB_OBJECT_LIMIT_BREAKAWAY_OK so every descendant stays bound.
	// A UTF-16 environment block is only interpreted as Unicode when the
	// corresponding creation flag is present.
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_UNICODE_ENVIRONMENT)

	if err := windows.CreateProcess(
		nil,
		commandLine,
		nil,
		nil,
		inheritHandles,
		flags,
		environment,
		directory,
		&startup,
		&processInfo,
	); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("create process: %w", err)
	}

	if spec.StartContext != nil && spec.StartContext.Err() != nil {
		_ = windows.TerminateProcess(processInfo.Process, 1)
		_, _ = windows.WaitForSingleObject(processInfo.Process, startupCleanupWaitMillis(spec.StartContext))
		windows.CloseHandle(processInfo.Thread)
		windows.CloseHandle(processInfo.Process)
		windows.CloseHandle(job)
		return nil, spec.StartContext.Err()
	}

	if err := windows.AssignProcessToJobObject(job, processInfo.Process); err != nil {
		_ = windows.TerminateProcess(processInfo.Process, 1)
		_, _ = windows.WaitForSingleObject(processInfo.Process, startupCleanupWaitMillis(spec.StartContext))
		windows.CloseHandle(processInfo.Thread)
		windows.CloseHandle(processInfo.Process)
		windows.CloseHandle(job)
		return nil, fmt.Errorf("assign process to job object: %w", err)
	}

	if spec.StartContext != nil && spec.StartContext.Err() != nil {
		_ = windows.TerminateJobObject(job, 1)
		_, _ = windows.WaitForSingleObject(processInfo.Process, startupCleanupWaitMillis(spec.StartContext))
		windows.CloseHandle(processInfo.Thread)
		windows.CloseHandle(processInfo.Process)
		windows.CloseHandle(job)
		return nil, spec.StartContext.Err()
	}

	if _, err := windows.ResumeThread(processInfo.Thread); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_, _ = windows.WaitForSingleObject(processInfo.Process, startupCleanupWaitMillis(spec.StartContext))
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
		var code uint32
		codeErr := windows.GetExitCodeProcess(processInfo.Process, &code)
		tree.mu.Lock()
		tree.exitCode = code
		tree.exitErr = codeErr
		tree.mu.Unlock()
		close(tree.done)
	}()

	trees.Store(tree.pid, tree)
	return tree, nil
}

// Pid is the root process identifier.
func (t *Tree) Pid() int { return t.pid }

// HasRetainedHandle reports true on Windows because Tree retains an open
// kernel Job Object handle (identity-bound, immune to PID recycling) until Stop
// proves ActiveProcesses == 0 and closes it.
func (t *Tree) HasRetainedHandle() bool { return true }

// ExitCode reports the root's exit code, or -1 when it is not known yet.
func (t *Tree) ExitCode() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exitErr != nil {
		return -1
	}
	return int(t.exitCode)
}

// Wait blocks until the root exits and reports a non-zero exit code. It never closes
// the Job Object while descendants may still be active; Stop owns job termination and
// handle release.
func (t *Tree) Wait() error {
	<-t.done

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.stopped {
		return nil
	}

	code := t.exitCode
	codeErr := t.exitErr

	if codeErr != nil {
		return codeErr
	}
	if code != 0 {
		return fmt.Errorf("process %d exited with code %d", t.pid, code)
	}
	return nil
}

// Stop terminates the whole job and verifies ActiveProcesses == 0 via job accounting
// and JobObjectBasicProcessIdList, plus waits for every member process handle and root
// to reach the signaled state before releasing handles.
func (t *Tree) Stop(ctx context.Context, grace time.Duration) error {
	// Serialize Stop operations so a second concurrent Stop can never observe or close
	// the Job Object handle while another Stop is still terminating/querying it.
	t.stopMu.Lock()
	defer t.stopMu.Unlock()

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	job := t.job
	t.stopped = true
	t.mu.Unlock()

	// Snapshot open handles to every process currently in the job before termination so we
	// can prove their kernel process objects reach the signaled state (WAIT_OBJECT_0).
	memberHandles := snapshotJobHandles(job)
	defer func() {
		for _, handle := range memberHandles {
			_ = windows.CloseHandle(handle)
		}
	}()

	if err := windows.TerminateJobObject(job, 1); err != nil {
		return fmt.Errorf("terminate job object: %w", err)
	}

	// Verify both job accounting AND the job PID list report zero live processes.
	if err := waitUntilGone(ctx, func() bool {
		active, err := queryActiveProcesses(job)
		if err != nil || active != 0 {
			return false
		}
		count, err := queryProcessIDCount(job)
		return err == nil && count == 0
	}, grace); err != nil {
		return fmt.Errorf("%w: job object still has active processes: %v", ErrTreeStillRunning, err)
	}

	// Wait for every snapshotted member process handle to finish kernel rundown and signal.
	deadline := time.Now().Add(grace)
	for _, handle := range memberHandles {
		remaining := time.Until(deadline)
		if remaining < 0 {
			remaining = 0
		}
		if err := waitHandleSignaled(ctx, handle, remaining); err != nil {
			return fmt.Errorf("%w: job member did not finish exiting: %v", ErrTreeStillRunning, err)
		}
	}

	if err := waitDone(ctx, t.done, grace); err != nil {
		return fmt.Errorf("%w: root process did not exit: %v", ErrTreeStillRunning, err)
	}

	t.mu.Lock()
	t.releaseLocked()
	t.mu.Unlock()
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

func queryActiveProcesses(job windows.Handle) (uint32, error) {
	var info jobObjectBasicAccountingInformation
	var retLen uint32
	if err := windows.QueryInformationJobObject(
		job,
		jobObjectBasicAccountingInfo,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		&retLen,
	); err != nil {
		return 0, err
	}
	return info.ActiveProcesses, nil
}

type jobObjectBasicProcessIdList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIdsInList  uint32
	ProcessIdList             [1]uintptr
}

func queryProcessIDCount(job windows.Handle) (uint32, error) {
	var info jobObjectBasicProcessIdList
	var retLen uint32
	err := windows.QueryInformationJobObject(
		job,
		windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		&retLen,
	)
	if err != nil {
		// ERROR_MORE_DATA means more than 1 process is still assigned to the job.
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			return info.NumberOfAssignedProcesses, nil
		}
		return 0, err
	}
	return info.NumberOfAssignedProcesses, nil
}

func snapshotJobHandles(job windows.Handle) []windows.Handle {
	const maxPIDs = 1024
	type pidListBuf struct {
		NumberOfAssignedProcesses uint32
		NumberOfProcessIdsInList  uint32
		ProcessIdList             [maxPIDs]uintptr
	}
	var buf pidListBuf
	var retLen uint32
	err := windows.QueryInformationJobObject(
		job,
		windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&buf)),
		uint32(unsafe.Sizeof(buf)),
		&retLen,
	)
	if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
		return nil
	}

	count := int(buf.NumberOfProcessIdsInList)
	if count > maxPIDs {
		count = maxPIDs
	}
	handles := make([]windows.Handle, 0, count)
	for i := range count {
		pid := uint32(buf.ProcessIdList[i])
		if pid == 0 {
			continue
		}
		if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid); err == nil {
			handles = append(handles, h)
		}
	}
	return handles
}

func waitHandleSignaled(ctx context.Context, handle windows.Handle, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			event, err := windows.WaitForSingleObject(handle, 0)
			if err != nil {
				return err
			}
			if event == waitObject0 {
				return nil
			}
			return ErrTreeStillRunning
		}
		wait := pollInterval
		if remaining < wait {
			wait = remaining
		}
		waitMillis := uint32(wait.Milliseconds())
		if waitMillis == 0 {
			waitMillis = 1
		}
		event, err := windows.WaitForSingleObject(handle, waitMillis)
		if err != nil {
			return err
		}
		switch event {
		case waitObject0:
			return nil
		case waitTimeout:
		default:
			return syscall.EINVAL
		}
	}
}

func waitDone(ctx context.Context, done <-chan struct{}, grace time.Duration) error {
	deadline := time.Now().Add(grace)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ErrTreeStillRunning
	}
}

func (t *Tree) releaseLocked() {
	if t.closed {
		return
	}
	t.closed = true
	trees.Delete(t.pid)
	if t.job != 0 {
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
	if t.process != 0 {
		_ = windows.CloseHandle(t.process)
		t.process = 0
	}
}

func startupCleanupWaitMillis(ctx context.Context) uint32 {
	if ctx == nil {
		return 5_000
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return 5_000
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return 0
	}
	if rem > 5*time.Second {
		return 5_000
	}
	return uint32(rem.Milliseconds())
}

func buildCommandLine(spec Spec) string {
	line := windows.EscapeArg(spec.Path)
	for _, argument := range spec.Args {
		line += " " + windows.EscapeArg(argument)
	}
	return line
}

// inheritableHandle marks one stdio handle inheritable so CreateProcess can
// pass it to the child, and returns it as a Windows handle.
func inheritableHandle(file *os.File) (windows.Handle, error) {
	handle := windows.Handle(file.Fd())
	if err := windows.SetHandleInformation(handle, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		return 0, fmt.Errorf("make stdio handle inheritable: %w", err)
	}
	return handle, nil
}

// environmentBlock renders a sorted UTF-16 environment block for CreateProcess.
// Duplicate names collapse last-wins, matching how a child would observe them.
func environmentBlock(entries []string) (*uint16, error) {
	values := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, value, found := strings.Cut(entry, "=")
		if !found || key == "" {
			return nil, fmt.Errorf("invalid environment entry %q", key)
		}
		values[strings.ToUpper(key)] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	block := make([]uint16, 0, len(values)*32)
	for _, key := range keys {
		encoded, err := syscall.UTF16FromString(key + "=" + values[key])
		if err != nil {
			return nil, fmt.Errorf("encode environment entry %s: %w", key, err)
		}
		trimmed := encoded[:len(encoded)-1]
		block = append(block, trimmed...)
		block = append(block, 0)
	}
	block = append(block, 0)
	return &block[0], nil
}
