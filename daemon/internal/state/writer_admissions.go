package state

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// AdmissionJournal contains the immutable request and the non-secret part of
// its receipt. On replay only Control can issue a usable run token.
type AdmissionJournal struct {
	ClaimID, WorkroomID, WorktreeID, Selection string
	Body, NoLaunchBody                         []byte
	RunID                                      string
	Fresh                                      bool
}

const pendingAdmissionColumns = `claim_id, workroom_id, worktree_id,
 selection, body, run_id, no_launch_body`

func scanAdmission(row interface{ Scan(...any) error }) (AdmissionJournal, error) {
	var a AdmissionJournal
	err := row.Scan(&a.ClaimID, &a.WorkroomID, &a.WorktreeID, &a.Selection, &a.Body, &a.RunID, &a.NoLaunchBody)
	return a, err
}

// ReserveAdmission journals the exact body before inserting the physical lock.
// The writes commit together; a busy worktree rolls back the new journal, too.
// Callers serialize delivery for a selection with the process-scoped OS guard.
func (s *Store) ReserveAdmission(ctx context.Context, a AdmissionJournal) (AdmissionJournal, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return AdmissionJournal{}, classify(err)
	}
	defer tx.Rollback()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return AdmissionJournal{}, err
	}
	prior, err := scanAdmission(tx.QueryRowContext(ctx, `SELECT `+pendingAdmissionColumns+`
 FROM writer_admissions WHERE selection = ? AND phase IN ('reserved','admitted')`, a.Selection))
	if err == nil {
		return prior, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AdmissionJournal{}, classify(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO writer_admissions
 (claim_id, workroom_id, worktree_id, selection, body, phase) VALUES (?, ?, ?, ?, ?, 'reserved')`,
		a.ClaimID, a.WorkroomID, a.WorktreeID, a.Selection, a.Body); err != nil {
		return AdmissionJournal{}, classify(err)
	}
	if a.WorktreeID != "" {
		now := formatTime(time.Now().UTC())
		result, err := tx.ExecContext(ctx, `INSERT INTO local_worktree_locks
 (worktree_id, owner_run_id, owner_session_id, claim_id, launch_state, state, claimed_at, updated_at)
 SELECT worktree_id, '', '', ?, 'reserved', 'writer', ?, ? FROM local_worktrees WHERE worktree_id = ?
 ON CONFLICT (worktree_id) DO NOTHING`, a.ClaimID, now, now, a.WorktreeID)
		if err != nil {
			return AdmissionJournal{}, classify(err)
		}
		if n, err := result.RowsAffected(); err != nil {
			return AdmissionJournal{}, err
		} else if n != 1 {
			return AdmissionJournal{}, fmt.Errorf("%w: physical worktree %s is busy or not registered", ErrWorktreeClaimed, a.WorktreeID)
		}
	}
	a.Fresh = true
	return a, classify(tx.Commit())
}

func (s *Store) admissionUpdate(ctx context.Context, update func(*sql.Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer tx.Rollback()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}
	if err := update(tx); err != nil {
		return err
	}
	return classify(tx.Commit())
}

func expectAdmissionRow(result sql.Result, err error) error {
	if err != nil {
		return classify(err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrWorktreeLockOwner
	}
	return nil
}

// BindAdmission persists the receipt without the token and binds only the
// exact reservation. A readonly receipt does not occupy the worktree.
func (s *Store) BindAdmission(ctx context.Context, a AdmissionJournal, runID string, writer bool, receipt []byte) error {
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if a.WorktreeID != "" {
			if writer {
				if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE local_worktree_locks
 SET owner_run_id = ?, updated_at = ? WHERE worktree_id = ? AND claim_id = ?
 AND owner_run_id IN ('', ?) AND launch_state = 'reserved'`,
					runID, formatTime(time.Now().UTC()), a.WorktreeID, a.ClaimID, runID)); err != nil {
					return err
				}
			} else if _, err := tx.ExecContext(ctx, `DELETE FROM local_worktree_locks
 WHERE worktree_id = ? AND claim_id = ? AND owner_run_id = '' AND launch_state = 'reserved'`, a.WorktreeID, a.ClaimID); err != nil {
				return classify(err)
			}
		}
		phase := "readonly"
		if writer {
			phase = "admitted"
		}
		return expectAdmissionRow(tx.ExecContext(ctx, `UPDATE writer_admissions SET run_id = ?, phase = ?, receipt = ?
 WHERE claim_id = ? AND run_id IN ('', ?) AND phase IN ('reserved','admitted')`, runID, phase, receipt, a.ClaimID, runID))
	})
}

