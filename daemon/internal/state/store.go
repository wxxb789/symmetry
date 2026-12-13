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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
)

// ErrReceiptConflict reports a differing body for an already stored transition.
var ErrReceiptConflict = errors.New("recovery receipt body conflicts with the stored body")

// ErrOutboxConflict reports a reused effect id with a different kind or payload.
var ErrOutboxConflict = errors.New("outbox id was reused for a different effect")

// ErrDiskFull reports SQLITE_FULL: the daemon must pause writes and surface the condition.
var ErrDiskFull = errors.New("sqlite database is full")

// ErrCheckpointBusy reports that a WAL checkpoint could not drain every frame yet.
var ErrCheckpointBusy = errors.New("wal checkpoint is blocked by active readers")

// ErrEnrollmentScopeMismatch reports that a runtime tried to read or write
// enrollment-scoped state after the active enrollment was switched.
var ErrEnrollmentScopeMismatch = errors.New("state: enrollment scope no longer matches active enrollment")

// ErrOutboxScrubberRequired reports an attempt to persist outbox bytes without
// a mandatory scrubbing boundary attached to the store.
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

// SetOutboxScrubber binds a mandatory pre-persistence scrubber to this store.
// When set, EnqueueOutbox routes every payload through it before writing.
func (s *Store) SetOutboxScrubber(fn OutboxScrubber) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.outboxScrubber = fn
}

// BoundEnrollmentScope returns the enrollment scope pinned on this store, if any.
func (s *Store) BoundEnrollmentScope() string {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.boundScope
}

