package execution

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// queueStore is the pending release queue in the order the state store gives it:
// least recently attempted first.
type queueStore struct {
	Store
	releases []state.WorktreeRelease
	evidence []state.WorktreeRelease
	locks    map[string]*state.WorktreeLock
	failed   map[string]bool
	acked    []string
}

func (s *queueStore) PendingEvidenceWorktreeReleases(context.Context) ([]state.WorktreeRelease, error) {
	return s.evidence, nil
}

func (s *queueStore) PendingWorktreeReleases(context.Context) ([]state.WorktreeRelease, error) {
	pending := slices.DeleteFunc(slices.Clone(s.releases), func(r state.WorktreeRelease) bool {
		return slices.Contains(s.acked, r.WorktreeID)
	})
	slices.SortStableFunc(pending, func(a, b state.WorktreeRelease) int { return a.LastAttemptAt.Compare(b.LastAttemptAt) })
	return pending, nil
}

func (s *queueStore) WorktreeReleaseFor(_ context.Context, worktreeID, _ string) (*state.WorktreeRelease, error) {
	i := slices.IndexFunc(s.evidence, func(r state.WorktreeRelease) bool { return r.WorktreeID == worktreeID })
	return &s.evidence[i], nil
}

func (s *queueStore) WorktreeEvidenceBody(context.Context, state.WorktreeRelease) ([]byte, error) {
	return []byte(`{}`), nil
}

func (s *queueStore) WorktreeLockFor(_ context.Context, worktreeID string) (*state.WorktreeLock, bool, error) {
	lock := s.locks[worktreeID]
	return lock, lock != nil, nil
}

func (s *queueStore) MarkWorktreeReleaseAttempted(_ context.Context, worktreeID, _ string, at time.Time) error {
	i := slices.IndexFunc(s.releases, func(r state.WorktreeRelease) bool { return r.WorktreeID == worktreeID })
	s.releases[i].LastAttemptAt = at
	s.failed[worktreeID] = true
	return nil
}

func (s *queueStore) AcknowledgeWriterStop(_ context.Context, r state.WorktreeRelease) error {
	s.acked = append(s.acked, r.WorktreeID)
	return nil
}

func (s *queueStore) LaunchingAdmissions(context.Context) ([]state.AdmissionJournal, error) {
	return nil, nil
}

func (s *queueStore) PendingAdmissions(context.Context) ([]state.AdmissionJournal, error) {
	return nil, nil
}

// stallingControl answers releases after their delay, or never while a
// worktree is stalled; Diff publishes never answer.
type stallingControl struct {
	Control
	delay map[string]time.Duration
	sent  []string
}

func (c *stallingControl) ReleaseWorktree(ctx context.Context, _, _, worktreeID string, _ []byte) (*control.WorktreeAck, error) {
	c.sent = append(c.sent, worktreeID)
	select {
	case <-time.After(c.delay[worktreeID]):
		return &control.WorktreeAck{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *stallingControl) UpdateDiffProjection(ctx context.Context, _, _ string, _ []byte) error {
	<-ctx.Done()
	return ctx.Err()
}

func newQueue(ids ...string) *queueStore {
	s := &queueStore{failed: map[string]bool{}}
	for _, id := range ids {
		s.releases = append(s.releases, state.WorktreeRelease{WorktreeID: id, OwnerRunID: "run", ClaimID: "claim", OSMechanism: "m", Pid: 1})
	}
	return s
}

const never = 24 * time.Hour

func TestStalledReleaseIsBoundedAndCannotStarveLaterOnes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newQueue("stalled-head", "healthy")
		// A stalled Diff publish has its own bound and does not eat the release budget.
		store.evidence = []state.WorktreeRelease{{WorktreeID: "stalled-diff", OwnerRunID: "run", ClaimID: "claim", TaskID: "task", EvidencePending: true}}
		remote := &stallingControl{delay: map[string]time.Duration{"stalled-head": never}}
		e := &Engine{Store: store, Control: remote}

		start := time.Now()
		released, err := e.ReplayReleases(context.Background(), nil, 4*worktreeReleasePerReceiptTimeout)
		if released != 1 || err == nil || !slices.Equal(store.acked, []string{"healthy"}) {
			t.Fatalf("released = %d, %v, acked = %v", released, err, store.acked)
		}
		if elapsed := time.Since(start); elapsed != 2*worktreeReleasePerReceiptTimeout {
			t.Fatalf("elapsed = %v, want one bound each for evidence and the stalled release", elapsed)
		}
		if !store.failed["stalled-head"] || store.failed["healthy"] {
			t.Fatalf("attempt marks = %v", store.failed)
		}
	})
}

func TestReleaseIsNeverAttemptedWithAClippedTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := worktreeReleasePerReceiptTimeout * 3 / 2
		store := newQueue("stalled", "waiting")
		remote := &stallingControl{delay: map[string]time.Duration{"stalled": never, "waiting": time.Second}}
		e := &Engine{Store: store, Control: remote}

		if n, err := e.ReplayReleases(context.Background(), nil, budget); n != 0 || err == nil {
			t.Fatalf("first tick = %d, %v", n, err)
		}
		if !slices.Equal(remote.sent, []string{"stalled"}) || store.failed["waiting"] {
			t.Fatalf("sent = %v, marks = %v", remote.sent, store.failed)
		}
		// The receipt that was not tried runs first on the next tick.
		remote.sent = nil
		if n, _ := e.ReplayReleases(context.Background(), nil, budget); n != 1 || remote.sent[0] != "waiting" {
			t.Fatalf("second tick released %d, sent %v", n, remote.sent)
		}
	})
}

func TestReplaySendsNoStopOverASuccessorClaim(t *testing.T) {
	t.Parallel()
	store := newQueue("superseded", "current")
	store.locks = map[string]*state.WorktreeLock{"superseded": {OwnerRunID: "run", ClaimID: "successor"}}
	remote := &stallingControl{}
	e := &Engine{Store: store, Control: remote}

	if n, err := e.ReplayReleases(context.Background(), nil, 0); n != 1 || err != nil || !slices.Equal(remote.sent, []string{"current"}) {
		t.Fatalf("replay = %d, %v, sent = %v", n, err, remote.sent)
	}
}
