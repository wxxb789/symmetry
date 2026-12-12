//go:build linux

package main

import (
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// startOrphanReaper drains reparented zombie grandchildren while the supervisor runs as PID 1,
// preventing zombie accumulation during long-lived container operation. It inspects /proc for
// zombie children (state 'Z', PPID == our PID) excluding the directly managed PIDs waited on
// by os/exec, then reaps each orphan zombie by exact PID so it never races with os/exec.Wait.
func startOrphanReaper(managedPIDs ...int) func() {
	managed := make(map[int]struct{}, len(managedPIDs))
	for _, pid := range managedPIDs {
		if pid > 0 {
			managed[pid] = struct{}{}
		}
	}
	sigchld := make(chan os.Signal, 8)
	signal.Notify(sigchld, syscall.SIGCHLD)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer signal.Stop(sigchld)
		self := os.Getpid()
		for {
			select {
			case <-stop:
				return
			case <-sigchld:
				reapUnownedZombies(self, managed)
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func reapUnownedZombies(selfPID int, managed map[int]struct{}) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID {
			continue
		}
		if _, owned := managed[pid]; owned {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err == nil && isZombieChildStat(raw, selfPID) {
			var status syscall.WaitStatus
			_, _ = syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
		}
	}
}

// reapOrphans collects grandchildren that PostgreSQL or the BEAM reparented to us (PID 1) after
// their parent died, so a crash path leaves no zombies behind.
func reapOrphans(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		switch {
		case err == syscall.EINTR:
			continue
		case err != nil:
			return
		case pid > 0:
			continue
		case time.Now().After(deadline):
			return
		default:
			time.Sleep(50 * time.Millisecond)
		}
	}
}
