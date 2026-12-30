package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
)

// schemaVersion identifies the one schema this build reads and writes. Any
// change to the tables below, including the collector_* tables that
// internal/collector reads and writes, bumps it: there are no migrations (ADR 0006).
const schemaVersion = "4"

// ErrSchemaMismatch reports a state database written with another schema.
var ErrSchemaMismatch = errors.New("state: database schema is not the current one")

// applySchema creates the current schema in an empty database and refuses any
// other database. The check and the creation share one write transaction, so
// concurrent first opens and crashes never leave a partial schema.
func (s *Store) applySchema(ctx context.Context) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("apply schema: %w", classify(err))
	}
	defer func() { _ = tx.Rollback() }()

	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'`).Scan(&tables); err != nil {
		return fmt.Errorf("inspect schema: %w", classify(err))
	}
	if tables > 0 {
		return s.verifySchemaVersion(ctx, tx)
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("apply schema: %w", classify(err))
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('schema_version', ?)`, schemaVersion); err != nil {
		return fmt.Errorf("record schema version: %w", classify(err))
	}
	return classify(tx.Commit())
}

func (s *Store) verifySchemaVersion(ctx context.Context, tx *sql.Tx) error {
	var hasMeta bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'meta')`).Scan(&hasMeta); err != nil {
		return fmt.Errorf("inspect schema: %w", classify(err))
	}
	found := ""
	if hasMeta {
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&found)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read schema version: %w", classify(err))
		}
	}
	if found != schemaVersion {
		return fmt.Errorf("%w: %s has schema_version %q, this symmetryd needs %q; stop symmetryd, delete the state directory %s and enroll again",
			ErrSchemaMismatch, s.path, found, schemaVersion, filepath.Dir(s.path))
	}
	return nil
}

