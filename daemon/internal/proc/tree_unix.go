//go:build !windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

// Tree is a root process started in its own process group.
type Tree struct {
	pid int
	cmd *exec.Cmd
}

// StartTree starts the root in a dedicated process group so every descendant inherits
// the group and can be signalled and proven gone as one unit.
func StartTree(spec Spec) (*Tree, error) {
	if spec.Path == "" {
		return nil, errors.New("process path is required")
	}

	command := exec.Command(spec.Path, spec.Args...)
	command.Dir = spec.Dir
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := command.Start(); err != nil {
		return nil, err
	}
	return &Tree{pid: command.Process.Pid, cmd: command}, nil
}

// Pid is the root process identifier, which is also the process group id.
func (t *Tree) Pid() int { return t.pid }

// Wait reaps the root process.
func (t *Tree) Wait() error { return t.cmd.Wait() }

// Stop signals the whole group, escalates to SIGKILL, and polls until the group is gone.
func (t *Tree) Stop(ctx context.Context, grace time.Duration) error {
	if t.cmd.ProcessState != nil {
		return nil
	}
	return stopGroup(ctx, t.pid, grace)
}

// Stop terminates the process group led by pid and proves every member disappeared.
func Stop(ctx context.Context, pid int, grace time.Duration) error {
	if pid <= 0 {
		return nil
	}
	return stopGroup(ctx, pid, grace)
}

func stopGroup(ctx context.Context, pgid int, grace time.Duration) error {
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}

	if err := waitUntilGone(ctx, func() bool { return groupGone(pgid) }, grace); err == nil {
		return nil
	} else if !errors.Is(err, ErrTreeStillRunning) {
		return err
	}

	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}

	if err := waitUntilGone(ctx, func() bool { return groupGone(pgid) }, 5*time.Second); err != nil {
		return fmt.Errorf("%w: process group %d", ErrTreeStillRunning, pgid)
	}
	return nil
}

func groupGone(pgid int) bool {
	return errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH)
}
