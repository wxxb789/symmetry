package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// WorkroomCursor is the daemon's last applied contiguous room position.
type WorkroomCursor struct {
	WorkroomID       string
	AfterSeq         int64
	RedactionVersion int64
	UpdatedAt        time.Time
}

// LocalWorktreeLock is the daemon-local mirror of the physical writer claim.
type LocalWorktreeLock struct {
	WorktreeID     string
	OwnerRunID     string
	OwnerSessionID string
	State          string
	SwitchID       string
	UpdatedAt      time.Time
}

// SwitchSeedAttempt records the switch-private staging directory before a conversion.
type SwitchSeedAttempt struct {
	SwitchID            string
	StagingDir          string
	TargetKind          string
	SeededTargetSession string
	StopProofJSON       string
	LossesJSON          string
	LocalWorktreeID     string
	ControlWorktreeID   string
	FromRunID           string
	ClaimID             string
	Generation          int64
	RuntimeEpoch        int64
	State               string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// SaveWorkroomCursor persists the contiguous replay position.
func (s *Store) SaveWorkroomCursor(ctx context.Context, workroomID string, afterSeq, redactionVersion int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.writeDB.ExecContext(ctx, `
INSERT INTO workroom_cursors (workroom_id, after_seq, redaction_version, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (workroom_id) DO UPDATE SET
  after_seq = excluded.after_seq,
  redaction_version = excluded.redaction_version,
  updated_at = excluded.updated_at
WHERE excluded.after_seq >= workroom_cursors.after_seq`,
		workroomID, afterSeq, redactionVersion, formatTime(time.Now().UTC())); err != nil {
		return fmt.Errorf("save workroom cursor: %w", classify(err))
	}
	return nil
}

// WorkroomCursor loads the last contiguous replay position.
func (s *Store) WorkroomCursor(ctx context.Context, workroomID string) (WorkroomCursor, bool, error) {
	var cursor WorkroomCursor
	var updatedAt string
	err := s.readDB.QueryRowContext(ctx, `
SELECT workroom_id, after_seq, redaction_version, updated_at
FROM workroom_cursors WHERE workroom_id = ?`, workroomID).Scan(
		&cursor.WorkroomID, &cursor.AfterSeq, &cursor.RedactionVersion, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkroomCursor{}, false, nil
	}
	if err != nil {
		return WorkroomCursor{}, false, classify(err)
	}
	if cursor.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return WorkroomCursor{}, false, err
	}
	return cursor, true, nil
}

// AdmitCommandReceipt atomically claims execution ownership of `(run_id, command_seq, command_id)`
// via a single-winner SQLite `INSERT OR IGNORE` (P1-07). Only the single caller receiving
// `won == true` may execute the command's side effect; any concurrent or restarted caller
// receives `won == false` along with the existing durable state (`admitted`/`applied`/`rejected`/`unknown`).
func (s *Store) AdmitCommandReceipt(ctx context.Context, runID string, commandSeq int64, commandID string) (won bool, existingState string, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return false, "", classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO command_receipts (run_id, command_seq, command_id, state, applied_at)
VALUES (?, ?, ?, 'admitted', ?)`,
		runID, commandSeq, commandID, formatTime(time.Now().UTC()))
	if err != nil {
		return false, "", fmt.Errorf("admit command receipt: %w", classify(err))
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, "", err
	}
	if affected == 1 {
		if err := tx.Commit(); err != nil {
			return false, "", classify(err)
		}
		return true, "admitted", nil
	}

	var storedID, state string
	if err := tx.QueryRowContext(ctx, `
SELECT command_id, state FROM command_receipts WHERE run_id = ? AND command_seq = ?`,
		runID, commandSeq).Scan(&storedID, &state); err != nil {
		return false, "", fmt.Errorf("read existing command receipt: %w", classify(err))
	}
	if storedID != commandID {
		return false, "", errors.New("command receipt id conflict")
	}
	return false, state, nil
}

// RecordCommandReceipt stores one applied command exactly once.
// Re-recording the same `(run_id, command_seq, command_id)` advances state (e.g.
// `admitted` -> `applied`/`rejected`/`unknown`) atomically.
func (s *Store) RecordCommandReceipt(ctx context.Context, runID string, commandSeq int64, commandID, state string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO command_receipts (run_id, command_seq, command_id, state, applied_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (run_id, command_seq) DO UPDATE SET
  state = excluded.state,
  applied_at = excluded.applied_at
WHERE command_receipts.command_id = excluded.command_id`,
		runID, commandSeq, commandID, state, formatTime(time.Now().UTC()))
	if err != nil {
		return false, fmt.Errorf("record command receipt: %w", classify(err))
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return inserted == 1, nil
}