// Open creates or opens the state database and applies its schema.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("state path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}

	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)"

	writeDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	writeDB.SetMaxOpenConns(1)

	readDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		_ = writeDB.Close()
		return nil, err
	}
	readDB.SetMaxOpenConns(4)

	store := &Store{path: path, writeDB: writeDB, readDB: readDB}
	if err := store.applySchema(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

func (s *Store) applySchema(ctx context.Context) error {
	const baseTables = `
CREATE TABLE IF NOT EXISTS meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS enrollment (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  instance_id TEXT NOT NULL,
  secret_ref TEXT NOT NULL DEFAULT '',
  token_sha256 BLOB NOT NULL DEFAULT x'',
  expires_at TEXT NOT NULL,
  control_url TEXT NOT NULL,
  instance_kind TEXT NOT NULL,
  enrolled_at TEXT NOT NULL,
  scope TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS outbox (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  payload BLOB NOT NULL,
  created_at TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  acked_at TEXT
);

CREATE TABLE IF NOT EXISTS recovery_receipts (
  run_id TEXT NOT NULL,
  transition_id TEXT NOT NULL,
  body BLOB NOT NULL,
  accepted_at TEXT NOT NULL,
  PRIMARY KEY (run_id, transition_id)
);

CREATE TABLE IF NOT EXISTS cursors (
  name TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS workroom_cursors (
  workroom_id TEXT PRIMARY KEY,
  after_seq INTEGER NOT NULL,
  redaction_version INTEGER NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS command_receipts (
  run_id TEXT NOT NULL,
  command_seq INTEGER NOT NULL,
  command_id TEXT NOT NULL,
  state TEXT NOT NULL,
  applied_in_turn_id TEXT NOT NULL DEFAULT '',
  applied_at TEXT NOT NULL,
  PRIMARY KEY (run_id, command_seq)
);

CREATE TABLE IF NOT EXISTS quarantine_tombstones (
  workroom_id TEXT NOT NULL,
  event_seq INTEGER NOT NULL,
  redacted_event_id TEXT NOT NULL DEFAULT '',
  recorded_at TEXT NOT NULL,
  PRIMARY KEY (workroom_id, event_seq)
);

CREATE TABLE IF NOT EXISTS switch_seed_attempts (
  switch_id TEXT PRIMARY KEY,
  staging_dir TEXT NOT NULL,
  target_kind TEXT NOT NULL,
  seeded_target_session_id TEXT,
  stop_proof_json TEXT NOT NULL DEFAULT '',
  losses_json TEXT NOT NULL DEFAULT '',
  local_worktree_id TEXT NOT NULL DEFAULT '',
  control_worktree_id TEXT NOT NULL DEFAULT '',
  from_run_id TEXT NOT NULL DEFAULT '',
  claim_id TEXT NOT NULL DEFAULT '',
  generation INTEGER NOT NULL DEFAULT 0,
  runtime_epoch INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS relay_recovery_journals (
  transfer_id TEXT PRIMARY KEY,
  payload BLOB NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS external_effect_journals (
  action_key TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  phase TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '',
  destination_json TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);
`
	if _, err := s.writeDB.ExecContext(ctx, baseTables); err != nil {
		return fmt.Errorf("apply schema: %w", classify(err))
	}

	if err := s.ensureColumn(ctx, "external_effect_journals", "destination_json", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "switch_seed_attempts", "losses_json", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "command_receipts", "applied_in_turn_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	for _, col := range []struct{ name, def string }{
		{"local_worktree_id", "TEXT NOT NULL DEFAULT ''"},
		{"control_worktree_id", "TEXT NOT NULL DEFAULT ''"},
		{"from_run_id", "TEXT NOT NULL DEFAULT ''"},
		{"claim_id", "TEXT NOT NULL DEFAULT ''"},
		{"generation", "INTEGER NOT NULL DEFAULT 0"},
		{"runtime_epoch", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := s.ensureColumn(ctx, "switch_seed_attempts", col.name, col.def); err != nil {
			return err
		}
	}

	if err := s.migrateLegacyEnrollment(ctx); err != nil {
		return err
	}
	if err := s.applyWorktreeSchema(ctx); err != nil {
		return err
	}
	return s.migrateHarnessKindAlias(ctx)
}

// migrateHarnessKindAlias rewrites the retired `claude` harness alias to the canonical
// `claude_code` in every durable harness-kind column. It is idempotent: once no row carries
// the alias both statements match nothing, and a legacy row that collides with an already
// canonical launch row is dropped in favour of the canonical binding.
func (s *Store) migrateHarnessKindAlias(ctx context.Context) error {
	statements := []string{
		`UPDATE OR IGNORE managed_launches SET harness_kind = 'claude_code' WHERE harness_kind = 'claude'`,
		`DELETE FROM managed_launches WHERE harness_kind = 'claude'`,
		`UPDATE switch_receipts SET source_harness_kind = 'claude_code' WHERE source_harness_kind = 'claude'`,
		`UPDATE switch_seed_attempts SET target_kind = 'claude_code' WHERE target_kind = 'claude'`,
	}
	for _, statement := range statements {
		if _, err := s.writeDB.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("rewrite harness kind alias: %w", classify(err))
		}
	}
	return nil
}

// migrateLegacyEnrollment atomically rebuilds any pre-keychain enrollment table (or recovers
// an interrupted `enrollment_legacy` rename), forces a one-time verified VACUUM + WAL TRUNCATE
// scrub on any pre-v3 database, and records schema_version = '3' only after the scrub succeeds.
func (s *Store) migrateLegacyEnrollment(ctx context.Context) error {
	legacyTableExists, err := s.tableExists(ctx, "enrollment_legacy")
	if err != nil {
		return err
	}

	columns, err := s.enrollmentColumns(ctx)
	if err != nil {
		return err
	}

	_, legacyToken := columns["instance_token"]
	_, secretRef := columns["secret_ref"]
	schemaVersion, err := s.metaValue(ctx, "schema_version")
	if err != nil {
		return err
	}
	existingDB := schemaVersion != ""
	needsScrub := legacyTableExists || legacyToken || !secretRef || (existingDB && schemaVersion != "3")

	if legacyTableExists || legacyToken || !secretRef {
		if err := s.atomicRebuildEnrollment(ctx, legacyTableExists); err != nil {
			return err
		}
	} else if needsScrub {
		if _, err := s.writeDB.ExecContext(ctx, `
INSERT INTO meta (key, value) VALUES ('legacy_scrub_required', '1')
ON CONFLICT (key) DO UPDATE SET value = '1'`); err != nil {
			return fmt.Errorf("mark legacy scrub required: %w", classify(err))
		}
	}

	scrubRequired, err := s.metaFlag(ctx, "legacy_scrub_required")
	if err != nil {
		return err
	}
	if scrubRequired {
		if _, err := s.writeDB.ExecContext(ctx, `VACUUM`); err != nil {
			return fmt.Errorf("vacuum legacy plaintext pages: %w", classify(err))
		}
		var busy, logFrames, checkpoints int
		if err := s.writeDB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpoints); err != nil {
			return fmt.Errorf("truncate legacy wal: %w", classify(err))
		}
		if busy != 0 || (logFrames > 0 && checkpoints < logFrames) {
			return fmt.Errorf("truncate legacy wal: %w", ErrCheckpointBusy)
		}
		if _, err := s.writeDB.ExecContext(ctx, `DELETE FROM meta WHERE key = 'legacy_scrub_required'`); err != nil {
			return fmt.Errorf("clear legacy scrub marker: %w", classify(err))
		}
	}

	if _, err := s.writeDB.ExecContext(ctx, `
INSERT INTO meta (key, value) VALUES ('schema_version', '3')
ON CONFLICT (key) DO UPDATE SET value = '3'`); err != nil {
		return fmt.Errorf("record schema version: %w", classify(err))
	}
	return nil
}

