//go:build linux

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func waitForProcessGroupExit(ctx context.Context, pid int, deadline time.Time, probe func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := probe()
		if errors.Is(err, syscall.ESRCH) {
			if budgetErr := checkProcessGroupProbeBudget(ctx, deadline); budgetErr != nil {
				return budgetErr
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("observe process group %d after containment close: %w", pid, err)
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("process group %d remained non-empty after containment close deadline", pid)
		}
		if remaining > containmentCloseProbeInterval {
			remaining = containmentCloseProbeInterval
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

type linuxProcessStat struct {
	pid       int
	pgrp      int64
	session   int64
	startTime uint64
}

type linuxProcessGroupAnchor struct {
	pid       int
	pgrp      int64
	session   int64
	startTime uint64
}

func (stat linuxProcessStat) matchesAnchor(anchor linuxProcessGroupAnchor) bool {
	return stat.pid == anchor.pid && stat.pgrp == anchor.pgrp && stat.session == anchor.session && stat.startTime == anchor.startTime
}

func observeLinuxProcessGroupLeader(pid int, anchor linuxProcessGroupAnchor) (bool, error) {
	return observeLinuxProcessGroupLeaderWithReader(pid, anchor, readLinuxProcessStat)
}

func observeLinuxProcessGroupLeaderWithReader(pid int, anchor linuxProcessGroupAnchor, readStat func(int) (linuxProcessStat, error)) (bool, error) {
	leader, err := readStat(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read process group leader %d: %w", pid, err)
	}
	if !leader.matchesAnchor(anchor) {
		return false, fmt.Errorf("process group leader %d identity or fence changed", pid)
	}
	return true, nil
}

func probeLinuxProcessGroupExit(ctx context.Context, deadline time.Time, pid int, anchor linuxProcessGroupAnchor, previousLeaderPresent bool, signal func(unix.Signal) error) error {
	leaderPresent, err := observeLinuxProcessGroupLeader(pid, anchor)
	if err != nil {
		return err
	}
	if !previousLeaderPresent && leaderPresent {
		return errors.New("process group leader appeared or was reused between fenced probes")
	}
	signalErr := signal(0)
	return observeLinuxProcessGroupAfterSignal(ctx, deadline, pid, anchor, leaderPresent, signalErr)
}

func observeLinuxProcessGroupAfterSignal(ctx context.Context, deadline time.Time, pid int, anchor linuxProcessGroupAnchor, leaderPresentBeforeSignal bool, signalErr error) error {
	if err := checkProcessGroupProbeBudget(ctx, deadline); err != nil {
		return err
	}
	if signalErr != nil && !errors.Is(signalErr, unix.ESRCH) {
		return signalErr
	}
	leaderPresentAfterSignal, err := observeLinuxProcessGroupLeader(pid, anchor)
	if err != nil {
		return err
	}
	if !leaderPresentBeforeSignal && leaderPresentAfterSignal {
		return errors.New("process group leader appeared or was reused during pidfd group probe")
	}
	if errors.Is(signalErr, unix.ESRCH) {
		return syscall.ESRCH
	}
	return nil
}

func captureLinuxProcessGroupAnchor(pid int) (linuxProcessGroupAnchor, error) {
	if pid <= 0 {
		return linuxProcessGroupAnchor{}, errors.New("process pid must be positive")
	}
	stat, err := readLinuxProcessStat(pid)
	if err != nil {
		return linuxProcessGroupAnchor{}, err
	}
	if stat.pid != pid {
		return linuxProcessGroupAnchor{}, fmt.Errorf("process stat pid = %d, want %d", stat.pid, pid)
	}
	if stat.pgrp != int64(pid) {
		return linuxProcessGroupAnchor{}, fmt.Errorf("process %d is in process group %d, want %d", pid, stat.pgrp, pid)
	}
	if stat.session == int64(pid) {
		return linuxProcessGroupAnchor{}, fmt.Errorf("process %d is a session leader; group anchor is unsafe", pid)
	}
	return linuxProcessGroupAnchor{
		pid:       stat.pid,
		pgrp:      int64(stat.pid),
		session:   stat.session,
		startTime: stat.startTime,
	}, nil
}

func captureLinuxEscapedDescendants(pid int, anchor linuxProcessGroupAnchor) ([]linuxProcessStat, error) {
	return captureLinuxEscapedDescendantsWithReaders(pid, anchor, readLinuxProcessStat, readLinuxProcessChildren)
}

func captureLinuxEscapedDescendantsWithReaders(pid int, anchor linuxProcessGroupAnchor, readStat func(int) (linuxProcessStat, error), readChildren func(int) ([]int, error)) ([]linuxProcessStat, error) {
	pending := []int{pid}
	visited := map[int]struct{}{pid: {}}
	var escaped []linuxProcessStat

	for len(pending) > 0 {
		current := pending[0]
		pending = pending[1:]
		children, err := readChildren(current)
		if errors.Is(err, os.ErrNotExist) && current != pid {
			// A descendant reaped mid-scan is the same observation as one reaped
			// between scans: its subtree is no longer reachable from the leader.
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			return escaped, fmt.Errorf("%w: process %d disappeared during fenced scan: %w", ErrLinuxDescendantContainmentUnproven, current, err)
		}
		if err != nil {
			return escaped, fmt.Errorf("%w: read children of process %d: %w", ErrLinuxDescendantContainmentUnproven, current, err)
		}
		for _, child := range children {
			if child <= 0 {
				return escaped, fmt.Errorf("%w: child pid %d is invalid", ErrLinuxDescendantContainmentUnproven, child)
			}
			if _, seen := visited[child]; seen {
				continue
			}
			visited[child] = struct{}{}
			stat, statErr := readStat(child)
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			if statErr != nil {
				return escaped, fmt.Errorf("%w: read descendant %d: %w", ErrLinuxDescendantContainmentUnproven, child, statErr)
			}
			if (stat.pgrp != anchor.pgrp || stat.session != anchor.session) && len(escaped) == 0 {
				escaped = append(escaped, stat)
			}
			pending = append(pending, child)
		}
	}
	return escaped, nil
}

// readLinuxProcFile reports a process reaped between open and read as absent.
// procfs returns ESRCH instead of ENOENT for that window, and both describe
// the same exited process.
func readLinuxProcFile(path string) ([]byte, error) {
	value, err := os.ReadFile(path)
	if errors.Is(err, syscall.ESRCH) {
		return nil, errors.Join(err, os.ErrNotExist)
	}
	return value, err
}

func readLinuxProcessStatFile(pid int) (linuxProcessStat, error) {
	if pid <= 0 {
		return linuxProcessStat{}, errors.New("process pid must be positive")
	}
	value, err := readLinuxProcFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
	}
	stat, err := parseLinuxProcessStat(string(value))
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
	}
	if stat.pid != pid {
		return linuxProcessStat{}, fmt.Errorf("read /proc/%d/stat returned pid %d", pid, stat.pid)
	}
	return stat, nil
}

func readLinuxProcessChildrenFile(pid int) ([]int, error) {
	if pid <= 0 {
		return nil, errors.New("process pid must be positive")
	}
	return readLinuxThreadChildren(pid, readLinuxTaskIDs, func(pid, tid int) ([]byte, error) {
		return readLinuxProcFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, tid))
	})
}

