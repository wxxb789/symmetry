package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Worktree claim and harness state errors.
var (
	// ErrWorktreeClaimed reports a second run holding the physical writer lock.
	ErrWorktreeClaimed = errors.New("worktree already has a writer")
	// ErrWorktreeLockOwner reports a release attempt by a different owner.
	ErrWorktreeLockOwner = errors.New("worktree lock is owned by another run")
	// ErrWorktreeStopProofRequired reports a release without a WaitStopped proof.
	ErrWorktreeStopProofRequired = errors.New("worktree release requires a same-owner WaitStopped proof")
	// ErrWorktreeReleaseNotProven reports a release with no durable supervisor receipt.
	ErrWorktreeReleaseNotProven = errors.New("worktree release requires a durable supervisor stop receipt")
	// ErrLaunchAlreadyActive reports a duplicate physical launch for the same worktree.
	ErrLaunchAlreadyActive = errors.New("worktree already has an active supervised launch incarnation")
	// ErrMergeApplyInFlight reports a concurrent live merge-proposal apply already owning the proposal.
	ErrMergeApplyInFlight = errors.New("merge_proposal_apply_in_flight")
)

var enrollmentScopedTables = []string{
	"local_worktrees",
	"local_worktree_locks",
	"worktree_releases",
	"managed_launches",
	"switch_receipts",
	"harness_bundles",
	"harness_state",
	"harness_approvals",
	"harness_proposals",
	"harness_merge_apply_intents",
}

const worktreeSchema = `
CREATE TABLE IF NOT EXISTS local_worktrees (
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

CREATE UNIQUE INDEX IF NOT EXISTS local_worktrees_identity
  ON local_worktrees (git_dir_fs_id, toplevel_fs_id);

CREATE TABLE IF NOT EXISTS local_worktree_locks (
  worktree_id TEXT PRIMARY KEY,
  owner_run_id TEXT NOT NULL,
  owner_session_id TEXT NOT NULL,
  launch_id TEXT NOT NULL DEFAULT '',
  receipt_id TEXT NOT NULL DEFAULT '',
  claim_id TEXT NOT NULL DEFAULT '',
  generation INTEGER NOT NULL DEFAULT 0,
  runtime_epoch INTEGER NOT NULL DEFAULT 0,
  launch_state TEXT NOT NULL DEFAULT 'started',
  state TEXT NOT NULL,
  claimed_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS harness_bundles (
  revision_id TEXT PRIMARY KEY,
  revision INTEGER NOT NULL,
  manifest_sha256 TEXT NOT NULL,
  git_commit_oid TEXT NOT NULL DEFAULT '',
  approved_by_user_id TEXT NOT NULL DEFAULT '',
  approved_at TEXT NOT NULL DEFAULT '',
  artifacts TEXT NOT NULL DEFAULT '[]',
  fetched_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS harness_state (
  scope TEXT PRIMARY KEY,
  revision_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  manifest_sha256 TEXT NOT NULL,
  state TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS harness_approvals (
  artifact_id TEXT NOT NULL,
  content_sha256 TEXT NOT NULL,
  approved_by_user_id TEXT NOT NULL DEFAULT '',
  approved_at TEXT NOT NULL,
  PRIMARY KEY (artifact_id, content_sha256)
);

CREATE TABLE IF NOT EXISTS harness_proposals (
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

CREATE TABLE IF NOT EXISTS worktree_releases (
  worktree_id TEXT NOT NULL,
  owner_run_id TEXT NOT NULL,
  owner_session_id TEXT NOT NULL,
  launch_id TEXT NOT NULL DEFAULT '',
  receipt_id TEXT NOT NULL DEFAULT '',
  claim_id TEXT NOT NULL DEFAULT '',
  generation INTEGER NOT NULL DEFAULT 0,
  runtime_epoch INTEGER NOT NULL DEFAULT 0,
  os_mechanism TEXT NOT NULL,
  pid INTEGER NOT NULL,
  proven_at TEXT NOT NULL,
  acknowledged_at TEXT,
  last_attempt_at TEXT NOT NULL DEFAULT '',
  ready_for_release INTEGER NOT NULL DEFAULT 1,
  task_id TEXT NOT NULL DEFAULT '',
  worktree_path TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (worktree_id, owner_run_id)
);

CREATE TABLE IF NOT EXISTS harness_merge_apply_intents (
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

CREATE TABLE IF NOT EXISTS managed_launches (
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

CREATE TABLE IF NOT EXISTS switch_receipts (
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
`

