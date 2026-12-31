package state_test

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func TestWorktreeRegistryKeepsOneRowPerPhysicalWorktree(t *testing.T) {
	t.Parallel()
	store := openWithWorktree(t)

	refreshed := worktree(worktreeID)
	refreshed.Toplevel = "/moved"
	must(t, store.RegisterWorktree(ctx, refreshed))

	alias := worktree(worktreeID)
	alias.WorktreeID = "alias"
	if err := store.RegisterWorktree(ctx, alias); err == nil {
		t.Fatal("one physical worktree registered under two ids")
	}
	for name, strip := range map[string]func(*state.Worktree){
		"id":             func(w *state.Worktree) { w.WorktreeID = "" },
		"git dir id":     func(w *state.Worktree) { w.GitDirFSID = "" },
		"toplevel fs id": func(w *state.Worktree) { w.ToplevelFSID = "" },
	} {
		incomplete := worktree("incomplete")
		strip(&incomplete)
		if err := store.RegisterWorktree(ctx, incomplete); err == nil {
			t.Fatalf("registration without %s was accepted", name)
		}
	}

	got, err := store.Worktrees(ctx)
	must(t, err)
	if len(got) != 1 || got[0].WorktreeID != worktreeID || got[0].Toplevel != "/moved" {
		t.Fatalf("registry = %+v", got)
	}
}
