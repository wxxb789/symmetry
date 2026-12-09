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
// Re-recording the same `(worktree_id, owner_run_id, owner_session_id,
// launch_id, receipt_id)` is idempotent. When a local writer lock is present
// for the worktree, the stop receipt must match the active lock's owner and
// launch_id so an unrelated receipt can never overwrite or release it.
func (s *Store) RecordWorktreeRelease(ctx context.Context, release WorktreeRelease) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if release.WorktreeID == "" || release.OwnerRunID == "" || release.OwnerSessionID == "" {
		return ErrWorktreeReleaseNotProven
	}
	if release.OSMechanism == "" || release.LaunchID == "" || release.ReceiptID == "" {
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

	var lockRun, lockSession, lockLaunch, lockClaim string
	var lockGeneration, lockEpoch int64
	lockErr := tx.QueryRowContext(ctx, `
SELECT owner_run_id, owner_session_id, launch_id, claim_id, generation, runtime_epoch
FROM local_worktree_locks WHERE worktree_id = ?`,
		release.WorktreeID).Scan(&lockRun, &lockSession, &lockLaunch, &lockClaim, &lockGeneration, &lockEpoch)
	if lockErr == nil {
		if lockRun != release.OwnerRunID || lockSession != release.OwnerSessionID ||
			(lockLaunch != "" && lockLaunch != release.LaunchID) ||
			(lockClaim != "" && lockClaim != release.ClaimID) ||
			(lockGeneration > 0 && lockGeneration != release.Generation) ||
			(lockClaim != "" && lockEpoch != release.RuntimeEpoch) {
			return ErrWorktreeLockOwner
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE local_worktree_locks SET launch_state = ?, updated_at = ?
WHERE worktree_id = ? AND owner_run_id = ? AND launch_id = ?`,
			LaunchStateStopped, formatTime(time.Now().UTC()), release.WorktreeID, release.OwnerRunID, release.LaunchID); err != nil {
			return fmt.Errorf("mark worktree lock stopped: %w", classify(err))
		}
	} else if !errors.Is(lockErr, sql.ErrNoRows) {
		return fmt.Errorf("read active worktree lock: %w", classify(lockErr))
	}

	var existingSession, existingLaunch, existingReceipt string
	var existingAck sql.NullString
	existErr := tx.QueryRowContext(ctx, `
SELECT owner_session_id, launch_id, receipt_id, acknowledged_at FROM worktree_releases
WHERE worktree_id = ? AND owner_run_id = ?`,
		release.WorktreeID, release.OwnerRunID).Scan(&existingSession, &existingLaunch, &existingReceipt, &existingAck)
	if existErr == nil {
		if existingSession != release.OwnerSessionID || existingLaunch != release.LaunchID || existingReceipt != release.ReceiptID {
			if !existingAck.Valid {
				return ErrWorktreeReleaseNotProven
			}
			if lockErr != nil || lockLaunch != release.LaunchID {
				return ErrWorktreeReleaseNotProven
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE worktree_releases
SET owner_session_id = ?, launch_id = ?, receipt_id = ?, claim_id = ?,
    generation = ?, runtime_epoch = ?, os_mechanism = ?, pid = ?,
    proven_at = ?, acknowledged_at = NULL
WHERE worktree_id = ? AND owner_run_id = ?`,
				release.OwnerSessionID, release.LaunchID, release.ReceiptID, release.ClaimID,
				release.Generation, release.RuntimeEpoch, release.OSMechanism, release.Pid,
				formatTime(release.ProvenAt), release.WorktreeID, release.OwnerRunID); err != nil {
				return fmt.Errorf("replace acknowledged worktree release: %w", classify(err))
			}
			return classify(tx.Commit())
		}
		return classify(tx.Commit())
	} else if !errors.Is(existErr, sql.ErrNoRows) {
		return fmt.Errorf("read existing worktree release: %w", classify(existErr))
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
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
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `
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
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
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

// AcknowledgeWorktreeRelease atomically marks the exact stop receipt
// `(worktree_id, owner_run_id, launch_id, receipt_id)` acknowledged AND clears
// ONLY the matching local claim inside one SQLite transaction. A delayed ACK
// for launch A can never acknowledge launch B's receipt or delete launch B's lock.
func (s *Store) AcknowledgeWorktreeRelease(ctx context.Context, worktreeID, ownerRunID, launchID, receiptID string, at time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if worktreeID == "" || ownerRunID == "" || launchID == "" || receiptID == "" {
		return ErrWorktreeReleaseNotProven
	}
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

	var storedLaunchID, storedReceiptID string
	var acknowledged sql.NullString
	err = tx.QueryRowContext(ctx, `
SELECT launch_id, receipt_id, acknowledged_at FROM worktree_releases
WHERE worktree_id = ? AND owner_run_id = ?`,
		worktreeID, ownerRunID).Scan(&storedLaunchID, &storedReceiptID, &acknowledged)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrWorktreeReleaseNotProven
	}
	if err != nil {
		return fmt.Errorf("read worktree release: %w", classify(err))
	}
	if storedLaunchID != launchID || storedReceiptID != receiptID {
		return ErrWorktreeReleaseNotProven
	}
	if !acknowledged.Valid {
		if _, err := tx.ExecContext(ctx, `
UPDATE worktree_releases SET acknowledged_at = ?
WHERE worktree_id = ? AND owner_run_id = ? AND launch_id = ? AND receipt_id = ? AND acknowledged_at IS NULL`,
			formatTime(at), worktreeID, ownerRunID, launchID, receiptID); err != nil {
			return fmt.Errorf("acknowledge worktree release: %w", classify(err))
		}
	}
	_, err = tx.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND owner_run_id = ? AND launch_id = ?`,
		worktreeID, ownerRunID, launchID)
	if err != nil {
		return fmt.Errorf("clear released worktree lock: %w", classify(err))
	}
	return classify(tx.Commit())
}

