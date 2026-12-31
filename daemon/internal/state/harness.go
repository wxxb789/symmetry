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
	// ErrWorktreeReleaseNotProven reports a release with no durable supervisor receipt.
	ErrWorktreeReleaseNotProven = errors.New("worktree release requires a durable supervisor stop receipt")
	// ErrMergeApplyInFlight reports a concurrent live merge-proposal apply already owning the proposal.
	ErrMergeApplyInFlight = errors.New("merge_proposal_apply_in_flight")
)

var enrollmentScopedTables = []string{
	"local_worktrees",
	"local_worktree_locks",
	"worktree_releases",
	"writer_admissions",
	"managed_launches",
	"switch_receipts",
	"harness_bundles",
	"harness_state",
	"harness_approvals",
	"harness_proposals",
	"harness_merge_apply_intents",
}

// VerifyAndBindEnrollmentScope checks that the persisted enrollment row carries
// the exact active `scope` and pins it on this Store handle. Once bound, every
// dependent read and write verifies atomically against the active enrollment
// row, so a stale runtime cannot commit after another command switches
// enrollment. Mismatched scopes fail closed with ErrEnrollmentScopeMismatch.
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
	if stored != scope || EnrollmentScope(controlURL, instanceID) != scope {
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
	LaunchStateStarted = "started"
	LaunchStateStopped = "stopped"
)

// WorktreeLock is the local physical writer claim.
type WorktreeLock struct {
	WorktreeID     string
	OwnerRunID     string
	OwnerSessionID string
	ClaimID        string
	LaunchState    string
	State          string
	ClaimedAt      time.Time
	UpdatedAt      time.Time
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
SELECT worktree_id, owner_run_id, owner_session_id, claim_id, launch_state, state, claimed_at, updated_at
FROM local_worktree_locks WHERE worktree_id = ?`, worktreeID).Scan(
		&lock.WorktreeID, &lock.OwnerRunID, &lock.OwnerSessionID,
		&lock.ClaimID, &lock.LaunchState, &lock.State, &claimedAt, &updatedAt)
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
SELECT worktree_id, owner_run_id, owner_session_id, claim_id, launch_state, state, claimed_at, updated_at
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
			&lock.WorktreeID, &lock.OwnerRunID, &lock.OwnerSessionID,
			&lock.ClaimID, &lock.LaunchState, &lock.State, &claimedAt, &updatedAt,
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
