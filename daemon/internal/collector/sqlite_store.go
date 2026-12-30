package collector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"modernc.org/sqlite"
)

// ErrDiskFull reports SQLITE_FULL. The collector runner must back off and
// retry rather than treat this as a permanent source failure.
var ErrDiskFull = errors.New("collector: sqlite database is full")

// Pools are the SQLite handles a collector store shares with the resident
// state database. The state owner alone truncates the WAL and closes them.
type Pools struct {
	Write *sql.DB
	Read  *sql.DB
	Path  string
}

// SQLiteCursorStore is the durable single-writer SQLite WAL cursor and outbox
// store. All mutations for one source happen inside one transaction, so an
// acknowledged cursor can never advance past an unsent batch and a staged batch
// can never be half-written. It always runs inside the resident process, which
// is the sole owner of the unified state database.
type SQLiteCursorStore struct {
	path    string
	writeDB *sql.DB
	readDB  *sql.DB
	mu      sync.Mutex
}

var _ CursorStore = (*SQLiteCursorStore)(nil)

// OpenCursorStore binds the collector tables, which the state schema creates,
// to the supplied pools.
func OpenCursorStore(pools Pools) (*SQLiteCursorStore, error) {
	if pools.Write == nil || pools.Read == nil {
		return nil, errors.New("collector: shared sqlite pools are required")
	}
	if pools.Path == "" {
		return nil, errors.New("collector: sqlite store path is required")
	}
	return &SQLiteCursorStore{path: pools.Path, writeDB: pools.Write, readDB: pools.Read}, nil
}

// Path returns the database path.
func (s *SQLiteCursorStore) Path() string { return s.path }

// Checkpoint runs a PASSIVE WAL checkpoint under the store's write mutex, so an
// idle collector never blocks or starves concurrent run stop-receipt persistence.
func (s *SQLiteCursorStore) Checkpoint(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.writeDB.QueryContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)")
	if err != nil {
		return false, classifySQLite(err)
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	var busy, logFrames, checkpoints int
	if err := rows.Scan(&busy, &logFrames, &checkpoints); err != nil {
		return false, classifySQLite(err)
	}
	return busy == 0, rows.Err()
}

func (s *SQLiteCursorStore) Load(ctx context.Context, sourceID string) (SourceCursor, bool, error) {
	var raw []byte
	err := s.readDB.QueryRowContext(ctx,
		"SELECT cursor_json FROM collector_cursors WHERE source_id = ?", sourceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceCursor{}, false, nil
	}
	if err != nil {
		return SourceCursor{}, false, classifySQLite(err)
	}
	var cursor SourceCursor
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return SourceCursor{}, false, err
	}
	return cursor, true, nil
}

func (s *SQLiteCursorStore) Save(ctx context.Context, cursor SourceCursor, expectedRevision uint64, receipts []QuarantineReceipt) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		pending, err := outboxPending(ctx, tx, cursor.SourceID)
		if err != nil {
			return err
		}
		if pending {
			return ErrOutboxStagePending
		}
		ok, err := revisionMatches(ctx, tx, cursor.SourceID, expectedRevision)
		if err != nil {
			return err
		}
		if !ok {
			return ErrCursorConflict
		}
		cursor.Revision = expectedRevision + 1
		if err := putCursor(ctx, tx, cursor); err != nil {
			return err
		}
		return putQuarantineReceipts(ctx, tx, cursor.SourceID, receipts)
	})
}

func (s *SQLiteCursorStore) LoadOutbox(ctx context.Context, sourceID string) (OutboxStage, bool, error) {
	var raw []byte
	err := s.readDB.QueryRowContext(ctx,
		"SELECT stage_json FROM collector_outbox WHERE source_id = ?", sourceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxStage{}, false, nil
	}
	if err != nil {
		return OutboxStage{}, false, classifySQLite(err)
	}
	var stage OutboxStage
	if err := json.Unmarshal(raw, &stage); err != nil {
		return OutboxStage{}, false, err
	}
	return stage, true, nil
}

