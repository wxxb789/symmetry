package state

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestOpenBackfillsLegacyCommandReceiptTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, seedErr := db.Exec(`
CREATE TABLE command_receipts (
  run_id TEXT NOT NULL,
  command_seq INTEGER NOT NULL,
  command_id TEXT NOT NULL,
  state TEXT NOT NULL,
  applied_in_turn_id TEXT NOT NULL DEFAULT '',
  applied_at TEXT NOT NULL,
  PRIMARY KEY (run_id, command_seq)
);
INSERT INTO command_receipts VALUES ('run-1', 4, 'cmd-a', 'applied', 'turn-legacy', '2026-12-10T10:00:00Z');
`)
	closeErr := db.Close()
	if seedErr != nil || closeErr != nil {
		t.Fatalf("initialize legacy receipts: seed=%v close=%v", seedErr, closeErr)
	}

	ctx := context.Background()
	for _, want := range []string{"turn-legacy", "turn-current"} {
		store, err := Open(path)
		if err != nil {
			t.Fatalf("migrate legacy store: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		gotState, turnID, found, err := store.CommandReceiptDetail(ctx, "run-1", 4, "cmd-a")
		if err != nil || !found || gotState != "applied" || turnID != want {
			t.Fatalf("migrated receipt: state=%q turn_id=%q found=%v err=%v; want applied in %q", gotState, turnID, found, err, want)
		}
		if want == "turn-legacy" {
			if _, err := store.RecordCommandReceiptWithTurn(ctx, "run-1", 4, "cmd-a", "applied", "turn-current"); err != nil {
				t.Fatalf("record newer turn proof before reopening: %v", err)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkroomCursorIsMonotonic(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if err := store.SaveWorkroomCursor(ctx, "room-1", 5, 1); err != nil {
		t.Fatalf("save cursor: %v", err)
	}
	if err := store.SaveWorkroomCursor(ctx, "room-1", 3, 0); err != nil {
		t.Fatalf("save stale cursor: %v", err)
	}

	cursor, found, err := store.WorkroomCursor(ctx, "room-1")
	if err != nil || !found {
		t.Fatalf("load cursor: found=%v err=%v", found, err)
	}
	if cursor.AfterSeq != 5 || cursor.RedactionVersion != 1 {
		t.Fatalf("cursor = %+v", cursor)
	}
}

func TestCommandReceiptsBindIdentity(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	inserted, err := store.RecordCommandReceipt(ctx, "run-1", 4, "cmd-a", "applied")
	if err != nil || !inserted {
		t.Fatalf("record receipt: inserted=%v err=%v", inserted, err)
	}
	// Conflicting command_id at same (run_id, command_seq) is rejected (0 rows affected).
	inserted, err = store.RecordCommandReceipt(ctx, "run-1", 4, "cmd-b", "applied")
	if err != nil || inserted {
		t.Fatalf("conflicting receipt: inserted=%v err=%v", inserted, err)
	}

	matches, err := store.CommandReceiptMatches(ctx, "run-1", 4, "cmd-a")
	if err != nil || !matches {
		t.Fatalf("matching receipt: matches=%v err=%v", matches, err)
	}
	matches, err = store.CommandReceiptMatches(ctx, "run-1", 4, "cmd-b")
	if err != nil || matches {
		t.Fatalf("conflicting receipt: matches=%v err=%v", matches, err)
	}
}

func TestLocalWorktreeLockIsSingleOwner(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	claimed, err := store.ClaimLocalWorktreeLock(ctx, "wt-1", "run-1", "", "switch-a")
	if err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	claimed, err = store.ClaimLocalWorktreeLock(ctx, "wt-1", "run-2", "", "switch-b")
	if err != nil || claimed {
		t.Fatalf("second claim: claimed=%v err=%v", claimed, err)
	}
	// P1-09: Single-winner CAS: a concurrent second claim with the SAME switch-a MUST NOT win!
	claimed, err = store.ClaimLocalWorktreeLock(ctx, "wt-1", "run-1", "", "switch-a")
	if err != nil || claimed {
		t.Fatalf("duplicate concurrent switch claim should lose CAS: claimed=%v err=%v", claimed, err)
	}

	// Foreign switch release must fail closed with ErrWorktreeLockOwner (P1-09).
	if err := store.ReleaseLocalWorktreeLock(ctx, "wt-1", "switch-b"); err == nil {
		t.Fatal("foreign release succeeded; expected ErrWorktreeLockOwner")
	}
	lock, err := store.LocalWorktreeLock(ctx, "wt-1")
	if err != nil || lock == nil || lock.OwnerRunID != "run-1" {
		t.Fatalf("lock after foreign release = %+v err=%v", lock, err)
	}

	if err := store.ReleaseLocalWorktreeLock(ctx, "wt-1", "switch-a"); err != nil {
		t.Fatalf("release: %v", err)
	}
	lock, err = store.LocalWorktreeLock(ctx, "wt-1")
	if err != nil || lock != nil {
		t.Fatalf("lock after release = %+v err=%v", lock, err)
	}
}

func TestSwitchSeedAttemptRoundTrip(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if err := store.RecordSwitchSeedAttempt(ctx, SwitchSeedAttempt{
		SwitchID:   "switch-1",
		StagingDir: "/tmp/switch-1",
		TargetKind: "codex",
		State:      "staging",
	}); err != nil {
		t.Fatalf("record attempt: %v", err)
	}

	if err := store.RecordSwitchSeedAttempt(ctx, SwitchSeedAttempt{
		SwitchID:            "switch-1",
		StagingDir:          "/tmp/switch-1",
		TargetKind:          "codex",
		SeededTargetSession: "session-1",
		State:               "installed",
	}); err != nil {
		t.Fatalf("update attempt: %v", err)
	}

	attempt, err := store.SwitchSeedAttempt(ctx, "switch-1")
	if err != nil || attempt == nil {
		t.Fatalf("load attempt: %v", err)
	}
	if attempt.State != "installed" || attempt.SeededTargetSession != "session-1" {
		t.Fatalf("attempt = %+v", attempt)
	}
}

func TestRelayRecoveryJournalIsDurableAndReplaceable(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if _, found, err := store.RelayRecoveryJournal(ctx, "transfer-1"); err != nil || found {
		t.Fatalf("expected no journal before save, found=%v err=%v", found, err)
	}

	if err := store.SaveRelayRecoveryJournal(ctx, "transfer-1", []byte(`{"state":"staged"}`)); err != nil {
		t.Fatalf("save journal: %v", err)
	}
	payload, found, err := store.RelayRecoveryJournal(ctx, "transfer-1")
	if err != nil || !found || string(payload) != `{"state":"staged"}` {
		t.Fatalf("load journal: payload=%q found=%v err=%v", payload, found, err)
	}

	if err := store.SaveRelayRecoveryJournal(ctx, "transfer-1", []byte(`{"state":"rolled_back"}`)); err != nil {
		t.Fatalf("replace journal: %v", err)
	}
	if payload, _, err = store.RelayRecoveryJournal(ctx, "transfer-1"); err != nil || string(payload) != `{"state":"rolled_back"}` {
		t.Fatalf("expected replaced payload, got %q err=%v", payload, err)
	}

	if err := store.DeleteRelayRecoveryJournal(ctx, "transfer-1"); err != nil {
		t.Fatalf("delete journal: %v", err)
	}
	if _, found, err = store.RelayRecoveryJournal(ctx, "transfer-1"); err != nil || found {
		t.Fatalf("expected journal cleared, found=%v err=%v", found, err)
	}
}