// harnessProposalColumns are added to a pre-existing harness_proposals table so
// an upgraded database keeps the reviewed patch and preview binding.
var harnessProposalColumns = []struct{ name, definition string }{
	{"managed_patch", "TEXT NOT NULL DEFAULT ''"},
	{"preview_sha256", "TEXT NOT NULL DEFAULT ''"},
	{"consented_at", "TEXT NOT NULL DEFAULT ''"},
	{"applied_at", "TEXT NOT NULL DEFAULT ''"},
}

var worktreeLockColumns = []struct{ name, definition string }{
	{"launch_id", "TEXT NOT NULL DEFAULT ''"},
	{"receipt_id", "TEXT NOT NULL DEFAULT ''"},
	{"claim_id", "TEXT NOT NULL DEFAULT ''"},
	{"generation", "INTEGER NOT NULL DEFAULT 0"},
	{"runtime_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"launch_state", "TEXT NOT NULL DEFAULT 'started'"},
	{"switch_id", "TEXT NOT NULL DEFAULT ''"},
}

var switchSeedAttemptColumns = []struct{ name, definition string }{
	{"stop_proof_json", "TEXT NOT NULL DEFAULT ''"},
}

var worktreeReleaseColumns = []struct{ name, definition string }{
	{"launch_id", "TEXT NOT NULL DEFAULT ''"},
	{"receipt_id", "TEXT NOT NULL DEFAULT ''"},
	{"claim_id", "TEXT NOT NULL DEFAULT ''"},
	{"generation", "INTEGER NOT NULL DEFAULT 0"},
	{"runtime_epoch", "INTEGER NOT NULL DEFAULT 0"},
	{"last_attempt_at", "TEXT NOT NULL DEFAULT ''"},
	{"ready_for_release", "INTEGER NOT NULL DEFAULT 1"},
	{"task_id", "TEXT NOT NULL DEFAULT ''"},
	{"worktree_path", "TEXT NOT NULL DEFAULT ''"},
}

var mergeApplyIntentColumns = []struct{ name, definition string }{
	{"attempt_id", "TEXT NOT NULL DEFAULT ''"},
	{"expected_content_sha256", "TEXT NOT NULL DEFAULT ''"},
	{"bundle_revision_id", "TEXT NOT NULL DEFAULT ''"},
	{"manifest_sha256", "TEXT NOT NULL DEFAULT ''"},
	{"artifact_id", "TEXT NOT NULL DEFAULT ''"},
	{"owner_id", "TEXT NOT NULL DEFAULT ''"},
	{"in_flight", "INTEGER NOT NULL DEFAULT 0"},
}

func (s *Store) applyWorktreeSchema(ctx context.Context) error {
	if _, err := s.writeDB.ExecContext(ctx, worktreeSchema); err != nil {
		return fmt.Errorf("apply worktree schema: %w", classify(err))
	}
	if err := s.ensureColumn(ctx, "enrollment", "scope", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	for _, column := range harnessProposalColumns {
		if err := s.ensureColumn(ctx, "harness_proposals", column.name, column.definition); err != nil {
			return err
		}
	}
	for _, column := range worktreeLockColumns {
		if err := s.ensureColumn(ctx, "local_worktree_locks", column.name, column.definition); err != nil {
			return err
		}
	}
	for _, column := range worktreeReleaseColumns {
		if err := s.ensureColumn(ctx, "worktree_releases", column.name, column.definition); err != nil {
			return err
		}
	}
	for _, column := range mergeApplyIntentColumns {
		if err := s.ensureColumn(ctx, "harness_merge_apply_intents", column.name, column.definition); err != nil {
			return err
		}
	}
	for _, column := range switchSeedAttemptColumns {
		if err := s.ensureColumn(ctx, "switch_seed_attempts", column.name, column.definition); err != nil {
			return err
		}
	}
	return nil
}

// ensureColumn adds one column when an existing table predates it.
func (s *Store) ensureColumn(ctx context.Context, table, column, definition string) error {
	rows, err := s.writeDB.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return fmt.Errorf("inspect %s columns: %w", table, classify(err))
	}
	defer rows.Close()

	for rows.Next() {
		var position int
		var name, kind string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&position, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return classify(err)
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return classify(err)
	}
	rows.Close()
	if _, err := s.writeDB.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+column+` `+definition); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, column, classify(err))
	}
	return nil
}