func readLinuxTaskIDs(pid int) ([]int, error) {
	tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			err = errors.Join(err, os.ErrNotExist)
		}
		return nil, fmt.Errorf("read /proc/%d/task: %w", pid, err)
	}
	tids := make([]int, 0, len(tasks))
	for _, task := range tasks {
		tid, parseErr := strconv.Atoi(task.Name())
		if parseErr != nil || tid <= 0 {
			return nil, fmt.Errorf("parse process %d task %q: invalid thread id", pid, task.Name())
		}
		tids = append(tids, tid)
	}
	return tids, nil
}

// readLinuxThreadChildren merges the children of every thread of pid. Each
// task file lists only the children that thread forked, and Go and Node fork
// from worker threads. A thread that exits hands its children to the main
// thread while the main thread runs, so reading the main thread last sees any
// child moved during the pass, including from a worker that vanished.
// ponytail: a main thread that exits while workers still run hands children
// to a worker that may already have been read; Go and Node keep the main
// thread alive. Treat a zombie main thread as unproven if a harness needs it.
func readLinuxThreadChildren(pid int, listTasks func(int) ([]int, error), readTask func(pid, tid int) ([]byte, error)) ([]int, error) {
	tids, err := listTasks(pid)
	if err != nil {
		return nil, err
	}
	ordered := make([]int, 0, len(tids)+1)
	for _, tid := range tids {
		if tid != pid {
			ordered = append(ordered, tid)
		}
	}
	ordered = append(ordered, pid)
	var children []int
	for _, tid := range ordered {
		value, err := readTask(pid, tid)
		if errors.Is(err, os.ErrNotExist) && tid != pid {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read /proc/%d/task/%d/children: %w", pid, tid, err)
		}
		for _, field := range strings.Fields(string(value)) {
			child, parseErr := strconv.Atoi(field)
			if parseErr != nil || child <= 0 {
				if parseErr == nil {
					parseErr = errors.New("pid must be positive")
				}
				return nil, fmt.Errorf("parse process child pid %q: %w", field, parseErr)
			}
			children = append(children, child)
		}
	}
	return children, nil
}

func parseLinuxProcessStat(value string) (linuxProcessStat, error) {
	firstSpace := strings.IndexByte(value, ' ')
	if firstSpace <= 0 {
		return linuxProcessStat{}, errors.New("parse /proc stat: missing pid")
	}
	pid, err := strconv.Atoi(value[:firstSpace])
	if err != nil || pid <= 0 {
		if err == nil {
			err = errors.New("pid must be positive")
		}
		return linuxProcessStat{}, fmt.Errorf("parse /proc stat pid: %w", err)
	}

	closingParenthesis := strings.LastIndexByte(value, ')')
	if closingParenthesis <= firstSpace || closingParenthesis+1 >= len(value) || value[closingParenthesis+1] != ' ' {
		return linuxProcessStat{}, errors.New("parse /proc stat: malformed comm")
	}
	fields := strings.Fields(value[closingParenthesis+1:])
	const startTimeIndex = 19
	if len(fields) <= startTimeIndex {
		return linuxProcessStat{}, errors.New("parse /proc stat: missing fields")
	}
	pgrp, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("parse /proc stat process group: %w", err)
	}
	session, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("parse /proc stat session: %w", err)
	}
	if pgrp < 0 || session < 0 {
		// procfs reports -1 after release_task detaches the signal state. The
		// task is reaped and can no longer run or own children.
		return linuxProcessStat{}, fmt.Errorf("parse /proc stat: process %d was released: %w", pid, os.ErrNotExist)
	}
	startTime, err := strconv.ParseUint(fields[startTimeIndex], 10, 64)
	if err != nil || startTime == 0 {
		if err == nil {
			err = errors.New("start time must be positive")
		}
		return linuxProcessStat{}, fmt.Errorf("parse /proc stat start time: %w", err)
	}
	return linuxProcessStat{pid: pid, pgrp: pgrp, session: session, startTime: startTime}, nil
}

func checkProcessGroupProbeBudget(ctx context.Context, deadline time.Time) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}
