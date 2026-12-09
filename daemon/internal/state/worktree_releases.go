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
	LastAttemptAt  time.Time
	// EvidencePending holds back Control/replay release until final Git/Diff capture completes (P1-01).
	// Default zero value (false) means ready_for_release = 1 so existing callers stay immediately releasable.
	EvidencePending bool
	TaskID          string
	WorktreePath    string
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
	readyInt := 1
	if release.EvidencePending {
		readyInt = 0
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
    proven_at = ?, acknowledged_at = NULL, last_attempt_at = '', ready_for_release = ?,
    task_id = ?, worktree_path = ?
WHERE worktree_id = ? AND owner_run_id = ?`,
				release.OwnerSessionID, release.LaunchID, release.ReceiptID, release.ClaimID,
				release.Generation, release.RuntimeEpoch, release.OSMechanism, release.Pid,
				formatTime(release.ProvenAt), readyInt, release.TaskID, release.WorktreePath,
				release.WorktreeID, release.OwnerRunID); err != nil {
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
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release, task_id, worktree_path)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?)`,
		release.WorktreeID, release.OwnerRunID, release.OwnerSessionID,
		release.LaunchID, release.ReceiptID, release.ClaimID, release.Generation, release.RuntimeEpoch,
		release.OSMechanism, release.Pid, formatTime(release.ProvenAt), readyInt,
		release.TaskID, release.WorktreePath)
	if err != nil {
		return fmt.Errorf("record worktree release: %w", classify(err))
	}
	return classify(tx.Commit())
}

