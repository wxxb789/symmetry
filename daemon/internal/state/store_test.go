package state

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "symmetry", "v2", "state.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func TestWALModeAndEnrollmentPersistence(t *testing.T) {
	store, path := openStore(t)
	ctx := context.Background()

	mode, err := store.JournalMode(ctx)
	if err != nil {
		t.Fatalf("journal mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("expected WAL journal mode, got %q", mode)
	}

	enrollment := Enrollment{
		InstanceID:   "0193ac10-1234-7abc-8def-0123456789ab",
		SecretRef:    "symmetryd/abc123",
		TokenSHA256:  []byte{1, 2, 3},
		ExpiresAt:    time.Now().UTC().Add(90 * 24 * time.Hour),
		ControlURL:   "http://127.0.0.1:4000",
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}
	if err := store.SaveEnrollment(ctx, enrollment); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	loaded, err := reopened.Enrollment(ctx)
	if err != nil || loaded == nil {
		t.Fatalf("load enrollment: %v %v", loaded, err)
	}
	if loaded.SecretRef != enrollment.SecretRef || loaded.InstanceKind != enrollment.InstanceKind {
		t.Fatalf("enrollment did not survive restart: %+v", loaded)
	}
	if string(loaded.TokenSHA256) != string(enrollment.TokenSHA256) {
		t.Fatalf("token digest did not survive restart: %+v", loaded)
	}
}

func TestOutboxReplayIsIdempotent(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.EnqueueOutbox(ctx, "effect-1", "terminal", []byte(`{"state":"succeeded"}`)); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := store.EnqueueOutbox(ctx, "effect-1", "terminal", []byte(`{"state":"succeeded"}`)); err != nil {
		t.Fatalf("duplicate enqueue: %v", err)
	}

	pending, err := store.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected one pending effect, got %d", len(pending))
	}

	if err := store.RecordDeliveryAttempt(ctx, "effect-1"); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if err := store.AckOutbox(ctx, "effect-1"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if err := store.AckOutbox(ctx, "effect-1"); err != nil {
		t.Fatalf("duplicate ack: %v", err)
	}

	pending, err = store.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatalf("pending after ack: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected no pending effects, got %d", len(pending))
	}
}

func TestOutboxConflictingIdentityIsRejected(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.EnqueueOutbox(ctx, "effect-conflict", "terminal", []byte(`{"state":"succeeded"}`)); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	if err := store.EnqueueOutbox(ctx, "effect-conflict", "other", []byte(`{"state":"succeeded"}`)); !errors.Is(err, ErrOutboxConflict) {
		t.Fatalf("expected kind conflict, got %v", err)
	}
	if err := store.EnqueueOutbox(ctx, "effect-conflict", "terminal", []byte(`{"state":"failed"}`)); !errors.Is(err, ErrOutboxConflict) {
		t.Fatalf("expected payload conflict, got %v", err)
	}
}

