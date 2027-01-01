package execution_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestPublishDiffScrubsTheProjectionOfTheClaimingRun(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-credential-value"
	f := newCheckout(t)
	ctx := context.Background()
	registry := scrubber.NewRegistry()
	boundary := egress.New(registry)
	if err := boundary.Register([]string{secret}); err != nil {
		t.Fatal(err)
	}
	f.engine.Scrub = func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.Envelope(raw)
		return scrubbed, err
	}
	journal := f.launchedWriter()
	f.repo.Write(t, "README.md", "token "+secret+"\n")

	if _, err := f.engine.PublishDiff(ctx, taskID, "0193ad10-0000-7000-8000-00000000ffff", "", f.worktree); err == nil {
		t.Fatal("diff published for a run that does not hold the claim")
	}
	const controlWorktree = "0193ad10-0000-7000-8000-0000000000f1"
	if _, err := f.engine.PublishDiff(ctx, taskID, runID, controlWorktree, f.worktree); err != nil {
		t.Fatal(err)
	}
	sent := f.requests(diffCall)
	if len(sent) != 1 || bytes.Contains(sent[0].Body, []byte(secret)) || !bytes.Contains(sent[0].Body, []byte("[REDACTED")) {
		t.Fatalf("requests = %d, body = %s", len(sent), sent[0].Body)
	}
	var got control.DiffProjectionRequest
	if err := json.Unmarshal(sent[0].Body, &got); err != nil {
		t.Fatal(err)
	}
	if got.RunID != runID || got.ClaimID != journal.ClaimID || got.WorktreeID != controlWorktree ||
		got.LocalWorktreeID != f.worktree.WorktreeID {
		t.Fatalf("identity = %+v", got)
	}
}

func TestEvidenceCaptureIsExclusivePerWorktree(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	ctx := context.Background()
	f.launchedWriter()
	var nested error
	f.on(diffCall, func(contractfake.Request) {
		_, nested = f.engine.PublishDiff(ctx, taskID, runID, "", f.worktree)
	})
	if _, err := f.engine.PublishDiff(ctx, taskID, runID, "", f.worktree); err != nil {
		t.Fatal(err)
	}
	if nested == nil || len(f.requests(diffCall)) != 1 {
		t.Fatalf("overlapping capture error = %v", nested)
	}
}

func TestFailedEvidencePublishReplaysTheCapturedBytes(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	ctx := context.Background()
	stop := f.stoppedWriter(func(r *state.WorktreeRelease) { r.EvidencePending = true })
	f.script(diffCall, controltest.Error(503, gen.ErrorEnrollmentRateLimited))
	f.repo.Write(t, "README.md", "first\n")

	// The release goes through although the evidence is still owed.
	if n, err := f.engine.ReplayReleases(ctx, nil, 0); n != 1 || err == nil || !f.release().EvidencePending {
		t.Fatalf("replay = %d, %v", n, err)
	}
	// A successor may have changed the checkout: the captured bytes are replayed.
	f.repo.Write(t, "README.md", "successor\n")
	if _, err := f.engine.ReplayReleases(ctx, nil, 0); err != nil {
		t.Fatal(err)
	}
	sent := f.requests(diffCall)
	if len(sent) != 2 || !bytes.Equal(sent[0].Body, sent[1].Body) || f.release().EvidencePending {
		t.Fatalf("diff requests = %d, calls = %v, release = %+v", len(sent), f.calls(), f.release())
	}
	other := stop
	other.ClaimID = "0193ad10-0000-7000-8000-00000000eeee"
	if err := f.store.MarkWorktreeReleaseEvidenceReady(ctx, other); !errors.Is(err, state.ErrWorktreeReleaseNotProven) {
		t.Fatalf("foreign claim marked evidence ready: %v", err)
	}
}

func TestPostStopCaptureWaitsForAConcurrentReplayOfTheSameStop(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	stop := f.stoppedWriter(func(r *state.WorktreeRelease) { r.EvidencePending = true })
	publishing, gate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	f.on(diffCall, func(contractfake.Request) {
		close(publishing)
		<-gate
	})
	replayed := make(chan error, 1)
	go func() {
		_, err := f.engine.ReplayReleases(context.Background(), nil, 0)
		replayed <- err
	}()
	<-publishing

	// A wait is bounded by the caller's context.
	cancelled, cancel := context.WithCancel(context.Background())
	execution.OnCaptureWait(f.engine, cancel)
	turn := stop
	if _, err := execution.ReconcileEvidence(f.engine, cancelled, &turn); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled wait error = %v", err)
	}
	execution.OnCaptureWait(f.engine, open)
	snap, err := execution.ReconcileEvidence(f.engine, context.Background(), &turn)
	open()
	if err != nil || snap.HEAD == "" {
		t.Errorf("snapshot = %+v, error = %v", snap, err)
	}
	if err := <-replayed; err != nil {
		t.Fatal(err)
	}
	if n := len(f.requests(diffCall)); n != 1 {
		t.Fatalf("diff publishes = %d", n)
	}
}

