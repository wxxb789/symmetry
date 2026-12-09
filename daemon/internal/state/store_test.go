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
		InstanceID:    "0193ac10-1234-7abc-8def-0123456789ab",
		InstanceToken: "sym_inst_persisted",
		ExpiresAt:     time.Now().UTC().Add(90 * 24 * time.Hour),
		ControlURL:    "http://127.0.0.1:4000",
		InstanceKind:  "member",
		EnrolledAt:    time.Now().UTC(),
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
	if loaded.InstanceToken != enrollment.InstanceToken || loaded.InstanceKind != enrollment.InstanceKind {
		t.Fatalf("enrollment did not survive restart: %+v", loaded)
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
