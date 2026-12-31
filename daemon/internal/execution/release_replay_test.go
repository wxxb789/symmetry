package execution_test

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestReleaseKeepsProofAndLockUntilControlReportsReleased(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*fixture) controltest.Reply{
		"refused":  func(*fixture) controltest.Reply { return controltest.Error(409, gen.ErrorStopProofMismatch) },
		"retained": func(f *fixture) controltest.Reply { return f.claimAck("writer", "retained") },
		"lost ack": func(*fixture) controltest.Reply { return controltest.Drop() },
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			f.stoppedWriter(nil)
			f.script(releaseCall, failure(f))

			if n, err := f.engine.ReplayReleases(ctx, nil, 0); n != 0 || err == nil {
				t.Fatalf("first replay = %d, %v", n, err)
			}
			pending, err := f.store.PendingWorktreeReleases(ctx)
			if err != nil || len(pending) != 1 || pending[0].LastAttemptAt.IsZero() || f.lock() == nil {
				t.Fatalf("pending = %+v, %v, lock = %+v", pending, err, f.lock())
			}

			f.restart()
			var out bytes.Buffer
			if n, err := f.engine.ReplayReleases(ctx, &out, 0); n != 1 || err != nil {
				t.Fatalf("second replay = %d, %v", n, err)
			}
			if !strings.Contains(out.String(), runID) || f.lock() != nil {
				t.Fatalf("out = %q, lock = %+v", out.String(), f.lock())
			}
			if _, err := f.engine.ReplayReleases(ctx, nil, 0); err != nil {
				t.Fatal(err)
			}
			sent := f.requests(releaseCall)
			if len(sent) != 2 || !bytes.Equal(sent[0].Body, sent[1].Body) {
				t.Fatalf("release requests = %d", len(sent))
			}
		})
	}
}

func TestUnobtainableEvidenceDoesNotBlockReleaseAndIsRetiredAfterIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.stoppedWriter(func(r *state.WorktreeRelease) {
		r.EvidencePending = true
		r.WorktreePath = f.worktree.Toplevel + "-gone"
	})

	n, err := f.engine.ReplayReleases(ctx, nil, 0)
	if n != 1 || err == nil || f.lock() != nil {
		t.Fatalf("first replay = %d, %v, lock = %+v", n, err, f.lock())
	}
	if _, err := f.engine.ReplayReleases(ctx, nil, 0); err != nil {
		t.Fatal(err)
	}
	if release := f.release(); release.EvidencePending {
		t.Fatalf("evidence still pending: %+v", release)
	}
	if got := f.calls(); !slices.Equal(got, []string{releaseCall}) {
		t.Fatalf("calls = %v", got)
	}
}

func TestConcurrentReleaseAndReplayOfOneStopAreIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	stop := f.stoppedWriter(nil)
	// Both requests are in flight before either is answered.
	var both sync.WaitGroup
	both.Add(2)
	f.on(releaseCall, func(contractfake.Request) { both.Done(); both.Wait() })

	replayed := make(chan error, 1)
	go func() {
		_, err := f.engine.ReplayReleases(ctx, nil, 0)
		replayed <- err
	}()
	if err := execution.ReleaseWriter(f.engine, ctx, stop.WorktreeID, stop.OwnerRunID, stop.ClaimID); err != nil {
		t.Fatal(err)
	}
	if err := <-replayed; err != nil {
		t.Fatal(err)
	}
	sent := f.requests(releaseCall)
	if len(sent) != 2 || !bytes.Equal(sent[0].Body, sent[1].Body) {
		t.Fatalf("release requests = %d", len(sent))
	}
	pending, err := f.store.PendingWorktreeReleases(ctx)
	if err != nil || len(pending) != 0 || f.lock() != nil || f.release().AcknowledgedAt.IsZero() {
		t.Fatalf("pending = %+v, %v, lock = %+v", pending, err, f.lock())
	}
}