// MergeApplyIntent records a recoverable local mixed-config apply intent and
// outcome bound to the exact reviewed preview digest and exclusive attempt_id.
type MergeApplyIntent struct {
	ProposalID            string
	PreviewSHA256         string
	AttemptID             string
	BundleRevisionID      string
	ManifestSHA256        string
	ArtifactID            string
	BaseContentSHA256     string
	ExpectedContentSHA256 string
	TargetPath            string
	Outcome               string // "admitting" | "pending" | "applied_local" | "acked" | "released"
	AppliedSHA256         string
	UpdatedAt             time.Time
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
  (proposal_id, preview_sha256, attempt_id, bundle_revision_id, manifest_sha256, artifact_id, base_content_sha256, expected_content_sha256, target_path, outcome, applied_sha256, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (proposal_id) DO UPDATE SET
  preview_sha256 = excluded.preview_sha256,
  attempt_id = excluded.attempt_id,
  bundle_revision_id = excluded.bundle_revision_id,
  manifest_sha256 = excluded.manifest_sha256,
  artifact_id = excluded.artifact_id,
  base_content_sha256 = excluded.base_content_sha256,
  expected_content_sha256 = excluded.expected_content_sha256,
  target_path = excluded.target_path,
  outcome = excluded.outcome,
  applied_sha256 = excluded.applied_sha256,
  updated_at = excluded.updated_at`,
		intent.ProposalID, intent.PreviewSHA256, intent.AttemptID, intent.BundleRevisionID, intent.ManifestSHA256, intent.ArtifactID,
		intent.BaseContentSHA256, intent.ExpectedContentSHA256, intent.TargetPath, intent.Outcome, intent.AppliedSHA256, formatTime(intent.UpdatedAt))
	if err != nil {
		return fmt.Errorf("save merge apply intent: %w", classify(err))
	}
	return classify(tx.Commit())
}

// MergeApplyIntentFor loads one durable merge-apply intent by proposal_id.
func (s *Store) MergeApplyIntentFor(ctx context.Context, proposalID string) (*MergeApplyIntent, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `
SELECT proposal_id, preview_sha256, attempt_id, bundle_revision_id, manifest_sha256, artifact_id, base_content_sha256, expected_content_sha256, target_path, outcome, applied_sha256, updated_at
FROM harness_merge_apply_intents WHERE proposal_id = ?`, proposalID)
	var intent MergeApplyIntent
	var updatedAt string
	if err := row.Scan(
		&intent.ProposalID, &intent.PreviewSHA256, &intent.AttemptID, &intent.BundleRevisionID, &intent.ManifestSHA256, &intent.ArtifactID,
		&intent.BaseContentSHA256, &intent.ExpectedContentSHA256, &intent.TargetPath, &intent.Outcome,
		&intent.AppliedSHA256, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	if intent.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &intent, nil
}