// AdoptEnrollmentScope binds every cached harness and worktree row to the
// enrollment that produced it. When the persisted scope is absent or belongs to
// another Control/instance pair, the namespaced state is cleared before use so
// a replacement enrollment can never inherit foreign authority. Once bound on
// a Store handle, every dependent read/write verifies atomically against the
// active enrollment row so a stale runtime cannot commit writes after another
// command switches enrollment.
func (s *Store) AdoptEnrollmentScope(ctx context.Context, scope string) error {
	if scope == "" {
		return errors.New("enrollment scope is required")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	var stored, instanceID, controlURL string
	err = tx.QueryRowContext(ctx, `SELECT scope, instance_id, control_url FROM enrollment WHERE id = 1`).
		Scan(&stored, &instanceID, &controlURL)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEnrollmentScopeMismatch
	}
	if err != nil {
		return fmt.Errorf("read enrollment scope: %w", classify(err))
	}
	activeIdentityScope := EnrollmentScope(controlURL, instanceID)
	// Never overwrite a newer enrollment with a stale runtime's earlier identity.
	if activeIdentityScope != scope {
		return ErrEnrollmentScopeMismatch
	}
	if stored == scope {
		if err := tx.Commit(); err != nil {
			return classify(err)
		}
		s.boundScope = scope
		return nil
	}

	// Upgraded unscoped row (stored == "") or mismatched stored scope: clear
	// dependent tables and stamp the active enrollment's verified scope.
	for _, table := range enrollmentScopedTables {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			return fmt.Errorf("clear foreign enrollment state in %s: %w", table, classify(err))
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE enrollment SET scope = ? WHERE id = 1`, scope); err != nil {
		return fmt.Errorf("bind enrollment scope: %w", classify(err))
	}
	if err := tx.Commit(); err != nil {
		return classify(err)
	}
	s.boundScope = scope
	return nil
}

// VerifyAndBindEnrollmentScope non-destructively checks that the persisted
// enrollment row already carries the exact active `scope` and pins it on this
// Store handle without deleting any local worktree_releases or lock rows.
// Empty or mismatched stored scopes fail closed with ErrEnrollmentScopeMismatch.
func (s *Store) VerifyAndBindEnrollmentScope(ctx context.Context, scope string) error {
	if scope == "" {
		return errors.New("enrollment scope is required")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	var stored, instanceID, controlURL string
	err = tx.QueryRowContext(ctx, `SELECT scope, instance_id, control_url FROM enrollment WHERE id = 1`).
		Scan(&stored, &instanceID, &controlURL)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEnrollmentScopeMismatch
	}
	if err != nil {
		return fmt.Errorf("read enrollment scope: %w", classify(err))
	}
	if stored == "" || stored != scope || EnrollmentScope(controlURL, instanceID) != scope {
		return ErrEnrollmentScopeMismatch
	}
	if err := tx.Commit(); err != nil {
		return classify(err)
	}
	s.boundScope = scope
	return nil
}

// verifyEnrollmentScopeTx atomically checks inside a SQLite transaction that
// the active enrollment row still matches this store's pinned scope.
func (s *Store) verifyEnrollmentScopeTx(ctx context.Context, tx *sql.Tx) error {
	if s.boundScope == "" {
		return nil
	}
	var stored, instanceID, controlURL string
	err := tx.QueryRowContext(ctx, `SELECT scope, instance_id, control_url FROM enrollment WHERE id = 1`).
		Scan(&stored, &instanceID, &controlURL)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEnrollmentScopeMismatch
	}
	if err != nil {
		return classify(err)
	}
	if stored != s.boundScope || EnrollmentScope(controlURL, instanceID) != s.boundScope {
		return ErrEnrollmentScopeMismatch
	}
	return nil
}

// beginScopedRead opens one SQLite read-only transaction (`BEGIN DEFERRED`)
// and verifies the active enrollment scope inside that same snapshot before
// returning the transaction. All enrollment-scoped reads execute their query
// inside this single snapshot so a stale handle can never observe rows from a
// replacement enrollment written concurrently.
func (s *Store) beginScopedRead(ctx context.Context) (*sql.Tx, error) {
	s.writeMu.Lock()
	scope := s.boundScope
	s.writeMu.Unlock()

	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, classify(err)
	}
	if scope == "" {
		return tx, nil
	}
	var stored, instanceID, controlURL string
	err = tx.QueryRowContext(ctx, `SELECT scope, instance_id, control_url FROM enrollment WHERE id = 1`).
		Scan(&stored, &instanceID, &controlURL)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, ErrEnrollmentScopeMismatch
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, classify(err)
	}
	if stored != scope || EnrollmentScope(controlURL, instanceID) != scope {
		_ = tx.Rollback()
		return nil, ErrEnrollmentScopeMismatch
	}
	return tx, nil
}

// Worktree is one physically identified Git worktree on this host.
type Worktree struct {
	WorktreeID       string
	GitDirFSID       string
	ToplevelFSID     string
	GitCommonDirFSID string
	Toplevel         string
	GitDir           string
	DisplayPath      string
	RegisteredAt     time.Time
	ReportedAt       time.Time
}

// RegisterWorktree inserts or refreshes one physical worktree identity.
func (s *Store) RegisterWorktree(ctx context.Context, worktree Worktree) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if worktree.WorktreeID == "" || worktree.GitDirFSID == "" || worktree.ToplevelFSID == "" {
		return errors.New("worktree identity is required")
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	var existing string
	err = tx.QueryRowContext(ctx, `
SELECT worktree_id FROM local_worktrees WHERE git_dir_fs_id = ? AND toplevel_fs_id = ?`,
		worktree.GitDirFSID, worktree.ToplevelFSID).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("look up worktree identity: %w", classify(err))
	}
	if existing != "" && existing != worktree.WorktreeID {
		return fmt.Errorf("worktree identity %s collides with %s", worktree.WorktreeID, existing)
	}

	registeredAt := worktree.RegisteredAt
	if registeredAt.IsZero() {
		registeredAt = time.Now().UTC()
	}
	reported := ""
	if !worktree.ReportedAt.IsZero() {
		reported = formatTime(worktree.ReportedAt)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO local_worktrees
  (worktree_id, git_dir_fs_id, toplevel_fs_id, git_common_dir_fs_id, toplevel, git_dir, display_path, registered_at, reported_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))
ON CONFLICT (worktree_id) DO UPDATE SET
  git_common_dir_fs_id = excluded.git_common_dir_fs_id,
  toplevel = excluded.toplevel,
  git_dir = excluded.git_dir,
  display_path = excluded.display_path,
  reported_at = COALESCE(excluded.reported_at, local_worktrees.reported_at)`,
		worktree.WorktreeID,
		worktree.GitDirFSID,
		worktree.ToplevelFSID,
		worktree.GitCommonDirFSID,
		worktree.Toplevel,
		worktree.GitDir,
		worktree.DisplayPath,
		formatTime(registeredAt),
		reported,
	)
	if err != nil {
		return fmt.Errorf("register worktree: %w", classify(err))
	}
	return classify(tx.Commit())
}

