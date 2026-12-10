package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ManagedLaunch records a Symmetry-launched run's verified physical worktree
// and native session association so the collector recognizes managed sessions
// as origin="symmetry_run" automatically across daemon restarts.
type ManagedLaunch struct {
	RunID           string
	HarnessKind     string
	NativeSessionID string
	RepositorySlug  string
	WorktreePath    string
	ToplevelFSID    string
	GitDirFSID      string
	CommonDirFSID   string
	LaunchedAt      time.Time
}

// SwitchReceiptRecord is the daemon-durable verified ccc switch receipt used
// by the collector's SwitchReceiptStore to authenticate on-disk switch markers.
type SwitchReceiptRecord struct {
	SwitchID              string
	SeededTargetSessionID string
	MarkerSHA256          string
	SourceSessionID       string
	SourceHarnessKind     string
	SourceIncarnationSeq  int
	TargetIncarnationSeq  int
	TargetUpToTurnSeq     int
	EntryDigests          []string
	RecordedAt            time.Time
}

// RecordManagedLaunch persists one verified Symmetry-managed launch binding.
func (s *Store) RecordManagedLaunch(ctx context.Context, launch ManagedLaunch) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if launch.RunID == "" || launch.HarnessKind == "" || launch.NativeSessionID == "" ||
		launch.WorktreePath == "" || launch.ToplevelFSID == "" || launch.GitDirFSID == "" || launch.CommonDirFSID == "" {
		return errors.New("managed launch requires run_id, harness_kind, native_session_id, worktree_path, and full physical identity")
	}
	if launch.LaunchedAt.IsZero() {
		launch.LaunchedAt = time.Now().UTC()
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
INSERT INTO managed_launches
  (run_id, harness_kind, native_session_id, repository_slug, worktree_path, toplevel_fs_id, git_dir_fs_id, common_dir_fs_id, launched_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (run_id, harness_kind, native_session_id) DO UPDATE SET
  repository_slug = COALESCE(NULLIF(excluded.repository_slug, ''), managed_launches.repository_slug),
  worktree_path = excluded.worktree_path,
  toplevel_fs_id = excluded.toplevel_fs_id,
  git_dir_fs_id = excluded.git_dir_fs_id,
  common_dir_fs_id = excluded.common_dir_fs_id,
  launched_at = excluded.launched_at`,
		launch.RunID, launch.HarnessKind, launch.NativeSessionID, launch.RepositorySlug,
		launch.WorktreePath, launch.ToplevelFSID, launch.GitDirFSID, launch.CommonDirFSID,
		formatTime(launch.LaunchedAt),
	)
	if err != nil {
		return fmt.Errorf("record managed launch: %w", classify(err))
	}
	return classify(tx.Commit())
}

// LookupManagedLaunches returns all durable Symmetry-managed launch
// associations matching the exact harness_kind and native_session_id (or
// optional owner session ID) without scanning unrelated runs.
func (s *Store) LookupManagedLaunches(ctx context.Context, harnessKind string, sessionIDs ...string) ([]ManagedLaunch, error) {
	var filtered []string
	seen := make(map[string]struct{}, len(sessionIDs))
	for _, id := range sessionIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		filtered = append(filtered, id)
	}
	if harnessKind == "" || len(filtered) == 0 {
		return nil, nil
	}
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	args := make([]any, 0, 1+len(filtered))
	args = append(args, harnessKind)
	query := `
SELECT run_id, harness_kind, native_session_id, repository_slug, worktree_path, toplevel_fs_id, git_dir_fs_id, common_dir_fs_id, launched_at
FROM managed_launches
WHERE harness_kind = ? AND native_session_id IN (`
	for i, id := range filtered {
		if i > 0 {
			query += ","
		}
		query += "?"
		args = append(args, id)
	}
	query += `) ORDER BY launched_at DESC, run_id ASC`

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var launches []ManagedLaunch
	for rows.Next() {
		var entry ManagedLaunch
		var launchedAt string
		if err := rows.Scan(
			&entry.RunID, &entry.HarnessKind, &entry.NativeSessionID, &entry.RepositorySlug,
			&entry.WorktreePath, &entry.ToplevelFSID, &entry.GitDirFSID, &entry.CommonDirFSID,
			&launchedAt,
		); err != nil {
			return nil, classify(err)
		}
		if entry.LaunchedAt, err = parseTime(launchedAt); err != nil {
			return nil, err
		}
		launches = append(launches, entry)
	}
	return launches, classify(rows.Err())
}

// ManagedLaunches lists all durable Symmetry-managed launch associations.
func (s *Store) ManagedLaunches(ctx context.Context) ([]ManagedLaunch, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
SELECT run_id, harness_kind, native_session_id, repository_slug, worktree_path, toplevel_fs_id, git_dir_fs_id, common_dir_fs_id, launched_at
FROM managed_launches
ORDER BY launched_at DESC, run_id ASC`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var launches []ManagedLaunch
	for rows.Next() {
		var entry ManagedLaunch
		var launchedAt string
		if err := rows.Scan(
			&entry.RunID, &entry.HarnessKind, &entry.NativeSessionID, &entry.RepositorySlug,
			&entry.WorktreePath, &entry.ToplevelFSID, &entry.GitDirFSID, &entry.CommonDirFSID,
			&launchedAt,
		); err != nil {
			return nil, classify(err)
		}
		if entry.LaunchedAt, err = parseTime(launchedAt); err != nil {
			return nil, err
		}
		launches = append(launches, entry)
	}
	return launches, classify(rows.Err())
}

// RecordSwitchReceipt persists a trusted ccc switch receipt.
func (s *Store) RecordSwitchReceipt(ctx context.Context, receipt SwitchReceiptRecord) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if receipt.SwitchID == "" || receipt.SeededTargetSessionID == "" || receipt.MarkerSHA256 == "" ||
		receipt.SourceSessionID == "" || receipt.SourceIncarnationSeq < 1 {
		return errors.New("switch receipt requires switch_id, target session, marker sha256, source session, and positive source incarnation")
	}
	if receipt.TargetIncarnationSeq == 0 {
		receipt.TargetIncarnationSeq = 1
	}
	if receipt.RecordedAt.IsZero() {
		receipt.RecordedAt = time.Now().UTC()
	}
	digests := receipt.EntryDigests
	if digests == nil {
		digests = []string{}
	}
	digestsJSON, err := json.Marshal(digests)
	if err != nil {
		return err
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
INSERT INTO switch_receipts
  (switch_id, seeded_target_session_id, marker_sha256, source_session_id, source_harness_kind, source_incarnation_seq, target_incarnation_seq, target_up_to_turn_seq, entry_digests_json, recorded_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (switch_id) DO UPDATE SET
  seeded_target_session_id = excluded.seeded_target_session_id,
  marker_sha256 = excluded.marker_sha256,
  source_session_id = excluded.source_session_id,
  source_harness_kind = excluded.source_harness_kind,
  source_incarnation_seq = excluded.source_incarnation_seq,
  target_incarnation_seq = excluded.target_incarnation_seq,
  target_up_to_turn_seq = excluded.target_up_to_turn_seq,
  entry_digests_json = excluded.entry_digests_json,
  recorded_at = excluded.recorded_at`,
		receipt.SwitchID, receipt.SeededTargetSessionID, receipt.MarkerSHA256,
		receipt.SourceSessionID, receipt.SourceHarnessKind, receipt.SourceIncarnationSeq,
		receipt.TargetIncarnationSeq, receipt.TargetUpToTurnSeq, string(digestsJSON),
		formatTime(receipt.RecordedAt),
	)
	if err != nil {
		return fmt.Errorf("record switch receipt: %w", classify(err))
	}
	return classify(tx.Commit())
}

// LookupSwitchReceipt reads one trusted switch receipt by switch_id.
func (s *Store) LookupSwitchReceipt(ctx context.Context, switchID string) (*SwitchReceiptRecord, bool, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var rec SwitchReceiptRecord
	var digestsRaw, recordedAt string
	err = tx.QueryRowContext(ctx, `
SELECT switch_id, seeded_target_session_id, marker_sha256, source_session_id, source_harness_kind,
       source_incarnation_seq, target_incarnation_seq, target_up_to_turn_seq, entry_digests_json, recorded_at
FROM switch_receipts WHERE switch_id = ?`, switchID).Scan(
		&rec.SwitchID, &rec.SeededTargetSessionID, &rec.MarkerSHA256, &rec.SourceSessionID,
		&rec.SourceHarnessKind, &rec.SourceIncarnationSeq, &rec.TargetIncarnationSeq,
		&rec.TargetUpToTurnSeq, &digestsRaw, &recordedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, classify(err)
	}
	if digestsRaw != "" {
		if err := json.Unmarshal([]byte(digestsRaw), &rec.EntryDigests); err != nil {
			return nil, false, err
		}
	}
	if rec.RecordedAt, err = parseTime(recordedAt); err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}
