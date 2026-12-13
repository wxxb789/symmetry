package state

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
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
	store.SetOutboxScrubber(func(payload []byte) ([]byte, error) { return payload, nil })
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func TestEnqueueOutboxFailsClosedWithoutScrubber(t *testing.T) {
	path := filepath.Join(t.TempDir(), "symmetry", "v2", "unbounded.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	err = store.EnqueueOutbox(context.Background(), "raw-effect", "terminal", []byte(`{"password":"secret"}`))
	if !errors.Is(err, ErrOutboxScrubberRequired) {
		t.Fatalf("bare store EnqueueOutbox = %v, want ErrOutboxScrubberRequired", err)
	}
	pending, err := store.PendingOutbox(context.Background(), 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("bare store persisted unscrubbed row: %+v err=%v", pending, err)
	}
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
	var busyTimeout, synchronous, foreignKeys int
	if err := store.writeDB.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d err=%v", busyTimeout, err)
	}
	if err := store.writeDB.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil || synchronous != 2 {
		t.Fatalf("synchronous = %d err=%v", synchronous, err)
	}
	if err := store.writeDB.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d err=%v", foreignKeys, err)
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

func TestOutboxReadsClassifySQLiteFullErrors(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.EnqueueOutbox(ctx, "e1", "terminal", make([]byte, 8192)); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}

	// Obtain a genuine *sqlite.Error with SQLITE_FULL (code 13) from the real SQLite driver,
	// then inject it at the database/sql query and rows-iteration boundaries of `store.readDB`
	// so PendingOutbox, PendingOutboxAfter, and PendingOutboxCount are each witnessed classifying
	// SQLITE_FULL as ErrDiskFull.
	tinyPath := filepath.Join(t.TempDir(), "tiny.db")
	tinyDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(tinyPath))
	if err != nil {
		t.Fatalf("open tiny db: %v", err)
	}
	defer tinyDB.Close()
	if _, err := tinyDB.ExecContext(ctx, `PRAGMA page_size=512; CREATE TABLE x(b BLOB); PRAGMA max_page_count=2;`); err != nil {
		t.Fatalf("setup tiny db: %v", err)
	}
	_, realFullErr := tinyDB.ExecContext(ctx, `INSERT INTO x VALUES (zeroblob(8192))`)
	if realFullErr == nil {
		t.Fatal("expected SQLITE_FULL driver error")
	}

	origReadDB := store.readDB
	defer func() { store.readDB = origReadDB }()

	// 1. Query-time SQLITE_FULL on PendingOutbox, PendingOutboxAfter, and PendingOutboxCount.
	queryFailDB := sql.OpenDB(&failingQueryConnector{queryErr: realFullErr})
	defer queryFailDB.Close()
	store.readDB = queryFailDB

	if _, err := store.PendingOutbox(ctx, 10); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("PendingOutbox query SQLITE_FULL must classify as ErrDiskFull, got %v", err)
	}
	if _, err := store.PendingOutboxAfter(ctx, time.Time{}, "", 10); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("PendingOutboxAfter query SQLITE_FULL must classify as ErrDiskFull, got %v", err)
	}
	if _, err := store.PendingOutboxCount(ctx); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("PendingOutboxCount query SQLITE_FULL must classify as ErrDiskFull, got %v", err)
	}

	// 2. Rows-iteration SQLITE_FULL on PendingOutbox and PendingOutboxAfter (`rows.Err()`).
	iterFailDB := sql.OpenDB(&failingQueryConnector{rowsErr: realFullErr})
	defer iterFailDB.Close()
	store.readDB = iterFailDB

	if _, err := store.PendingOutbox(ctx, 10); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("PendingOutbox rows.Err SQLITE_FULL must classify as ErrDiskFull, got %v", err)
	}
	if _, err := store.PendingOutboxAfter(ctx, time.Time{}, "", 10); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("PendingOutboxAfter rows.Err SQLITE_FULL must classify as ErrDiskFull, got %v", err)
	}
}

type failingQueryConnector struct {
	queryErr error
	rowsErr  error
}

func (c *failingQueryConnector) Connect(context.Context) (driver.Conn, error) {
	return &failingQueryConn{queryErr: c.queryErr, rowsErr: c.rowsErr}, nil
}

func (c *failingQueryConnector) Driver() driver.Driver { return nil }