// Worktrees lists every registered physical worktree.
func (s *Store) Worktrees(ctx context.Context) ([]Worktree, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT worktree_id, git_dir_fs_id, toplevel_fs_id, git_common_dir_fs_id, toplevel, git_dir, display_path, registered_at, reported_at
FROM local_worktrees ORDER BY worktree_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var worktrees []Worktree
	for rows.Next() {
		var worktree Worktree
		var registeredAt string
		var reportedAt sql.NullString
		if err := rows.Scan(
			&worktree.WorktreeID,
			&worktree.GitDirFSID,
			&worktree.ToplevelFSID,
			&worktree.GitCommonDirFSID,
			&worktree.Toplevel,
			&worktree.GitDir,
			&worktree.DisplayPath,
			&registeredAt,
			&reportedAt,
		); err != nil {
			return nil, classify(err)
		}
		if worktree.RegisteredAt, err = parseTime(registeredAt); err != nil {
			return nil, err
		}
		if reportedAt.Valid {
			if worktree.ReportedAt, err = parseTime(reportedAt.String); err != nil {
				return nil, err
			}
		}
		worktrees = append(worktrees, worktree)
	}
	return worktrees, classify(rows.Err())
}

// MarkWorktreesReported records that Control accepted a heartbeat for these worktrees.
func (s *Store) MarkWorktreesReported(ctx context.Context, worktreeIDs []string, at time.Time) error {
	if len(worktreeIDs) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	if at.IsZero() {
		at = time.Now().UTC()
	}
	statement, err := tx.PrepareContext(ctx, `UPDATE local_worktrees SET reported_at = ? WHERE worktree_id = ?`)
	if err != nil {
		return classify(err)
	}
	defer statement.Close()

	for _, worktreeID := range worktreeIDs {
		if _, err := statement.ExecContext(ctx, formatTime(at), worktreeID); err != nil {
			return fmt.Errorf("mark worktree %s reported: %w", worktreeID, classify(err))
		}
	}
	return classify(tx.Commit())
}

