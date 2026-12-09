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
	"sort"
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
	// does not reap orphans. Only certify a zombie-only group stopped when two consecutive
	// complete observations prove the exact same non-empty zombie set with zero living tasks
	// and zero mid-scan disappearances (fail closed on any incomplete observation).
	return groupZombieOnlyDoubleChecked(pgid)
}

type procScanOutcome int

const (
	scanUnavailable procScanOutcome = iota
	scanIncomplete
	scanHasLiving
	scanZombieOnly
)

type zombieSet []string

func (z zombieSet) equal(other zombieSet) bool {
	if len(z) != len(other) {
		return false
	}
	for i := range z {
		if z[i] != other[i] {
			return false
		}
	}
	return true
}

func groupZombieOnlyDoubleChecked(pgid int) bool {
	first, firstSet := scanProcGroup(pgid)
	if first == scanUnavailable {
		return groupZombieOnlyPS(pgid)
	}
	if first != scanZombieOnly || len(firstSet) == 0 {
		return false
	}
	if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
		return true
	}
	second, secondSet := scanProcGroup(pgid)
	if second != scanZombieOnly || !firstSet.equal(secondSet) {
		return false
	}
	return true
}

// scanProcGroup inspects Linux /proc/<pid>/task/*/stat for every numeric PID in /proc.
// Any mid-scan disappearance (ENOENT) or unreadable task entry returns scanIncomplete so
// a racing fork/exit can NEVER certify a live group as stopped.
func scanProcGroup(pgid int) (procScanOutcome, zombieSet) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return scanUnavailable, nil
	}

	var zombies zombieSet
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pidStr := entry.Name()
		if _, err := strconv.Atoi(pidStr); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", pidStr, "stat"))
		if err != nil {
			// A process vanished mid-scan (ENOENT) or could not be observed: fail closed.
			return scanIncomplete, nil
		}
		state, pgrp, ok := parseProcStat(data)
		if !ok {
			return scanIncomplete, nil
		}
		if pgrp != pgid {
			continue
		}
		if !isDeadProcState(state) {
			return scanHasLiving, nil
		}

		// Thread-group leader is dead/zombie: verify EVERY task under /proc/<pid>/task/*.
		tasks, err := os.ReadDir(filepath.Join("/proc", pidStr, "task"))
		if err != nil {
			return scanIncomplete, nil
		}
		for _, task := range tasks {
			tid := task.Name()
			taskData, err := os.ReadFile(filepath.Join("/proc", pidStr, "task", tid, "stat"))
			if err != nil {
				return scanIncomplete, nil
			}
			tState, tPgrp, ok := parseProcStat(taskData)
			if !ok {
				return scanIncomplete, nil
			}
			if tPgrp == pgid && !isDeadProcState(tState) {
				return scanHasLiving, nil
			}
			zombies = append(zombies, pidStr+":"+tid)
		}
	}

	if len(zombies) == 0 {
		// kill(-pgid, 0) was non-ESRCH yet zero members were observed: a fork/exit raced
		// the /proc snapshot. Never certify stopped from an empty scan.
		return scanIncomplete, nil
	}
	sort.Strings(zombies)
	return scanZombieOnly, zombies
}

func parseProcStat(data []byte) (state string, pgrp int, ok bool) {
	// Format: pid (comm) state ppid pgrp ...
	closeParen := bytes.LastIndexByte(data, ')')
	if closeParen < 0 || closeParen+2 >= len(data) {
		return "", 0, false
	}
	fields := strings.Fields(string(data[closeParen+2:]))
	if len(fields) < 3 {
		return "", 0, false
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return "", 0, false
	}
	return fields[0], pgrp, true
}

func isDeadProcState(state string) bool {
	return state == "Z" || state == "X" || state == "x"
}

// groupZombieOnlyPS is the BSD/macOS fallback when /proc is absent: requires two
// consecutive non-empty zombie-only snapshots of identical PIDs.
func groupZombieOnlyPS(pgid int) bool {
	first, ok := scanPSGroup(pgid)
	if !ok {
		return false
	}
	if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
		return true
	}
	second, ok := scanPSGroup(pgid)
	return ok && first.equal(second)
}

func scanPSGroup(pgid int) (zombieSet, bool) {
	out, err := exec.Command("ps", "-o", "pid=,stat=", "-g", strconv.Itoa(pgid)).Output()
	if err != nil {
		return nil, false
	}
	var zombies zombieSet
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, state := fields[0], fields[1]
		if !strings.HasPrefix(state, "Z") {
			return nil, false
		}
		zombies = append(zombies, pid)
	}
	if len(zombies) == 0 {
		return nil, false
	}
	sort.Strings(zombies)
	return zombies, true
}