// atomicRebuildEnrollment runs the legacy enrollment table replacement inside one explicit
// IMMEDIATE transaction so a crash can never leave a live `enrollment_legacy` table or lose
// the local identity row, and recovers cleanly if an older crash already left `enrollment_legacy`
// while preserving any valid modern keychain-backed enrollment row.
func (s *Store) atomicRebuildEnrollment(ctx context.Context, legacyTableExists bool) error {
	conn, err := s.writeDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration conn: %w", classify(err))
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin enrollment rebuild: %w", classify(err))
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	if _, err := conn.ExecContext(ctx, `
INSERT INTO meta (key, value) VALUES ('legacy_scrub_required', '1')
ON CONFLICT (key) DO UPDATE SET value = '1'`); err != nil {
		return fmt.Errorf("mark legacy scrub required: %w", classify(err))
	}

	const createEnrollment = `
CREATE TABLE enrollment (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  instance_id TEXT NOT NULL,
  secret_ref TEXT NOT NULL DEFAULT '',
  token_sha256 BLOB NOT NULL DEFAULT x'',
  expires_at TEXT NOT NULL,
  control_url TEXT NOT NULL,
  instance_kind TEXT NOT NULL,
  enrolled_at TEXT NOT NULL
)`

	if !legacyTableExists {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE enrollment RENAME TO enrollment_legacy`); err != nil {
			return fmt.Errorf("rename legacy enrollment: %w", classify(err))
		}
		if _, err := conn.ExecContext(ctx, createEnrollment); err != nil {
			return fmt.Errorf("create rebuilt enrollment table: %w", classify(err))
		}
		const copyRows = `
INSERT INTO enrollment (id, instance_id, expires_at, control_url, instance_kind, enrolled_at)
  SELECT id, instance_id, expires_at, control_url, instance_kind, enrolled_at FROM enrollment_legacy`
		if _, err := conn.ExecContext(ctx, copyRows); err != nil {
			return fmt.Errorf("copy legacy enrollment row: %w", classify(err))
		}
	} else {
		modernCols, err := connEnrollmentColumns(ctx, conn)
		if err != nil {
			return err
		}
		_, hasLegacyToken := modernCols["instance_token"]
		_, hasSecretRef := modernCols["secret_ref"]
		modernSchemaValid := len(modernCols) > 0 && hasSecretRef && !hasLegacyToken

		if !modernSchemaValid {
			if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS enrollment`); err != nil {
				return fmt.Errorf("drop partial enrollment table: %w", classify(err))
			}
			if _, err := conn.ExecContext(ctx, createEnrollment); err != nil {
				return fmt.Errorf("create rebuilt enrollment table: %w", classify(err))
			}
		}

		var modernValidCount int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM enrollment WHERE id = 1 AND secret_ref != ''`).Scan(&modernValidCount); err != nil {
			return fmt.Errorf("check modern enrollment row: %w", classify(err))
		}
		if modernValidCount == 0 {
			// Preserve nothing stale if modern table is empty or only holds a blank shell;
			// copy identity metadata from enrollment_legacy when modern enrollment is absent.
			const copyMissing = `