// Supervised launch incarnation lifecycle states in local_worktree_locks.
const (
	LaunchStateAdmitting = "admitting"
	LaunchStateStarting  = "starting"
	LaunchStateStarted   = "started"
	LaunchStateStopped   = "stopped"
)

// WorktreeLock is the local physical writer claim.
type WorktreeLock struct {
	WorktreeID     string
	OwnerRunID     string
	OwnerSessionID string
	LaunchID       string
	ReceiptID      string
	ClaimID        string
	Generation     int64
	RuntimeEpoch   int64
	LaunchState    string
	State          string
	ClaimedAt      time.Time
	UpdatedAt      time.Time
}

// AcquireWorktreeLock takes or retains the writer claim for one exact owner.
// Admission is strictly exclusive per physical launch incarnation: a second
// launch seeing an already active (`admitting`/`starting`/`started`) lock fails
// with ErrLaunchAlreadyActive instead of reusing the launch_id or starting a
// second process tree. Acquiring a fresh incarnation invalidates any
// stale prior stop receipt for `(worktree_id, owner_run_id)`.
func (s *Store) AcquireWorktreeLock(ctx context.Context, lock WorktreeLock) error {
	_, err := s.acquireWorktreeLock(ctx, lock, false)
	return err
}

// ReconcileAdmittingWorktreeLock either acquires a brand-new `admitting` row
// for lock, or re-enters an existing `admitting` row ONLY when the caller
// presents the exact same `(worktree_id, owner_run_id, owner_session_id,
// claim_id, generation, runtime_epoch)` tuple and no process start has been
// granted yet (state is still `admitting`, never `starting`/`started`). It
// returns the durable LaunchID bound to the admitting row so the caller
// reconciles the exact same launch_id against Control before atomically
// CAS-ing `admitting -> starting`.
func (s *Store) ReconcileAdmittingWorktreeLock(ctx context.Context, lock WorktreeLock) (WorktreeLock, error) {
	lock.LaunchState = LaunchStateAdmitting
	return s.acquireWorktreeLock(ctx, lock, true)
}

