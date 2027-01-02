// Package state owns the daemon's single-writer SQLite WAL store.
package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
	"modernc.org/sqlite"
)

// ErrReceiptConflict reports a differing body for an already journaled receipt.
var ErrReceiptConflict = errors.New("receipt body conflicts with the journaled body")

// ErrOutboxConflict reports a reused effect id with a different kind or payload.
var ErrOutboxConflict = errors.New("outbox id was reused for a different effect")

// ErrDiskFull reports SQLITE_FULL: the daemon must pause writes and surface the condition.
var ErrDiskFull = errors.New("sqlite database is full")

// ErrCheckpointBusy reports that a WAL checkpoint could not drain every frame yet.
var ErrCheckpointBusy = errors.New("wal checkpoint is blocked by active readers")

// ErrEnrollmentScopeMismatch reports that a runtime tried to read or write
// enrollment-scoped state after the active enrollment was switched.
var ErrEnrollmentScopeMismatch = errors.New("state: enrollment scope no longer matches active enrollment")

// ErrOutboxScrubberRequired reports an attempt to scrub or persist outbox bytes
// without a mandatory scrubbing boundary attached to the store.
var ErrOutboxScrubberRequired = errors.New("state: outbox scrubber boundary is required")

// OutboxScrubber transforms a raw outbox payload before SQLite persistence.
type OutboxScrubber func(payload []byte) ([]byte, error)

// Enrollment is the durable instance identity used after daemon restarts.
type Enrollment struct {
	InstanceID   string
	SecretRef    string
	TokenSHA256  []byte
	ExpiresAt    time.Time
	ControlURL   string
	InstanceKind string
	EnrolledAt   time.Time
}

// Scope is the enrollment namespace every cached harness and worktree row
// belongs to. A different Control URL or instance identity is a different
// namespace, so a replacement enrollment can never inherit the previous one's
// bundle, approvals, provenance, proposals, or worktrees.
func (enrollment Enrollment) Scope() string {
	return EnrollmentScope(enrollment.ControlURL, enrollment.InstanceID)
}

// EnrollmentScope derives the stable namespace for one Control/instance pair.
func EnrollmentScope(controlURL, instanceID string) string {
	digest := sha256.Sum256([]byte(strings.TrimRight(controlURL, "/") + "\x00" + instanceID))
	return hex.EncodeToString(digest[:16])
}

// CheckpointResult is SQLite's `wal_checkpoint` result: `busy` is 1 when readers
// prevented a full checkpoint.
type CheckpointResult struct {
	Busy        int
	LogFrames   int
	Checkpoints int
}

// OutboxItem is one durable pending external effect.
type OutboxItem struct {
	Seq       int64
	ID        string
	Kind      string
	Payload   []byte
	CreatedAt time.Time
	Attempts  int
}

// Store serializes all writes through one connection and allows WAL readers.
type Store struct {
	path           string
	writeDB        *sql.DB
	readDB         *sql.DB
	writeMu        sync.Mutex
	closed         sync.Once
	boundScope     string
	outboxScrubber OutboxScrubber
}

// SetOutboxScrubber binds the one scrubber of outbox payloads to this store.
// Every outbox insertion fails closed until it is bound.
func (s *Store) SetOutboxScrubber(fn OutboxScrubber) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.outboxScrubber = fn
}

// ScrubOutbox returns the bytes of payload that may be journaled and sent.
// Callers scrub once and pass the result to an EnqueuePreScrubbed method, so
// the journaled bytes are the sent bytes.
func (s *Store) ScrubOutbox(payload []byte) ([]byte, error) {
	s.writeMu.Lock()
	scrub := s.outboxScrubber
	s.writeMu.Unlock()
	if scrub == nil {
		return nil, ErrOutboxScrubberRequired
	}
	return scrub(payload)
}

// Open creates or opens the state database. It first refuses a state directory
// another local user could tamper with (config.EnsurePrivateStateDir), creating
// a missing one owner-only, and Path reports the absolute path it judged. A
// database with another schema fails closed with ErrSchemaMismatch before any
// table or row is changed.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("state path is required")
	}
	// The guard and SQLite must see one path. Abs drops ".." lexically, while the
	// kernel resolves it after following symlinks, which can lead elsewhere.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve state database path: %w", err)
	}
	if err := config.EnsurePrivateStateDir(path); err != nil {
		return nil, err
	}

	dsn := sqlitecfg.DSN(path)

	writeDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	writeDB.SetMaxOpenConns(1)

	readDB, err := sql.Open("sqlite", sqlitecfg.ReadDSN(path))
	if err != nil {
		_ = writeDB.Close()
		return nil, err
	}
	readDB.SetMaxOpenConns(4)

	store := &Store{path: path, writeDB: writeDB, readDB: readDB}
	if err := retryBusy(func() error { return store.applySchema(context.Background()) }); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// retryBusy repeats open while SQLite reports the database locked. Switching a