// CommandReceiptState returns the durable state of a command attempt if present.
func (s *Store) CommandReceiptState(ctx context.Context, runID string, commandSeq int64, commandID string) (string, bool, error) {
	var storedID, state string
	err := s.readDB.QueryRowContext(ctx, `
SELECT command_id, state FROM command_receipts WHERE run_id = ? AND command_seq = ?`,
		runID, commandSeq).Scan(&storedID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, classify(err)
	}
	if storedID != commandID {
		return "", false, errors.New("command receipt id conflict")
	}
	return state, true, nil
}

// CommandReceiptMatches reports whether the stored receipt binds the same command identity.
func (s *Store) CommandReceiptMatches(ctx context.Context, runID string, commandSeq int64, commandID string) (bool, error) {
	var stored string
	err := s.readDB.QueryRowContext(ctx, `
SELECT command_id FROM command_receipts WHERE run_id = ? AND command_seq = ?`,
		runID, commandSeq).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, classify(err)
	}
	return stored == commandID, nil
}

// ClaimLocalWorktreeLock admits exactly one local owner or claims a switch fence
// via an atomic single-winner CAS (P1-09). Concurrent live attempts with a different
// switch_id are always rejected; re-entering an interrupted in-progress switch uses
// ReclaimLocalWorktreeSwitchLock so restart recovery cannot strand its own fence.
func (s *Store) ClaimLocalWorktreeLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID, switchID string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := formatTime(time.Now().UTC())
	if switchID != "" {
		result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, state, switch_id, claimed_at, updated_at)
VALUES (?, ?, ?, 'owned', ?, ?, ?)
ON CONFLICT (worktree_id) DO UPDATE SET
  owner_run_id = excluded.owner_run_id,
  owner_session_id = COALESCE(NULLIF(excluded.owner_session_id, ''), local_worktree_locks.owner_session_id),
  state = 'owned',
  switch_id = excluded.switch_id,
  updated_at = excluded.updated_at
WHERE (local_worktree_locks.switch_id = '' OR local_worktree_locks.switch_id IS NULL)
  AND (local_worktree_locks.owner_run_id = '' OR local_worktree_locks.owner_run_id IS NULL OR local_worktree_locks.owner_run_id = excluded.owner_run_id)`,
			worktreeID, ownerRunID, ownerSessionID, switchID, now, now)
		if err != nil {
			return false, fmt.Errorf("claim local worktree switch lock: %w", classify(err))
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		return affected == 1, nil
	}

	result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, state, switch_id, claimed_at, updated_at)
VALUES (?, ?, ?, 'owned', '', ?, ?)
ON CONFLICT (worktree_id) DO UPDATE SET
  owner_run_id = excluded.owner_run_id,
  owner_session_id = COALESCE(NULLIF(excluded.owner_session_id, ''), local_worktree_locks.owner_session_id),
  state = 'owned',
  updated_at = excluded.updated_at
WHERE (local_worktree_locks.switch_id = '' OR local_worktree_locks.switch_id IS NULL)
  AND (local_worktree_locks.owner_run_id = '' OR local_worktree_locks.owner_run_id IS NULL OR local_worktree_locks.owner_run_id = excluded.owner_run_id)`,
		worktreeID, ownerRunID, ownerSessionID, now, now)
	if err != nil {
		return false, fmt.Errorf("claim local worktree lock: %w", classify(err))
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return inserted == 1, nil
}

