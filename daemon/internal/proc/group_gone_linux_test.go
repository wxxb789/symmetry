package proc

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestUnreapedZombieKeepsItsGroupFromBeingGone(t *testing.T) {
	t.Parallel()
	command := exec.Command("sh", "-c", "exit 0")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	group := command.Process.Pid
	// WNOWAIT observes the exit and leaves the child unreaped.
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, group, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EINTR) {
			t.Fatalf("waitid: %v", err)
		}
	}
	if groupGone(group) {
		t.Error("a group held by a zombie must not count as gone")
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if !groupGone(group) {
		t.Error("a reaped group must count as gone")
	}
}