const schema = `CREATE TABLE meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE enrollment (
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

CREATE TABLE outbox (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  id TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL,
  payload BLOB NOT NULL,
  created_at TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  acked_at TEXT
);

CREATE INDEX outbox_pending_seq ON outbox (seq) WHERE acked_at IS NULL;

CREATE TABLE workroom_cursors (
  workroom_id TEXT PRIMARY KEY,
  after_seq INTEGER NOT NULL,
  redaction_version INTEGER NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE command_receipts (
  run_id TEXT NOT NULL,
  command_seq INTEGER NOT NULL,
  command_id TEXT NOT NULL,
  state TEXT NOT NULL,
  turn_id TEXT NOT NULL DEFAULT '',
  claim_id TEXT NOT NULL DEFAULT '',
  applied_at TEXT NOT NULL,
  PRIMARY KEY (run_id, command_seq)
);

CREATE TABLE quarantine_tombstones (
  workroom_id TEXT NOT NULL,
  event_seq INTEGER NOT NULL,
  redacted_event_id TEXT NOT NULL DEFAULT '',
  recorded_at TEXT NOT NULL,
  PRIMARY KEY (workroom_id, event_seq)
);

CREATE TABLE switch_seed_attempts (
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
  state TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE relay_recovery_journals (
  transfer_id TEXT PRIMARY KEY,
  payload BLOB NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE external_effect_journals (
  action_key TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  phase TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '',
  destination_json TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);

CREATE TABLE local_worktrees (
  worktree_id TEXT PRIMARY KEY,
  git_dir_fs_id TEXT NOT NULL,
  toplevel_fs_id TEXT NOT NULL,
  git_common_dir_fs_id TEXT NOT NULL DEFAULT '',
  toplevel TEXT NOT NULL,
  git_dir TEXT NOT NULL,
  display_path TEXT NOT NULL DEFAULT '',
  registered_at TEXT NOT NULL,
  reported_at TEXT
);

CREATE UNIQUE INDEX local_worktrees_identity
  ON local_worktrees (git_dir_fs_id, toplevel_fs_id);

CREATE TABLE local_worktree_locks (
  worktree_id TEXT PRIMARY KEY,
  owner_run_id TEXT NOT NULL,
  owner_session_id TEXT NOT NULL,
  claim_id TEXT NOT NULL DEFAULT '',
  launch_state TEXT NOT NULL DEFAULT 'started',
  switch_id TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  claimed_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE writer_admissions (
  claim_id TEXT PRIMARY KEY,
  workroom_id TEXT NOT NULL,
  worktree_id TEXT NOT NULL,
  selection TEXT NOT NULL,
  body BLOB NOT NULL,
  phase TEXT NOT NULL,
  run_id TEXT NOT NULL DEFAULT '',
  receipt BLOB,
  no_launch_body BLOB
);

CREATE UNIQUE INDEX writer_admissions_pending_selection
  ON writer_admissions (selection) WHERE phase IN ('reserved','admitted');

CREATE UNIQUE INDEX writer_admissions_run
  ON writer_admissions (run_id) WHERE run_id <> '';

CREATE INDEX writer_admissions_pending_claims
  ON writer_admissions (claim_id) WHERE phase IN ('reserved','admitted','no_launch');

CREATE TABLE harness_bundles (
  revision_id TEXT PRIMARY KEY,
  revision INTEGER NOT NULL,
  manifest_sha256 TEXT NOT NULL,
  git_commit_oid TEXT NOT NULL DEFAULT '',
  approved_by_user_id TEXT NOT NULL DEFAULT '',
  approved_at TEXT NOT NULL DEFAULT '',
  artifacts TEXT NOT NULL DEFAULT '[]',
  fetched_at TEXT NOT NULL
);

CREATE TABLE harness_state (
  scope TEXT PRIMARY KEY,
  revision_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  manifest_sha256 TEXT NOT NULL,
  state TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE harness_approvals (
  artifact_id TEXT NOT NULL,
  content_sha256 TEXT NOT NULL,
  approved_by_user_id TEXT NOT NULL DEFAULT '',
  approved_at TEXT NOT NULL,
  PRIMARY KEY (artifact_id, content_sha256)
);

CREATE TABLE harness_proposals (
  proposal_id TEXT PRIMARY KEY,
  artifact_id TEXT NOT NULL,
  target_path TEXT NOT NULL,
  bundle_revision_id TEXT NOT NULL,
  manifest_sha256 TEXT NOT NULL,
  content_sha256 TEXT NOT NULL,
  base_content_sha256 TEXT NOT NULL DEFAULT '',
  unified_diff TEXT NOT NULL,
  managed_keys TEXT NOT NULL DEFAULT '[]',
  managed_patch TEXT NOT NULL DEFAULT '',
  preview_sha256 TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  consented_at TEXT NOT NULL DEFAULT '',
  applied_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE worktree_releases (
  worktree_id TEXT NOT NULL,
  owner_run_id TEXT NOT NULL,
  claim_id TEXT NOT NULL DEFAULT '',
  os_mechanism TEXT NOT NULL,
  pid INTEGER NOT NULL,
  proven_at TEXT NOT NULL,
  acknowledged_at TEXT,
  last_attempt_at TEXT NOT NULL DEFAULT '',
  ready_for_release INTEGER NOT NULL DEFAULT 1,
  diff_body BLOB,
  task_id TEXT NOT NULL DEFAULT '',
  worktree_path TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (worktree_id, owner_run_id)
);

CREATE TABLE harness_merge_apply_intents (
  proposal_id TEXT PRIMARY KEY,
  preview_sha256 TEXT NOT NULL,
  attempt_id TEXT NOT NULL DEFAULT '',
  bundle_revision_id TEXT NOT NULL DEFAULT '',
  manifest_sha256 TEXT NOT NULL DEFAULT '',
  artifact_id TEXT NOT NULL DEFAULT '',
  base_content_sha256 TEXT NOT NULL,
  expected_content_sha256 TEXT NOT NULL DEFAULT '',
  target_path TEXT NOT NULL,
  outcome TEXT NOT NULL,
  applied_sha256 TEXT NOT NULL DEFAULT '',
  owner_id TEXT NOT NULL DEFAULT '',
  in_flight INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
);

CREATE TABLE managed_launches (
  run_id TEXT NOT NULL,
  harness_kind TEXT NOT NULL,
  native_session_id TEXT NOT NULL,
  repository_slug TEXT NOT NULL DEFAULT '',
  worktree_path TEXT NOT NULL,
  toplevel_fs_id TEXT NOT NULL,
  git_dir_fs_id TEXT NOT NULL,
  common_dir_fs_id TEXT NOT NULL,
  launched_at TEXT NOT NULL,
  PRIMARY KEY (run_id, harness_kind, native_session_id)
);

CREATE TABLE switch_receipts (
  switch_id TEXT PRIMARY KEY,
  seeded_target_session_id TEXT NOT NULL,
  marker_sha256 TEXT NOT NULL,
  source_session_id TEXT NOT NULL,
  source_harness_kind TEXT NOT NULL DEFAULT '',
  source_incarnation_seq INTEGER NOT NULL,
  target_incarnation_seq INTEGER NOT NULL DEFAULT 1,
  target_up_to_turn_seq INTEGER NOT NULL DEFAULT 0,
  entry_digests_json TEXT NOT NULL DEFAULT '[]',
  recorded_at TEXT NOT NULL
);

CREATE TABLE collector_cursors (
  source_id TEXT PRIMARY KEY,
  revision INTEGER NOT NULL,
  cursor_json BLOB NOT NULL
);

CREATE TABLE collector_outbox (
  source_id TEXT PRIMARY KEY,
  stage_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  stage_json BLOB NOT NULL
);

CREATE TABLE collector_quarantine_receipts (
  receipt_id TEXT PRIMARY KEY,
  source_id TEXT NOT NULL,
  receipt_json BLOB NOT NULL,
  created_at TEXT NOT NULL,
  delivered_at TEXT
);`
