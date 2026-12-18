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
	return s.AdmitCommandReceiptWithFence(ctx, runID, commandSeq, commandID, "", 0, 0)
}

// AdmitCommandReceiptWithFence atomically claims execution ownership of `(run_id, command_seq, command_id)`
// and persists the owning run's fence in the same transaction so crash-recovery / readonly replay
// always retains the fence even if the daemon crashes before acknowledging.
func (s *Store) AdmitCommandReceiptWithFence(ctx context.Context, runID string, commandSeq int64, commandID, claimID string, generation, runtimeEpoch int64) (won bool, existingState string, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return false, "", classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO command_receipts (run_id, command_seq, command_id, state, claim_id, generation, runtime_epoch, applied_at)
VALUES (?, ?, ?, 'admitted', ?, ?, ?, ?)`,
		runID, commandSeq, commandID, claimID, generation, runtimeEpoch, formatTime(time.Now().UTC()))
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
	return s.RecordCommandReceiptWithTurn(ctx, runID, commandSeq, commandID, state, "")
}

// RecordCommandReceiptWithTurn stores one command state together with its verified
// `turn_id` so a lost-ACK replay always echoes the exact settled turn (P1-03).
func (s *Store) RecordCommandReceiptWithTurn(ctx context.Context, runID string, commandSeq int64, commandID, state, appliedTurnID string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	result, err := s.writeDB.ExecContext(ctx, `
INSERT INTO command_receipts (run_id, command_seq, command_id, state, turn_id, applied_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (run_id, command_seq) DO UPDATE SET
  state = excluded.state,
  turn_id = COALESCE(NULLIF(excluded.turn_id, ''), command_receipts.turn_id),
  applied_at = excluded.applied_at
WHERE command_receipts.command_id = excluded.command_id`,
		runID, commandSeq, commandID, state, appliedTurnID, formatTime(time.Now().UTC()))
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
	state, _, found, err := s.CommandReceiptDetail(ctx, runID, commandSeq, commandID)
	return state, found, err
}

// CommandReceiptDetail returns both the durable state AND the persisted `turn_id`
// for a command receipt so ACK replay always forwards the exact turn proof (P1-03).
func (s *Store) CommandReceiptDetail(ctx context.Context, runID string, commandSeq int64, commandID string) (string, string, bool, error) {
	var storedID, state, turnID string
	err := s.readDB.QueryRowContext(ctx, `
SELECT command_id, state, turn_id FROM command_receipts WHERE run_id = ? AND command_seq = ?`,
		runID, commandSeq).Scan(&storedID, &state, &turnID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, classify(err)
	}
	if storedID != commandID {
		return "", "", false, errors.New("command receipt id conflict")
	}
	return state, turnID, true, nil
}

// CommandReceiptFenceFor returns the fence persisted for one exact command receipt row.
func (s *Store) CommandReceiptFenceFor(ctx context.Context, runID string, commandSeq int64, commandID string) (claimID string, generation, runtimeEpoch int64, ok bool) {
	var storedID string
	err := s.readDB.QueryRowContext(ctx, `
SELECT command_id, claim_id, generation, runtime_epoch
FROM command_receipts WHERE run_id = ? AND command_seq = ?`,
		runID, commandSeq).Scan(&storedID, &claimID, &generation, &runtimeEpoch)
	if err != nil || storedID != commandID || claimID == "" {
		return "", 0, 0, false
	}
	return claimID, generation, runtimeEpoch, true
}

// CommandReceiptFence returns the persisted RunFence for a command receipt or any
// local worktree lock / release belonging to runID.
func (s *Store) CommandReceiptFence(ctx context.Context, runID string) (string, int64, int64, bool) {
	var claimID string
	var generation, runtimeEpoch int64
	err := s.readDB.QueryRowContext(ctx, `
SELECT claim_id, generation, runtime_epoch
FROM command_receipts
WHERE run_id = ? AND claim_id != ''
ORDER BY command_seq DESC LIMIT 1`, runID).Scan(&claimID, &generation, &runtimeEpoch)
	if err == nil && claimID != "" {
		return claimID, generation, runtimeEpoch, true
	}
	err = s.readDB.QueryRowContext(ctx, `
SELECT claim_id, generation, runtime_epoch
FROM local_worktree_locks
WHERE owner_run_id = ? AND claim_id != '' LIMIT 1`, runID).Scan(&claimID, &generation, &runtimeEpoch)
	if err == nil && claimID != "" {
		return claimID, generation, runtimeEpoch, true
	}
	err = s.readDB.QueryRowContext(ctx, `
SELECT claim_id, generation, runtime_epoch
FROM worktree_releases
WHERE owner_run_id = ? AND claim_id != ''
ORDER BY proven_at DESC LIMIT 1`, runID).Scan(&claimID, &generation, &runtimeEpoch)
	if err == nil && claimID != "" {
		return claimID, generation, runtimeEpoch, true
	}
	return "", 0, 0, false
}

// RecordQuarantineTombstone durably persists a redacted `(workroom_id, event_seq)` tombstone
// in SQLite so quarantine invalidation survives disconnects, restarts, and crash recovery (P1-06).
func (s *Store) RecordQuarantineTombstone(ctx context.Context, workroomID string, eventSeq int64, redactedEventID string) error {
	if workroomID == "" || eventSeq <= 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.writeDB.ExecContext(ctx, `
INSERT INTO quarantine_tombstones (workroom_id, event_seq, redacted_event_id, recorded_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (workroom_id, event_seq) DO UPDATE SET
  redacted_event_id = COALESCE(NULLIF(excluded.redacted_event_id, ''), quarantine_tombstones.redacted_event_id),
  recorded_at = excluded.recorded_at`,
		workroomID, eventSeq, redactedEventID, formatTime(time.Now().UTC())); err != nil {
		return fmt.Errorf("record quarantine tombstone: %w", classify(err))
	}
	return nil
}

// QuarantineTombstone is one redacted room sequence / event ID pair persisted atomically
// alongside a workroom cursor update (P1-06).
type QuarantineTombstone struct {
	EventSeq        int64
	RedactedEventID string
}

// SaveWorkroomCursorWithTombstones atomically persists BOTH pending quarantine tombstones
// and the updated `(after_seq, redaction_version)` cursor in ONE SQLite transaction so
// tombstones can NEVER be lost while replay is marked caught up (P1-06).
func (s *Store) SaveWorkroomCursorWithTombstones(
	ctx context.Context,
	workroomID string,
	afterSeq, redactionVersion int64,
	tombstones []QuarantineTombstone,
) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	now := formatTime(time.Now().UTC())
	for _, tb := range tombstones {
		if workroomID == "" || tb.EventSeq <= 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO quarantine_tombstones (workroom_id, event_seq, redacted_event_id, recorded_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (workroom_id, event_seq) DO UPDATE SET
  redacted_event_id = COALESCE(NULLIF(excluded.redacted_event_id, ''), quarantine_tombstones.redacted_event_id),
  recorded_at = excluded.recorded_at`,
			workroomID, tb.EventSeq, tb.RedactedEventID, now); err != nil {
			return fmt.Errorf("record quarantine tombstone in tx: %w", classify(err))
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO workroom_cursors (workroom_id, after_seq, redaction_version, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (workroom_id) DO UPDATE SET
  after_seq = excluded.after_seq,
  redaction_version = excluded.redaction_version,
  updated_at = excluded.updated_at
WHERE excluded.after_seq >= workroom_cursors.after_seq`,
		workroomID, afterSeq, redactionVersion, now); err != nil {
		return fmt.Errorf("save workroom cursor in tx: %w", classify(err))
	}
	return classify(tx.Commit())
}

// HasQuarantineTombstoneUpTo reports whether any durably recorded quarantine tombstone exists
// for workroomID at `event_seq <= maxSeq` (or any seq when `maxSeq <= 0`) (P1-06).
func (s *Store) HasQuarantineTombstoneUpTo(ctx context.Context, workroomID string, maxSeq int64) (bool, error) {
	if workroomID == "" {
		return false, nil
	}
	var count int
	var err error
	if maxSeq > 0 {
		err = s.readDB.QueryRowContext(ctx, `
SELECT COUNT(1) FROM quarantine_tombstones WHERE workroom_id = ? AND event_seq <= ?`,
			workroomID, maxSeq).Scan(&count)
	} else {
		err = s.readDB.QueryRowContext(ctx, `
SELECT COUNT(1) FROM quarantine_tombstones WHERE workroom_id = ?`,
			workroomID).Scan(&count)
	}
	if err != nil {
		return false, classify(err)
	}
	return count > 0, nil
}

// IsSequenceOrEventQuarantined reports whether an exact `(workroom_id, seq)` or `redacted_event_id`
// has been durably quarantined in SQLite (P1-06).
func (s *Store) IsSequenceOrEventQuarantined(ctx context.Context, workroomID string, seq int64, eventID string) (bool, error) {
	if workroomID == "" {
		return false, nil
	}
	var count int
	err := s.readDB.QueryRowContext(ctx, `
SELECT COUNT(1) FROM quarantine_tombstones
WHERE workroom_id = ?
  AND ((? > 0 AND event_seq = ?) OR (? != '' AND redacted_event_id = ?))`,
		workroomID, seq, seq, eventID, eventID).Scan(&count)
	if err != nil {
		return false, classify(err)
	}
	return count > 0, nil
}

// ListQuarantinedEventIDs returns all durably quarantined event IDs for workroomID (P1-06).
func (s *Store) ListQuarantinedEventIDs(ctx context.Context, workroomID string) ([]string, error) {
	if workroomID == "" {
		return nil, nil
	}
	rows, err := s.readDB.QueryContext(ctx, `
SELECT redacted_event_id FROM quarantine_tombstones
WHERE workroom_id = ? AND redacted_event_id != ''`, workroomID)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, classify(err)
		}
		ids = append(ids, id)
	}
	return ids, classify(rows.Err())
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

// SaveRelayRecoveryJournal upserts the durable relay import recovery record for one transfer.
// The daemon state store is the only durable journal owner: recovery state never lives in a
// temp-file JSON journal or a rename-based marker (daemon/AGENTS.md).
func (s *Store) SaveRelayRecoveryJournal(ctx context.Context, transferID string, payload []byte) error {
	if transferID == "" {
		return errors.New("relay recovery journal requires a transfer id")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.writeDB.ExecContext(ctx, `
INSERT INTO relay_recovery_journals (transfer_id, payload, updated_at)
VALUES (?, ?, ?)
ON CONFLICT (transfer_id) DO UPDATE SET
  payload = excluded.payload,
  updated_at = excluded.updated_at`,
		transferID, payload, formatTime(time.Now().UTC())); err != nil {
		return fmt.Errorf("save relay recovery journal: %w", classify(err))
	}
	return nil
}

// RelayRecoveryJournal loads the durable recovery record for one transfer.
func (s *Store) RelayRecoveryJournal(ctx context.Context, transferID string) ([]byte, bool, error) {
	var payload []byte
	err := s.readDB.QueryRowContext(ctx, `
SELECT payload FROM relay_recovery_journals WHERE transfer_id = ?`, transferID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, classify(err)
	}
	return payload, true, nil
}

// DeleteRelayRecoveryJournal clears the recovery record once settlement is durably complete.
func (s *Store) DeleteRelayRecoveryJournal(ctx context.Context, transferID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.writeDB.ExecContext(ctx, `
DELETE FROM relay_recovery_journals WHERE transfer_id = ?`, transferID); err != nil {
		return fmt.Errorf("delete relay recovery journal: %w", classify(err))
	}
	return nil
}
