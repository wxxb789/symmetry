package state_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestWriterLockClearsOnlyForAJournaledAndAcknowledgedStop(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	admission := admit(t, store, "claim-1", "run-1")
	must(t, store.SetWriterLaunch(ctx, worktreeID, "run-1", "claim-1", true))
	proof := stopOf(admission)

	refused := func(name string, record func(state.WorktreeRelease) error, mutate func(*state.WorktreeRelease)) {
		t.Helper()
		release := proof
		mutate(&release)
		if err := record(release); err == nil {
			t.Fatalf("%s was accepted", name)
		}
		if owner := lockOwner(t, store); owner != "run-1" {
			t.Fatalf("%s changed the lock: owner %q", name, owner)
		}
	}
	record := func(r state.WorktreeRelease) error { return store.RecordWriterStop(ctx, r) }
	ack := func(r state.WorktreeRelease) error { return store.AcknowledgeWriterStop(ctx, r) }

	refused("ack without a journaled stop", ack, func(*state.WorktreeRelease) {})
	refused("stop without claim", record, func(r *state.WorktreeRelease) { r.ClaimID = "" })
	refused("stop without mechanism", record, func(r *state.WorktreeRelease) { r.OSMechanism = "" })
	refused("stop without pid", record, func(r *state.WorktreeRelease) { r.Pid = 0 })
	refused("stop for another claim", record, func(r *state.WorktreeRelease) { r.ClaimID = "claim-other" })
	refused("stop for another run", record, func(r *state.WorktreeRelease) { r.OwnerRunID = "run-other" })

	must(t, record(proof))
	if owner := lockOwner(t, store); owner != "run-1" {
		t.Fatalf("journaling alone released the lock: owner %q", owner)
	}
	must(t, record(proof))
	refused("re-record with another pid", record, func(r *state.WorktreeRelease) { r.Pid = 7 })
	refused("ack of another claim", ack, func(r *state.WorktreeRelease) { r.ClaimID = "claim-other" })
	refused("ack of another mechanism", ack, func(r *state.WorktreeRelease) { r.OSMechanism = "systemd_scope" })

	must(t, ack(proof))
	if owner := lockOwner(t, store); owner != "free" {
		t.Fatalf("acknowledged stop left the lock with %q", owner)
	}
	must(t, ack(proof))
	pending, err := store.PendingWorktreeReleases(ctx)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("acknowledged release still pending: %+v", pending)
	}
}

func TestARunLaunchesAtMostOnce(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	admission := admit(t, store, "claim-1", "run-1")
	launch := func() error { return store.SetWriterLaunch(ctx, worktreeID, "run-1", "claim-1", true) }
	mustNotLaunch := func(when string) {
		t.Helper()
		if err := launch(); !errors.Is(err, state.ErrWorktreeLockOwner) {
			t.Fatalf("launch %s: err = %v, want ErrWorktreeLockOwner", when, err)
		}
	}

	release := launchAndStop(t, store, admission)
	mustNotLaunch("after stop")
	must(t, store.AcknowledgeWriterStop(ctx, release))
	mustNotLaunch("after stop ACK")

	journaled, err := store.WorktreeReleaseFor(ctx, worktreeID, "run-1")
	must(t, err)
	if journaled == nil || journaled.ClaimID != "claim-1" || journaled.Pid != release.Pid {
		t.Fatalf("stop journal was not retained: %+v", journaled)
	}
}

func TestNoLaunchStopAppliesOnlyToANeverLaunchedRun(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	admission := admit(t, store, "claim-1", "run-1")
	body := []byte(`{"stop":1}`)
	record := func(body []byte) error { return store.RecordNoLaunchStop(ctx, worktreeID, "run-1", "claim-1", body) }
	setLaunch := func(launching bool) error {
		return store.SetWriterLaunch(ctx, worktreeID, "run-1", "claim-1", launching)
	}

	if err := setLaunch(false); err == nil {
		t.Fatal("lowered a launch barrier that was never raised")
	}
	must(t, setLaunch(true))
	if err := record(body); err == nil {
		t.Fatal("no-launch stop accepted while launching")
	}
	// The supervisor confirmed that no child existed.
	must(t, setLaunch(false))

	must(t, record(body))
	must(t, record(body))
	if err := record([]byte(`{"stop":2}`)); err == nil {
		t.Fatal("a different no-launch body replaced the journaled one")
	}
	if err := setLaunch(true); err == nil {
		t.Fatal("stopped run launched")
	}

	admission.NoLaunchBody = []byte(`{"stop":2}`)
	if err := store.AckNoLaunchStop(ctx, admission); !errors.Is(err, state.ErrWorktreeLockOwner) {
		t.Fatalf("ack of another body: err = %v", err)
	}
	if owner := lockOwner(t, store); owner != "run-1" {
		t.Fatalf("lock released by a foreign ACK: owner %q", owner)
	}
	admission.NoLaunchBody = body
	must(t, store.AckNoLaunchStop(ctx, admission))
	if owner := lockOwner(t, store); owner != "free" {
		t.Fatalf("acknowledged no-launch stop left the lock with %q", owner)
	}
}

