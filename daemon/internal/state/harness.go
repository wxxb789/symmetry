package state

import (
	"context"
	"database/sql"
	"encoding/json"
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
)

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
  os_mechanism TEXT NOT NULL,
  pid INTEGER NOT NULL,
  proven_at TEXT NOT NULL,
  acknowledged_at TEXT,
  PRIMARY KEY (worktree_id, owner_run_id)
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
// a replacement enrollment can never inherit foreign authority.
func (s *Store) AdoptEnrollmentScope(ctx context.Context, scope string) error {
	if scope == "" {
		return errors.New("enrollment scope is required")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var stored string
	err := s.writeDB.QueryRowContext(ctx, `SELECT scope FROM enrollment WHERE id = 1`).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read enrollment scope: %w", classify(err))
	}
	if stored == scope {
		return nil
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, table := range []string{
		"local_worktrees",
		"local_worktree_locks",
		"worktree_releases",
		"harness_bundles",
		"harness_state",
		"harness_approvals",
		"harness_proposals",
	} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			return fmt.Errorf("clear foreign enrollment state in %s: %w", table, classify(err))
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE enrollment SET scope = ? WHERE id = 1`, scope); err != nil {
		return fmt.Errorf("bind enrollment scope: %w", classify(err))
	}
	return classify(tx.Commit())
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

	var existing string
	err := s.writeDB.QueryRowContext(ctx, `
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

	_, err = s.writeDB.ExecContext(ctx, `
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
	return nil
}

// Worktrees lists every registered physical worktree.
func (s *Store) Worktrees(ctx context.Context) ([]Worktree, error) {
	rows, err := s.readDB.QueryContext(ctx, `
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

	if at.IsZero() {
		at = time.Now().UTC()
	}
	statement, err := s.writeDB.PrepareContext(ctx, `UPDATE local_worktrees SET reported_at = ? WHERE worktree_id = ?`)
	if err != nil {
		return classify(err)
	}
	defer statement.Close()

	for _, worktreeID := range worktreeIDs {
		if _, err := statement.ExecContext(ctx, formatTime(at), worktreeID); err != nil {
			return fmt.Errorf("mark worktree %s reported: %w", worktreeID, classify(err))
		}
	}
	return nil
}

// WorktreeLock is the local physical writer claim.
type WorktreeLock struct {
	WorktreeID     string
	OwnerRunID     string
	OwnerSessionID string
	State          string
	ClaimedAt      time.Time
	UpdatedAt      time.Time
}

// AcquireWorktreeLock takes or retains the writer claim for one exact owner.
func (s *Store) AcquireWorktreeLock(ctx context.Context, lock WorktreeLock) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if lock.WorktreeID == "" || lock.OwnerRunID == "" || lock.OwnerSessionID == "" {
		return errors.New("worktree lock owner is required")
	}
	if lock.State == "" {
		lock.State = "writer"
	}

	now := time.Now().UTC()
	if lock.ClaimedAt.IsZero() {
		lock.ClaimedAt = now
	}

	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, state, claimed_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (worktree_id) DO UPDATE SET
  owner_run_id = excluded.owner_run_id,
  owner_session_id = excluded.owner_session_id,
  state = excluded.state,
  updated_at = excluded.updated_at
WHERE local_worktree_locks.owner_run_id = excluded.owner_run_id
  AND local_worktree_locks.owner_session_id = excluded.owner_session_id`,
		lock.WorktreeID, lock.OwnerRunID, lock.OwnerSessionID, lock.State, formatTime(lock.ClaimedAt), formatTime(now))
	if err != nil {
		return fmt.Errorf("acquire worktree lock: %w", classify(err))
	}

	var ownerRunID, ownerSessionID string
	err = s.writeDB.QueryRowContext(ctx, `
SELECT owner_run_id, owner_session_id FROM local_worktree_locks WHERE worktree_id = ?`, lock.WorktreeID).
		Scan(&ownerRunID, &ownerSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("worktree lock vanished after acquire")
	}
	if err != nil {
		return fmt.Errorf("read worktree lock: %w", classify(err))
	}
	if ownerRunID != lock.OwnerRunID || ownerSessionID != lock.OwnerSessionID {
		return fmt.Errorf("%w: %s is held by run %s session %s", ErrWorktreeClaimed, lock.WorktreeID, ownerRunID, ownerSessionID)
	}
	return nil
}

// WorktreeLockFor returns the current writer claim for a worktree.
func (s *Store) WorktreeLockFor(ctx context.Context, worktreeID string) (*WorktreeLock, bool, error) {
	var lock WorktreeLock
	var claimedAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, state, claimed_at, updated_at
FROM local_worktree_locks WHERE worktree_id = ?`, worktreeID).Scan(
		&lock.WorktreeID, &lock.OwnerRunID, &lock.OwnerSessionID, &lock.State, &claimedAt, &updatedAt)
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
	rows, err := s.readDB.QueryContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, state, claimed_at, updated_at
FROM local_worktree_locks ORDER BY worktree_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var locks []WorktreeLock
	for rows.Next() {
		var lock WorktreeLock
		var claimedAt, updatedAt string
		if err := rows.Scan(&lock.WorktreeID, &lock.OwnerRunID, &lock.OwnerSessionID, &lock.State, &claimedAt, &updatedAt); err != nil {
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

	var currentOwner, currentSession string
	err := s.writeDB.QueryRowContext(ctx, `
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

	if _, err := s.writeDB.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND owner_run_id = ? AND owner_session_id = ?`,
		worktreeID, ownerRunID, ownerSessionID); err != nil {
		return fmt.Errorf("release worktree lock: %w", classify(err))
	}
	return nil
}

// HarnessBundle is the cached selected Team Harness Bundle revision.
type HarnessBundle struct {
	RevisionID       string
	Revision         int64
	ManifestSHA256   string
	GitCommitOID     string
	ApprovedByUserID string
	ApprovedAt       time.Time
	Artifacts        []byte
	FetchedAt        time.Time
}

// SaveHarnessBundle caches one fetched immutable revision.
func (s *Store) SaveHarnessBundle(ctx context.Context, bundle HarnessBundle) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if bundle.RevisionID == "" || bundle.ManifestSHA256 == "" {
		return errors.New("harness bundle identity is required")
	}
	if bundle.FetchedAt.IsZero() {
		bundle.FetchedAt = time.Now().UTC()
	}
	approvedAt := ""
	if !bundle.ApprovedAt.IsZero() {
		approvedAt = formatTime(bundle.ApprovedAt)
	}
	if len(bundle.Artifacts) == 0 {
		bundle.Artifacts = []byte("[]")
	}

	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO harness_bundles
  (revision_id, revision, manifest_sha256, git_commit_oid, approved_by_user_id, approved_at, artifacts, fetched_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (revision_id) DO UPDATE SET
  revision = excluded.revision,
  manifest_sha256 = excluded.manifest_sha256,
  git_commit_oid = excluded.git_commit_oid,
  approved_by_user_id = excluded.approved_by_user_id,
  approved_at = excluded.approved_at,
  artifacts = excluded.artifacts,
  fetched_at = excluded.fetched_at`,
		bundle.RevisionID, bundle.Revision, bundle.ManifestSHA256, bundle.GitCommitOID,
		bundle.ApprovedByUserID, approvedAt, string(bundle.Artifacts), formatTime(bundle.FetchedAt))
	if err != nil {
		return fmt.Errorf("save harness bundle: %w", classify(err))
	}
	return nil
}

// HarnessBundle returns the highest cached revision.
func (s *Store) HarnessBundle(ctx context.Context) (*HarnessBundle, error) {
	row := s.readDB.QueryRowContext(ctx, `
SELECT revision_id, revision, manifest_sha256, git_commit_oid, approved_by_user_id, approved_at, artifacts, fetched_at
FROM harness_bundles ORDER BY revision DESC LIMIT 1`)

	var bundle HarnessBundle
	var approvedAt string
	var artifacts string
	var fetchedAt string
	if err := row.Scan(
		&bundle.RevisionID, &bundle.Revision, &bundle.ManifestSHA256, &bundle.GitCommitOID,
		&bundle.ApprovedByUserID, &approvedAt, &artifacts, &fetchedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	var err error
	if approvedAt != "" {
		if bundle.ApprovedAt, err = parseTime(approvedAt); err != nil {
			return nil, err
		}
	}
	if bundle.FetchedAt, err = parseTime(fetchedAt); err != nil {
		return nil, err
	}
	bundle.Artifacts = []byte(artifacts)
	return &bundle, nil
}

// HarnessState is the persisted managed projection plus its bound revision.
type HarnessState struct {
	Scope          string
	RevisionID     string
	Revision       int64
	ManifestSHA256 string
	State          []byte
	UpdatedAt      time.Time
}

// SaveHarnessState replaces the managed state for one scope.
func (s *Store) SaveHarnessState(ctx context.Context, harness HarnessState) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if harness.Scope == "" || harness.RevisionID == "" {
		return errors.New("harness state scope and revision are required")
	}
	if harness.UpdatedAt.IsZero() {
		harness.UpdatedAt = time.Now().UTC()
	}
	if len(harness.State) == 0 {
		harness.State = []byte("{}")
	}

	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO harness_state (scope, revision_id, revision, manifest_sha256, state, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (scope) DO UPDATE SET
  revision_id = excluded.revision_id,
  revision = excluded.revision,
  manifest_sha256 = excluded.manifest_sha256,
  state = excluded.state,
  updated_at = excluded.updated_at`,
		harness.Scope, harness.RevisionID, harness.Revision, harness.ManifestSHA256, string(harness.State), formatTime(harness.UpdatedAt))
	if err != nil {
		return fmt.Errorf("save harness state: %w", classify(err))
	}
	return nil
}

// HarnessStateFor loads one scope's managed state.
func (s *Store) HarnessStateFor(ctx context.Context, scope string) (*HarnessState, error) {
	row := s.readDB.QueryRowContext(ctx, `
SELECT scope, revision_id, revision, manifest_sha256, state, updated_at
FROM harness_state WHERE scope = ?`, scope)

	var harness HarnessState
	var state string
	var updatedAt string
	if err := row.Scan(&harness.Scope, &harness.RevisionID, &harness.Revision, &harness.ManifestSHA256, &state, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	var err error
	if harness.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	harness.State = []byte(state)
	return &harness, nil
}

// Approval gates one exact executable artifact digest.
type Approval struct {
	ArtifactID       string
	ContentSHA256    string
	ApprovedByUserID string
	ApprovedAt       time.Time
}

// ReplaceApprovals installs the authoritative approval set from Control.
func (s *Store) ReplaceApprovals(ctx context.Context, approvals []Approval) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM harness_approvals`); err != nil {
		return fmt.Errorf("clear approvals: %w", classify(err))
	}
	statement, err := tx.PrepareContext(ctx, `
INSERT INTO harness_approvals (artifact_id, content_sha256, approved_by_user_id, approved_at)
VALUES (?, ?, ?, ?)`)
	if err != nil {
		return classify(err)
	}
	defer statement.Close()

	for _, approval := range approvals {
		if approval.ArtifactID == "" || approval.ContentSHA256 == "" {
			return errors.New("approval requires an artifact id and content digest")
		}
		approvedAt := approval.ApprovedAt
		if approvedAt.IsZero() {
			approvedAt = time.Now().UTC()
		}
		if _, err := statement.ExecContext(ctx, approval.ArtifactID, approval.ContentSHA256, approval.ApprovedByUserID, formatTime(approvedAt)); err != nil {
			return fmt.Errorf("store approval: %w", classify(err))
		}
	}
	return classify(tx.Commit())
}

// Approvals lists the current executable approvals.
func (s *Store) Approvals(ctx context.Context) ([]Approval, error) {
	rows, err := s.readDB.QueryContext(ctx, `
SELECT artifact_id, content_sha256, approved_by_user_id, approved_at
FROM harness_approvals ORDER BY artifact_id, content_sha256`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var approvals []Approval
	for rows.Next() {
		var approval Approval
		var approvedAt string
		if err := rows.Scan(&approval.ArtifactID, &approval.ContentSHA256, &approval.ApprovedByUserID, &approvedAt); err != nil {
			return nil, classify(err)
		}
		if approval.ApprovedAt, err = parseTime(approvedAt); err != nil {
			return nil, err
		}
		approvals = append(approvals, approval)
	}
	return approvals, classify(rows.Err())
}

// Proposal is one daemon-computed mixed-config merge proposal awaiting consent.
type Proposal struct {
	ProposalID        string
	ArtifactID        string
	TargetPath        string
	BundleRevisionID  string
	ManifestSHA256    string
	ContentSHA256     string
	BaseContentSHA256 string
	UnifiedDiff       string
	ManagedKeys       []string
	// ManagedPatch is the bounded, scrubbed patch the reviewer consented to.
	ManagedPatch  []byte
	PreviewSHA256 string
	State         string
	ConsentedAt   time.Time
	AppliedAt     time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// SaveProposal upserts one merge proposal.
func (s *Store) SaveProposal(ctx context.Context, proposal Proposal) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if proposal.ProposalID == "" || proposal.ArtifactID == "" {
		return errors.New("proposal id and artifact id are required")
	}
	if proposal.State == "" {
		proposal.State = "pending"
	}
	now := time.Now().UTC()
	if proposal.CreatedAt.IsZero() {
		proposal.CreatedAt = now
	}
	if proposal.UpdatedAt.IsZero() {
		proposal.UpdatedAt = now
	}
	managedKeys := proposal.ManagedKeys
	if managedKeys == nil {
		managedKeys = []string{}
	}
	encodedKeys, err := json.Marshal(managedKeys)
	if err != nil {
		return fmt.Errorf("encode managed keys: %w", err)
	}

	_, err = s.writeDB.ExecContext(ctx, `
INSERT INTO harness_proposals
  (proposal_id, artifact_id, target_path, bundle_revision_id, manifest_sha256, content_sha256,
   base_content_sha256, unified_diff, managed_keys, managed_patch, preview_sha256, state,
   consented_at, applied_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (proposal_id) DO UPDATE SET
  artifact_id = excluded.artifact_id,
  target_path = excluded.target_path,
  bundle_revision_id = excluded.bundle_revision_id,
  manifest_sha256 = excluded.manifest_sha256,
  content_sha256 = excluded.content_sha256,
  base_content_sha256 = excluded.base_content_sha256,
  unified_diff = excluded.unified_diff,
  managed_keys = excluded.managed_keys,
  managed_patch = excluded.managed_patch,
  preview_sha256 = excluded.preview_sha256,
  state = excluded.state,
  consented_at = excluded.consented_at,
  applied_at = excluded.applied_at,
  updated_at = excluded.updated_at`,
		proposal.ProposalID, proposal.ArtifactID, proposal.TargetPath, proposal.BundleRevisionID,
		proposal.ManifestSHA256, proposal.ContentSHA256, proposal.BaseContentSHA256,
		proposal.UnifiedDiff, string(encodedKeys), string(proposal.ManagedPatch), proposal.PreviewSHA256,
		proposal.State, formatOptionalTime(proposal.ConsentedAt), formatOptionalTime(proposal.AppliedAt),
		formatTime(proposal.CreatedAt), formatTime(proposal.UpdatedAt))
	if err != nil {
		return fmt.Errorf("save proposal: %w", classify(err))
	}
	return nil
}

// Proposals lists stored merge proposals ordered by creation.
func (s *Store) Proposals(ctx context.Context) ([]Proposal, error) {
	rows, err := s.readDB.QueryContext(ctx, `
SELECT proposal_id, artifact_id, target_path, bundle_revision_id, manifest_sha256, content_sha256,
       base_content_sha256, unified_diff, managed_keys, managed_patch, preview_sha256, state,
       consented_at, applied_at, created_at, updated_at
FROM harness_proposals ORDER BY created_at, proposal_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var proposals []Proposal
	for rows.Next() {
		var proposal Proposal
		var managedKeys, managedPatch, consentedAt, appliedAt, createdAt, updatedAt string
		if err := rows.Scan(
			&proposal.ProposalID, &proposal.ArtifactID, &proposal.TargetPath, &proposal.BundleRevisionID,
			&proposal.ManifestSHA256, &proposal.ContentSHA256, &proposal.BaseContentSHA256,
			&proposal.UnifiedDiff, &managedKeys, &managedPatch, &proposal.PreviewSHA256,
			&proposal.State, &consentedAt, &appliedAt, &createdAt, &updatedAt,
		); err != nil {
			return nil, classify(err)
		}
		if err := json.Unmarshal([]byte(managedKeys), &proposal.ManagedKeys); err != nil {
			return nil, fmt.Errorf("decode managed keys: %w", err)
		}
		if managedPatch != "" {
			proposal.ManagedPatch = []byte(managedPatch)
		}
		if consentedAt != "" {
			if proposal.ConsentedAt, err = parseTime(consentedAt); err != nil {
				return nil, err
			}
		}
		if appliedAt != "" {
			if proposal.AppliedAt, err = parseTime(appliedAt); err != nil {
				return nil, err
			}
		}
		if proposal.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, err
		}
		if proposal.UpdatedAt, err = parseTime(updatedAt); err != nil {
			return nil, err
		}
		proposals = append(proposals, proposal)
	}
	return proposals, classify(rows.Err())
}

// WorktreeRelease is the durable supervisor stop receipt for one writer run.
// It is written after the process tree is proven gone, before the Control
// release is attempted, so a lost response replays instead of losing evidence.
type WorktreeRelease struct {
	WorktreeID     string
	OwnerRunID     string
	OwnerSessionID string
	OSMechanism    string
	Pid            int
	ProvenAt       time.Time
	AcknowledgedAt time.Time
}

// RecordWorktreeRelease journals a proven stop for one exact writer owner.
// Re-recording the same owner is idempotent; a different session keeps the
// earlier unacknowledged receipt so replay stays stable.
func (s *Store) RecordWorktreeRelease(ctx context.Context, release WorktreeRelease) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if release.WorktreeID == "" || release.OwnerRunID == "" || release.OwnerSessionID == "" {
		return ErrWorktreeReleaseNotProven
	}
	if release.OSMechanism == "" {
		return ErrWorktreeReleaseNotProven
	}
	if release.ProvenAt.IsZero() {
		release.ProvenAt = time.Now().UTC()
	}

	_, err := s.writeDB.ExecContext(ctx, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, os_mechanism, pid, proven_at, acknowledged_at)
VALUES (?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT (worktree_id, owner_run_id) DO UPDATE SET
  owner_session_id = worktree_releases.owner_session_id,
  os_mechanism = excluded.os_mechanism,
  pid = excluded.pid,
  proven_at = excluded.proven_at`,
		release.WorktreeID, release.OwnerRunID, release.OwnerSessionID,
		release.OSMechanism, release.Pid, formatTime(release.ProvenAt))
	if err != nil {
		return fmt.Errorf("record worktree release: %w", classify(err))
	}
	return nil
}

// WorktreeReleaseFor returns the durable stop receipt for one owner, if any.
func (s *Store) WorktreeReleaseFor(ctx context.Context, worktreeID, ownerRunID string) (*WorktreeRelease, error) {
	row := s.readDB.QueryRowContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, os_mechanism, pid, proven_at, acknowledged_at
FROM worktree_releases WHERE worktree_id = ? AND owner_run_id = ?`, worktreeID, ownerRunID)

	var release WorktreeRelease
	var provenAt string
	var acknowledgedAt sql.NullString
	if err := row.Scan(
		&release.WorktreeID, &release.OwnerRunID, &release.OwnerSessionID, &release.OSMechanism,
		&release.Pid, &provenAt, &acknowledgedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	var err error
	if release.ProvenAt, err = parseTime(provenAt); err != nil {
		return nil, err
	}
	if acknowledgedAt.Valid {
		if release.AcknowledgedAt, err = parseTime(acknowledgedAt.String); err != nil {
			return nil, err
		}
	}
	return &release, nil
}

// PendingWorktreeReleases lists proven stops whose Control release never landed.
func (s *Store) PendingWorktreeReleases(ctx context.Context) ([]WorktreeRelease, error) {
	rows, err := s.readDB.QueryContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, os_mechanism, pid, proven_at
FROM worktree_releases WHERE acknowledged_at IS NULL
ORDER BY proven_at, worktree_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var releases []WorktreeRelease
	for rows.Next() {
		var release WorktreeRelease
		var provenAt string
		if err := rows.Scan(
			&release.WorktreeID, &release.OwnerRunID, &release.OwnerSessionID,
			&release.OSMechanism, &release.Pid, &provenAt,
		); err != nil {
			return nil, classify(err)
		}
		if release.ProvenAt, err = parseTime(provenAt); err != nil {
			return nil, err
		}
		releases = append(releases, release)
	}
	return releases, classify(rows.Err())
}

// AcknowledgeWorktreeRelease records that Control accepted the release, then
// clears the local claim for exactly that owner.
func (s *Store) AcknowledgeWorktreeRelease(ctx context.Context, worktreeID, ownerRunID string, at time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if at.IsZero() {
		at = time.Now().UTC()
	}
	result, err := s.writeDB.ExecContext(ctx, `
UPDATE worktree_releases SET acknowledged_at = ?
WHERE worktree_id = ? AND owner_run_id = ? AND acknowledged_at IS NULL`,
		formatTime(at), worktreeID, ownerRunID)
	if err != nil {
		return fmt.Errorf("acknowledge worktree release: %w", classify(err))
	}
	if affected, err := result.RowsAffected(); err == nil && affected == 0 {
		var acknowledged sql.NullString
		if err := s.writeDB.QueryRowContext(ctx, `
SELECT acknowledged_at FROM worktree_releases WHERE worktree_id = ? AND owner_run_id = ?`,
			worktreeID, ownerRunID).Scan(&acknowledged); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrWorktreeReleaseNotProven
			}
			return fmt.Errorf("read worktree release: %w", classify(err))
		}
		if !acknowledged.Valid {
			return ErrWorktreeReleaseNotProven
		}
	}
	_, err = s.writeDB.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND owner_run_id = ?`,
		worktreeID, ownerRunID)
	if err != nil {
		return fmt.Errorf("clear released worktree lock: %w", classify(err))
	}
	return nil
}
