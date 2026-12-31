package supervise_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

func command(t *testing.T, script childproc.Script) supervise.Command {
	t.Helper()
	argv := childproc.Argv(t, script)
	return supervise.Command{Path: argv[0], Args: argv[1:], Stream: true, StopGrace: 10 * time.Second}
}

func requireProof(t *testing.T, outcome supervise.Outcome) {
	t.Helper()
	want := proc.StopProof{OSMechanism: proc.Mechanism(), Pid: outcome.Pid, Proven: true}
	if outcome.Pid <= 0 || outcome.Proof != want {
		t.Fatalf("proof = %+v (pid %d), want %+v", outcome.Proof, outcome.Pid, want)
	}
}

func TestRunCapturesOutputAndProvesTheTreeStopped(t *testing.T) {
	t.Parallel()
	for name, exit := range map[string]int{"success": 0, "non-zero exit": 7} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var handlePid int
			outcome, err := supervise.Run(context.Background(), supervise.Plan{
				Command: command(t, childproc.Script{Stdout: "out", Stderr: "err", Exit: exit}),
				OnStarted: func(_ context.Context, handle *supervise.Handle) error {
					handlePid = handle.Pid()
					return nil
				},
			})
			if err != nil {
				t.Fatalf("supervision failed: %v", err)
			}
			if string(outcome.Stdout) != "out" || string(outcome.Stderr) != "err" {
				t.Fatalf("captured %q / %q", outcome.Stdout, outcome.Stderr)
			}
			if (outcome.ExitErr != nil) != (exit != 0) {
				t.Fatalf("ExitErr = %v for exit %d", outcome.ExitErr, exit)
			}
			requireProof(t, outcome)
			if handlePid != outcome.Pid {
				t.Fatalf("handle pid = %d, outcome pid = %d", handlePid, outcome.Pid)
			}
		})
	}
}

func TestCancellationStopsTheChildAndProvesIt(t *testing.T) {
	t.Parallel()
	for name, stream := range map[string]bool{"streamed": true, "not streamed": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			child := command(t, childproc.Script{Hang: true})
			child.Stream = stream
			outcome, err := supervise.Run(ctx, supervise.Plan{
				Command:   child,
				OnStarted: func(context.Context, *supervise.Handle) error { cancel(); return nil },
			})
			if err != nil {
				t.Fatalf("supervision failed: %v", err)
			}
			if !errors.Is(outcome.ExitErr, context.Canceled) {
				t.Fatalf("ExitErr = %v, want context.Canceled", outcome.ExitErr)
			}
			requireProof(t, outcome)
		})
	}
}

func TestStartHookFailureStopsTheChild(t *testing.T) {
	t.Parallel()
	refused := errors.New("registration refused")
	outcome, err := supervise.Run(context.Background(), supervise.Plan{
		Command:   command(t, childproc.Script{Hang: true}),
		OnStarted: func(context.Context, *supervise.Handle) error { return refused },
	})
	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want the hook error", err)
	}
	requireProof(t, outcome)
}

func TestStartFailureYieldsNoProof(t *testing.T) {
	t.Parallel()
	for name, path := range map[string]string{
		"empty path":         "",
		"missing executable": filepath.Join(t.TempDir(), "absent"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outcome, err := supervise.Run(context.Background(), supervise.Plan{Command: supervise.Command{Path: path, Stream: true}})
			if err == nil || outcome.Pid != 0 || outcome.Proof != (proc.StopProof{}) {
				t.Fatalf("outcome = %+v, err = %v; want an error, no pid and no proof", outcome, err)
			}
		})
	}
}

func TestDetachedOutlivesCancellationForAtMostTheStopGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithCancel(context.Background())
		detached, cancel := supervise.Detached(parent)
		defer cancel()
		cancelParent()
		if err := detached.Err(); err != nil {
			t.Fatalf("detached context ended with its parent: %v", err)
		}
		started := time.Now()
		<-detached.Done()
		if elapsed := time.Since(started); elapsed != supervise.DefaultStopGrace {
			t.Fatalf("detached context lasted %s, want %s", elapsed, supervise.DefaultStopGrace)
		}
	})
}
