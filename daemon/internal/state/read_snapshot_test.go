package state

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/testkit"
)

// A scoped read verifies the scope and reads its rows in one snapshot, so an
// enrollment switched in between cannot leak the replacement's rows.
func TestScopedReadSeesOneSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	open := func() *Store {
		store, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	enroll := func(store *Store, url, worktreeID string) {
		if err := store.SaveEnrollment(ctx, Enrollment{InstanceID: "instance", ControlURL: url, TokenSHA256: []byte{}, ExpiresAt: time.Now(), EnrolledAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterWorktree(ctx, Worktree{WorktreeID: worktreeID, GitDirFSID: worktreeID, ToplevelFSID: worktreeID}); err != nil {
			t.Fatal(err)
		}
	}
	reader, writer := open(), open()
	enroll(reader, "https://first.example", "first")

	tx, err := reader.beginScopedRead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	enroll(writer, "https://second.example", "second")

	var seen string
	if err := tx.QueryRowContext(ctx, `SELECT group_concat(worktree_id) FROM local_worktrees`).Scan(&seen); err != nil {
		t.Fatal(err)
	}
	if seen != "first" {
		t.Fatalf("scoped read saw %q after the switch", seen)
	}
}