// new database to WAL fails at once, without consulting busy_timeout, when
// another process is opening it at the same moment.
func retryBusy(open func() error) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := open()
		var sqliteErr *sqlite.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != sqliteCodeBusy || time.Now().After(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// Pools exposes the resident single-writer pool and the read pool so a
// co-located subsystem (the collector) shares this database instead of opening
// a competing writer process.
func (s *Store) Pools() (write, read *sql.DB) {
	return s.writeDB, s.readDB
}

// Close checkpoints the WAL and closes both pools.
func (s *Store) Close() error {
	var errs []error
	s.closed.Do(func() {
		if _, err := s.writeDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			errs = append(errs, err)
		}
		if err := s.writeDB.Close(); err != nil {
			errs = append(errs, err)
		}
		if err := s.readDB.Close(); err != nil {
			errs = append(errs, err)
		}
	})
	return errors.Join(errs...)
}

// SaveEnrollment replaces the single durable enrollment row.
func (s *Store) SaveEnrollment(ctx context.Context, enrollment Enrollment) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	scope := enrollment.Scope()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	var previousScope string
	err = tx.QueryRowContext(ctx, `SELECT scope FROM enrollment WHERE id = 1`).Scan(&previousScope)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read previous enrollment scope: %w", classify(err))
	}
	// A replacement enrollment never inherits the previous namespace's rows.
	if previousScope != scope {
		for _, table := range enrollmentScopedTables {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
				return fmt.Errorf("clear foreign enrollment state in %s: %w", table, classify(err))
			}
		}
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO enrollment (id, instance_id, secret_ref, token_sha256, expires_at, control_url, instance_kind, enrolled_at, scope)
VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
  instance_id = excluded.instance_id,
  secret_ref = excluded.secret_ref,
  token_sha256 = excluded.token_sha256,
  expires_at = excluded.expires_at,
  control_url = excluded.control_url,
  instance_kind = excluded.instance_kind,
  enrolled_at = excluded.enrolled_at,
  scope = excluded.scope
`,
		enrollment.InstanceID,
		enrollment.SecretRef,
		enrollment.TokenSHA256,
		formatTime(enrollment.ExpiresAt),
		enrollment.ControlURL,
		enrollment.InstanceKind,
		formatTime(enrollment.EnrolledAt),
		scope,
	)
	if err != nil {
		return fmt.Errorf("save enrollment: %w", classify(err))
	}
	if err := tx.Commit(); err != nil {
		return classify(err)
	}
	s.boundScope = scope
	return nil
}

// Enrollment returns the durable enrollment, if any.
func (s *Store) Enrollment(ctx context.Context) (*Enrollment, error) {
	row := s.readDB.QueryRowContext(ctx, `
SELECT instance_id, secret_ref, token_sha256, expires_at, control_url, instance_kind, enrolled_at
FROM enrollment WHERE id = 1`)

	var enrollment Enrollment
	var expiresAt, enrolledAt string
	if err := row.Scan(
		&enrollment.InstanceID,
		&enrollment.SecretRef,
		&enrollment.TokenSHA256,
		&expiresAt,
		&enrollment.ControlURL,
		&enrollment.InstanceKind,
		&enrolledAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	var err error
	if enrollment.ExpiresAt, err = parseTime(expiresAt); err != nil {
		return nil, err
	}
	if enrollment.EnrolledAt, err = parseTime(enrolledAt); err != nil {
		return nil, err
	}
	return &enrollment, nil
}

// EnqueuePreScrubbedOutbox inserts one external effect exactly once by id. It
// takes the bytes ScrubOutbox returned and never re-scrubs them, so the
// journaled bytes stay identical to the body sent initially and on replay.
func (s *Store) EnqueuePreScrubbedOutbox(ctx context.Context, item OutboxItem) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.outboxScrubber == nil {
		return fmt.Errorf("enqueue outbox %s: %w", item.ID, ErrOutboxScrubberRequired)
	}
	return enqueuePreScrubbedOutbox(ctx, s.writeDB, item, formatTime(time.Now().UTC()))
}

type outboxWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func enqueuePreScrubbedOutbox(ctx context.Context, db outboxWriter, item OutboxItem, now string) error {
	res, err := db.ExecContext(ctx, `