type failingQueryConn struct {
	queryErr error
	rowsErr  error
}

func (c *failingQueryConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *failingQueryConn) Close() error                        { return nil }
func (c *failingQueryConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *failingQueryConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	return &failingRows{err: c.rowsErr}, nil
}

type failingRows struct{ err error }

func (r *failingRows) Columns() []string {
	return []string{"id", "kind", "payload", "created_at", "attempts"}
}
func (r *failingRows) Close() error              { return nil }
func (r *failingRows) Next([]driver.Value) error { return r.err }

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

func TestLegacyPartialRebuildAndAmbiguousV2FilesAreRecoveredAndScrubbed(t *testing.T) {
	const sentinel = "sym_inst_partial_rebuild_plaintext_secret_999"
	path := filepath.Join(t.TempDir(), "partial.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Case 1: simulate a crash mid-rebuild that left `enrollment_legacy` with plaintext + empty `enrollment`.
	if _, err := store.writeDB.Exec(`
CREATE TABLE enrollment_legacy (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  instance_id TEXT NOT NULL,
  instance_token TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  control_url TEXT NOT NULL,
  instance_kind TEXT NOT NULL,
  enrolled_at TEXT NOT NULL
);
INSERT INTO enrollment_legacy (id, instance_id, instance_token, expires_at, control_url, instance_kind, enrolled_at)
VALUES (1, 'partial-inst', '` + sentinel + `', '2030-01-01T00:00:00Z', 'https://control.example', 'automation', '2026-01-01T00:00:00Z');
UPDATE meta SET value = '2' WHERE key = 'schema_version';
`); err != nil {
		t.Fatalf("seed partial rebuild: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen partial rebuild: %v", err)
	}
	enrolled, err := reopened.Enrollment(context.Background())
	if err != nil || enrolled == nil {
		t.Fatalf("enrollment lost during partial-rebuild recovery: %+v %v", enrolled, err)
	}
	if enrolled.InstanceID != "partial-inst" || enrolled.InstanceKind != "automation" || enrolled.ControlURL != "https://control.example" {
		t.Fatalf("recovered enrollment metadata mismatch: %+v", enrolled)
	}
	legacyExists, err := reopened.tableExists(context.Background(), "enrollment_legacy")
	if err != nil || legacyExists {
		t.Fatalf("enrollment_legacy must be removed on recovery: exists=%v err=%v", legacyExists, err)
	}
	ver, err := reopened.metaValue(context.Background(), "schema_version")
	if err != nil || ver != "3" {
		t.Fatalf("expected schema_version 3 after verified scrub, got %q err=%v", ver, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close recovered: %v", err)
	}

	rawDB, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read db file: %v", err)
	}
	if bytes.Contains(rawDB, []byte(sentinel)) {
		t.Fatal("plaintext legacy bearer bytes survived partial-rebuild scrub in database file")
	}

	// Case 2: simulate an ambiguous Round 3 v2 file (new table, schema_version='2', no marker,
	// residual plaintext bytes on free pages) and prove reopening upgrades to v3 and scrubs free pages.
	const v2Sentinel = "sym_inst_ambiguous_v2_freepage_secret_888"
	v2Path := filepath.Join(t.TempDir(), "ambiguous-v2.db")
	v2Store, err := Open(v2Path)
	if err != nil {
		t.Fatalf("open v2: %v", err)
	}
	if _, err := v2Store.writeDB.Exec(`
INSERT INTO cursors (name, value, updated_at) VALUES ('tmp_secret', '` + v2Sentinel + `', '2026-01-01T00:00:00Z');
DELETE FROM cursors WHERE name = 'tmp_secret';
DELETE FROM meta WHERE key = 'legacy_scrub_required';
UPDATE meta SET value = '2' WHERE key = 'schema_version';
`); err != nil {
		t.Fatalf("seed ambiguous v2: %v", err)
	}
	if err := v2Store.Close(); err != nil {
		t.Fatalf("close v2: %v", err)
	}

	upgraded, err := Open(v2Path)
	if err != nil {
		t.Fatalf("reopen ambiguous v2: %v", err)
	}
	ver, err = upgraded.metaValue(context.Background(), "schema_version")
	if err != nil || ver != "3" {
		t.Fatalf("expected schema_version 3 after v2 scrub, got %q err=%v", ver, err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatalf("close upgraded: %v", err)
	}
	rawV2, err := os.ReadFile(v2Path)
	if err != nil {
		t.Fatalf("read v2 file: %v", err)
	}
	if bytes.Contains(rawV2, []byte(v2Sentinel)) {
		t.Fatal("residual plaintext bytes survived ambiguous v2 -> v3 scrub")
	}

	// Case 3: populated valid modern keychain-backed enrollment + leftover `enrollment_legacy`.
	// Reopening MUST preserve the valid modern row (secret_ref and token_sha256) while dropping
	// and scrubbing `enrollment_legacy`.
	const leftoverSentinel = "sym_inst_leftover_legacy_secret_777"
	modernPath := filepath.Join(t.TempDir(), "modern-with-legacy.db")
	modernStore, err := Open(modernPath)
	if err != nil {
		t.Fatalf("open modern-with-legacy: %v", err)
	}
	modernWant := Enrollment{
		InstanceID:   "modern-inst-99",
		SecretRef:    "keychain://symmetry/modern-inst-99",
		TokenSHA256:  []byte("0123456789abcdef0123456789abcdef"),
		ExpiresAt:    time.Date(2031, 5, 1, 0, 0, 0, 0, time.UTC),
		ControlURL:   "https://control.modern.example",
		InstanceKind: "member",
		EnrolledAt:   time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := modernStore.SaveEnrollment(context.Background(), modernWant); err != nil {
		t.Fatalf("save modern enrollment: %v", err)
	}
	if _, err := modernStore.writeDB.Exec(`
CREATE TABLE enrollment_legacy (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  instance_id TEXT NOT NULL,
  instance_token TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  control_url TEXT NOT NULL,
  instance_kind TEXT NOT NULL,
  enrolled_at TEXT NOT NULL
);
INSERT INTO enrollment_legacy (id, instance_id, instance_token, expires_at, control_url, instance_kind, enrolled_at)
VALUES (1, 'old-inst-1', '` + leftoverSentinel + `', '2027-01-01T00:00:00Z', 'https://old.example', 'automation', '2025-01-01T00:00:00Z');
`); err != nil {
		t.Fatalf("seed leftover legacy table: %v", err)
	}
	if err := modernStore.Close(); err != nil {
		t.Fatalf("close modern-with-legacy: %v", err)
	}

	reopenedModern, err := Open(modernPath)
	if err != nil {
		t.Fatalf("reopen modern-with-legacy: %v", err)
	}
	gotModern, err := reopenedModern.Enrollment(context.Background())
	if err != nil || gotModern == nil {
		t.Fatalf("valid modern enrollment lost during leftover legacy repair: %+v %v", gotModern, err)
	}
	if gotModern.InstanceID != modernWant.InstanceID ||
		gotModern.SecretRef != modernWant.SecretRef ||
		!bytes.Equal(gotModern.TokenSHA256, modernWant.TokenSHA256) ||
		gotModern.ControlURL != modernWant.ControlURL ||
		gotModern.InstanceKind != modernWant.InstanceKind {
		t.Fatalf("valid modern enrollment altered during repair: got=%+v want=%+v", gotModern, modernWant)
	}
	legacyStillThere, err := reopenedModern.tableExists(context.Background(), "enrollment_legacy")
	if err != nil || legacyStillThere {
		t.Fatalf("leftover enrollment_legacy survived repair: exists=%v err=%v", legacyStillThere, err)
	}
	if err := reopenedModern.Close(); err != nil {
		t.Fatalf("close reopened modern: %v", err)
	}
	rawModern, err := os.ReadFile(modernPath)
	if err != nil {
		t.Fatalf("read modern db file: %v", err)
	}
	if bytes.Contains(rawModern, []byte(leftoverSentinel)) {
		t.Fatal("leftover legacy plaintext secret survived scrub")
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

func TestMetaValuePersistence(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if _, found, err := store.MetaValue(ctx, "runtime_toggle"); err != nil || found {
		t.Fatalf("unexpected meta: found=%v err=%v", found, err)
	}
	if err := store.SetMetaValue(ctx, "runtime_toggle", "1024"); err != nil {
		t.Fatalf("set meta: %v", err)
	}
	value, found, err := store.MetaValue(ctx, "runtime_toggle")
	if err != nil || !found || value != "1024" {
		t.Fatalf("meta mismatch: %q %v %v", value, found, err)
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
