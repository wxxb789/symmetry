//go:build windows

package proc

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

func TestStopTerminatesWindowsTree(t *testing.T) {
	command := exec.Command("cmd", "/c", "ping", "-n", "60", "127.0.0.1")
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
		t.Fatal("process tree did not exit after Stop")
	}
}
