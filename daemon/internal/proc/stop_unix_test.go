//go:build !windows

package proc

import (
	"context"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestStopTerminatesUnixGroup(t *testing.T) {
	command := exec.Command("sh", "-c", "sleep 60")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- command.Wait() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := Stop(ctx, command.Process.Pid, 5*time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("process group did not exit after Stop")
	}
}