INSERT INTO outbox (id, kind, payload, created_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (id) DO NOTHING`, item.ID, item.Kind, item.Payload, now)
	if err != nil {
		return fmt.Errorf("enqueue outbox %s: %w", item.ID, classify(err))
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		var existingKind string
		var existingPayload []byte
		if err := db.QueryRowContext(ctx, `SELECT kind, payload FROM outbox WHERE id = ?`, item.ID).
			Scan(&existingKind, &existingPayload); err != nil {
			return fmt.Errorf("read conflicting outbox %s: %w", item.ID, classify(err))
		}
		if existingKind != item.Kind || !bytes.Equal(existingPayload, item.Payload) {
			return fmt.Errorf("%w: %s", ErrOutboxConflict, item.ID)
		}
	}
	return nil
}

// EnqueuePreScrubbedOutboxPair atomically persists two already-scrubbed canonical
// outbox payloads in one SQLite transaction WITHOUT re-scrubbing them so the exact
// bytes sent on initial HTTP and replayed on recovery are guaranteed identical (P1-06, P1-09).
func (s *Store) EnqueuePreScrubbedOutboxPair(ctx context.Context, first, second OutboxItem) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.outboxScrubber == nil {
		return fmt.Errorf("enqueue outbox pair %s/%s: %w", first.ID, second.ID, ErrOutboxScrubberRequired)
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	now := formatTime(time.Now().UTC())
	for _, item := range []OutboxItem{first, second} {
		if err := enqueuePreScrubbedOutbox(ctx, tx, item, now); err != nil {
			return err
		}
	}
	return classify(tx.Commit())
}

// ReplaceTurnOutbox journals a fallback before retiring the refused Publish row.
// A crash sees either the original row or the durable fallback, never neither.
func (s *Store) ReplaceTurnOutbox(ctx context.Context, refusedID string, fallback OutboxItem) error {
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if s.outboxScrubber == nil {
			return ErrOutboxScrubberRequired
		}
		now := formatTime(time.Now().UTC())
		if err := enqueuePreScrubbedOutbox(ctx, tx, fallback, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE outbox SET acked_at = ? WHERE id = ? AND acked_at IS NULL`, now, refusedID)
		return classify(err)
	})
}

func scanOutboxRows(rows *sql.Rows) ([]OutboxItem, error) {
	var items []OutboxItem
	for rows.Next() {
		var item OutboxItem
		var createdAt string
		if err := rows.Scan(&item.Seq, &item.ID, &item.Kind, &item.Payload, &createdAt, &item.Attempts); err != nil {
			return nil, classify(err)
		}
		created, err := parseTime(createdAt)
		if err != nil {
			return nil, err
		}
		item.CreatedAt = created
		items = append(items, item)
	}
	return items, classify(rows.Err())
}

// PendingOutboxCount returns the exact number of unacknowledged outbox rows.
func (s *Store) PendingOutboxCount(ctx context.Context) (int, error) {
	var count int
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox WHERE acked_at IS NULL`).Scan(&count); err != nil {
		return 0, classify(err)
	}
	return count, nil
}

// PendingOutboxAfter lists up to limit unacknowledged effects strictly after the
// sequence cursor, allowing callers to drain past blocked/deferred rows.
func (s *Store) PendingOutboxAfter(ctx context.Context, afterSeq int64, limit int) ([]OutboxItem, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.readDB.QueryContext(ctx, `
SELECT seq, id, kind, payload, created_at, attempts
FROM outbox
WHERE acked_at IS NULL AND seq > ?
ORDER BY seq LIMIT ?`, afterSeq, limit)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	return scanOutboxRows(rows)
}

// AckOutbox marks an effect acknowledged; repeated acks are harmless.
func (s *Store) AckOutbox(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writeDB.ExecContext(ctx, `UPDATE outbox SET acked_at = ? WHERE id = ? AND acked_at IS NULL`, formatTime(time.Now().UTC()), id)
	return classify(err)
}

// RecordDeliveryAttempt increments the attempt counter for an effect.
func (s *Store) RecordDeliveryAttempt(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writeDB.ExecContext(ctx, `UPDATE outbox SET attempts = attempts + 1 WHERE id = ?`, id)
	return classify(err)
}

// Checkpoint runs a bounded PASSIVE WAL checkpoint and reports blocked readers.
func (s *Store) Checkpoint(ctx context.Context) (CheckpointResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var result CheckpointResult
	row := s.writeDB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
	if err := row.Scan(&result.Busy, &result.LogFrames, &result.Checkpoints); err != nil {
		return result, classify(err)
	}
	// SQLite PASSIVE checkpoint can return busy=0 even when an active reader pinned frames
	// (checkpointed < log). Treat any uncheckpointed frame as busy so callers surface it.
	if result.Busy != 0 || (result.LogFrames > 0 && result.Checkpoints < result.LogFrames) {
		return result, ErrCheckpointBusy
	}
	return result, nil
}

// SetMetaValue persists one daemon-local setting that is not collector state.
func (s *Store) SetMetaValue(ctx context.Context, key, value string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO meta (key, value) VALUES (?, ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		key, value)
	return classify(err)
}

// MetaValue loads one daemon-local setting.
func (s *Store) MetaValue(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := s.readDB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, classify(err)
}

// timeLayout is RFC 3339 with a fixed-width fraction, so that ordering the text
// columns orders the instants. RFC3339Nano trims zeros and does not.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(value time.Time) string {
	return value.UTC().Format(timeLayout)
}

// formatOptionalTime writes the empty marker for a zero time so optional
// timestamps never claim the Unix epoch.
func formatOptionalTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return formatTime(value)
}

func parseTime(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse state timestamp %q: %w", value, err)
	}
	return parsed, nil
}

const (
	sqliteCodeBusy = 5
	sqliteCodeFull = 13
)

// classify surfaces SQLITE_FULL (including extended codes) as ErrDiskFull so a running
// daemon can pause effects instead of retrying into the same exhausted database.
func classify(err error) error {
	if err == nil {
		return nil
	}

	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqliteCodeFull {
		return fmt.Errorf("%w: %v", ErrDiskFull, err)
	}
	return err
}
