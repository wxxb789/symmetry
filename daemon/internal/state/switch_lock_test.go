package state_test

import (
	"errors"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func claimed(t testing.TB) func(bool, error) bool {
	return func(won bool, err error) bool {
		t.Helper()
		must(t, err)
		return won
	}
}

func TestSwitchFenceHasOneWinner(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	won := claimed(t)
	claim := func(run, switchID string) bool {
		t.Helper()
		return won(store.ClaimLocalWorktreeLock(ctx, worktreeID, run, "session", switchID))
	}

	if !claim("run-1", "switch-1") {
		t.Fatal("free worktree was not claimed")
	}
	if claim("run-1", "switch-1") || claim("run-1", "switch-2") || claim("run-2", "switch-2") || claim("run-2", "") {
		t.Fatal("a fenced worktree admitted a second claim")
	}
	for _, foreign := range []string{"switch-2", ""} {
		if err := store.ReleaseLocalWorktreeLock(ctx, worktreeID, foreign); !errors.Is(err, state.ErrWorktreeLockOwner) {
			t.Fatalf("release with switch %q: err = %v, want ErrWorktreeLockOwner", foreign, err)
		}
	}
	must(t, store.ReleaseLocalWorktreeLock(ctx, worktreeID, "switch-1"))
	if !claim("run-2", "switch-2") {
		t.Fatal("released worktree was not claimable")
	}
}

func TestReclaimReentersOnlyTheSameSwitchAndOwner(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	won := claimed(t)
	reclaim := func(run, switchID string) bool {
		t.Helper()
		return won(store.ReclaimLocalWorktreeSwitchLock(ctx, worktreeID, run, "session", switchID))
	}

	if !reclaim("run-1", "switch-1") || !reclaim("run-1", "switch-1") {
		t.Fatal("interrupted switch could not re-enter its own fence")
	}
	if reclaim("run-2", "switch-1") || reclaim("run-1", "switch-2") {
		t.Fatal("fence re-entered by a foreign switch or owner")
	}
}

func TestSwitchOverlayNeverDisplacesAWriter(t *testing.T) {
	t.Parallel()
	overlays := map[string]func(*state.Store, string, string) (bool, error){
		"claim": func(store *state.Store, run, switchID string) (bool, error) {
			return store.ClaimLocalWorktreeLock(ctx, worktreeID, run, "session", switchID)
		},
		"reclaim": func(store *state.Store, run, switchID string) (bool, error) {
			return store.ReclaimLocalWorktreeSwitchLock(ctx, worktreeID, run, "session", switchID)
		},
	}
	for name, overlay := range overlays {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			won := claimed(t)
			store := openWithWorktree(t)
			journal, err := store.ReserveAdmission(ctx, state.AdmissionJournal{ClaimID: "claim-1", WorktreeID: worktreeID, Selection: "s", Body: []byte(`{}`)})
			must(t, err)
			if won(overlay(store, "run-1", "switch-1")) {
				t.Fatal("overlaid a reserved but unbound admission")
			}
			must(t, store.BindAdmission(ctx, journal, "run-1", true, nil))
			if won(overlay(store, "run-2", "switch-1")) {
				t.Fatal("overlaid another Run's Writer Lock")
			}
			if !won(overlay(store, "run-1", "switch-1")) {
				t.Fatal("writer could not fence its own worktree")
			}

			must(t, store.ReleaseLocalWorktreeLock(ctx, worktreeID, "switch-1"))

			lock, held, err := store.WorktreeLockFor(ctx, worktreeID)
			must(t, err)
			if !held || lock.OwnerRunID != "run-1" || lock.ClaimID != "claim-1" || lock.State != "writer" {
				t.Fatalf("releasing the overlay did not restore the Writer Lock: held=%v %+v", held, lock)
			}
			if err := store.ReleaseLocalWorktreeLock(ctx, worktreeID, ""); !errors.Is(err, state.ErrWorktreeLockOwner) {
				t.Fatalf("switch release removed a writer reservation: err = %v", err)
			}
		})
	}
}

func TestSwitchSeedAttemptUpsertsBySwitch(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	absent, err := store.SwitchSeedAttempt(ctx, "switch-1")
	must(t, err)
	if absent != nil {
		t.Fatalf("unknown switch has an attempt: %+v", absent)
	}
	attempt := state.SwitchSeedAttempt{SwitchID: "switch-1", StagingDir: "/staging", TargetKind: "codex", LocalWorktreeID: worktreeID, State: "staging"}
	must(t, store.RecordSwitchSeedAttempt(ctx, attempt))
	attempt.State, attempt.SeededTargetSession, attempt.LocalWorktreeID = "installed", "session-2", ""
	must(t, store.RecordSwitchSeedAttempt(ctx, attempt))

	got, err := store.SwitchSeedAttempt(ctx, "switch-1")
	must(t, err)
	if got.State != "installed" || got.SeededTargetSession != "session-2" || got.LocalWorktreeID != worktreeID {
		t.Fatalf("attempt = %+v", got)
	}
}

func TestRelayRecoveryJournalIsReplaceableAndDeletable(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	expect := func(want string, wantFound bool) {
		t.Helper()
		payload, found, err := store.RelayRecoveryJournal(ctx, "transfer-1")
		must(t, err)
		if string(payload) != want || found != wantFound {
			t.Fatalf("journal = %q found=%v, want %q found=%v", payload, found, want, wantFound)
		}
	}

	expect("", false)
	must(t, store.SaveRelayRecoveryJournal(ctx, "transfer-1", []byte("one")))
	must(t, store.SaveRelayRecoveryJournal(ctx, "transfer-1", []byte("two")))
	expect("two", true)
	must(t, store.DeleteRelayRecoveryJournal(ctx, "transfer-1"))
	expect("", false)
}