// ReclaimLocalWorktreeSwitchLock atomically claims a free local worktree lock OR
// re-enters an existing lock already fenced by the exact same `(worktree_id, switch_id, owner_run_id)`
// for crash/restart recovery of an interrupted in-progress switch attempt (`stop_proven`/`staging`),
// while strictly rejecting any foreign `switch_id` or conflicting owner (P1-09).
func (s *Store) ReclaimLocalWorktreeSwitchLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID, switchID string) (bool, error) {
	if switchID == "" {
		return s.ClaimLocalWorktreeLock(ctx, worktreeID, ownerRunID, ownerSessionID, "")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := formatTime(time.Now().UTC())
	result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, state, switch_id, claimed_at, updated_at)
VALUES (?, ?, ?, 'owned', ?, ?, ?)
ON CONFLICT (worktree_id) DO UPDATE SET
  owner_run_id = excluded.owner_run_id,
  owner_session_id = COALESCE(NULLIF(excluded.owner_session_id, ''), local_worktree_locks.owner_session_id),
  state = 'owned',
  switch_id = excluded.switch_id,
  updated_at = excluded.updated_at
WHERE (
    (local_worktree_locks.switch_id = '' OR local_worktree_locks.switch_id IS NULL)
    AND (local_worktree_locks.owner_run_id = '' OR local_worktree_locks.owner_run_id IS NULL OR local_worktree_locks.owner_run_id = excluded.owner_run_id)
  ) OR (
    local_worktree_locks.switch_id = excluded.switch_id
    AND (local_worktree_locks.owner_run_id = '' OR local_worktree_locks.owner_run_id IS NULL OR local_worktree_locks.owner_run_id = excluded.owner_run_id)
  )`,
		worktreeID, ownerRunID, ownerSessionID, switchID, now, now)
	if err != nil {
		return false, fmt.Errorf("reclaim local worktree switch lock: %w", classify(err))
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// ReleaseLocalWorktreeLock clears the local owner only for the matching switch/run fence.
func (s *Store) ReleaseLocalWorktreeLock(ctx context.Context, worktreeID, switchID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.writeDB.ExecContext(ctx, `
DELETE FROM local_worktree_locks
WHERE worktree_id = ? AND (switch_id = ? OR (switch_id = '' AND ? = ''))`,
		worktreeID, switchID, switchID)
	if err != nil {
		return fmt.Errorf("release local worktree lock: %w", classify(err))
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return classify(err)
	}
	if rows == 0 {
		// Check whether a contradicting lock still exists; fail closed instead of silently succeeding.
		var existing string
		qErr := s.writeDB.QueryRowContext(ctx, `SELECT switch_id FROM local_worktree_locks WHERE worktree_id = ?`, worktreeID).Scan(&existing)
		if qErr == nil {
			return fmt.Errorf("%w: switch_id %q does not match active lock %q", ErrWorktreeLockOwner, switchID, existing)
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			return classify(qErr)
		}
	}
	return nil
}

// LocalWorktreeLock loads one daemon-local writer lock.
func (s *Store) LocalWorktreeLock(ctx context.Context, worktreeID string) (*LocalWorktreeLock, error) {
	var lock LocalWorktreeLock
	var updatedAt string
	var ownerRunID, ownerSessionID, switchID sql.NullString
	err := s.readDB.QueryRowContext(ctx, `
SELECT worktree_id, owner_run_id, owner_session_id, state, switch_id, updated_at
FROM local_worktree_locks WHERE worktree_id = ?`, worktreeID).Scan(
		&lock.WorktreeID, &ownerRunID, &ownerSessionID, &lock.State, &switchID, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, classify(err)
	}
	lock.OwnerRunID = ownerRunID.String
	lock.OwnerSessionID = ownerSessionID.String
	lock.SwitchID = switchID.String
	if lock.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &lock, nil
}

// RecordSwitchSeedAttempt persists the switch-private staging attempt before conversion.
func (s *Store) RecordSwitchSeedAttempt(ctx context.Context, attempt SwitchSeedAttempt) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	if attempt.CreatedAt.IsZero() {
		attempt.CreatedAt = now
	}
	if _, err := s.writeDB.ExecContext(ctx, `
INSERT INTO switch_seed_attempts (
  switch_id, staging_dir, target_kind, seeded_target_session_id,
  stop_proof_json, losses_json, local_worktree_id, control_worktree_id,
  from_run_id, claim_id, generation, runtime_epoch, state, created_at, updated_at
)
VALUES (?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (switch_id) DO UPDATE SET
  staging_dir = excluded.staging_dir,
  target_kind = excluded.target_kind,
  seeded_target_session_id = COALESCE(excluded.seeded_target_session_id, switch_seed_attempts.seeded_target_session_id),
  stop_proof_json = COALESCE(NULLIF(excluded.stop_proof_json, ''), switch_seed_attempts.stop_proof_json),
  losses_json = COALESCE(NULLIF(excluded.losses_json, ''), switch_seed_attempts.losses_json),
  local_worktree_id = COALESCE(NULLIF(excluded.local_worktree_id, ''), switch_seed_attempts.local_worktree_id),
  control_worktree_id = COALESCE(NULLIF(excluded.control_worktree_id, ''), switch_seed_attempts.control_worktree_id),
  from_run_id = COALESCE(NULLIF(excluded.from_run_id, ''), switch_seed_attempts.from_run_id),
  claim_id = COALESCE(NULLIF(excluded.claim_id, ''), switch_seed_attempts.claim_id),
  generation = CASE WHEN excluded.generation > 0 THEN excluded.generation ELSE switch_seed_attempts.generation END,
  runtime_epoch = CASE WHEN excluded.runtime_epoch > 0 THEN excluded.runtime_epoch ELSE switch_seed_attempts.runtime_epoch END,
  state = excluded.state,
  updated_at = excluded.updated_at`,
		attempt.SwitchID, attempt.StagingDir, attempt.TargetKind, attempt.SeededTargetSession,
		attempt.StopProofJSON, attempt.LossesJSON, attempt.LocalWorktreeID, attempt.ControlWorktreeID,
		attempt.FromRunID, attempt.ClaimID, attempt.Generation, attempt.RuntimeEpoch,
		attempt.State, formatTime(attempt.CreatedAt), formatTime(now)); err != nil {
		return fmt.Errorf("record switch seed attempt: %w", classify(err))
	}
	return nil
}

// SwitchSeedAttempt loads one switch-bound staging attempt.
func (s *Store) SwitchSeedAttempt(ctx context.Context, switchID string) (*SwitchSeedAttempt, error) {
	var attempt SwitchSeedAttempt
	var seeded, stopProof, losses sql.NullString
	var localWT, controlWT, fromRun, claimID sql.NullString
	var createdAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx, `
SELECT switch_id, staging_dir, target_kind, seeded_target_session_id, stop_proof_json, losses_json,
       local_worktree_id, control_worktree_id, from_run_id, claim_id, generation, runtime_epoch,
       state, created_at, updated_at
FROM switch_seed_attempts WHERE switch_id = ?`, switchID).Scan(
		&attempt.SwitchID, &attempt.StagingDir, &attempt.TargetKind, &seeded, &stopProof, &losses,
		&localWT, &controlWT, &fromRun, &claimID, &attempt.Generation, &attempt.RuntimeEpoch,
		&attempt.State, &createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, classify(err)
	}
	attempt.SeededTargetSession = seeded.String
	attempt.StopProofJSON = stopProof.String
	attempt.LossesJSON = losses.String
	attempt.LocalWorktreeID = localWT.String
	attempt.ControlWorktreeID = controlWT.String
	attempt.FromRunID = fromRun.String
	attempt.ClaimID = claimID.String
	if attempt.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if attempt.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &attempt, nil
}
