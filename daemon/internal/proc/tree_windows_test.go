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
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func openCheckedProcess(t *testing.T, pid int) windows.Handle {
	t.Helper()
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d) failed: %v", pid, err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })
	return handle
}

func handleAlive(t *testing.T, handle windows.Handle) bool {
	t.Helper()
	event, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		t.Fatalf("WaitForSingleObject failed: %v", err)
	}
	return event == waitTimeout
}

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
	grandchildHandle := openCheckedProcess(t, grandchild)
	rootHandle := openCheckedProcess(t, tree.Pid())

	if !handleAlive(t, grandchildHandle) {
		t.Fatalf("grandchild %d did not start", grandchild)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := tree.Stop(ctx, 10*time.Second); err != nil {
		t.Fatalf("stop tree: %v", err)
	}

	if handleAlive(t, grandchildHandle) {
		t.Fatalf("grandchild %d survived Stop", grandchild)
	}
	if handleAlive(t, rootHandle) {
		t.Fatalf("root %d survived Stop", tree.Pid())
	}
}

func TestStopWhenRootExitsBeforeGrandchildAndConcurrentWaitStop(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")

	// Root spawns grandchild directly via .NET Process.Start and immediately exits 0;
	// grandchild remains alive inside the retained Job Object.
	script := fmt.Sprintf(
		`$psi = [System.Diagnostics.ProcessStartInfo]::new('ping.exe', '-n 120 127.0.0.1'); $psi.UseShellExecute = $false; $psi.CreateNoWindow = $true; $p = [System.Diagnostics.Process]::Start($psi); Set-Content -Path '%s' -Value $p.Id; exit 0`,
		pidFile,
	)

	tree, err := StartTree(Spec{Path: "powershell", Args: []string{"-NoProfile", "-NonInteractive", "-Command", script}})
	if err != nil {
		t.Fatalf("start tree: %v", err)
	}
	t.Cleanup(func() {
		_ = tree.Stop(context.Background(), 5*time.Second)
	})

	grandchild := waitForPIDFile(t, pidFile, 20*time.Second)
	grandchildHandle := openCheckedProcess(t, grandchild)

	// Wait for root to exit first; job handle MUST stay open because grandchild is still active.
	if err := tree.Wait(); err != nil {
		t.Fatalf("root Wait failed: %v", err)
	}
	if !handleAlive(t, grandchildHandle) {
		t.Fatalf("expected grandchild %d to still be alive after root exited", grandchild)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var stopErr error
	go func() {
		defer wg.Done()
		_ = tree.Wait()
	}()
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		stopErr = tree.Stop(ctx, 10*time.Second)
	}()
	wg.Wait()

	if stopErr != nil {
		t.Fatalf("Stop after root exit failed: %v", stopErr)
	}
	if handleAlive(t, grandchildHandle) {
		t.Fatalf("grandchild %d survived Stop after root exited", grandchild)
	}
}

func TestConcurrentDualStopNeverRacesOnJobHandle(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "dual-stop.pid")
	script := fmt.Sprintf(
		`$p = Start-Process -PassThru -NoNewWindow -FilePath ping -ArgumentList '-n','120','127.0.0.1'; Set-Content -Path '%s' -Value $p.Id; Start-Sleep -Seconds 120`,
		pidFile,
	)
	tree, err := StartTree(Spec{Path: "powershell", Args: []string{"-NoProfile", "-NonInteractive", "-Command", script}})
	if err != nil {
		t.Fatalf("start tree: %v", err)
	}
	grandchild := waitForPIDFile(t, pidFile, 20*time.Second)
	grandchildHandle := openCheckedProcess(t, grandchild)

	errs := make([]error, 4)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			errs[idx] = tree.Stop(ctx, 10*time.Second)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, stopErr := range errs {
		if stopErr != nil {
			t.Fatalf("concurrent Stop[%d] failed: %v", i, stopErr)
		}
	}
	if handleAlive(t, grandchildHandle) {
		t.Fatalf("grandchild %d survived concurrent Stop", grandchild)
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
