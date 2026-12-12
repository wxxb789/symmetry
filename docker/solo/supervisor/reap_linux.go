//go:build linux

package main

import (
	"syscall"
	"time"
)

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
