package execution_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

// A writer stage runs in the registered checkout. Its Stop Proof is durable
// before evidence capture, the dirty-tree Diff precedes the terminal and the
// release, and neither a non-zero exit nor a failed Diff publish suppresses them.
func TestWriterRunJournalsStopThenDeliversDiffTerminalAndRelease(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	ctx := context.Background()
	f.script(diffCall, controltest.Error(503, gen.ErrorEnrollmentRateLimited))
	var atCapture *state.WorktreeRelease
	f.on(diffCall, func(contractfake.Request) { atCapture = f.release() })
	run := f.admit()
	identity, err := run.Worktree(ctx)
	if err != nil || identity.Toplevel != f.worktree.Toplevel {
		t.Fatalf("worktree = %q, %v; want the registered checkout", identity.Toplevel, err)
	}
	f.repo.Write(t, "README.md", "dirty tree\n")

	var streamed []byte
	const exitCode = 3
	process := child(t, childproc.Script{Stdout: "last words", Exit: exitCode})
	process.Plan.Stream = true
	process.AfterExit = func(outcome supervise.Outcome, _ error) error { streamed = outcome.Stdout; return nil }
	exit, err := run.Supervise(ctx, process)
	if err != nil || exit.ExitErr == nil || exit.EvidenceErr == nil {
		t.Fatalf("supervise = %v, exit = %v, evidence = %v", err, exit.ExitErr, exit.EvidenceErr)
	}
	if string(streamed) != "last words" {
		t.Fatalf("streams not drained before the stop: %q", streamed)
	}
	if atCapture == nil || atCapture.Pid != exit.Pid || atCapture.OSMechanism != proc.Mechanism() ||
		atCapture.ClaimID != run.ClaimID || !atCapture.EvidencePending {
		t.Fatalf("receipt at evidence time = %+v", atCapture)
	}
	code := exitCode
	if err := run.Settle(ctx, execution.Terminal{State: "failed", TransitionID: transitionID, ExitCode: &code}); err != nil {
		t.Fatal(err)
	}
	if err := run.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.calls(); !slices.Equal(got, []string{admitCall, diffCall, terminalCall, releaseCall}) {
		t.Fatalf("calls = %v", got)
	}
	var diff struct {
		RunID string `json:"run_id"`
		Dirty bool   `json:"dirty"`
	}
	if err := json.Unmarshal(f.requests(diffCall)[0].Body, &diff); err != nil || diff.RunID != runID || !diff.Dirty {
		t.Fatalf("diff = %+v, %v", diff, err)
	}
	if f.lock() != nil || f.release().AcknowledgedAt.IsZero() {
		t.Fatalf("lock = %+v", f.lock())
	}
}

// Cancelling the command stops the child; the post-exit hook runs before the
// stop is journaled and nothing it or the context does suppresses cleanup.
func TestCancelledRunStillJournalsStopSettlesAndReleases(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	run := f.admit()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hookFailed := errors.New("hook failed")

	process := child(t, childproc.Script{Hang: true})
	process.Plan.OnStarted = func(context.Context, *supervise.Handle) error {
		if lock := f.lock(); lock == nil || lock.LaunchState != state.LaunchStateStarted {
			t.Errorf("launch barrier not raised before launch: %+v", lock)
		}
		cancel()
		return nil
	}
	process.AfterExit = func(supervise.Outcome, error) error {
		if f.release() != nil {
			t.Error("stop journaled before AfterExit")
		}
		return hookFailed
	}
	exit, err := run.Supervise(ctx, process)
	// Evidence capture runs although the command context is already cancelled.
	if !errors.Is(err, hookFailed) || exit.EvidenceErr != nil {
		t.Fatalf("supervise error = %v, evidence error = %v", err, exit.EvidenceErr)
	}
	if release := f.release(); release == nil || release.EvidencePending {
		t.Fatalf("stop with published evidence = %+v", release)
	}
	if err := run.Settle(ctx, execution.Terminal{State: "stopped", TransitionID: transitionID}); err != nil {
		t.Fatal(err)
	}
	if err := run.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.calls(); !slices.Equal(got, []string{admitCall, diffCall, terminalCall, releaseCall}) || f.lock() != nil {
		t.Fatalf("calls = %v, lock = %+v", got, f.lock())
	}
}

func TestLaunchBarrierIsLoweredOnlyWhenNoChildExisted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("spawn failure", func(t *testing.T) {
		t.Parallel()
		f := newCheckout(t)
		run := f.admit()
		process := execution.Process{Plan: supervise.Plan{Command: supervise.Command{Path: f.repo.Dir + "/missing-binary"}}}
		if _, err := run.Supervise(ctx, process); err == nil {
			t.Fatal("spawn of a missing binary succeeded")
		}
		if lock := f.lock(); run.Started() || f.release() != nil || lock == nil || lock.LaunchState == state.LaunchStateStarted {
			t.Fatalf("started = %v, lock = %+v", run.Started(), lock)
		}
		if err := run.Close(ctx, nil, execution.Terminal{}); err != nil || f.lock() != nil {
			t.Fatalf("Close = %v, lock = %+v", err, f.lock())
		}
	})

	t.Run("failure after the child exists", func(t *testing.T) {
		t.Parallel()
		f := newCheckout(t)
		run := f.admit()
		process := child(t, childproc.Script{Hang: true})
		process.Plan.OnStarted = func(context.Context, *supervise.Handle) error { return errors.New("seed refused") }
		if _, err := run.Supervise(ctx, process); err == nil || !run.Started() || f.release() == nil {
			t.Fatalf("supervise = %v, started = %v", err, run.Started())
		}
		if _, err := run.Supervise(ctx, child(t, childproc.Script{})); err == nil {
			t.Fatal("a second process tree was started")
		}
	})
}