// RefuseAdmission drops only a never-bound reservation. An ambiguous send or
// replay of a Run already bound locally must not be passed here.
func (s *Store) RefuseAdmission(ctx context.Context, a AdmissionJournal) error {
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if err := expectAdmissionRow(tx.ExecContext(ctx, `DELETE FROM writer_admissions
 WHERE claim_id = ? AND phase = 'reserved' AND run_id = ''`, a.ClaimID)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM local_worktree_locks
 WHERE worktree_id = ? AND claim_id = ? AND owner_run_id = '' AND launch_state = 'reserved'`, a.WorktreeID, a.ClaimID)
		return classify(err)
	})
}

// SetWriterLaunch changes the durable launch barrier immediately before an
// OS launch (or reverts it when the supervisor confirms no child existed).
func (s *Store) SetWriterLaunch(ctx context.Context, worktreeID, runID, claimID string, launching bool) error {
	fromPhase, toPhase := "admitted", "launching"
	fromLock, toLock := "reserved", LaunchStateStarted
	if !launching {
		fromPhase, toPhase = toPhase, fromPhase
		fromLock, toLock = toLock, fromLock
	}
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE writer_admissions SET phase = ?
 WHERE claim_id = ? AND run_id = ? AND worktree_id = ? AND phase = ?`,
			toPhase, claimID, runID, worktreeID, fromPhase)); err != nil {
			return err
		}
		return expectAdmissionRow(tx.ExecContext(ctx, `UPDATE local_worktree_locks SET launch_state = ?, updated_at = ?
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND launch_state = ?`,
			toLock, formatTime(time.Now().UTC()), worktreeID, runID, claimID, fromLock))
	})
}

func (s *Store) RecordNoLaunchStop(ctx context.Context, worktreeID, runID, claimID string, body []byte) error {
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE writer_admissions SET phase = 'no_launch', no_launch_body = ?
 WHERE claim_id = ? AND run_id = ? AND worktree_id = ?
 AND (phase = 'admitted' OR (phase = 'no_launch' AND no_launch_body = ?))`,
			body, claimID, runID, worktreeID, body)); err != nil {
			return err
		}
		return expectAdmissionRow(tx.ExecContext(ctx, `UPDATE local_worktree_locks SET launch_state = 'stopped', updated_at = ?
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND launch_state IN ('reserved','stopped')`,
			formatTime(time.Now().UTC()), worktreeID, runID, claimID))
	})
}

// RecordFailedLaunchStop is RecordNoLaunchStop for a launch whose barrier is
// still up although the supervisor confirmed that no child ever existed. It
// retires the barrier and journals the NoLaunchStop in one transaction. Only the
// live owner of the launch knows that; recovery must never call it.
func (s *Store) RecordFailedLaunchStop(ctx context.Context, worktreeID, runID, claimID string, body []byte) error {
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE writer_admissions SET phase = 'no_launch', no_launch_body = ?
 WHERE claim_id = ? AND run_id = ? AND worktree_id = ? AND phase = 'launching'`,
			body, claimID, runID, worktreeID)); err != nil {
			return err
		}
		return expectAdmissionRow(tx.ExecContext(ctx, `UPDATE local_worktree_locks SET launch_state = 'stopped', updated_at = ?
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND launch_state = 'started'`,
			formatTime(time.Now().UTC()), worktreeID, runID, claimID))
	})
}

func (s *Store) AckNoLaunchStop(ctx context.Context, a AdmissionJournal) error {
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE writer_admissions SET phase = 'stopped'
 WHERE claim_id = ? AND run_id = ? AND worktree_id = ? AND no_launch_body = ? AND phase IN ('no_launch','stopped')`,
			a.ClaimID, a.RunID, a.WorktreeID, a.NoLaunchBody)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM local_worktree_locks
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND launch_state = 'stopped'`, a.WorktreeID, a.RunID, a.ClaimID)
		return classify(err)
	})
}

func (s *Store) PendingAdmissions(ctx context.Context) ([]AdmissionJournal, error) {
	return s.listAdmissions(ctx, `phase IN ('reserved','admitted','no_launch')`)
}

// LaunchingAdmissions lists writers whose launch barrier is up: either live, or
// left with no Stop Fact and therefore still holding the Writer Lock.
func (s *Store) LaunchingAdmissions(ctx context.Context) ([]AdmissionJournal, error) {
	return s.listAdmissions(ctx, `phase = 'launching'`)
}