func (s *SQLiteCursorStore) ListOutbox(ctx context.Context) ([]OutboxStage, error) {
	rows, err := s.readDB.QueryContext(ctx, "SELECT stage_json FROM collector_outbox ORDER BY source_id")
	if err != nil {
		return nil, classifySQLite(err)
	}
	defer rows.Close()
	var stages []OutboxStage
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, classifySQLite(err)
		}
		var stage OutboxStage
		if err := json.Unmarshal(raw, &stage); err != nil {
			return nil, err
		}
		stages = append(stages, stage)
	}
	return stages, rows.Err()
}

func (s *SQLiteCursorStore) StageOutbox(ctx context.Context, stage OutboxStage, expectedRevision uint64, receipts []QuarantineReceipt) error {
	if stage.SourceID == "" || stage.StageID == "" {
		return fmt.Errorf("%w: missing source or stage id", ErrInvalidBatch)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		pending, err := outboxPending(ctx, tx, stage.SourceID)
		if err != nil {
			return err
		}
		if pending {
			return ErrOutboxStagePending
		}
		ok, err := revisionMatches(ctx, tx, stage.SourceID, expectedRevision)
		if err != nil {
			return err
		}
		if !ok {
			return ErrCursorConflict
		}
		stage.Revision = expectedRevision
		raw, err := json.Marshal(stage)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO collector_outbox (source_id, stage_id, revision, stage_json) VALUES (?, ?, ?, ?)",
			stage.SourceID, stage.StageID, stage.Revision, raw)
		if err != nil {
			return err
		}
		return putQuarantineReceipts(ctx, tx, stage.SourceID, receipts)
	})
}

func (s *SQLiteCursorStore) AdvanceOutbox(ctx context.Context, sourceID, stageID string, acked int) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		stage, ok, err := getStage(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if !ok || stage.StageID != stageID {
			return ErrOutboxStageMismatch
		}
		if acked <= stage.Acked && stage.InFlightBatch == nil {
			return nil
		}
		if acked > stage.Acked {
			stage.Acked = acked
		}
		stage.InFlightBatch = nil
		return putStage(ctx, tx, stage)
	})
}

func (s *SQLiteCursorStore) MarkOutboxInFlight(ctx context.Context, sourceID, stageID string, marker OutboxInFlight) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		stage, ok, err := getStage(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if !ok || stage.StageID != stageID {
			return ErrOutboxStageMismatch
		}
		copied := marker
		stage.InFlightBatch = &copied
		return putStage(ctx, tx, stage)
	})
}

func (s *SQLiteCursorStore) ClearOutboxInFlight(ctx context.Context, sourceID, stageID string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		stage, ok, err := getStage(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if !ok || stage.StageID != stageID {
			return ErrOutboxStageMismatch
		}
		if stage.InFlightBatch == nil {
			return nil
		}
		stage.InFlightBatch = nil
		return putStage(ctx, tx, stage)
	})
}

func (s *SQLiteCursorStore) SettleOutbox(ctx context.Context, stage OutboxStage) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, ok, err := getStage(ctx, tx, stage.SourceID)
		if err != nil {
			return err
		}
		if !ok || existing.StageID != stage.StageID {
			return ErrOutboxStageMismatch
		}
		ok, err = revisionMatches(ctx, tx, stage.SourceID, existing.Revision)
		if err != nil {
			return err
		}
		if !ok {
			return ErrCursorConflict
		}
		committed := existing.Cursor
		committed.SourceID = stage.SourceID
		committed.Revision = existing.Revision + 1
		if err := putCursor(ctx, tx, committed); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM collector_outbox WHERE source_id = ? AND stage_id = ?",
			stage.SourceID, stage.StageID)
		return err
	})
}

func (s *SQLiteCursorStore) DiscardOutbox(ctx context.Context, sourceID, stageID string, reconcileCursor *SourceCursor) error {
	return s.discardOutbox(ctx, sourceID, stageID, -1, reconcileCursor)
}