// journalFailingStore loses the Stop Proof write.
type journalFailingStore struct {
	*state.Store
	err error
}

func (s journalFailingStore) RecordWriterStop(context.Context, state.WorktreeRelease) error {
	return s.err
}

func TestFailedStopJournalSurfacesAndReleasesNothing(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	diskGone := errors.New("disk gone")
	f.engine.Store = journalFailingStore{f.store, diskGone}
	run := f.admit()

	if _, err := run.Supervise(context.Background(), child(t, childproc.Script{})); !errors.Is(err, diskGone) {
		t.Fatalf("supervise error = %v", err)
	}
	if err := run.Release(context.Background()); !errors.Is(err, state.ErrWorktreeReleaseNotProven) {
		t.Fatalf("release error = %v", err)
	}
	if got := f.calls(); !slices.Equal(got, []string{admitCall}) || f.lock() == nil {
		t.Fatalf("calls = %v, lock = %+v", got, f.lock())
	}
}

// A supervisor that could not prove the tree stopped may still name a mechanism
// and pid; that must never be journaled as a Stop Proof.
func TestExitWithoutAStopProofKeepsTheLock(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	execution.StubSupervise(f.engine, func(context.Context, supervise.Plan) (supervise.Outcome, error) {
		return supervise.Outcome{Pid: 4242, Proof: proc.StopProof{OSMechanism: proc.Mechanism(), Pid: 4242}}, nil
	})
	run := f.admit()

	if _, err := run.Supervise(context.Background(), execution.Process{}); !errors.Is(err, state.ErrWorktreeReleaseNotProven) {
		t.Fatalf("supervise error = %v", err)
	}
	if err := run.Release(context.Background()); !errors.Is(err, state.ErrWorktreeReleaseNotProven) {
		t.Fatalf("release error = %v", err)
	}
	if got := f.calls(); !slices.Equal(got, []string{admitCall}) || f.release() != nil || f.lock() == nil {
		t.Fatalf("calls = %v, release = %+v, lock = %+v", got, f.release(), f.lock())
	}
}

// busyJournalStore fails the first Stop Proof writes.
type busyJournalStore struct {
	*state.Store
	failures *int
}

func (s busyJournalStore) RecordWriterStop(ctx context.Context, release state.WorktreeRelease) error {
	if *s.failures > 0 {
		*s.failures--
		return errors.New("database is locked")
	}
	return s.Store.RecordWriterStop(ctx, release)
}

func TestStopProofJournalIsRetriedBeforeTheProofIsLost(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	failures := 2
	f.engine.Store = busyJournalStore{f.store, &failures}
	run := f.admit()

	if _, err := run.Supervise(context.Background(), child(t, childproc.Script{})); err != nil {
		t.Fatalf("supervise error = %v", err)
	}
	if err := run.Release(context.Background()); err != nil || f.lock() != nil {
		t.Fatalf("release = %v, lock = %+v", err, f.lock())
	}
}

func TestReleaseRefusedBySwitchSubmitsNoCompetingTerminal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.script(releaseCall, controltest.Error(409, gen.ErrorSwitchInProgress))
	run := f.admit()
	f.stop(run)
	refused := run.Release(ctx)
	if refused == nil {
		t.Fatal("release refusal swallowed")
	}
	if err := run.Close(ctx, refused, execution.Terminal{State: "failed", TransitionID: transitionID}); err != refused {
		t.Fatalf("Close = %v", err)
	}
	if got := f.calls(); slices.Contains(got, terminalCall) || f.lock() == nil {
		t.Fatalf("calls = %v", got)
	}
}

func TestRunHasOneTerminalWhoseLostAckIsReplayedExactly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.access = "readonly"
	ctx := context.Background()
	f.script(terminalCall, controltest.Drop())
	run := f.admit()

	terminal := execution.Terminal{State: "succeeded", TransitionID: transitionID}
	if err := run.Settle(ctx, terminal); err == nil {
		t.Fatal("a lost ACK must surface")
	}
	if err := run.Settle(ctx, execution.Terminal{State: "failed", TransitionID: "other-transition"}); err != nil {
		t.Fatal(err)
	}
	if err := run.Close(ctx, nil, terminal); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.store.PendingOutboxCount(ctx); err != nil || pending != 1 {
		t.Fatalf("pending = %d, %v", pending, err)
	}
	for range 2 {
		if _, err := f.box.Drain(ctx, outbox.HaltOnFailure); err != nil {
			t.Fatal(err)
		}
	}
	sent := f.requests(terminalCall)
	if len(sent) != 2 || !bytes.Equal(sent[0].Body, sent[1].Body) {
		t.Fatalf("terminal requests = %d", len(sent))
	}
	for i, token := range []string{"Bearer run-token-1", "Bearer instance-token"} {
		header := sent[i].Header
		if header.Get("authorization") != token || header.Get("idempotency-key") != transitionID ||
			!strings.HasSuffix(sent[i].Path, "/"+transitionID) {
			t.Fatalf("request %d: %s %v", i, sent[i].Path, header)
		}
	}
}

func TestCloseSettlesAStartedRunThatWasNeverDecided(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.access = "readonly"
	ctx := context.Background()
	run := f.admit()
	if _, err := run.Supervise(ctx, child(t, childproc.Script{})); err != nil {
		t.Fatal(err)
	}
	unfinished := execution.Terminal{State: "failed", TransitionID: transitionID}
	for range 2 {
		if err := run.Close(ctx, nil, unfinished); err != nil {
			t.Fatal(err)
		}
	}
	sent := f.requests(terminalCall)
	if len(sent) != 1 || !bytes.Contains(sent[0].Body, []byte(`"failed"`)) {
		t.Fatalf("terminals = %d", len(sent))
	}
}
