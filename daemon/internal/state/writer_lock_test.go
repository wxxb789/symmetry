package state_test

import (
	"errors"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func TestReserveAdmissionIsExclusivePerPhysicalWorktree(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	first := state.AdmissionJournal{ClaimID: "claim-1", WorktreeID: worktreeID, Selection: "selection-1", Body: []byte(`{"n":1}`)}

	reserved, err := store.ReserveAdmission(ctx, first)
	must(t, err)
	if !reserved.Fresh {
		t.Fatal("first reservation is not fresh")
	}

	retry := first
	retry.ClaimID, retry.Body = "claim-retry", []byte(`{"n":2}`)
	prior, err := store.ReserveAdmission(ctx, retry)
	must(t, err)
	if prior.Fresh || prior.ClaimID != "claim-1" || string(prior.Body) != `{"n":1}` {
		t.Fatalf("pending selection did not get its prior admission back: %+v", prior)
	}

	for name, journal := range map[string]state.AdmissionJournal{
		"held worktree":         {ClaimID: "claim-2", WorktreeID: worktreeID, Selection: "selection-2", Body: []byte(`{}`)},
		"unregistered worktree": {ClaimID: "claim-3", WorktreeID: "never-registered", Selection: "selection-3", Body: []byte(`{}`)},
	} {
		if _, err := store.ReserveAdmission(ctx, journal); !errors.Is(err, state.ErrWorktreeClaimed) {
			t.Fatalf("%s: err = %v, want ErrWorktreeClaimed", name, err)
		}
		if _, found, err := store.PendingAdmission(ctx, journal.ClaimID); err != nil || found {
			t.Fatalf("%s: rejected journal survived (found=%v err=%v)", name, found, err)
		}
	}
	lock, held, err := store.WorktreeLockFor(ctx, worktreeID)
	must(t, err)
	if !held || lock.ClaimID != "claim-1" {
		t.Fatalf("lock changed by rejected reservations: held=%v %+v", held, lock)
	}
}

func TestOnlyANeverBoundReservationCanBeRefused(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	journal, err := store.ReserveAdmission(ctx, state.AdmissionJournal{ClaimID: "claim-1", WorktreeID: worktreeID, Selection: "s1", Body: []byte(`{}`)})
	must(t, err)
	must(t, store.RefuseAdmission(ctx, journal))
	if owner := lockOwner(t, store); owner != "free" {
		t.Fatalf("refused reservation left the lock with %q", owner)
	}

	bound := admit(t, store, "claim-2", "run-2")
	if err := store.RefuseAdmission(ctx, bound); !errors.Is(err, state.ErrWorktreeLockOwner) {
		t.Fatalf("refusing a bound admission: err = %v, want ErrWorktreeLockOwner", err)
	}
	if owner := lockOwner(t, store); owner != "run-2" {
		t.Fatalf("bound writer lost its lock to a refusal: owner %q", owner)
	}
}

func TestReadonlyBindFreesTheReservation(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	journal, err := store.ReserveAdmission(ctx, state.AdmissionJournal{ClaimID: "claim-1", WorktreeID: worktreeID, Selection: "s1", Body: []byte(`{}`)})
	must(t, err)

	must(t, store.BindAdmission(ctx, journal, "run-1", false, nil))

	if owner := lockOwner(t, store); owner != "free" {
		t.Fatalf("readonly run holds the Writer Lock: %q", owner)
	}
}

func TestARunBindsAtMostOneClaim(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)
	must(t, store.RegisterWorktree(ctx, worktree("worktree-2")))
	admit(t, store, "claim-1", "run-1")
	second, err := store.ReserveAdmission(ctx, state.AdmissionJournal{ClaimID: "claim-2", WorktreeID: "worktree-2", Selection: "s2", Body: []byte(`{}`)})
	must(t, err)

	if err := store.BindAdmission(ctx, second, "run-1", true, nil); err == nil {
		t.Fatal("run-1 was bound to a second claim")
	}
}

// A replayed ACK of an earlier claim must never free the Writer Lock of the
// Run that reserved the worktree after it.
func TestReplayedStopAckLeavesTheSuccessorLocked(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, store *state.Store, first state.AdmissionJournal) (ack func() error){
		"stop proof": func(t *testing.T, store *state.Store, first state.AdmissionJournal) func() error {
			release := launchAndStop(t, store, first)
			return func() error { return store.AcknowledgeWriterStop(ctx, release) }
		},
		"no-launch stop": func(t *testing.T, store *state.Store, first state.AdmissionJournal) func() error {
			must(t, store.RecordNoLaunchStop(ctx, worktreeID, first.RunID, first.ClaimID, []byte(`{"stop":1}`)))
			first.NoLaunchBody = []byte(`{"stop":1}`)
			return func() error { return store.AckNoLaunchStop(ctx, first) }
		},
	}
	for name, stop := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := openWithWorktree(t)
			ack := stop(t, store, admit(t, store, "claim-1", "run-1"))
			must(t, ack())
			admit(t, store, "claim-2", "run-2")

			must(t, ack())

			if owner := lockOwner(t, store); owner != "run-2" {
				t.Fatalf("replayed ACK changed the successor's lock: owner %q", owner)
			}
		})
	}
}
