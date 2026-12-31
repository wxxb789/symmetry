package execution_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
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