func TestDiffEvidenceIsAppendOnlyWhileTheStoppedLockIsHeld(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	admission := admit(t, store, "claim-1", "run-1")
	must(t, store.SetWriterLaunch(ctx, worktreeID, "run-1", "claim-1", true))
	release := stopOf(admission)
	release.EvidencePending = true
	must(t, store.RecordWriterStop(ctx, release))
	foreign := release
	foreign.ClaimID = "claim-other"

	if err := store.JournalWorktreeEvidence(ctx, foreign, []byte("diff")); err == nil {
		t.Fatal("evidence journaled under a foreign claim")
	}
	must(t, store.JournalWorktreeEvidence(ctx, release, []byte("diff")))
	must(t, store.JournalWorktreeEvidence(ctx, release, []byte("diff")))
	if err := store.JournalWorktreeEvidence(ctx, release, []byte("other")); !errors.Is(err, state.ErrReceiptConflict) {
		t.Fatalf("differing evidence: err = %v, want ErrReceiptConflict", err)
	}
	body, err := store.WorktreeEvidenceBody(ctx, release)
	must(t, err)
	if string(body) != "diff" {
		t.Fatalf("evidence = %q", body)
	}

	if err := store.MarkWorktreeReleaseEvidenceReady(ctx, foreign); !errors.Is(err, state.ErrWorktreeReleaseNotProven) {
		t.Fatalf("marking a foreign claim ready: err = %v", err)
	}
	unready, err := store.PendingEvidenceWorktreeReleases(ctx)
	must(t, err)
	if len(unready) != 1 {
		t.Fatalf("evidence-pending releases = %+v", unready)
	}
	must(t, store.MarkWorktreeReleaseEvidenceReady(ctx, release))
	unready, err = store.PendingEvidenceWorktreeReleases(ctx)
	must(t, err)
	if len(unready) != 0 {
		t.Fatalf("release still awaits evidence: %+v", unready)
	}
}

func TestDiffEvidenceIsRefusedOnceTheWorktreeIsHandedOver(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	release := launchAndStop(t, store, admit(t, store, "claim-1", "run-1"))
	must(t, store.AcknowledgeWriterStop(ctx, release))

	if err := store.JournalWorktreeEvidence(ctx, release, []byte("diff")); err == nil {
		t.Fatal("evidence captured after the lock was released")
	}
}

// Never-attempted receipts come first, then the least recently attempted, so a
// stalled receipt cannot starve the others.
func TestPendingReleasesRotateByLastAttempt(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	// The fractions differ in printed length, which a text column would misorder.
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, stop := range []struct {
		worktree string
		provenAt time.Time
	}{
		{"wt-b", base.Add(500 * time.Millisecond)},
		{"wt-a", base.Add(500 * time.Millisecond)},
		{"wt-c", base},
		{"wt-d", base},
		{"wt-e", base},
	} {
		must(t, store.RegisterWorktree(ctx, worktree(stop.worktree)))
		admission := statetest.AdmitWriter(t, store,
			state.AdmissionJournal{ClaimID: "claim-" + stop.worktree, WorktreeID: stop.worktree}, "run-"+stop.worktree)
		must(t, store.SetWriterLaunch(ctx, stop.worktree, admission.RunID, admission.ClaimID, true))
		release := stopOf(admission)
		release.ProvenAt = stop.provenAt
		must(t, store.RecordWriterStop(ctx, release))
	}
	order := func() []string {
		t.Helper()
		pending, err := store.PendingWorktreeReleases(ctx)
		must(t, err)
		var ids []string
		for _, release := range pending {
			ids = append(ids, release.WorktreeID)
		}
		return ids
	}
	if got, want := order(), []string{"wt-c", "wt-d", "wt-e", "wt-a", "wt-b"}; !slices.Equal(got, want) {
		t.Fatalf("never-attempted order = %v, want %v", got, want)
	}

	must(t, store.MarkWorktreeReleaseAttempted(ctx, "wt-c", "run-wt-c", base.Add(time.Minute+500*time.Millisecond)))
	must(t, store.MarkWorktreeReleaseAttempted(ctx, "wt-d", "run-wt-d", base.Add(time.Minute)))

	if got, want := order(), []string{"wt-e", "wt-a", "wt-b", "wt-d", "wt-c"}; !slices.Equal(got, want) {
		t.Fatalf("order after attempts = %v, want %v", got, want)
	}
}
