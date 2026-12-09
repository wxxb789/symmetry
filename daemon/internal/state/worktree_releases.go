package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// WorktreeRelease is the durable supervisor stop receipt for one writer run.
// It is written after the process tree is proven gone, before the Control
// release is attempted, so a lost response replays instead of losing evidence.
type WorktreeRelease struct {
	WorktreeID     string
	OwnerRunID     string
	OwnerSessionID string
	LaunchID       string
	ReceiptID      string
	ClaimID        string
	Generation     int64
	RuntimeEpoch   int64
	OSMechanism    string
	Pid            int
	ProvenAt       time.Time
	AcknowledgedAt time.Time
}

// RecordWorktreeRelease journals a proven stop for one exact writer owner.
// Re-recording the same owner is idempotent; a different session or launch
// incarnation keeps the earlier unacknowledged receipt so replay stays stable.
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

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT (worktree_id, owner_run_id) DO UPDATE SET
  owner_session_id = worktree_releases.owner_session_id,
  launch_id = CASE WHEN worktree_releases.launch_id != '' THEN worktree_releases.launch_id ELSE excluded.launch_id END,
  receipt_id = CASE WHEN worktree_releases.receipt_id != '' THEN worktree_releases.receipt_id ELSE excluded.receipt_id END,
  claim_id = CASE WHEN worktree_releases.claim_id != '' THEN worktree_releases.claim_id ELSE excluded.claim_id END,
  generation = CASE WHEN worktree_releases.generation > 0 THEN worktree_releases.generation ELSE excluded.generation END,
  runtime_epoch = CASE WHEN worktree_releases.runtime_epoch > 0 THEN worktree_releases.runtime_epoch ELSE excluded.runtime_epoch END,
  os_mechanism = excluded.os_mechanism,
  pid = excluded.pid,
  proven_at = excluded.proven_at`,
		release.WorktreeID, release.OwnerRunID, release.OwnerSessionID,
		release.LaunchID, release.ReceiptID, release.ClaimID, release.Generation, release.RuntimeEpoch,
		release.OSMechanism, release.Pid, formatTime(release.ProvenAt))
	if err != nil {
		return fmt.Errorf("record worktree release: %w", classify(err))
	}
	return classify(tx.Commit())
}

// WorktreeReleaseFor returns the durable stop receipt for one owner, if any.
func (s *Store) WorktreeReleaseFor(ctx context.Context, worktreeID, ownerRunID string) (*WorktreeRelease, error) {
	if err := s.verifyEnrollmentScopeRead(ctx); err != nil {
		return nil, err
	}
	row := s.readDB.QueryRowContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at
FROM worktree_releases WHERE worktree_id = ? AND owner_run_id = ?`, worktreeID, ownerRunID)

	var release WorktreeRelease
	var provenAt string
	var acknowledgedAt sql.NullString
	if err := row.Scan(
		&release.WorktreeID, &release.OwnerRunID, &release.OwnerSessionID,
		&release.LaunchID, &release.ReceiptID, &release.ClaimID, &release.Generation, &release.RuntimeEpoch,
		&release.OSMechanism,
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

// PendingWorktreeReleases lists proven stops whose Control release never landed
// or whose local lock still needs atomic settlement.
func (s *Store) PendingWorktreeReleases(ctx context.Context) ([]WorktreeRelease, error) {
	if err := s.verifyEnrollmentScopeRead(ctx); err != nil {
		return nil, err
	}
	rows, err := s.readDB.QueryContext(ctx, `
SELECT r.worktree_id, r.owner_run_id, r.owner_session_id, r.launch_id, r.receipt_id,
       r.claim_id, r.generation, r.runtime_epoch, r.os_mechanism, r.pid, r.proven_at, r.acknowledged_at
FROM worktree_releases r
LEFT JOIN local_worktree_locks l
  ON l.worktree_id = r.worktree_id AND l.owner_run_id = r.owner_run_id
WHERE r.acknowledged_at IS NULL
   OR (l.worktree_id IS NOT NULL AND (r.launch_id = '' OR l.launch_id = '' OR l.launch_id = r.launch_id))
ORDER BY r.proven_at, r.worktree_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var releases []WorktreeRelease
	for rows.Next() {
		var release WorktreeRelease
		var provenAt string
		var acknowledgedAt sql.NullString
		if err := rows.Scan(
			&release.WorktreeID, &release.OwnerRunID, &release.OwnerSessionID,
			&release.LaunchID, &release.ReceiptID, &release.ClaimID, &release.Generation, &release.RuntimeEpoch,
			&release.OSMechanism, &release.Pid, &provenAt, &acknowledgedAt,
		); err != nil {
			return nil, classify(err)
		}
		if release.ProvenAt, err = parseTime(provenAt); err != nil {
			return nil, err
		}
		if acknowledgedAt.Valid {
			if release.AcknowledgedAt, err = parseTime(acknowledgedAt.String); err != nil {
				return nil, err
			}
		}
		releases = append(releases, release)
	}
	return releases, classify(rows.Err())
}

// AcknowledgeWorktreeRelease atomically marks the stop receipt acknowledged
// AND clears the matching local claim inside one SQLite transaction, so a crash
// between the two can never leave an acknowledged receipt with a dangling lock.
func (s *Store) AcknowledgeWorktreeRelease(ctx context.Context, worktreeID, ownerRunID string, at time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if at.IsZero() {
		at = time.Now().UTC()
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	var receiptLaunchID string
	var acknowledged sql.NullString
	err = tx.QueryRowContext(ctx, `
SELECT launch_id, acknowledged_at FROM worktree_releases WHERE worktree_id = ? AND owner_run_id = ?`,
		worktreeID, ownerRunID).Scan(&receiptLaunchID, &acknowledged)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrWorktreeReleaseNotProven
	}
	if err != nil {
		return fmt.Errorf("read worktree release: %w", classify(err))
	}
	if !acknowledged.Valid {
		if _, err := tx.ExecContext(ctx, `
UPDATE worktree_releases SET acknowledged_at = ?
WHERE worktree_id = ? AND owner_run_id = ? AND acknowledged_at IS NULL`,
			formatTime(at), worktreeID, ownerRunID); err != nil {
			return fmt.Errorf("acknowledge worktree release: %w", classify(err))
		}
	}
	if receiptLaunchID != "" {
		_, err = tx.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND owner_run_id = ? AND (launch_id = '' OR launch_id = ?)`,
			worktreeID, ownerRunID, receiptLaunchID)
	} else {
		_, err = tx.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND owner_run_id = ?`,
			worktreeID, ownerRunID)
	}
	if err != nil {
		return fmt.Errorf("clear released worktree lock: %w", classify(err))
	}
	return classify(tx.Commit())
}

// MergeApplyIntent records a recoverable local mixed-config apply intent and
// outcome bound to the exact reviewed preview digest.
type MergeApplyIntent struct {
	ProposalID        string
	PreviewSHA256     string
	BaseContentSHA256 string
	TargetPath        string
	Outcome           string // "pending" | "applied_local" | "acked"
	AppliedSHA256     string
	UpdatedAt         time.Time
}

// SaveMergeApplyIntent persists or updates one merge-apply intent atomically.
func (s *Store) SaveMergeApplyIntent(ctx context.Context, intent MergeApplyIntent) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if intent.ProposalID == "" || intent.PreviewSHA256 == "" {
		return errors.New("merge apply intent requires proposal_id and preview_sha256")
	}
	if intent.UpdatedAt.IsZero() {
		intent.UpdatedAt = time.Now().UTC()
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO harness_merge_apply_intents
  (proposal_id, preview_sha256, base_content_sha256, target_path, outcome, applied_sha256, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (proposal_id) DO UPDATE SET
  preview_sha256 = excluded.preview_sha256,
  base_content_sha256 = excluded.base_content_sha256,
  target_path = excluded.target_path,
  outcome = excluded.outcome,
  applied_sha256 = excluded.applied_sha256,
  updated_at = excluded.updated_at`,
		intent.ProposalID, intent.PreviewSHA256, intent.BaseContentSHA256,
		intent.TargetPath, intent.Outcome, intent.AppliedSHA256, formatTime(intent.UpdatedAt))
	if err != nil {
		return fmt.Errorf("save merge apply intent: %w", classify(err))
	}
	return classify(tx.Commit())
}

// MergeApplyIntentFor loads one durable merge-apply intent by proposal_id.
func (s *Store) MergeApplyIntentFor(ctx context.Context, proposalID string) (*MergeApplyIntent, error) {
	if err := s.verifyEnrollmentScopeRead(ctx); err != nil {
		return nil, err
	}
	row := s.readDB.QueryRowContext(ctx, `
SELECT proposal_id, preview_sha256, base_content_sha256, target_path, outcome, applied_sha256, updated_at
FROM harness_merge_apply_intents WHERE proposal_id = ?`, proposalID)
	var intent MergeApplyIntent
	var updatedAt string
	if err := row.Scan(
		&intent.ProposalID, &intent.PreviewSHA256, &intent.BaseContentSHA256,
		&intent.TargetPath, &intent.Outcome, &intent.AppliedSHA256, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	var err error
	if intent.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &intent, nil
}