func (s *SQLiteCursorStore) DiscardOutboxIfAcked(ctx context.Context, sourceID, stageID string, expectedAcked int, reconcileCursor *SourceCursor) error {
	return s.discardOutbox(ctx, sourceID, stageID, expectedAcked, reconcileCursor)
}

func (s *SQLiteCursorStore) discardOutbox(ctx context.Context, sourceID, stageID string, expectedAcked int, reconcileCursor *SourceCursor) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		existing, ok, err := getStage(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if existing.StageID != stageID {
			return ErrOutboxStageMismatch
		}
		if expectedAcked >= 0 && (existing.Acked != expectedAcked || existing.InFlightBatch != nil) {
			return ErrOutboxStageMismatch
		}
		if reconcileCursor != nil {
			ok, err = revisionMatches(ctx, tx, sourceID, existing.Revision)
			if err != nil {
				return err
			}
			if !ok {
				return ErrCursorConflict
			}
			committed := *reconcileCursor
			committed.SourceID = sourceID
			committed.Revision = existing.Revision + 1
			if err := putCursor(ctx, tx, committed); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM collector_outbox WHERE source_id = ? AND stage_id = ?", sourceID, existing.StageID)
		return err
	})
}

func (s *SQLiteCursorStore) MarkOutboxBlocked(ctx context.Context, sourceID, stageID string, block OutboxBlock) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		stage, ok, err := getStage(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if !ok || stage.StageID != stageID {
			return ErrOutboxStageMismatch
		}
		copied := block
		stage.Blocked = &copied
		return putStage(ctx, tx, stage)
	})
}

func (s *SQLiteCursorStore) ClearOutboxBlock(ctx context.Context, sourceID, stageID string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		stage, ok, err := getStage(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if !ok || stage.StageID != stageID {
			return ErrOutboxStageMismatch
		}
		if stage.Blocked == nil {
			return nil
		}
		stage.Blocked = nil
		return putStage(ctx, tx, stage)
	})
}

func (s *SQLiteCursorStore) write(ctx context.Context, fn func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classifySQLite(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return classifySQLite(err)
	}
	if err := tx.Commit(); err != nil {
		return classifySQLite(err)
	}
	return nil
}

func outboxPending(ctx context.Context, tx *sql.Tx, sourceID string) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx,
		"SELECT 1 FROM collector_outbox WHERE source_id = ? LIMIT 1", sourceID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

func revisionMatches(ctx context.Context, tx *sql.Tx, sourceID string, expected uint64) (bool, error) {
	var revision uint64
	err := tx.QueryRowContext(ctx,
		"SELECT revision FROM collector_cursors WHERE source_id = ?", sourceID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return expected == 0, nil
	}
	if err != nil {
		return false, err
	}
	return revision == expected, nil
}

func putCursor(ctx context.Context, tx *sql.Tx, cursor SourceCursor) error {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO collector_cursors (source_id, revision, cursor_json) VALUES (?, ?, ?)
		 ON CONFLICT(source_id) DO UPDATE SET revision = excluded.revision, cursor_json = excluded.cursor_json`,
		cursor.SourceID, cursor.Revision, raw)
	return err
}

func getStage(ctx context.Context, tx *sql.Tx, sourceID string) (OutboxStage, bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx,
		"SELECT stage_json FROM collector_outbox WHERE source_id = ?", sourceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxStage{}, false, nil
	}
	if err != nil {
		return OutboxStage{}, false, err
	}
	var stage OutboxStage
	if err := json.Unmarshal(raw, &stage); err != nil {
		return OutboxStage{}, false, err
	}
	return stage, true, nil
}

func putStage(ctx context.Context, tx *sql.Tx, stage OutboxStage) error {
	raw, err := json.Marshal(stage)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		"UPDATE collector_outbox SET stage_json = ? WHERE source_id = ? AND stage_id = ?",
		raw, stage.SourceID, stage.StageID)
	return err
}

func classifySQLite(err error) error {
	if err == nil {
		return nil
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == 13 {
		return fmt.Errorf("%w: %v", ErrDiskFull, err)
	}
	return err
}
