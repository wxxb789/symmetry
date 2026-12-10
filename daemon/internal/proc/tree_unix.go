//go:build !windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

var trees sync.Map

// Tree is a root process started in its own process group.
// A single background goroutine reaps the direct child once so Stop never blocks on an
// unreaped zombie and root exit never short-circuits descendant termination.
type Tree struct {
	pid     int
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
}

// StartTree starts the root in a dedicated process group so every descendant inherits
// the group and can be signalled and proven gone as one unit.
func StartTree(spec Spec) (*Tree, error) {
	if spec.Path == "" {
		return nil, errors.New("process path is required")
	}
	if spec.StartContext != nil {
		if err := spec.StartContext.Err(); err != nil {
			return nil, err
		}
	}

	command := exec.Command(spec.Path, spec.Args...)
	command.Dir = spec.Dir
	command.Env = spec.Env
	// P2 (P1-03): Avoid assigning a typed-nil (*os.File)(nil) to io.Reader command.Stdin;
	// leaving command.Stdin as a true nil interface makes os/exec attach /dev/null (EOF)
	// instead of closing fd 0.
	if spec.Stdin != nil {
		command.Stdin = spec.Stdin
	}
	command.Stdout = spec.Stdout
	command.Stderr = spec.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := command.Start(); err != nil {
		return nil, err
	}

	tree := &Tree{
		pid:  command.Process.Pid,
		cmd:  command,
		done: make(chan struct{}),
	}
	trees.Store(tree.pid, tree)

	go func() {
		tree.waitErr = command.Wait()
		close(tree.done)
	}()

	return tree, nil
}

// Pid is the root process identifier, which is also the process group id.
func (t *Tree) Pid() int { return t.pid }

// ExitCode reports the root's exit code, or -1 when it is not known yet.
func (t *Tree) ExitCode() int {
	select {
	case <-t.done:
	default:
		return -1
	}
	if t.cmd.ProcessState == nil {
		return -1
	}
	return t.cmd.ProcessState.ExitCode()
}

// Wait blocks until the root process has been reaped and returns its exit error.
func (t *Tree) Wait() error {
	<-t.done
	return t.waitErr
}

// Stop signals the whole group, escalates to SIGKILL, and polls until the group is gone.
// Even if the root already exited, Stop still terminates and verifies the entire process group.
func (t *Tree) Stop(ctx context.Context, grace time.Duration) error {
	defer trees.Delete(t.pid)
	if err := stopGroup(ctx, t.pid, grace); err != nil {
		return err
	}
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// HasRetainedHandle reports false on POSIX because process groups are addressed
// by numeric PGID rather than a kernel handle; once Stop has issued SIGKILL,
// callers MUST NOT schedule a background Stop retry that could signal a
// recycled PGID.
func (t *Tree) HasRetainedHandle() bool { return false }

// Stop terminates the process group led by pid and proves every member disappeared.
func Stop(ctx context.Context, pid int, grace time.Duration) error {
	if pid <= 0 {
		return nil
	}
	if value, ok := trees.Load(pid); ok {
		return value.(*Tree).Stop(ctx, grace)
	}
	return stopGroup(ctx, pid, grace)
}

func stopGroup(ctx context.Context, pgid int, grace time.Duration) error {
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}

	if grace > 0 && ctx.Err() == nil {
		if err := waitUntilGone(ctx, func() bool { return groupGone(pgid) }, grace); err == nil {
			return nil
		}
		// Whether the soft grace elapsed OR the outer context deadline fired
		// while waiting for SIGTERM, NEVER return while the group is alive
		// without issuing SIGKILL first.
	}

	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if groupGone(pgid) {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%w: process group %d (%v)", ErrTreeStillRunning, pgid, ctx.Err())
	}

	killWait := grace
	if killWait <= 0 {
		if deadline, ok := ctx.Deadline(); ok {
			killWait = time.Until(deadline)
		}
		if killWait < 0 {
			killWait = 0
		}
	}
	if err := waitUntilGone(ctx, func() bool { return groupGone(pgid) }, killWait); err != nil {
		return fmt.Errorf("%w: process group %d", ErrTreeStillRunning, pgid)
	}
	return nil
}

// groupGone relies strictly on the kernel process-group probe returning ESRCH.
// Userspace /proc or ps snapshots are never allowed to override a non-ESRCH group probe
// because hidden/nondumpable processes or concurrent PGID changes can mask a living writer.
func groupGone(pgid int) bool {
	return errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH)
}