INSERT OR IGNORE INTO enrollment (id, instance_id, expires_at, control_url, instance_kind, enrolled_at)
  SELECT id, instance_id, expires_at, control_url, instance_kind, enrolled_at FROM enrollment_legacy`
			if _, err := conn.ExecContext(ctx, copyMissing); err != nil {
				return fmt.Errorf("copy legacy enrollment row: %w", classify(err))
			}
		}
	}

	if _, err := conn.ExecContext(ctx, `DROP TABLE enrollment_legacy`); err != nil {
		return fmt.Errorf("drop legacy enrollment table: %w", classify(err))
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit enrollment rebuild: %w", classify(err))
	}
	committed = true
	return nil
}

func connEnrollmentColumns(ctx context.Context, conn *sql.Conn) (map[string]struct{}, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(enrollment)`)
	if err != nil {
		return nil, fmt.Errorf("inspect enrollment schema: %w", classify(err))
	}
	defer rows.Close()

	columns := map[string]struct{}{}
	for rows.Next() {
		var position int
		var name, kind string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&position, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return nil, classify(err)
		}
		columns[name] = struct{}{}
	}
	return columns, classify(rows.Err())
}

func (s *Store) tableExists(ctx context.Context, name string) (bool, error) {
	var found string
	err := s.writeDB.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check table %s: %w", name, classify(err))
	}
	return found == name, nil
}

func (s *Store) metaValue(ctx context.Context, key string) (string, error) {
	var value string
	err := s.writeDB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read meta %s: %w", key, classify(err))
	}
	return value, nil
}

func (s *Store) metaFlag(ctx context.Context, key string) (bool, error) {
	value, err := s.metaValue(ctx, key)
	if err != nil {
		return false, err
	}
	return value == "1", nil
}

