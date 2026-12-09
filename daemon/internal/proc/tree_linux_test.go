//go:build linux

package proc

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestGroupGoneFailsClosedWhileUnreapedZombieHoldsPGID(t *testing.T) {
	// Start a direct child that exits immediately without reaping it yet; synchronize on
	// kernel-observed child exit via waitid(P_PID, pid, WEXITED|WNOWAIT) so the child is
	// guaranteed to be an unreaped zombie before asserting groupGone fails closed.
	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start zombie child: %v", err)
	}

	pgid := cmd.Process.Pid
	waitForZombieWithoutReaping(t, pgid)

	if groupGone(pgid) {
		_ = cmd.Wait()
		t.Fatalf("groupGone must fail closed while unreaped zombie process group %d is still visible to kill(-pgid, 0)", pgid)
	}

	// Once reaped, kill(-pgid, 0) returns ESRCH and groupGone certifies stop cleanly.
	if err := cmd.Wait(); err != nil {
		t.Fatalf("reap zombie child: %v", err)
	}
	if !groupGone(pgid) {
		t.Fatalf("expected reaped process group %d to satisfy groupGone via ESRCH", pgid)
	}
}

func waitForZombieWithoutReaping(t *testing.T, pid int) {
	t.Helper()

	// siginfo_t is 128 bytes on Linux (all architectures).
	var siginfo [128]byte
	for {
		_, _, errno := unix.Syscall6(
			unix.SYS_WAITID,
			uintptr(unix.P_PID),
			uintptr(pid),
			uintptr(unsafe.Pointer(&siginfo[0])),
			uintptr(unix.WEXITED|unix.WNOWAIT),
			0,
			0,
		)
		if errno == 0 {
			return
		}
		if errors.Is(errno, unix.EINTR) {
			continue
		}
		t.Fatalf("waitid(P_PID, %d, WEXITED|WNOWAIT) failed: %v", pid, errno)
	}
}
