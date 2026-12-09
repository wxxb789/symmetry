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

// RecordCommandReceipt stores one applied command exactly once.
func (s *Store) RecordCommandReceipt(ctx context.Context, runID string, commandSeq int64, commandID, state string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO command_receipts (run_id, command_seq, command_id, state, applied_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (run_id, command_seq) DO NOTHING`,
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

// ClaimLocalWorktreeLock admits exactly one local owner or the same active switch.
func (s *Store) ClaimLocalWorktreeLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID, switchID string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, state, switch_id, updated_at)
VALUES (?, ?, ?, 'owned', NULLIF(?, ''), ?)
ON CONFLICT (worktree_id) DO UPDATE SET
  owner_run_id = excluded.owner_run_id,
  owner_session_id = excluded.owner_session_id,
  state = 'owned',
  updated_at = excluded.updated_at
WHERE local_worktree_locks.owner_run_id IS NULL
   OR local_worktree_locks.owner_run_id = excluded.owner_run_id
   OR local_worktree_locks.switch_id = excluded.switch_id`,
		worktreeID, ownerRunID, ownerSessionID, switchID, formatTime(time.Now().UTC()))
	if err != nil {
		return false, fmt.Errorf("claim local worktree lock: %w", classify(err))
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return inserted == 1, nil
}

// ReleaseLocalWorktreeLock clears the local owner only for the matching switch/run fence.
func (s *Store) ReleaseLocalWorktreeLock(ctx context.Context, worktreeID, switchID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.writeDB.ExecContext(ctx, `
UPDATE local_worktree_locks
SET owner_run_id = NULL, owner_session_id = NULL, state = 'idle', switch_id = NULL, updated_at = ?
WHERE worktree_id = ? AND (switch_id = ? OR (switch_id IS NULL AND ? = ''))`,
		formatTime(time.Now().UTC()), worktreeID, switchID, switchID); err != nil {
		return fmt.Errorf("release local worktree lock: %w", classify(err))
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
INSERT INTO switch_seed_attempts (switch_id, staging_dir, target_kind, seeded_target_session_id, state, created_at, updated_at)
VALUES (?, ?, ?, NULLIF(?, ''), ?, ?, ?)
ON CONFLICT (switch_id) DO UPDATE SET
  staging_dir = excluded.staging_dir,
  target_kind = excluded.target_kind,
  seeded_target_session_id = excluded.seeded_target_session_id,
  state = excluded.state,
  updated_at = excluded.updated_at`,
		attempt.SwitchID, attempt.StagingDir, attempt.TargetKind, attempt.SeededTargetSession,
		attempt.State, formatTime(attempt.CreatedAt), formatTime(now)); err != nil {
		return fmt.Errorf("record switch seed attempt: %w", classify(err))
	}
	return nil
}

// SwitchSeedAttempt loads one switch-bound staging attempt.
func (s *Store) SwitchSeedAttempt(ctx context.Context, switchID string) (*SwitchSeedAttempt, error) {
	var attempt SwitchSeedAttempt
	var seeded sql.NullString
	var createdAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx, `
SELECT switch_id, staging_dir, target_kind, seeded_target_session_id, state, created_at, updated_at
FROM switch_seed_attempts WHERE switch_id = ?`, switchID).Scan(
		&attempt.SwitchID, &attempt.StagingDir, &attempt.TargetKind, &seeded, &attempt.State,
		&createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, classify(err)
	}
	attempt.SeededTargetSession = seeded.String
	if attempt.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if attempt.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &attempt, nil
}
