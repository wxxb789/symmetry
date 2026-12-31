package execution_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestWriterThatNeverStartedEndsBeforeItsNoLaunchStopAndReplaysVerbatim(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.script(terminalCall, controltest.Drop())
	f.script(noLaunchCall, controltest.Drop())

	run := f.admit()
	if err := run.Close(ctx, nil, execution.Terminal{}); err == nil {
		t.Fatal("a lost End ACK must surface")
	}
	if got := f.calls(); !slices.Equal(got, []string{admitCall, terminalCall}) {
		t.Fatalf("NoLaunchStop must wait for End: %v", got)
	}

	// Second attempt: End lands, the NoLaunchStop ACK is lost. Third: both land.
	for attempt, wantSettled := range []int{0, 1} {
		f.restart()
		settled, err := f.engine.ReplayReleases(ctx, nil, 0)
		if settled != wantSettled || (err == nil) != (wantSettled == 1) {
			t.Fatalf("attempt %d settled %d, error %v", attempt, settled, err)
		}
		if held := f.lock() != nil; held != (wantSettled == 0) {
			t.Fatalf("attempt %d lock held = %v", attempt, held)
		}
	}
	want := []string{admitCall, terminalCall, terminalCall, noLaunchCall, terminalCall, noLaunchCall}
	if got := f.calls(); !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for _, name := range []string{terminalCall, noLaunchCall} {
		sent := f.requests(name)
		for i, request := range sent {
			if !bytes.Equal(request.Body, sent[0].Body) {
				t.Fatalf("%s replay %d changed bytes", name, i)
			}
			if name == terminalCall && !strings.HasSuffix(request.Path, "/"+prelaunchID()) {
				t.Fatalf("terminal path = %s", request.Path)
			}
			// The first End is sent live with the run token.
			want := "Bearer instance-token"
			if name == terminalCall && i == 0 {
				want = "Bearer run-token-1"
			}
			if got := request.Header.Get("authorization"); got != want {
				t.Fatalf("%s %d authorization = %q, want %q", name, i, got, want)
			}
		}
	}
	if release := f.release(); release != nil {
		t.Fatalf("no-launch recorded OS evidence: %+v", release)
	}
}

func TestRefusedEndDoesNotBlockNoLaunchStop(t *testing.T) {
	t.Parallel()
	for _, code := range []gen.ErrorCode{gen.ErrorTerminalGraceExpired, gen.ErrorTerminalAlreadySettled} {
		t.Run(string(code), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.script(terminalCall, controltest.Error(409, code))
			if err := f.admit().Close(context.Background(), nil, execution.Terminal{}); err != nil {
				t.Fatal(err)
			}
			if got := f.calls(); !slices.Equal(got, []string{admitCall, terminalCall, noLaunchCall}) || f.lock() != nil {
				t.Fatalf("calls = %v, lock = %+v", got, f.lock())
			}
		})
	}
}

func TestCallerDecisionsCannotBypassNoLaunchSettlement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	requested := execution.Terminal{State: "succeeded", TransitionID: transitionID}
	unlaunched := []string{admitCall, terminalCall, noLaunchCall}
	cases := []struct {
		name   string
		access string
		act    func(*execution.Run) error
		want   []string
	}{
		{name: "hand off is ignored", access: "writer", want: unlaunched,
			act: func(run *execution.Run) error { run.HandOffTerminal(); return nil }},
		{name: "settle ignores the requested terminal", access: "writer", want: unlaunched,
			act: func(run *execution.Run) error { return run.Settle(ctx, requested) }},
		{name: "release sends nothing", access: "writer", want: unlaunched,
			act: func(run *execution.Run) error { return run.Release(ctx) }},
		{name: "readonly run only ends", access: "readonly", want: []string{admitCall, terminalCall},
			act: func(run *execution.Run) error { return run.Release(ctx) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.access = tc.access
			run := f.admit()
			if err := tc.act(run); err != nil {
				t.Fatal(err)
			}
			if err := run.Close(ctx, nil, requested); err != nil {
				t.Fatal(err)
			}
			if got := f.calls(); !slices.Equal(got, tc.want) {
				t.Fatalf("calls = %v, want %v", got, tc.want)
			}
			// A writer that never started has no other terminal than the prelaunch one.
			if end := f.requests(terminalCall)[0]; tc.access == "writer" && !strings.HasSuffix(end.Path, "/"+prelaunchID()) {
				t.Fatalf("terminal path = %s", end.Path)
			}
		})
	}
}

// A crash mid-launch leaves the barrier up: nothing proves whether a child
// exists, so neither the live command nor recovery may claim it never ran.
func TestRaisedLaunchBarrierWithoutStopProofKeepsTheLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("live command cannot report no launch", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		run := f.admit()
		if err := f.store.SetWriterLaunch(ctx, f.worktree.WorktreeID, run.RunID, run.ClaimID, true); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := f.engine.ReplayReleases(ctx, &out, 0); err != nil || out.Len() != 0 {
			t.Fatalf("a live launch was reported stranded: %q, %v", out.String(), err)
		}
		if err := run.Close(ctx, nil, execution.Terminal{}); !errors.Is(err, state.ErrWorktreeLockOwner) {
			t.Fatalf("Close error = %v", err)
		}
		if got := f.calls(); !slices.Equal(got, []string{admitCall}) {
			t.Fatalf("calls = %v", got)
		}
	})

	t.Run("recovery synthesizes nothing", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		journal := f.launchedWriter()
		f.restart()
		var out bytes.Buffer
		if n, err := f.engine.ReplayReleases(ctx, &out, 0); n != 0 || err != nil {
			t.Fatalf("replay = %d, %v", n, err)
		}
		for _, want := range []string{"stranded writer", f.worktree.WorktreeID, runID, journal.ClaimID, "forfeit"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("report %q lacks %q", out.String(), want)
			}
		}
		lock := f.lock()
		if len(f.calls()) != 0 || f.release() != nil || len(f.pendingAdmissions()) != 0 ||
			lock == nil || lock.LaunchState != state.LaunchStateStarted {
			t.Fatalf("calls = %v, lock = %+v", f.calls(), lock)
		}
	})
}

// barrierStuckStore cannot lower a raised launch barrier.
type barrierStuckStore struct {
	*state.Store
	err error
}

func (s barrierStuckStore) SetWriterLaunch(ctx context.Context, worktreeID, runID, claimID string, launching bool) error {
	if !launching {
		return s.err
	}
	return s.Store.SetWriterLaunch(ctx, worktreeID, runID, claimID, launching)
}

func TestFailedBarrierRevertStillSettlesTheChildlessWriter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCheckout(t)
	busy := errors.New("database is locked")
	f.engine.Store = barrierStuckStore{f.store, busy}
	run := f.admit()
	process := execution.Process{Plan: supervise.Plan{Command: supervise.Command{Path: f.repo.Dir + "/missing-binary"}}}
	if _, err := run.Supervise(ctx, process); !errors.Is(err, busy) {
		t.Fatalf("supervise error = %v", err)
	}
	if err := run.Close(ctx, nil, execution.Terminal{}); err != nil {
		t.Fatal(err)
	}
	if got := f.calls(); !slices.Equal(got, []string{admitCall, terminalCall, noLaunchCall}) || f.lock() != nil {
		t.Fatalf("calls = %v, lock = %+v", got, f.lock())
	}
}