func TestCheckpointReportsFramesAndBusyReaders(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.EnqueueOutbox(ctx, "effect-seed", "noop", []byte(`{}`)); err != nil {
		t.Fatalf("seed enqueue: %v", err)
	}

	// Pin a read transaction on the read pool BEFORE appending new WAL frames.
	readTx, err := store.readDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin read tx: %v", err)
	}
	var pinnedCount int
	if err := readTx.QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox`).Scan(&pinnedCount); err != nil {
		_ = readTx.Rollback()
		t.Fatalf("pin reader snapshot: %v", err)
	}

	for index := range 16 {
		if err := store.EnqueueOutbox(ctx, fmt.Sprintf("effect-checkpoint-%d", index), "noop", make([]byte, 512)); err != nil {
			_ = readTx.Rollback()
			t.Fatalf("enqueue: %v", err)
		}
	}

	result, err := store.Checkpoint(ctx)
	if !errors.Is(err, ErrCheckpointBusy) {
		_ = readTx.Rollback()
		t.Fatalf("expected ErrCheckpointBusy while reader pins WAL, got result=%+v err=%v", result, err)
	}

	// Release the pinned reader; a follow-up checkpoint must drain cleanly.
	if err := readTx.Rollback(); err != nil {
		t.Fatalf("release reader: %v", err)
	}
	result, err = store.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("checkpoint after reader release: %v", err)
	}
	if result.Busy != 0 || (result.LogFrames > 0 && result.Checkpoints < result.LogFrames) {
		t.Fatalf("expected a clean checkpoint after releasing reader, got %+v", result)
	}
}

func TestDiskFullIsSurfaced(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if _, err := store.writeDB.ExecContext(ctx, `PRAGMA journal_mode=DELETE`); err != nil {
		t.Fatalf("journal mode: %v", err)
	}
	if _, err := store.writeDB.ExecContext(ctx, `PRAGMA max_page_count=2`); err != nil {
		t.Fatalf("limit pages: %v", err)
	}

	large := make([]byte, 8192)
	err := store.EnqueueOutbox(ctx, "effect-full", "terminal", large)
	if !errors.Is(err, ErrDiskFull) {
		t.Fatalf("expected SQLITE_FULL classification, got %v", err)
	}

	err = store.StoreRecoveryReceipt(ctx, "run-full", "trans-full", large)
	if !errors.Is(err, ErrDiskFull) {
		t.Fatalf("expected SQLITE_FULL classification on StoreRecoveryReceipt, got %v", err)
	}
}

func TestLegacyPlaintextEnrollmentIsDroppedOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	store, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := store.writeDB.Exec(`
ALTER TABLE enrollment RENAME TO enrollment_new;
CREATE TABLE enrollment (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  instance_id TEXT NOT NULL,
  instance_token TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  control_url TEXT NOT NULL,
  instance_kind TEXT NOT NULL,
  enrolled_at TEXT NOT NULL
);
DROP TABLE enrollment_new;
INSERT INTO enrollment (id, instance_id, instance_token, expires_at, control_url, instance_kind, enrolled_at)
VALUES (1, 'legacy-instance', 'sym_inst_legacy_plaintext', '2030-01-01T00:00:00Z', 'http://127.0.0.1:4000', 'member', '2026-01-01T00:00:00Z');
`); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	columns, err := reopened.enrollmentColumns(context.Background())
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	if _, legacy := columns["instance_token"]; legacy {
		t.Fatal("legacy plaintext column survived the schema rebuild")
	}

	enrollment, err := reopened.Enrollment(context.Background())
	if err != nil || enrollment == nil {
		t.Fatalf("enrollment: %+v %v", enrollment, err)
	}
	if enrollment.SecretRef != "" || len(enrollment.TokenSHA256) != 0 {
		t.Fatalf("rebuilt enrollment must not keep a plaintext credential: %+v", enrollment)
	}

	// Scrub marker must be cleared once VACUUM + verified TRUNCATE succeeded.
	pendingScrub, err := reopened.metaFlag(context.Background(), "legacy_scrub_required")
	if err != nil || pendingScrub {
		t.Fatalf("expected legacy_scrub_required cleared after clean scrub, got %v err=%v", pendingScrub, err)
	}
}

func TestLegacyScrubMarkerRetriesOnReopenAfterInterruptedScrub(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Simulate an interrupted migration where column was dropped but legacy_scrub_required remained set.
	if _, err := store.writeDB.Exec(`INSERT INTO meta (key, value) VALUES ('legacy_scrub_required', '1') ON CONFLICT (key) DO UPDATE SET value = '1'`); err != nil {
		t.Fatalf("set scrub marker: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen to retry scrub: %v", err)
	}
	defer reopened.Close()

	pendingScrub, err := reopened.metaFlag(context.Background(), "legacy_scrub_required")
	if err != nil || pendingScrub {
		t.Fatalf("expected reopen to finish scrub and clear marker, got %v err=%v", pendingScrub, err)
	}
}

func TestRecoveryReceiptIsIdempotentAndConflictAware(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	body := []byte(`{"claim_id":"0193ad0a-1234-7abc-8def-0123456789ab","generation":1}`)
	if err := store.StoreRecoveryReceipt(ctx, "run-1", "transition-1", body); err != nil {
		t.Fatalf("store receipt: %v", err)
	}
	if err := store.StoreRecoveryReceipt(ctx, "run-1", "transition-1", body); err != nil {
		t.Fatalf("replay receipt: %v", err)
	}
	if err := store.StoreRecoveryReceipt(ctx, "run-1", "transition-1", []byte(`{"generation":2}`)); !errors.Is(err, ErrReceiptConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}

	loaded, err := store.RecoveryReceipt(ctx, "run-1", "transition-1")
	if err != nil || string(loaded) != string(body) {
		t.Fatalf("load receipt: %q %v", loaded, err)
	}
}

func TestCursorPersistence(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if _, found, err := store.Cursor(ctx, "collector"); err != nil || found {
		t.Fatalf("unexpected cursor: found=%v err=%v", found, err)
	}
	if err := store.SetCursor(ctx, "collector", "1024"); err != nil {
		t.Fatalf("set cursor: %v", err)
	}
	value, found, err := store.Cursor(ctx, "collector")
	if err != nil || !found || value != "1024" {
		t.Fatalf("cursor mismatch: %q %v %v", value, found, err)
	}
}

func TestConcurrentWritersSerialize(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	var wait sync.WaitGroup
	errs := make(chan error, 16)
	for worker := range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for sequence := range 4 {
				id := fmt.Sprintf("effect-%d-%d", worker, sequence)
				if err := store.EnqueueOutbox(ctx, id, "noop", []byte(`{}`)); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write: %v", err)
	}

	pending, err := store.PendingOutbox(ctx, 100)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 32 {
		t.Fatalf("expected 32 effects, got %d", len(pending))
	}
}
