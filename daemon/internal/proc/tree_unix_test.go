//go:build !windows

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
	"syscall"
	"testing"
	"time"
)

func TestStartTreeStopsGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	tree, err := StartTree(Spec{
		Path: "sh",
		Args: []string{"-c", fmt.Sprintf("sleep 120 & echo $! > %s; wait", pidFile)},
	})
	if err != nil {
		t.Fatalf("start tree: %v", err)
	}

	grandchild := waitForPIDFile(t, pidFile, 10*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := tree.Stop(ctx, 5*time.Second); err != nil {
		t.Fatalf("stop tree: %v", err)
	}

	if !pidStoppedOrZombie(grandchild) {
		t.Fatalf("grandchild %d survived Stop", grandchild)
	}

	_ = tree.Wait()
}

func TestStopProvesGroupGone(t *testing.T) {
	tree, err := StartTree(Spec{Path: "sh", Args: []string{"-c", "sleep 120"}})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if err := Stop(context.Background(), tree.Pid(), 5*time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !pidStoppedOrZombie(tree.Pid()) {
		t.Fatalf("process %d survived Stop", tree.Pid())
	}
	_ = tree.Wait()
}

func TestStopEscalatesWhenGraceIsZeroButProvesDisappearance(t *testing.T) {
	tree, err := StartTree(Spec{Path: "sh", Args: []string{"-c", "trap '' TERM; sleep 120"}})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	if err := tree.Stop(context.Background(), 200*time.Millisecond); err != nil {
		t.Fatalf("stop with SIGKILL escalation: %v", err)
	}
	if !pidStoppedOrZombie(tree.Pid()) {
		t.Fatalf("immune process %d survived Stop", tree.Pid())
	}
	_ = tree.Wait()
}

func TestStopTerminatesSurvivingDescendantAfterRootExits(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")

	tree, err := StartTree(Spec{
		Path: "sh",
		Args: []string{"-c", fmt.Sprintf("sleep 120 & echo $! > %s; exit 0", pidFile)},
	})
	if err != nil {
		t.Fatalf("start tree: %v", err)
	}

	grandchild := waitForPIDFile(t, pidFile, 10*time.Second)
	if err := tree.Wait(); err != nil {
		t.Fatalf("root wait: %v", err)
	}
	if pidStoppedOrZombie(grandchild) {
		t.Fatalf("expected grandchild %d to still be alive after root exit", grandchild)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tree.Stop(ctx, 3*time.Second); err != nil {
		t.Fatalf("stop tree after root exit: %v", err)
	}
	if !pidStoppedOrZombie(grandchild) {
		t.Fatalf("grandchild %d survived Stop after root exit", grandchild)
	}
}

func TestGroupGoneFailsClosedWhileUnreapedZombieHoldsPGID(t *testing.T) {
	// Start a direct child that exits immediately without reaping it yet; while the kernel
	// still reports the process group present (kill(-pgid, 0) != ESRCH), groupGone MUST NOT
	// certify the group stopped via a userspace /proc zombie scan.
	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start zombie child: %v", err)
	}

	pgid := cmd.Process.Pid
	// Wait briefly for the child to exit into zombie state while still unreaped.
	time.Sleep(100 * time.Millisecond)
	if groupGone(pgid) {
		_ = cmd.Wait()
		t.Fatalf("groupGone must fail closed while unreaped process group %d is still visible to kill(-pgid, 0)", pgid)
	}

	// Once reaped, kill(-pgid, 0) returns ESRCH and groupGone certifies stop cleanly.
	if err := cmd.Wait(); err != nil {
		t.Fatalf("reap zombie child: %v", err)
	}
	if !groupGone(pgid) {
		t.Fatalf("expected reaped process group %d to satisfy groupGone via ESRCH", pgid)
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
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for grandchild pid file %s", path)
	return 0
}

func pidStoppedOrZombie(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
