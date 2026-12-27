package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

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
  turn_id TEXT NOT NULL DEFAULT '',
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
	if err := s.applyOutboxSchema(ctx); err != nil {
		return fmt.Errorf("apply outbox schema: %w", classify(err))
	}

	if err := s.ensureColumn(ctx, "external_effect_journals", "destination_json", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "switch_seed_attempts", "losses_json", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "command_receipts", "turn_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	var hasLegacyTurnID bool
	if err := s.writeDB.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM pragma_table_info('command_receipts') WHERE name = 'applied_in_turn_id')
`).Scan(&hasLegacyTurnID); err != nil {
		return fmt.Errorf("inspect legacy command receipt turn column: %w", classify(err))
	}
	if hasLegacyTurnID {
		if _, err := s.writeDB.ExecContext(ctx, `
UPDATE command_receipts SET turn_id = applied_in_turn_id
WHERE (turn_id IS NULL OR turn_id = '') AND applied_in_turn_id IS NOT NULL AND applied_in_turn_id != ''
`); err != nil {
			return fmt.Errorf("backfill command receipt turn proofs: %w", classify(err))
		}
	}
	for _, col := range []struct{ name, def string }{
		{"claim_id", "TEXT NOT NULL DEFAULT ''"},
		{"generation", "INTEGER NOT NULL DEFAULT 0"},
		{"runtime_epoch", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := s.ensureColumn(ctx, "command_receipts", col.name, col.def); err != nil {
			return err
		}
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

func (s *Store) applyOutboxSchema(ctx context.Context) error {
	const create = `
CREATE TABLE IF NOT EXISTS outbox (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  id TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL,
  payload BLOB NOT NULL,
  created_at TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  acked_at TEXT
);`
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, create); err != nil {
		return err
	}
	var hasSequence bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM pragma_table_info('outbox') WHERE name = 'seq')`).Scan(&hasSequence); err != nil {
		return err
	}
	if !hasSequence {
		// Keep the old replay order for retained rows. Replace all rows and the
		// schema in one transaction so a restart never sees a partial copy.
		if _, err := tx.ExecContext(ctx, `ALTER TABLE outbox RENAME TO outbox_legacy`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, create); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO outbox (id, kind, payload, created_at, attempts, acked_at)
SELECT id, kind, payload, created_at, attempts, acked_at FROM outbox_legacy ORDER BY created_at, id;
DROP TABLE outbox_legacy;`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS outbox_pending_seq ON outbox (seq) WHERE acked_at IS NULL`); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateHarnessKindAlias rewrites the retired `claude` harness alias to the canonical
// `claude_code` in every durable harness-kind column. It is idempotent: once no row carries
// the alias no statement matches, and a legacy row that collides with an already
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
		modernCols, err := enrollmentColumnsFor(ctx, conn)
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

// enrollmentColumnQuery is satisfied by the writer pool and by one pinned connection.
type enrollmentColumnQuery interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func enrollmentColumnsFor(ctx context.Context, query enrollmentColumnQuery) (map[string]struct{}, error) {
	rows, err := query.QueryContext(ctx, `PRAGMA table_info(enrollment)`)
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

func (s *Store) enrollmentColumns(ctx context.Context) (map[string]struct{}, error) {
	return enrollmentColumnsFor(ctx, s.writeDB)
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
