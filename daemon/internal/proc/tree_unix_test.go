//go:build !windows

package proc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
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

// P1-7 / P3-R6-1: Synchronize on shell readiness AFTER installing `trap ” TERM`
// and spawning a child sleep member, then call Stop with an outer deadline
// strictly shorter than grace (< grace) so SIGTERM cannot succeed and SIGKILL
// escalation MUST fire and terminate BOTH the lead process and its child member.
func TestStopShortDeadlineForcesSIGKILLOnSIGTERMImmunity(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "member.pid")
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer stdoutRead.Close()

	script := `trap '' TERM; (trap '' TERM; exec sleep 120) & echo $! > "$1"; echo READY; wait`
	tree, err := StartTree(Spec{
		Path:   "sh",
		Args:   []string{"-c", script, "sh", pidFile},
		Stdout: stdoutWrite,
	})
	_ = stdoutWrite.Close()
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	// Block until the shell has installed `trap '' TERM` and spawned its child
	// member so a plain SIGTERM before trap installation can never pass the test.
	readyCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdoutRead)
		if scanner.Scan() {
			readyCh <- strings.TrimSpace(scanner.Text())
		}
		close(readyCh)
	}()
	select {
	case line := <-readyCh:
		if line != "READY" {
			t.Fatalf("unexpected readiness line %q, want READY", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SIGTERM-immune shell readiness")
	}
	memberPID := waitForPIDFile(t, pidFile, 5*time.Second)

	// Outer deadline (50ms) is strictly shorter than soft grace (500ms),
	// proving stopGroup escalates to SIGKILL even when ctx expires mid-grace.
	const (
		outerDeadline = 50 * time.Millisecond
		softGrace     = 500 * time.Millisecond
	)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), outerDeadline)
	defer stopCancel()
	start := time.Now()
	_ = tree.Stop(stopCtx, softGrace)
	elapsed := time.Since(start)
	if elapsed >= softGrace {
		t.Fatalf("Stop took %v (>= soft grace %v); outer deadline %v did not clamp grace before SIGKILL", elapsed, softGrace, outerDeadline)
	}

	// Even if synchronous proof hit the 50ms context deadline, SIGKILL MUST
	// already have been delivered so BOTH the lead PID and the spawned child
	// member exit promptly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pidStoppedOrZombie(tree.Pid()) && pidStoppedOrZombie(memberPID) {
			_ = tree.Wait()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("SIGTERM-immune group (lead=%d member=%d) survived short-deadline Stop without SIGKILL", tree.Pid(), memberPID)
}

// P2 (P1-03): Leaving Spec.Stdin nil must give the child a readable /dev/null EOF
// (NOT a closed fd 0 caused by assigning a typed-nil (*os.File)(nil) to io.Reader).
func TestStartTreeNilStdinProvidesReadableEOF(t *testing.T) {
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	defer stdoutRead.Close()

	tree, err := StartTree(Spec{
		Path:   "/bin/cat",
		Stdin:  nil,
		Stdout: stdoutWrite,
	})
	_ = stdoutWrite.Close()
	if err != nil {
		t.Fatalf("StartTree /bin/cat: %v", err)
	}
	if err := tree.Wait(); err != nil {
		t.Fatalf("/bin/cat with nil Stdin exited with error (exit %d): %v", tree.ExitCode(), err)
	}
	if code := tree.ExitCode(); code != 0 {
		t.Fatalf("/bin/cat exit code = %d, want 0", code)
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
