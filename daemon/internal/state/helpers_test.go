package state_test

import (
	"context"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

var ctx = context.Background()

const (
	worktreeID = "worktree-1"
	controlURL = "https://control.example"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// worktree is a registry row whose physical identity derives from its id; no
// Git repository is needed to exercise the store.
func worktree(id string) state.Worktree {
	return state.Worktree{
		WorktreeID:   id,
		GitDirFSID:   "git-dir:" + id,
		ToplevelFSID: "toplevel:" + id,
		Toplevel:     "/work/" + id,
		GitDir:       "/work/" + id + "/.git",
	}
}

// openWithWorktree returns a fresh store with worktreeID registered.
func openWithWorktree(t testing.TB) *state.Store {
	t.Helper()
	store := statetest.Open(t)
	must(t, store.RegisterWorktree(ctx, worktree(worktreeID)))
	return store
}

// admit binds runID as the writer of worktreeID under claimID.
func admit(t testing.TB, store *state.Store, claimID, runID string) state.AdmissionJournal {
	t.Helper()
	return statetest.AdmitWriter(t, store, state.AdmissionJournal{ClaimID: claimID, WorktreeID: worktreeID}, runID)
}

// stopOf is the complete OS stop proof of one admitted writer.
func stopOf(admission state.AdmissionJournal) state.WorktreeRelease {
	return state.WorktreeRelease{
		WorktreeID:  admission.WorktreeID,
		OwnerRunID:  admission.RunID,
		ClaimID:     admission.ClaimID,
		OSMechanism: "windows_job_object",
		Pid:         4242,
	}
}

// launchAndStop takes an admitted writer through launch to a journaled stop.
func launchAndStop(t testing.TB, store *state.Store, admission state.AdmissionJournal) state.WorktreeRelease {
	t.Helper()
	must(t, store.SetWriterLaunch(ctx, admission.WorktreeID, admission.RunID, admission.ClaimID, true))
	release := stopOf(admission)
	must(t, store.RecordWriterStop(ctx, release))
	return release
}

// lockOwner returns the Run holding the Writer Lock, or "free".
func lockOwner(t testing.TB, store *state.Store) string {
	t.Helper()
	lock, held, err := store.WorktreeLockFor(ctx, worktreeID)
	must(t, err)
	if !held {
		return "free"
	}
	return lock.OwnerRunID
}

func pendingIDs(t testing.TB, store *state.Store) []string {
	t.Helper()
	items, err := store.PendingOutboxAfter(ctx, 0, 1000)
	must(t, err)
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}