func (s *Store) listAdmissions(ctx context.Context, where string) ([]AdmissionJournal, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+pendingAdmissionColumns+`
 FROM writer_admissions WHERE `+where+` ORDER BY claim_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	var pending []AdmissionJournal
	for rows.Next() {
		a, err := scanAdmission(rows)
		if err != nil {
			return nil, classify(err)
		}
		pending = append(pending, a)
	}
	return pending, classify(rows.Err())
}

func (s *Store) PendingAdmission(ctx context.Context, claimID string) (AdmissionJournal, bool, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return AdmissionJournal{}, false, err
	}
	defer tx.Rollback()
	a, err := scanAdmission(tx.QueryRowContext(ctx, `SELECT `+pendingAdmissionColumns+`
 FROM writer_admissions WHERE claim_id = ? AND phase IN ('reserved','admitted','no_launch')`, claimID))
	if errors.Is(err, sql.ErrNoRows) {
		return AdmissionJournal{}, false, nil
	}
	return a, err == nil, classify(err)
}

// RecordWriterStop commits one immutable OS stop and retires the launch
// barrier atomically. Never-launched attempts use the separate transition.
func (s *Store) RecordWriterStop(ctx context.Context, rel WorktreeRelease) error {
	if rel.ClaimID == "" || rel.WorktreeID == "" || rel.OwnerRunID == "" || rel.OSMechanism == "" || rel.Pid <= 0 {
		return ErrWorktreeReleaseNotProven
	}
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		var claim, mechanism string
		var pid int
		err := tx.QueryRowContext(ctx, `SELECT claim_id, os_mechanism, pid FROM worktree_releases
 WHERE worktree_id = ? AND owner_run_id = ?`, rel.WorktreeID, rel.OwnerRunID).Scan(&claim, &mechanism, &pid)
		if err == nil {
			if claim != rel.ClaimID || mechanism != rel.OSMechanism || pid != rel.Pid {
				return ErrWorktreeReleaseNotProven
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return classify(err)
		}
		if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE writer_admissions SET phase = 'stopped'
 WHERE claim_id = ? AND run_id = ? AND worktree_id = ? AND phase = 'launching'`,
			rel.ClaimID, rel.OwnerRunID, rel.WorktreeID)); err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE local_worktree_locks SET launch_state = 'stopped', updated_at = ?
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND launch_state = 'started'`,
			formatTime(now), rel.WorktreeID, rel.OwnerRunID, rel.ClaimID)); err != nil {
			return err
		}
		if rel.ProvenAt.IsZero() {
			rel.ProvenAt = now
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO worktree_releases
 (worktree_id, owner_run_id, claim_id, os_mechanism, pid, proven_at, ready_for_release, task_id, worktree_path)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, rel.WorktreeID, rel.OwnerRunID, rel.ClaimID, rel.OSMechanism,
			rel.Pid, formatTime(rel.ProvenAt), !rel.EvidencePending, rel.TaskID, rel.WorktreePath)
		return classify(err)
	})
}

// AcknowledgeWriterStop matches the exact journaled proof, and can only clear
// the stopped lock of that Run and claim, even after a successor reserves.
func (s *Store) AcknowledgeWriterStop(ctx context.Context, rel WorktreeRelease) error {
	if rel.ClaimID == "" || rel.OSMechanism == "" {
		return ErrWorktreeReleaseNotProven
	}
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		if err := expectAdmissionRow(tx.ExecContext(ctx, `UPDATE worktree_releases
 SET acknowledged_at = COALESCE(acknowledged_at, ?) WHERE worktree_id = ? AND owner_run_id = ?
 AND claim_id = ? AND os_mechanism = ?`, formatTime(time.Now().UTC()), rel.WorktreeID,
			rel.OwnerRunID, rel.ClaimID, rel.OSMechanism)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM local_worktree_locks
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND launch_state = 'stopped'`,
			rel.WorktreeID, rel.OwnerRunID, rel.ClaimID)
		return classify(err)
	})
}

// WorktreeEvidenceBody returns the already captured immutable Diff projection.
func (s *Store) WorktreeEvidenceBody(ctx context.Context, rel WorktreeRelease) ([]byte, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var body []byte
	err = tx.QueryRowContext(ctx, `SELECT diff_body FROM worktree_releases
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ?`, rel.WorktreeID, rel.OwnerRunID, rel.ClaimID).Scan(&body)
	return body, classify(err)
}

// JournalWorktreeEvidence snapshots the scrubbed body before the stopped lock
// can be handed to a successor. Once captured, replay never rereads its worktree.
func (s *Store) JournalWorktreeEvidence(ctx context.Context, rel WorktreeRelease, body []byte) error {
	return s.admissionUpdate(ctx, func(tx *sql.Tx) error {
		var existing []byte
		if err := tx.QueryRowContext(ctx, `SELECT diff_body FROM worktree_releases
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ?`, rel.WorktreeID, rel.OwnerRunID, rel.ClaimID).Scan(&existing); err != nil {
			return classify(err)
		}
		if len(existing) > 0 {
			if !bytes.Equal(existing, body) {
				return ErrReceiptConflict
			}
			return nil
		}
		return expectAdmissionRow(tx.ExecContext(ctx, `UPDATE worktree_releases SET diff_body = ?
 WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND EXISTS (
 SELECT 1 FROM local_worktree_locks WHERE worktree_id = ? AND owner_run_id = ? AND claim_id = ? AND launch_state = 'stopped')`,
			body, rel.WorktreeID, rel.OwnerRunID, rel.ClaimID, rel.WorktreeID, rel.OwnerRunID, rel.ClaimID))
	})
}

// RegisteredWorktreePath reads the physical path, never the display projection.
func (s *Store) RegisteredWorktreePath(ctx context.Context, worktreeID string) (string, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var path string
	if err := tx.QueryRowContext(ctx, `SELECT toplevel FROM local_worktrees WHERE worktree_id = ?`, worktreeID).Scan(&path); err != nil {
		return "", fmt.Errorf("registered worktree %s: %w", worktreeID, classify(err))
	}
	return path, nil
}
