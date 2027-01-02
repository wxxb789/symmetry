package state_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestWorkroomCursorNeverMovesBackwards(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	saves := map[string]func(room string, seq, redaction int64) error{
		"cursor": func(room string, seq, redaction int64) error {
			return store.SaveWorkroomCursor(ctx, room, seq, redaction)
		},
		"cursor with tombstones": func(room string, seq, redaction int64) error {
			return store.SaveWorkroomCursorWithTombstones(ctx, room, seq, redaction, nil)
		},
	}
	for name, save := range saves {
		for _, stale := range []struct{ seq, redaction, wantSeq, wantRedaction int64 }{
			{3, 1, 5, 2},
			{6, 1, 6, 2},
			{5, 1, 5, 2},
		} {
			room := fmt.Sprintf("%s-%d", name, stale.seq)
			must(t, save(room, 5, 2))
			must(t, save(room, stale.seq, stale.redaction))
			cursor, found, err := store.WorkroomCursor(ctx, room)
			must(t, err)
			if !found || cursor.AfterSeq != stale.wantSeq || cursor.RedactionVersion != stale.wantRedaction {
				t.Errorf("%s: save(%d, %d) over (5, 2) gave (%d, %d)", name, stale.seq, stale.redaction, cursor.AfterSeq, cursor.RedactionVersion)
			}
		}
	}
}

func TestCommandReceiptBindsOneCommandAndKeepsItsTurn(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	store := statetest.OpenAt(t, path)
	record := func(commandID, commandState, turnID string) bool {
		t.Helper()
		recorded, err := store.RecordCommandReceiptWithTurn(ctx, "run-1", 4, commandID, commandState, turnID)
		must(t, err)
		return recorded
	}

	record("command-a", "admitted", "turn-1")
	record("command-a", "applied", "turn-2")
	record("command-a", "applied", "")
	if record("command-b", "rejected", "turn-3") {
		t.Fatal("a second command was recorded at the same sequence")
	}
	must(t, store.Close())
	reopened := statetest.OpenAt(t, path)

	commandState, turnID, found, err := reopened.CommandReceiptDetail(ctx, "run-1", 4, "command-a")
	must(t, err)
	if !found || commandState != "applied" || turnID != "turn-2" {
		t.Fatalf("receipt = %q %q found=%v", commandState, turnID, found)
	}
	if _, _, _, err := reopened.CommandReceiptDetail(ctx, "run-1", 4, "command-b"); err == nil {
		t.Fatal("lookup of a conflicting command id did not fail")
	}
}
