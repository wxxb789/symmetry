//go:build !windows

package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

	command := exec.Command(spec.Path, spec.Args...)
	command.Dir = spec.Dir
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
	// Wait for the reaper goroutine to finish reaping the root before returning.
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return fmt.Errorf("%w: root %d was not reaped", ErrTreeStillRunning, t.pid)
	}
}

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
	if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
		return true
	}
	// An un-reaped orphan zombie stays visible to kill(-pgid, 0) in containers whose PID 1
	// does not reap orphans. Distinguish dead zombies (state Z/X) from living members.
	if living, ok := groupHasLivingProc(pgid); ok {
		return !living
	}
	if living, ok := groupHasLivingPS(pgid); ok {
		return !living
	}
	return false
}

// groupHasLivingProc inspects Linux /proc/<pid>/stat to check whether any non-zombie
// process remains in pgid. Returns (_, false) when /proc is unavailable.
func groupHasLivingProc(pgid int) (bool, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		// Format: pid (comm) state ppid pgrp ...
		closeParen := bytes.LastIndexByte(data, ')')
		if closeParen < 0 || closeParen+2 >= len(data) {
			continue
		}
		fields := strings.Fields(string(data[closeParen+2:]))
		if len(fields) < 3 {
			continue
		}
		state := fields[0]
		pgrp, err := strconv.Atoi(fields[2])
		if err != nil || pgrp != pgid {
			continue
		}
		if state != "Z" && state != "X" && state != "x" {
			return true, true
		}
	}
	return false, true
}

// groupHasLivingPS is the BSD/macOS fallback when /proc is absent.
func groupHasLivingPS(pgid int) (bool, bool) {
	out, err := exec.Command("ps", "-o", "stat=", "-g", strconv.Itoa(pgid)).Output()
	if err != nil {
		// ps exits non-zero when no processes match the process group.
		if len(bytes.TrimSpace(out)) == 0 && errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return false, true
		}
		return false, false
	}
	for _, line := range strings.Split(string(out), "\n") {
		state := strings.TrimSpace(line)
		if state == "" {
			continue
		}
		if !strings.HasPrefix(state, "Z") {
			return true, true
		}
	}
	return false, true
}