// MarkWorktreeReleaseEvidenceReady flips `ready_for_release = 1` for an exact proven
// stop receipt ONLY after final GitStatus & Diff evidence capture has completed,
// making it eligible for Control release and heartbeat replay (P1-01).
func (s *Store) MarkWorktreeReleaseEvidenceReady(ctx context.Context, worktreeID, ownerRunID, launchID, receiptID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if worktreeID == "" || ownerRunID == "" || launchID == "" || receiptID == "" {
		return ErrWorktreeReleaseNotProven
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
UPDATE worktree_releases SET ready_for_release = 1
WHERE worktree_id = ? AND owner_run_id = ? AND launch_id = ? AND receipt_id = ?`,
		worktreeID, ownerRunID, launchID, receiptID)
	if err != nil {
		return fmt.Errorf("mark worktree release evidence ready: %w", classify(err))
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return classify(err)
	}
	if rows == 0 {
		return ErrWorktreeReleaseNotProven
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
SELECT worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release, task_id, worktree_path
FROM worktree_releases WHERE worktree_id = ? AND owner_run_id = ?`, worktreeID, ownerRunID)

	var release WorktreeRelease
	var provenAt string
	var acknowledgedAt sql.NullString
	var readyInt int
	if err := row.Scan(
		&release.WorktreeID, &release.OwnerRunID, &release.OwnerSessionID,
		&release.LaunchID, &release.ReceiptID, &release.ClaimID, &release.Generation, &release.RuntimeEpoch,
		&release.OSMechanism,
		&release.Pid, &provenAt, &acknowledgedAt, &readyInt, &release.TaskID, &release.WorktreePath,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	release.EvidencePending = readyInt == 0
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
// or whose local lock still needs atomic settlement. Results are ordered
// fairly by least-recently-attempted first (`last_attempt_at ASC`, with never-
// attempted receipts first, then `proven_at ASC, worktree_id ASC`) so a
// repeatedly stalled receipt rotates to the back and cannot starve later
// receipts across replay ticks.
func (s *Store) PendingWorktreeReleases(ctx context.Context) ([]WorktreeRelease, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT r.worktree_id, r.owner_run_id, r.owner_session_id, r.launch_id, r.receipt_id,
       r.claim_id, r.generation, r.runtime_epoch, r.os_mechanism, r.pid, r.proven_at, r.acknowledged_at, r.last_attempt_at, r.ready_for_release, r.task_id, r.worktree_path
FROM worktree_releases r
LEFT JOIN local_worktree_locks l
  ON l.worktree_id = r.worktree_id AND l.owner_run_id = r.owner_run_id
WHERE r.ready_for_release = 1
  AND (r.acknowledged_at IS NULL
       OR (l.worktree_id IS NOT NULL AND (r.launch_id = '' OR l.launch_id = '' OR l.launch_id = r.launch_id)))
ORDER BY r.last_attempt_at ASC, r.proven_at ASC, r.worktree_id ASC`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var releases []WorktreeRelease
	for rows.Next() {
		var release WorktreeRelease
		var provenAt string
		var acknowledgedAt sql.NullString
		var lastAttemptAt string
		var readyInt int
		if err := rows.Scan(
			&release.WorktreeID, &release.OwnerRunID, &release.OwnerSessionID,
			&release.LaunchID, &release.ReceiptID, &release.ClaimID, &release.Generation, &release.RuntimeEpoch,
			&release.OSMechanism, &release.Pid, &provenAt, &acknowledgedAt,
			&lastAttemptAt, &readyInt, &release.TaskID, &release.WorktreePath,
		); err != nil {
			return nil, classify(err)
		}
		release.EvidencePending = readyInt == 0
		if release.ProvenAt, err = parseTime(provenAt); err != nil {
			return nil, err
		}
		if acknowledgedAt.Valid {
			if release.AcknowledgedAt, err = parseTime(acknowledgedAt.String); err != nil {
				return nil, err
			}
		}
		if lastAttemptAt != "" {
			if release.LastAttemptAt, err = parseTime(lastAttemptAt); err != nil {
				return nil, err
			}
		}
		releases = append(releases, release)
	}
	return releases, classify(rows.Err())
}

// PendingEvidenceWorktreeReleases lists proven stops whose final Git/Diff evidence
// capture (`ready_for_release = 0`) was interrupted and needs recovery before release (P1-01).
func (s *Store) PendingEvidenceWorktreeReleases(ctx context.Context) ([]WorktreeRelease, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT r.worktree_id, r.owner_run_id, r.owner_session_id, r.launch_id, r.receipt_id,
       r.claim_id, r.generation, r.runtime_epoch, r.os_mechanism, r.pid, r.proven_at,
       r.acknowledged_at, r.last_attempt_at, r.ready_for_release, r.task_id,
       CASE WHEN r.worktree_path <> '' THEN r.worktree_path ELSE COALESCE(w.toplevel, '') END
FROM worktree_releases r
LEFT JOIN local_worktrees w ON w.worktree_id = r.worktree_id
WHERE r.ready_for_release = 0 AND r.acknowledged_at IS NULL
ORDER BY r.proven_at ASC, r.worktree_id ASC`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	var releases []WorktreeRelease
	for rows.Next() {
		var release WorktreeRelease
		var provenAt, lastAttemptAt string
		var acknowledgedAt sql.NullString
		var readyInt int
		if err := rows.Scan(
			&release.WorktreeID, &release.OwnerRunID, &release.OwnerSessionID,
			&release.LaunchID, &release.ReceiptID, &release.ClaimID, &release.Generation, &release.RuntimeEpoch,
			&release.OSMechanism, &release.Pid, &provenAt, &acknowledgedAt,
			&lastAttemptAt, &readyInt, &release.TaskID, &release.WorktreePath,
		); err != nil {
			return nil, classify(err)
		}
		release.EvidencePending = readyInt == 0
		if release.ProvenAt, err = parseTime(provenAt); err != nil {
			return nil, err
		}
		if acknowledgedAt.Valid {
			if release.AcknowledgedAt, err = parseTime(acknowledgedAt.String); err != nil {
				return nil, err
			}
		}
		if lastAttemptAt != "" {
			if release.LastAttemptAt, err = parseTime(lastAttemptAt); err != nil {
				return nil, err
			}
		}
		releases = append(releases, release)
	}
	return releases, classify(rows.Err())
}

// MarkWorktreeReleaseAttempted updates `last_attempt_at` for an exact pending
// stop receipt so a failed or timed-out head receipt rotates behind other
// pending receipts on subsequent replay ticks.
func (s *Store) MarkWorktreeReleaseAttempted(ctx context.Context, worktreeID, ownerRunID, launchID, receiptID string, at time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if worktreeID == "" || ownerRunID == "" {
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
	if _, err := tx.ExecContext(ctx, `
UPDATE worktree_releases SET last_attempt_at = ?
WHERE worktree_id = ? AND owner_run_id = ? AND launch_id = ? AND receipt_id = ?`,
		formatTime(at), worktreeID, ownerRunID, launchID, receiptID); err != nil {
		return fmt.Errorf("mark worktree release attempted: %w", classify(err))
	}
	return classify(tx.Commit())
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
	OwnerID               string
	InFlight              bool
	UpdatedAt             time.Time
}

// AcquireMergeApplyIntent atomically grants exclusive local ownership of a
// merge-proposal apply to `ownerID` inside one SQLite write transaction.
//   - If no row exists, inserts a new `admitting` row with `in_flight = 1`
//     using `intent.AttemptID` and returns it (`priorOutcome = ""`).
//   - If a row exists with `in_flight = 1` and its owning invocation is still
//     live (`isOwnerAlive(existing.OwnerID)` is true), returns
//     `ErrMergeApplyInFlight` immediately WITHOUT modifying `attempt_id` or any
//     durable field.
//   - If a row exists and is NOT held by a live owner (either `in_flight = 0`
//     after an earlier call exited/crashed cleanly, or `isOwnerAlive` returns
//     false for a dead prior process), cold-start recovery atomically takes
//     exclusive ownership (`in_flight = 1`, `owner_id = ownerID`):
//   - For a matching `preview_sha256` whose prior outcome is still
//     in-progress (`admitting`/`pending`/`applied_local`/`acked`), preserves
//     the persisted `attempt_id` and `expected_content_sha256` so recovery
//     reconciles/settles/releases the exact prior Control reservation.
//   - For a terminal `released` row, starts a fresh `admitting` attempt
//     with `intent.AttemptID`.
//   - If a different `preview_sha256` still has an un-released prior
//     attempt, returns `(existing, existing.Outcome, ErrMergeApplyInFlight)`
//     WITHOUT modifying the row so the caller can perform authoritative Control
//     readback/release reconciliation on `existing` before replacing it.
func (s *Store) AcquireMergeApplyIntent(
	ctx context.Context,
	intent MergeApplyIntent,
	ownerID string,
	isOwnerAlive func(existingOwnerID string) bool,
) (*MergeApplyIntent, string, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if intent.ProposalID == "" || intent.PreviewSHA256 == "" || intent.AttemptID == "" || ownerID == "" {
		return nil, "", errors.New("merge apply intent requires proposal_id, preview_sha256, attempt_id, and owner_id")
	}
	now := time.Now().UTC()
	if intent.UpdatedAt.IsZero() {
		intent.UpdatedAt = now
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return nil, "", err
	}

	// Fast path: atomic INSERT OR IGNORE claims a brand-new proposal row in a
	// single statement with zero read-then-write race window.
	res, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO harness_merge_apply_intents
  (proposal_id, preview_sha256, attempt_id, bundle_revision_id, manifest_sha256, artifact_id, base_content_sha256, expected_content_sha256, target_path, outcome, applied_sha256, owner_id, in_flight, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		intent.ProposalID, intent.PreviewSHA256, intent.AttemptID, intent.BundleRevisionID, intent.ManifestSHA256, intent.ArtifactID,
		intent.BaseContentSHA256, intent.ExpectedContentSHA256, intent.TargetPath, "admitting", "", ownerID, formatTime(intent.UpdatedAt))
	if err != nil {
		return nil, "", fmt.Errorf("acquire merge apply intent: %w", classify(err))
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return nil, "", classify(err)
	}
	if inserted == 1 {
		if err := classify(tx.Commit()); err != nil {
			return nil, "", err
		}
		acquired := intent
		acquired.Outcome = "admitting"
		acquired.OwnerID = ownerID
		acquired.InFlight = true
		return &acquired, "", nil
	}

	// Row already existed: inspect under the serialized write transaction.
	var existing MergeApplyIntent
	var inFlightInt int
	var updatedAt string
	err = tx.QueryRowContext(ctx, `
SELECT proposal_id, preview_sha256, attempt_id, bundle_revision_id, manifest_sha256, artifact_id, base_content_sha256, expected_content_sha256, target_path, outcome, applied_sha256, owner_id, in_flight, updated_at
FROM harness_merge_apply_intents WHERE proposal_id = ?`, intent.ProposalID).Scan(
		&existing.ProposalID, &existing.PreviewSHA256, &existing.AttemptID, &existing.BundleRevisionID, &existing.ManifestSHA256, &existing.ArtifactID,
		&existing.BaseContentSHA256, &existing.ExpectedContentSHA256, &existing.TargetPath, &existing.Outcome,
		&existing.AppliedSHA256, &existing.OwnerID, &inFlightInt, &updatedAt,
	)
	if err != nil {
		return nil, "", fmt.Errorf("read existing merge apply intent: %w", classify(err))
	}
	if existing.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, "", err
	}
	existing.InFlight = inFlightInt != 0

	// Exclusive live ownership check: NEVER let a second live invocation
	// share the attempt_id or overwrite the journal.
	if existing.InFlight && existing.OwnerID != "" && existing.OwnerID != ownerID {
		if isOwnerAlive == nil || isOwnerAlive(existing.OwnerID) {
			return nil, existing.Outcome, ErrMergeApplyInFlight
		}
	}

	priorOutcome := existing.Outcome
	if existing.Outcome == "released" {
		if _, err := tx.ExecContext(ctx, `
UPDATE harness_merge_apply_intents
SET preview_sha256 = ?, attempt_id = ?, bundle_revision_id = ?, manifest_sha256 = ?, artifact_id = ?,
    base_content_sha256 = ?, expected_content_sha256 = ?, target_path = ?, outcome = 'admitting',
    applied_sha256 = '', owner_id = ?, in_flight = 1, updated_at = ?
WHERE proposal_id = ? AND owner_id = ? AND in_flight = ?`,
			intent.PreviewSHA256, intent.AttemptID, intent.BundleRevisionID, intent.ManifestSHA256, intent.ArtifactID,
			intent.BaseContentSHA256, intent.ExpectedContentSHA256, intent.TargetPath, ownerID, formatTime(intent.UpdatedAt),
			intent.ProposalID, existing.OwnerID, inFlightInt); err != nil {
			return nil, "", fmt.Errorf("reset released merge apply intent: %w", classify(err))
		}
		if err := classify(tx.Commit()); err != nil {
			return nil, "", err
		}
		acquired := intent
		acquired.Outcome = "admitting"
		acquired.OwnerID = ownerID
		acquired.InFlight = true
		return &acquired, priorOutcome, nil
	}

	// Un-released prior row for a DIFFERENT preview digest: refuse to overwrite
	// the prior attempt's durable token, but return the existing row so the
	// caller can reconcile it against Control before replacing it.
	if existing.PreviewSHA256 != intent.PreviewSHA256 {
		return &existing, priorOutcome, ErrMergeApplyInFlight
	}

	// Cold-start recovery on the same preview_sha256: take exclusive ownership
	// while preserving the persisted attempt_id and expected digest so recovery
	// settles or releases the exact prior Control reservation.
	attemptToKeep := existing.AttemptID
	if attemptToKeep == "" {
		attemptToKeep = intent.AttemptID
	}
	expectedToKeep := existing.ExpectedContentSHA256
	if expectedToKeep == "" {
		expectedToKeep = intent.ExpectedContentSHA256
	}
	result, err := tx.ExecContext(ctx, `
UPDATE harness_merge_apply_intents
SET attempt_id = ?, expected_content_sha256 = ?, owner_id = ?, in_flight = 1, updated_at = ?
WHERE proposal_id = ? AND owner_id = ? AND in_flight = ?`,
		attemptToKeep, expectedToKeep, ownerID, formatTime(intent.UpdatedAt),
		intent.ProposalID, existing.OwnerID, inFlightInt)
	if err != nil {
		return nil, "", fmt.Errorf("claim cold-start merge apply intent: %w", classify(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, "", classify(err)
	}
	if rows == 0 {
		return nil, priorOutcome, ErrMergeApplyInFlight
	}
	if err := classify(tx.Commit()); err != nil {
		return nil, "", err
	}
	existing.AttemptID = attemptToKeep
	existing.ExpectedContentSHA256 = expectedToKeep
	existing.OwnerID = ownerID
	existing.InFlight = true
	existing.UpdatedAt = intent.UpdatedAt
	return &existing, priorOutcome, nil
}

// ClearStaleMergeApplyIntent atomically transitions a stale prior
// `(proposal_id, attempt_id, preview_sha256)` row to `released` (`in_flight = 0`)
// AFTER authoritative Control readback/release has proven that Control holds no
// active admission for that prior attempt. Must only be called while the caller
// holds the exclusive OS lock for `proposal_id`.
func (s *Store) ClearStaleMergeApplyIntent(ctx context.Context, proposalID, priorPreviewSHA, priorAttemptID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if proposalID == "" || priorPreviewSHA == "" || priorAttemptID == "" {
		return errors.New("clear stale merge apply intent requires proposal_id, prior preview_sha256, and prior attempt_id")
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
UPDATE harness_merge_apply_intents
SET outcome = 'released', in_flight = 0, updated_at = ?
WHERE proposal_id = ? AND preview_sha256 = ? AND attempt_id = ?`,
		formatTime(time.Now().UTC()), proposalID, priorPreviewSHA, priorAttemptID)
	if err != nil {
		return fmt.Errorf("clear stale merge apply intent: %w", classify(err))
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return classify(err)
	}
	if rows == 0 {
		return ErrMergeApplyInFlight
	}
	return classify(tx.Commit())
}

// UpdateOwnedMergeApplyIntent conditionally updates a merge-apply intent ONLY
// when the caller still owns `(proposal_id, attempt_id, owner_id)`.
func (s *Store) UpdateOwnedMergeApplyIntent(ctx context.Context, intent MergeApplyIntent) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if intent.ProposalID == "" || intent.AttemptID == "" || intent.OwnerID == "" {
		return errors.New("owned merge apply intent requires proposal_id, attempt_id, and owner_id")
	}
	if intent.UpdatedAt.IsZero() {
		intent.UpdatedAt = time.Now().UTC()
	}
	inFlightInt := 0
	if intent.InFlight {
		inFlightInt = 1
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
UPDATE harness_merge_apply_intents
SET expected_content_sha256 = COALESCE(NULLIF(?, ''), expected_content_sha256),
    outcome = ?, applied_sha256 = ?, in_flight = ?, updated_at = ?
WHERE proposal_id = ? AND attempt_id = ? AND owner_id = ?`,
		intent.ExpectedContentSHA256, intent.Outcome, intent.AppliedSHA256, inFlightInt, formatTime(intent.UpdatedAt),
		intent.ProposalID, intent.AttemptID, intent.OwnerID)
	if err != nil {
		return fmt.Errorf("update owned merge apply intent: %w", classify(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return classify(err)
	}
	if rows == 0 {
		return ErrMergeApplyInFlight
	}
	return classify(tx.Commit())
}

// ReleaseMergeApplyOwnership clears the active `in_flight` flag for the exact
// owner on exit while preserving the durable journaled `attempt_id` and
// `outcome` for later cold-start recovery.
func (s *Store) ReleaseMergeApplyOwnership(ctx context.Context, proposalID, attemptID, ownerID string) error {
	if proposalID == "" || attemptID == "" || ownerID == "" {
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
	if _, err := tx.ExecContext(ctx, `
UPDATE harness_merge_apply_intents
SET in_flight = 0, updated_at = ?
WHERE proposal_id = ? AND attempt_id = ? AND owner_id = ?`,
		formatTime(time.Now().UTC()), proposalID, attemptID, ownerID); err != nil {
		return fmt.Errorf("release merge apply ownership: %w", classify(err))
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
SELECT proposal_id, preview_sha256, attempt_id, bundle_revision_id, manifest_sha256, artifact_id, base_content_sha256, expected_content_sha256, target_path, outcome, applied_sha256, owner_id, in_flight, updated_at
FROM harness_merge_apply_intents WHERE proposal_id = ?`, proposalID)
	var intent MergeApplyIntent
	var inFlightInt int
	var updatedAt string
	if err := row.Scan(
		&intent.ProposalID, &intent.PreviewSHA256, &intent.AttemptID, &intent.BundleRevisionID, &intent.ManifestSHA256, &intent.ArtifactID,
		&intent.BaseContentSHA256, &intent.ExpectedContentSHA256, &intent.TargetPath, &intent.Outcome,
		&intent.AppliedSHA256, &intent.OwnerID, &inFlightInt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	if intent.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	intent.InFlight = inFlightInt != 0
	return &intent, nil
}