func TestReplayingCapturedEvidenceStillSnapshotsForTheClaimHolder(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	ctx := context.Background()
	stop := f.stoppedWriter(func(r *state.WorktreeRelease) { r.EvidencePending = true })
	f.script(diffCall, controltest.Error(503, gen.ErrorEnrollmentRateLimited))
	if _, err := execution.ReconcileEvidence(f.engine, ctx, &stop); err == nil {
		t.Fatal("publish failure swallowed")
	}
	snap, err := execution.ReconcileEvidence(f.engine, ctx, &stop)
	if err != nil || snap.HEAD == "" {
		t.Fatalf("snapshot = %+v, error = %v", snap, err)
	}
}

// Once the stop is acknowledged no newer attempt can change Control's answer,
// so a body it refuses for good must leave the replay queue.
func TestReplayRetiresEvidenceControlRefusesForGoodAfterTheStop(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		body    string
		replies []controltest.Reply
		sent    int
	}{
		"definitive refusal": {replies: []controltest.Reply{
			controltest.Error(503, gen.ErrorEnrollmentRateLimited), controltest.Error(409, gen.ErrorHostInstanceMismatch),
		}, sent: 2},
		"body the request schema refuses": {body: `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCheckout(t)
			ctx := context.Background()
			stop := f.stoppedWriter(func(r *state.WorktreeRelease) { r.EvidencePending = true })
			if test.body != "" {
				if err := f.store.JournalWorktreeEvidence(ctx, stop, []byte(test.body)); err != nil {
					t.Fatal(err)
				}
			}
			f.script(diffCall, test.replies...)
			// Before the stop is acknowledged the refusal keeps the evidence owed.
			if n, err := f.engine.ReplayReleases(ctx, nil, 0); n != 1 || err == nil || !f.release().EvidencePending {
				t.Fatalf("first replay = %d, %v", n, err)
			}
			if _, err := f.engine.ReplayReleases(ctx, nil, 0); err != nil {
				t.Fatalf("second replay = %v", err)
			}
			if f.release().EvidencePending || len(f.requests(diffCall)) != test.sent {
				t.Fatalf("release = %+v, diff requests = %d", f.release(), len(f.requests(diffCall)))
			}
		})
	}
}

// Only a definitive refusal retires owed evidence: a transient or lost reply
// after the stop is acknowledged keeps it owed until Control accepts it.
func TestReplayKeepsEvidenceOwedThroughTransientFailuresAfterTheStop(t *testing.T) {
	t.Parallel()
	for name, transient := range map[string]controltest.Reply{
		"server error": controltest.Error(500, gen.ErrorEnrollmentRateLimited),
		"rate limited": controltest.Error(503, gen.ErrorEnrollmentRateLimited),
		"lost reply":   controltest.Drop(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCheckout(t)
			ctx := context.Background()
			stop := f.stoppedWriter(func(r *state.WorktreeRelease) { r.EvidencePending = true })
			// The stop is acknowledged by the first replay; later Diff calls succeed.
			f.script(diffCall, controltest.Error(503, gen.ErrorEnrollmentRateLimited), transient)
			for replay := 1; replay <= 2; replay++ {
				_, _ = f.engine.ReplayReleases(ctx, nil, 0)
				if !f.release().EvidencePending {
					t.Fatalf("replay %d retired the evidence after a transient failure", replay)
				}
			}
			if _, err := f.engine.ReplayReleases(ctx, nil, 0); err != nil || f.release().EvidencePending {
				t.Fatalf("third replay = %v, release = %+v; want the accepted evidence retired", err, f.release())
			}
			if got := len(f.requests(diffCall)); got != 3 {
				t.Fatalf("diff requests = %d, want 3 (refused, transient, accepted)", got)
			}
			_ = stop
		})
	}
}

// deadlineControl records how long the Diff publish was given.
type deadlineControl struct {
	execution.Control
	deadline *time.Time
}

func (c deadlineControl) UpdateDiffProjection(ctx context.Context, token, taskID string, body []byte) error {
	if deadline, ok := ctx.Deadline(); ok {
		*c.deadline = deadline
	}
	return c.Control.UpdateDiffProjection(ctx, token, taskID, body)
}

// Capture runs many Git processes, which outlast the stop grace on a loaded host.
// The budget is measured from before the run, so a slow capture cannot fail it.
func TestPostStopCaptureIsNotBoundByTheStopGrace(t *testing.T) {
	t.Parallel()
	f := newCheckout(t)
	var deadline time.Time
	f.engine.Control = deadlineControl{f.engine.Control, &deadline}
	run := f.admit()

	before := time.Now()
	exit, err := run.Supervise(context.Background(), child(t, childproc.Script{}))
	if err != nil || exit.EvidenceErr != nil {
		t.Fatalf("supervise = %v, evidence = %v", err, exit.EvidenceErr)
	}
	if budget := deadline.Sub(before); budget <= supervise.DefaultStopGrace {
		t.Fatalf("capture budget %s from the run's start, want more than the stop grace %s", budget, supervise.DefaultStopGrace)
	}
}
