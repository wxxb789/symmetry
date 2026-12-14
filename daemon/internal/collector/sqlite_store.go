package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
	"modernc.org/sqlite"
)

// ErrDiskFull reports SQLITE_FULL. The collector runner must back off and
// retry rather than treat this as a permanent source failure.
var ErrDiskFull = errors.New("collector: sqlite database is full")

// ErrCollectorLockHeld reports that another collector engine/process already
// owns the exclusive OS advisory file lock for this collector database.
var ErrCollectorLockHeld = errors.New("collector: database already locked by another collector process")

// SQLiteCursorStore is the durable single-writer SQLite WAL cursor and outbox
// store. All mutations for one source happen inside one transaction, so an
// acknowledged cursor can never advance past an unsent batch and a staged batch
// can never be half-written.
type SQLiteCursorStore struct {
	path     string
	writeDB  *sql.DB
	readDB   *sql.DB
	lockFile *oslock.Lock
	mu       sync.Mutex
}

var _ CursorStore = (*SQLiteCursorStore)(nil)

// OpenSQLiteCursorStore opens (or creates) the collector database.
func OpenSQLiteCursorStore(path string) (*SQLiteCursorStore, error) {
	if path == "" {
		return nil, errors.New("collector: sqlite store path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("collector: create sqlite directory: %w", err)
	}

	lockFile, err := oslock.Acquire(path+".lock", oslock.NonBlocking)
	if errors.Is(err, oslock.ErrHeld) {
		return nil, fmt.Errorf("%w: %s", ErrCollectorLockHeld, path)
	}
	if err != nil {
		return nil, err
	}

	dsn := sqlitecfg.DSN(path)

	writeDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		_ = lockFile.Release()
		return nil, err
	}
	writeDB.SetMaxOpenConns(1)

	readDB, err := sql.Open("sqlite", sqlitecfg.ReadDSN(path))
	if err != nil {
		_ = writeDB.Close()
		_ = lockFile.Release()
		return nil, err
	}
	readDB.SetMaxOpenConns(4)

	store := &SQLiteCursorStore{path: path, writeDB: writeDB, readDB: readDB, lockFile: lockFile}
	if err := store.applySchema(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := store.migrateHarnessKindAlias(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// Path returns the database path.
func (s *SQLiteCursorStore) Path() string { return s.path }

func (s *SQLiteCursorStore) applySchema(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS collector_cursors (
  source_id TEXT PRIMARY KEY,
  revision INTEGER NOT NULL,
  cursor_json BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS collector_outbox (
  source_id TEXT PRIMARY KEY,
  stage_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  stage_json BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS collector_quarantine_receipts (
  receipt_id TEXT PRIMARY KEY,
  source_id TEXT NOT NULL,
  receipt_json BLOB NOT NULL,
  created_at TEXT NOT NULL,
  delivered_at TEXT
);`
	_, err := s.writeDB.ExecContext(ctx, schema)
	return classifySQLite(err)
}

const (
	legacyHarnessKind    = "claude"
	canonicalHarnessKind = "claude_code"
)

// migrateHarnessKindAlias rewrites the retired `claude` harness identity inside the two
// durable JSON documents. A cursor or a staged outbox batch serialized before the upgrade
// would otherwise fail Draft 2020-12 validation on every upload attempt and pin the source
// forever. Only the harness identity changes, so running it twice is a no-op.
func (s *SQLiteCursorStore) migrateHarnessKindAlias(ctx context.Context) error {
	if err := s.migrateStoredDocuments(ctx, "collector_cursors", "cursor_json", migrateCursorDocument); err != nil {
		return err
	}
	return s.migrateStoredDocuments(ctx, "collector_outbox", "stage_json", migrateOutboxStageDocument)
}

func (s *SQLiteCursorStore) migrateStoredDocuments(
	ctx context.Context,
	table, column string,
	migrate func([]byte) ([]byte, bool, error),
) error {
	rows, err := s.readDB.QueryContext(ctx, "SELECT rowid, "+column+" FROM "+table)
	if err != nil {
		return classifySQLite(err)
	}
	type stored struct {
		rowid    int64
		document []byte
	}
	var documents []stored
	for rows.Next() {
		var document stored
		if err := rows.Scan(&document.rowid, &document.document); err != nil {
			_ = rows.Close()
			return classifySQLite(err)
		}
		documents = append(documents, document)
	}
	if err := rows.Close(); err != nil {
		return classifySQLite(err)
	}
	if err := rows.Err(); err != nil {
		return classifySQLite(err)
	}
	if len(documents) == 0 {
		return nil
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, document := range documents {
			rewritten, changed, err := migrate(document.document)
			if err != nil {
				return fmt.Errorf("collector: migrate %s.%s harness kind: %w", table, column, err)
			}
			if !changed {
				continue
			}
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+column+" = ? WHERE rowid = ?", rewritten, document.rowid); err != nil {
				return classifySQLite(err)
			}
		}
		return nil
	})
}

func rewriteHarnessKindAlias(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		changed := false
		for key, child := range node {
			switch key {
			case "harness_kind", "source_harness_kind", "seeded_from_harness_kind":
				if kind, ok := child.(string); ok && kind == legacyHarnessKind {
					node[key] = canonicalHarnessKind
					changed = true
					continue
				}
			}
			if rewriteHarnessKindAlias(child) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for _, child := range node {
			if rewriteHarnessKindAlias(child) {
				changed = true
			}
		}
		return changed
	default:
		return false
	}
}

// migrateCursorDocument rewrites every harness identity a provider continuation can carry.
// The continuation is provider-owned raw JSON, so it is walked generically.
func migrateCursorDocument(raw []byte) ([]byte, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false, fmt.Errorf("decode cursor document: %w", err)
	}
	if !rewriteHarnessKindAlias(value) {
		return nil, false, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false, err
	}
	return encoded, true, nil
}

// migrateOutboxStageDocument rewrites one retained stage: the recorded auth identity, both
// cursor snapshots, the per-batch watermarks, and the gzip-compressed request inside every
// batch. A batch's `batch_id` is the digest of its wire sessions, so a rewritten request also
// takes a new batch id and the in-flight marker follows it. The stage id is the durable row
// identity and stays unchanged.
func migrateOutboxStageDocument(raw []byte) ([]byte, bool, error) {
	var stage OutboxStage
	if err := json.Unmarshal(raw, &stage); err != nil {
		return nil, false, fmt.Errorf("decode outbox stage: %w", err)
	}
	changed := rewriteAuthRefHarnessKind(&stage.Auth)
	for _, cursor := range []*SourceCursor{&stage.BaseCursor, &stage.Cursor} {
		if rewriteCollectedSessionHarnessKind(cursor.Session) {
			changed = true
		}
		rewritten, err := rewriteContinuationHarnessKind(&cursor.Continuation)
		if err != nil {
			return nil, false, err
		}
		changed = changed || rewritten
	}
	rewritten, err := rewriteContinuationHarnessKind(&stage.RetiredContinuation)
	if err != nil {
		return nil, false, err
	}
	changed = changed || rewritten
	for i := range stage.BatchWatermarks {
		watermark := &stage.BatchWatermarks[i]
		if rewriteCollectedSessionHarnessKind(watermark.Session) {
			changed = true
		}
		rewritten, err := rewriteContinuationHarnessKind(&watermark.Continuation)
		if err != nil {
			return nil, false, err
		}
		changed = changed || rewritten
	}
	for i := range stage.Batches {
		batch := &stage.Batches[i]
		previousID := batch.BatchID
		rewritten, err := rewriteStagedBatch(batch)
		if err != nil {
			return nil, false, fmt.Errorf("staged batch %d: %w", i, err)
		}
		if !rewritten {
			continue
		}
		changed = true
		// A block records the batch id it rejected, so it must follow the rewritten batch
		// instead of leaving operator diagnostics on a retired id.
		if stage.Blocked != nil && previousID != "" && stage.Blocked.BatchID == previousID {
			stage.Blocked.BatchID = batch.BatchID
		}
	}
	if marker := stage.InFlightBatch; marker != nil &&
		marker.BatchIndex >= 0 && marker.BatchIndex < len(stage.Batches) &&
		marker.BatchID != stage.Batches[marker.BatchIndex].BatchID {
		marker.BatchID = stage.Batches[marker.BatchIndex].BatchID
		changed = true
	}
	if !changed {
		return nil, false, nil
	}
	encoded, err := json.Marshal(stage)
	if err != nil {
		return nil, false, err
	}
	return encoded, true, nil
}

func rewriteAuthRefHarnessKind(auth *OutboxAuthRef) bool {
	if auth.Kind != legacyHarnessKind {
		return false
	}
	auth.Kind = canonicalHarnessKind
	return true
}

func rewriteCollectedSessionHarnessKind(session *CollectedSession) bool {
	if session == nil || session.HarnessKind != legacyHarnessKind {
		return false
	}
	session.HarnessKind = canonicalHarnessKind
	return true
}

func rewriteContinuationHarnessKind(continuation *json.RawMessage) (bool, error) {
	if len(*continuation) == 0 {
		return false, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(*continuation))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return false, fmt.Errorf("decode provider continuation: %w", err)
	}
	if !rewriteHarnessKindAlias(value) {
		return false, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	*continuation = encoded
	return true, nil
}

// rewriteStagedBatch decodes the retained request, rewrites its harness identity, and
// re-derives the batch id from the rewritten wire sessions. A payload this build cannot
// interpret is already unuploadable, so it stays byte-identical instead of failing the store
// open.
func rewriteStagedBatch(batch *EncodedBatch) (bool, error) {
	reader, err := gzip.NewReader(bytes.NewReader(batch.Payload))
	if err != nil {
		return false, nil
	}
	raw, readErr := io.ReadAll(io.LimitReader(reader, int64(MaxBatchDecompressedBytes)+1))
	_ = reader.Close()
	if readErr != nil || len(raw) > MaxBatchDecompressedBytes {
		return false, nil
	}
	var request ArchiveIngestRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return false, nil
	}
	if request.SchemaVersion != ArchiveIngestSchemaVersion {
		return false, nil
	}
	changed := false
	for i := range request.Sessions {
		session := &request.Sessions[i]
		if session.HarnessKind == legacyHarnessKind {
			session.HarnessKind = canonicalHarnessKind
			changed = true
		}
		if session.SeededFromHarnessKind == legacyHarnessKind {
			session.SeededFromHarnessKind = canonicalHarnessKind
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	sessions, err := encodeJSON(request.Sessions)
	if err != nil {
		return false, err
	}
	request.BatchID = computeBatchUUID(request.InstanceID, sessions)
	encoded, err := encodeJSON(request)
	if err != nil {
		return false, err
	}
	compressed, err := compressPayload(encoded)
	if err != nil {
		return false, err
	}
	batch.BatchID = request.BatchID
	batch.DecompressedBytes = len(encoded)
	batch.CompressedBytes = len(compressed)
	batch.Payload = compressed
	return true, nil
}

// Checkpoint truncates the WAL when no reader blocks it. Idle and shutdown
// callers use this so the durable store never grows an unbounded -wal file.
func (s *SQLiteCursorStore) Checkpoint(ctx context.Context) (bool, error) {
	rows, err := s.readDB.QueryContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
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

// Close checkpoints and closes both handles.
func (s *SQLiteCursorStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	_, cpErr := s.Checkpoint(ctx)
	readErr := s.readDB.Close()
	writeErr := s.writeDB.Close()
	lockErr := s.lockFile.Release()
	s.lockFile = nil
	return errors.Join(cpErr, readErr, writeErr, lockErr)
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
		if stageID != "" && existing.StageID != stageID {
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
		if sourceID != "" {
			stage, ok, err := getStage(ctx, tx, sourceID)
			if err != nil {
				return err
			}
			if !ok || (stageID != "" && stage.StageID != stageID) {
				return ErrOutboxStageMismatch
			}
			if stage.Blocked == nil {
				return nil
			}
			stage.Blocked = nil
			return putStage(ctx, tx, stage)
		}
		if stageID != "" {
			return ErrOutboxStageMismatch
		}
		rows, err := tx.QueryContext(ctx, "SELECT stage_json FROM collector_outbox")
		if err != nil {
			return err
		}
		var toUpdate []OutboxStage
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			var stage OutboxStage
			if err := json.Unmarshal(raw, &stage); err != nil {
				rows.Close()
				return err
			}
			if stage.Blocked != nil {
				stage.Blocked = nil
				toUpdate = append(toUpdate, stage)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, stage := range toUpdate {
			if err := putStage(ctx, tx, stage); err != nil {
				return err
			}
		}
		return nil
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