func (s *Store) enrollmentColumns(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.writeDB.QueryContext(ctx, `PRAGMA table_info(enrollment)`)
	if err != nil {
		return nil, fmt.Errorf("inspect enrollment schema: %w", classify(err))
	}
	defer rows.Close()

	columns := map[string]struct{}{}
	for rows.Next() {
		var position int
		var name, kind string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&position, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return nil, err
		}
		columns[name] = struct{}{}
	}
	return columns, rows.Err()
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

	var previousScope, previousInstanceID, previousControlURL string
	var hadEnrollment bool
	err = tx.QueryRowContext(ctx, `SELECT scope, instance_id, control_url FROM enrollment WHERE id = 1`).
		Scan(&previousScope, &previousInstanceID, &previousControlURL)
	if err == nil {
		hadEnrollment = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read previous enrollment scope: %w", classify(err))
	}

	effectivePrevious := previousScope
	if effectivePrevious == "" && hadEnrollment {
		effectivePrevious = EnrollmentScope(previousControlURL, previousInstanceID)
	}

	// Purge dependent tables whenever the enrollment changes OR when upgrading
	// from a legacy unscoped (scope == '') row whose identity differs (or on any
	// replacement enrollment with unscoped legacy data).
	if hadEnrollment && (previousScope == "" || effectivePrevious != scope) && effectivePrevious != scope {
		for _, table := range enrollmentScopedTables {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
				return fmt.Errorf("clear foreign enrollment state in %s: %w", table, classify(err))
			}
		}
	} else if !hadEnrollment {
		// Ensure any orphaned legacy rows from an empty enrollment table cannot
		// survive into a brand-new enrollment.
		for _, table := range enrollmentScopedTables {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
				return fmt.Errorf("clear orphaned enrollment state in %s: %w", table, classify(err))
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

// EnqueueOutbox inserts an external effect exactly once by id. It fails closed
// unless an OutboxScrubber boundary is attached to the store so raw bytes can
// never bypass scrubbing into SQLite.
func (s *Store) EnqueueOutbox(ctx context.Context, id, kind string, payload []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.outboxScrubber == nil {
		return fmt.Errorf("enqueue outbox %s: %w", id, ErrOutboxScrubberRequired)
	}
	scrubbed, err := s.outboxScrubber(payload)
	if err != nil {
		return fmt.Errorf("scrub outbox %s: %w", id, err)
	}
	payload = scrubbed

	result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO outbox (id, kind, payload, created_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (id) DO NOTHING`, id, kind, payload, formatTime(time.Now().UTC()))
	if err != nil {
		return fmt.Errorf("enqueue outbox %s: %w", id, classify(err))
	}

	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		var existingKind string
		var existingPayload []byte
		if err := s.writeDB.QueryRowContext(ctx, `SELECT kind, payload FROM outbox WHERE id = ?`, id).
			Scan(&existingKind, &existingPayload); err != nil {
			return fmt.Errorf("read conflicting outbox %s: %w", id, classify(err))
		}
		if existingKind != kind || !bytes.Equal(existingPayload, payload) {
			return fmt.Errorf("%w: %s", ErrOutboxConflict, id)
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
		res, err := tx.ExecContext(ctx, `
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
			if err := tx.QueryRowContext(ctx, `SELECT kind, payload FROM outbox WHERE id = ?`, item.ID).
				Scan(&existingKind, &existingPayload); err != nil {
				return fmt.Errorf("read conflicting outbox %s: %w", item.ID, classify(err))
			}
			if existingKind != item.Kind || !bytes.Equal(existingPayload, item.Payload) {
				return fmt.Errorf("%w: %s", ErrOutboxConflict, item.ID)
			}
		}
	}
	return classify(tx.Commit())
}

// PendingOutbox lists unacknowledged effects in creation order.
func (s *Store) PendingOutbox(ctx context.Context, limit int) ([]OutboxItem, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.readDB.QueryContext(ctx, `
SELECT id, kind, payload, created_at, attempts
FROM outbox WHERE acked_at IS NULL ORDER BY created_at, id LIMIT ?`, limit)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	return scanOutboxRows(rows)
}

// PendingOutboxByKindPrefix lists up to limit unacknowledged effects whose `kind` starts
// with prefix, filtered in SQL BEFORE LIMIT so unrelated older rows can never mask them.
func (s *Store) PendingOutboxByKindPrefix(ctx context.Context, prefix string, limit int) ([]OutboxItem, error) {
	return s.PendingOutboxByKindPrefixAfter(ctx, prefix, time.Time{}, "", limit)
}

// PendingOutboxByKindPrefixAfter lists up to limit unacknowledged effects whose `kind`
// starts with prefix strictly after the `(afterCreatedAt, afterID)` keyset cursor,
// allowing callers to paginate past deferred/transiently failing rows without head-of-line blocking.
func (s *Store) PendingOutboxByKindPrefixAfter(ctx context.Context, prefix string, afterCreatedAt time.Time, afterID string, limit int) ([]OutboxItem, error) {
	if limit <= 0 {
		limit = 100
	}
	upper := prefix + "\xff"
	var (
		rows *sql.Rows
		err  error
	)
	if afterID == "" {
		rows, err = s.readDB.QueryContext(ctx, `
SELECT id, kind, payload, created_at, attempts
FROM outbox
WHERE acked_at IS NULL AND kind >= ? AND kind < ?
ORDER BY created_at, id LIMIT ?`, prefix, upper, limit)
	} else {
		afterStr := formatTime(afterCreatedAt)
		rows, err = s.readDB.QueryContext(ctx, `
SELECT id, kind, payload, created_at, attempts
FROM outbox
WHERE acked_at IS NULL AND kind >= ? AND kind < ? AND (created_at > ? OR (created_at = ? AND id > ?))
ORDER BY created_at, id LIMIT ?`, prefix, upper, afterStr, afterStr, afterID, limit)
	}
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	return scanOutboxRows(rows)
}

func scanOutboxRows(rows *sql.Rows) ([]OutboxItem, error) {
	var items []OutboxItem
	for rows.Next() {
		var item OutboxItem
		var createdAt string
		if err := rows.Scan(&item.ID, &item.Kind, &item.Payload, &createdAt, &item.Attempts); err != nil {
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
// `(createdAt, id)` keyset cursor, allowing callers to drain past blocked/deferred rows.
func (s *Store) PendingOutboxAfter(ctx context.Context, afterCreatedAt time.Time, afterID string, limit int) ([]OutboxItem, error) {
	if limit <= 0 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if afterID == "" {
		rows, err = s.readDB.QueryContext(ctx, `
SELECT id, kind, payload, created_at, attempts
FROM outbox WHERE acked_at IS NULL ORDER BY created_at, id LIMIT ?`, limit)
	} else {
		afterStr := formatTime(afterCreatedAt)
		rows, err = s.readDB.QueryContext(ctx, `
SELECT id, kind, payload, created_at, attempts
FROM outbox
WHERE acked_at IS NULL AND (created_at > ? OR (created_at = ? AND id > ?))
ORDER BY created_at, id LIMIT ?`, afterStr, afterStr, afterID, limit)
	}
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

// StoreRecoveryReceipt persists a terminal replay body exactly once.
func (s *Store) StoreRecoveryReceipt(ctx context.Context, runID, transitionID string, body []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	var existing []byte
	err = tx.QueryRowContext(ctx, `SELECT body FROM recovery_receipts WHERE run_id = ? AND transition_id = ?`, runID, transitionID).Scan(&existing)
	switch {
	case err == nil:
		if !bytes.Equal(existing, body) {
			return ErrReceiptConflict
		}
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return classify(err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO recovery_receipts (run_id, transition_id, body, accepted_at) VALUES (?, ?, ?, ?)`,
		runID, transitionID, body, formatTime(time.Now().UTC())); err != nil {
		return classify(err)
	}
	return classify(tx.Commit())
}

// RecoveryReceipt loads one stored terminal replay body.
func (s *Store) RecoveryReceipt(ctx context.Context, runID, transitionID string) ([]byte, error) {
	var body []byte
	err := s.readDB.QueryRowContext(ctx, `SELECT body FROM recovery_receipts WHERE run_id = ? AND transition_id = ?`, runID, transitionID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return body, classify(err)
}

// SetCursor persists a named collector offset.
func (s *Store) SetCursor(ctx context.Context, name, value string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO cursors (name, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT (name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		name, value, formatTime(time.Now().UTC()))
	return classify(err)
}

// Cursor loads a named collector offset.
func (s *Store) Cursor(ctx context.Context, name string) (string, bool, error) {
	var value string
	err := s.readDB.QueryRowContext(ctx, `SELECT value FROM cursors WHERE name = ?`, name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, classify(err)
}

// JournalMode reports the active SQLite journal mode.
func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	err := s.writeDB.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	return mode, err
}

func formatTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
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

const sqliteCodeFull = 13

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
