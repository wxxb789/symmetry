//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestStartTreeStopsGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	script := fmt.Sprintf(
		`$p = Start-Process -PassThru -NoNewWindow -FilePath ping -ArgumentList '-n','120','127.0.0.1'; Set-Content -Path '%s' -Value $p.Id; Start-Sleep -Seconds 120`,
		pidFile,
	)

	tree, err := StartTree(Spec{Path: "powershell", Args: []string{"-NoProfile", "-NonInteractive", "-Command", script}})
	if err != nil {
		t.Fatalf("start tree: %v", err)
	}

	grandchild := waitForPIDFile(t, pidFile, 20*time.Second)
	if !processAlive(grandchild) {
		t.Fatalf("grandchild %d did not start", grandchild)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := tree.Stop(ctx, 10*time.Second); err != nil {
		t.Fatalf("stop tree: %v", err)
	}

	if processAlive(grandchild) {
		t.Fatalf("grandchild %d survived Stop", grandchild)
	}
	if processAlive(tree.Pid()) {
		t.Fatalf("root %d survived Stop", tree.Pid())
	}
}

func TestStopFailsClosedForUnmanagedProcess(t *testing.T) {
	command := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 30")
	if err := command.Start(); err != nil {
		t.Fatalf("start unmanaged process: %v", err)
	}
	defer func() { _ = command.Process.Kill() }()

	err := Stop(context.Background(), command.Process.Pid, time.Second)
	if !errors.Is(err, ErrUnmanagedProcess) {
		t.Fatalf("expected fail-closed unmanaged process error, got %v", err)
	}
}

func waitForPIDFile(t *testing.T, path string, limit time.Duration) int {
	t.Helper()

	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		content, err := os.ReadFile(path)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
			if err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for grandchild pid file %s", path)
	return 0
}

func processAlive(pid int) bool {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)

	event, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return false
	}
	return event == waitTimeout
}