func (s *Store) acquireWorktreeLock(ctx context.Context, lock WorktreeLock, allowAdmittingRetry bool) (WorktreeLock, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if lock.WorktreeID == "" || lock.OwnerRunID == "" || lock.OwnerSessionID == "" {
		return WorktreeLock{}, errors.New("worktree lock owner is required")
	}
	if lock.State == "" {
		lock.State = "writer"
	}
	if lock.LaunchState == "" {
		lock.LaunchState = LaunchStateStarted
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return WorktreeLock{}, classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return WorktreeLock{}, err
	}

	now := time.Now().UTC()
	if lock.ClaimedAt.IsZero() {
		lock.ClaimedAt = now
	}
	lock.UpdatedAt = now

	var ownerRunID, ownerSessionID, existingLaunchID, existingReceiptID, existingClaimID, existingLaunchState string
	var existingGeneration, existingEpoch int64
	err = tx.QueryRowContext(ctx, `
SELECT owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, launch_state
FROM local_worktree_locks WHERE worktree_id = ?`, lock.WorktreeID).
		Scan(&ownerRunID, &ownerSessionID, &existingLaunchID, &existingReceiptID, &existingClaimID, &existingGeneration, &existingEpoch, &existingLaunchState)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return WorktreeLock{}, fmt.Errorf("read worktree lock: %w", classify(err))
	}

	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO local_worktree_locks
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, launch_state, state, claimed_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			lock.WorktreeID, lock.OwnerRunID, lock.OwnerSessionID, lock.LaunchID, lock.ReceiptID,
			lock.ClaimID, lock.Generation, lock.RuntimeEpoch, lock.LaunchState, lock.State,
			formatTime(lock.ClaimedAt), formatTime(now)); err != nil {
			return WorktreeLock{}, fmt.Errorf("acquire worktree lock: %w", classify(err))
		}
		// Reacquisition invalidates any prior stop receipt for this owner so an
		// old stop proof can never be replayed to release the new incarnation.
		if _, err := tx.ExecContext(ctx, `
DELETE FROM worktree_releases WHERE worktree_id = ? AND owner_run_id = ?`,
			lock.WorktreeID, lock.OwnerRunID); err != nil {
			return WorktreeLock{}, fmt.Errorf("invalidate prior stop receipt: %w", classify(err))
		}
		if err := classify(tx.Commit()); err != nil {
			return WorktreeLock{}, err
		}
		return lock, nil
	}

	if ownerRunID != lock.OwnerRunID || ownerSessionID != lock.OwnerSessionID {
		return WorktreeLock{}, fmt.Errorf("%w: %s is held by run %s session %s", ErrWorktreeClaimed, lock.WorktreeID, ownerRunID, ownerSessionID)
	}
	// Safe lost-ACK recovery: an `admitting` row means Control claim admission
	// was interrupted BEFORE StartTree was ever authorized. Re-entering with
	// the exact same owner+fence tuple reuses the persisted launch_id so
	// Control's idempotent claim can finish, while the subsequent atomic CAS
	// (`admitting -> starting`) guarantees at most one caller can ever start a
	// process tree.
	if allowAdmittingRetry &&
		existingLaunchID != "" &&
		existingLaunchState == LaunchStateAdmitting &&
		existingClaimID != "" &&
		existingClaimID == lock.ClaimID &&
		existingGeneration == lock.Generation &&
		existingEpoch == lock.RuntimeEpoch {
		if _, err := tx.ExecContext(ctx, `
UPDATE local_worktree_locks SET updated_at = ?
WHERE worktree_id = ? AND launch_id = ? AND launch_state = ?`,
			formatTime(now), lock.WorktreeID, existingLaunchID, LaunchStateAdmitting); err != nil {
			return WorktreeLock{}, fmt.Errorf("reconcile admitting worktree lock: %w", classify(err))
		}
		if err := classify(tx.Commit()); err != nil {
			return WorktreeLock{}, err
		}
		lock.LaunchID = existingLaunchID
		if existingReceiptID != "" {
			lock.ReceiptID = existingReceiptID
		}
		lock.LaunchState = LaunchStateAdmitting
		return lock, nil
	}
	// Every writer claim is bound to one physical launch incarnation; a
	// differing launch_id or promoting an empty/mismatched lock is rejected.
	if existingLaunchID != lock.LaunchID {
		return WorktreeLock{}, fmt.Errorf("%w: %s is held by launch %s", ErrLaunchAlreadyActive, lock.WorktreeID, existingLaunchID)
	}
	// Once a physical launch incarnation exists with a non-empty launch_id,
	// any second AcquireWorktreeLock attempt for the same worktree MUST fail
	// with ErrLaunchAlreadyActive so a second live process can never be started
	// under a reused launch_id.
	if existingLaunchID != "" && (existingLaunchState == LaunchStateAdmitting || existingLaunchState == LaunchStateStarting || existingLaunchState == LaunchStateStarted) {
		return WorktreeLock{}, fmt.Errorf("%w: %s already has active launch %s (%s)", ErrLaunchAlreadyActive, lock.WorktreeID, existingLaunchID, existingLaunchState)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE local_worktree_locks
SET launch_id = ?, receipt_id = COALESCE(NULLIF(?, ''), receipt_id),
    claim_id = COALESCE(NULLIF(?, ''), claim_id),
    generation = CASE WHEN ? > 0 THEN ? ELSE generation END,
    runtime_epoch = ?,
    launch_state = ?, state = ?, updated_at = ?
WHERE worktree_id = ?`,
		existingLaunchID, lock.ReceiptID, lock.ClaimID, lock.Generation, lock.Generation,
		lock.RuntimeEpoch, lock.LaunchState, lock.State, formatTime(now), lock.WorktreeID); err != nil {
		return WorktreeLock{}, fmt.Errorf("retain worktree lock: %w", classify(err))
	}
	if err := classify(tx.Commit()); err != nil {
		return WorktreeLock{}, err
	}
	return lock, nil
}

// TransitionWorktreeLockLaunchState atomically advances an existing local
// writer lock for the exact incarnation `(worktree_id, owner_run_id,
// owner_session_id, launch_id)` from expectedFrom to nextState.
func (s *Store) TransitionWorktreeLockLaunchState(
	ctx context.Context,
	worktreeID, ownerRunID, ownerSessionID, launchID, expectedFrom, nextState string,
) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if worktreeID == "" || ownerRunID == "" || ownerSessionID == "" || launchID == "" {
		return errors.New("worktree lock incarnation identity is required")
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx, `
UPDATE local_worktree_locks
SET launch_state = ?, updated_at = ?
WHERE worktree_id = ? AND owner_run_id = ? AND owner_session_id = ? AND launch_id = ? AND launch_state = ?`,
		nextState, formatTime(time.Now().UTC()), worktreeID, ownerRunID, ownerSessionID, launchID, expectedFrom)
	if err != nil {
		return fmt.Errorf("transition worktree lock launch state: %w", classify(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return classify(err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s launch %s is not in state %s", ErrLaunchAlreadyActive, worktreeID, launchID, expectedFrom)
	}
	return classify(tx.Commit())
}

// WorktreeLockFor returns the current writer claim for a worktree.
func (s *Store) WorktreeLockFor(ctx context.Context, worktreeID string) (*WorktreeLock, bool, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	var lock WorktreeLock
	var claimedAt, updatedAt string
	err = tx.QueryRowContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, launch_state, state, claimed_at, updated_at
FROM local_worktree_locks WHERE worktree_id = ?`, worktreeID).Scan(
		&lock.WorktreeID, &lock.OwnerRunID, &lock.OwnerSessionID, &lock.LaunchID, &lock.ReceiptID,
		&lock.ClaimID, &lock.Generation, &lock.RuntimeEpoch, &lock.LaunchState, &lock.State, &claimedAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, classify(err)
	}
	parsedClaim, err := parseTime(claimedAt)
	if err != nil {
		return nil, false, err
	}
	parsedUpdate, err := parseTime(updatedAt)
	if err != nil {
		return nil, false, err
	}
	lock.ClaimedAt, lock.UpdatedAt = parsedClaim, parsedUpdate
	return &lock, true, nil
}

// WorktreeLocks lists every local writer claim.
func (s *Store) WorktreeLocks(ctx context.Context) ([]WorktreeLock, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, launch_state, state, claimed_at, updated_at
FROM local_worktree_locks ORDER BY worktree_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var locks []WorktreeLock
	for rows.Next() {
		var lock WorktreeLock
		var claimedAt, updatedAt string
		if err := rows.Scan(
			&lock.WorktreeID, &lock.OwnerRunID, &lock.OwnerSessionID, &lock.LaunchID, &lock.ReceiptID,
			&lock.ClaimID, &lock.Generation, &lock.RuntimeEpoch, &lock.LaunchState, &lock.State, &claimedAt, &updatedAt,
		); err != nil {
			return nil, classify(err)
		}
		if lock.ClaimedAt, err = parseTime(claimedAt); err != nil {
			return nil, err
		}
		if lock.UpdatedAt, err = parseTime(updatedAt); err != nil {
			return nil, err
		}
		locks = append(locks, lock)
	}
	return locks, classify(rows.Err())
}

// ReleaseWorktreeLock clears a claim only for the same owner with a durable
// WaitStopped proof. Turn completion never reaches this method.
func (s *Store) ReleaseWorktreeLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID string, waitStopped bool) error {
	if !waitStopped {
		return ErrWorktreeStopProofRequired
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	var currentOwner, currentSession string
	err = tx.QueryRowContext(ctx, `
SELECT owner_run_id, owner_session_id FROM local_worktree_locks WHERE worktree_id = ?`, worktreeID).
		Scan(&currentOwner, &currentSession)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read worktree lock: %w", classify(err))
	}
	if currentOwner != ownerRunID || currentSession != ownerSessionID {
		return fmt.Errorf("%w: %s is held by run %s session %s", ErrWorktreeLockOwner, worktreeID, currentOwner, currentSession)
	}

	if _, err := tx.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND owner_run_id = ? AND owner_session_id = ?`,
		worktreeID, ownerRunID, ownerSessionID); err != nil {
		return fmt.Errorf("release worktree lock: %w", classify(err))
	}
	return classify(tx.Commit())
}

// AbortAdmittingWorktreeLock rolls back a local writer reservation ONLY when
// the row is still in `admitting` state for the exact `(worktree_id,
// owner_run_id, owner_session_id, launch_id)` incarnation. A rejected replay
// can therefore never delete a `starting` or `started` row owned by a
// concurrent winner.
func (s *Store) AbortAdmittingWorktreeLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID, launchID string) error {
	if worktreeID == "" || ownerRunID == "" || ownerSessionID == "" || launchID == "" {
		return errors.New("admitting worktree lock incarnation identity is required")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND owner_run_id = ? AND owner_session_id = ? AND launch_id = ? AND launch_state = ?`,
		worktreeID, ownerRunID, ownerSessionID, launchID, LaunchStateAdmitting); err != nil {
		return fmt.Errorf("abort admitting worktree lock: %w", classify(err))
	}
	return classify(tx.Commit())
}
