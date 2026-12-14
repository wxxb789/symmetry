package collector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
)

// LegacyCollectorDBName is the retired per-collector database absorbed into the
// resident unified state database at cutover.
const LegacyCollectorDBName = "collector.db"

// MigrateLegacyCollectorDB imports a sibling collector.db into statePath once
// and retires it. It is the only path that may create collector tables from a
// legacy database: the resident daemon calls it before opening state.db.
//
// The copy of cursors, pending outbox stages, and quarantine receipts commits
// in one write transaction; a conflict or corrupt legacy database fails closed
// and leaves collector.db in place so durable pending effects are never
// silently dropped. After the commit, collector.db and its WAL sidecars are
// renamed to a timestamped `.migrated-*` quarantine name.
func MigrateLegacyCollectorDB(ctx context.Context, statePath string) (bool, error) {
	if strings.TrimSpace(statePath) == "" {
		return false, errors.New("collector: state path is required")
	}
	absoluteStatePath, err := filepath.Abs(statePath)
	if err != nil {
		return false, fmt.Errorf("collector: resolve state path: %w", err)
	}
	legacyPath := filepath.Join(filepath.Dir(absoluteStatePath), LegacyCollectorDBName)
	if legacyPath == absoluteStatePath {
		return false, nil
	}
	info, err := os.Lstat(legacyPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("collector: inspect legacy %s: %w", legacyPath, err)
	case info.Mode()&os.ModeSymlink != 0:
		return false, fmt.Errorf("collector: legacy %s is a symlink; refusing to migrate", legacyPath)
	case !info.Mode().IsRegular():
		return false, fmt.Errorf("collector: legacy %s is not a regular file", legacyPath)
	}

	// A pre-cutover collector process holds `<legacy>.lock` for its whole
	// lifetime. Excluding it here means the copy cannot race a live writer.
	lock, err := oslock.Acquire(legacyPath+".lock", oslock.NonBlocking)
	if errors.Is(err, oslock.ErrHeld) {
		return false, fmt.Errorf("collector: legacy %s is locked by a running collector; stop it before starting the resident daemon", legacyPath)
	}
	if err != nil {
		return false, fmt.Errorf("collector: lock legacy %s: %w", legacyPath, err)
	}
	defer func() { _ = lock.Release() }()

	legacy, err := sql.Open("sqlite", sqlitecfg.DSN(legacyPath))
	if err != nil {
		return false, fmt.Errorf("collector: open legacy %s: %w", legacyPath, err)
	}
	legacy.SetMaxOpenConns(1)
	defer legacy.Close()

	// Validate the legacy schema before touching state.db so a corrupt or
	// unsupported collector database has zero side effects.
	schema, err := readLegacyCollectorSchema(ctx, legacy)
	if err != nil {
		return false, fmt.Errorf("collector: inspect legacy %s: %w", legacyPath, err)
	}

	target, err := openStandaloneCursorStore(absoluteStatePath)
	if err != nil {
		return false, err
	}
	if err := target.importLegacyDatabase(ctx, legacy, schema); err != nil {
		_ = target.Close()
		return false, fmt.Errorf("collector: migrate legacy %s into %s: %w", legacyPath, absoluteStatePath, err)
	}
	if err := target.Close(); err != nil {
		return false, fmt.Errorf("collector: close migrated state database %s: %w", absoluteStatePath, err)
	}
	// Windows cannot rename a database that still has an open SQLite handle.
	if err := legacy.Close(); err != nil {
		return false, fmt.Errorf("collector: close legacy %s: %w", legacyPath, err)
	}
	if err := retireLegacyCollectorDB(legacyPath); err != nil {
		return false, err
	}
	return true, nil
}

// openStandaloneCursorStore owns the pools for the migration window only; the
// resident daemon reopens state.db through state.Store immediately afterwards.
func openStandaloneCursorStore(path string) (*SQLiteCursorStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("collector: create state directory: %w", err)
	}
	write, err := sql.Open("sqlite", sqlitecfg.DSN(path))
	if err != nil {
		return nil, err
	}
	write.SetMaxOpenConns(1)
	read, err := sql.Open("sqlite", sqlitecfg.ReadDSN(path))
	if err != nil {
		_ = write.Close()
		return nil, err
	}
	read.SetMaxOpenConns(4)
	store, err := OpenCursorStore(Pools{Write: write, Read: read, Path: path, Owned: true})
	if err != nil {
		_ = write.Close()
		_ = read.Close()
		return nil, err
	}
	return store, nil
}

// legacyCollectorSchema is the validated set of recognized legacy tables.
type legacyCollectorSchema struct {
	cursorsTable  string
	outboxTable   string
	receiptsTable string
}

// readLegacyCollectorSchema proves the legacy database contains at least one
// recognized collector table with the columns this import reads. Unknown or
// partially compatible schemas fail closed instead of silently losing rows.
func readLegacyCollectorSchema(ctx context.Context, legacy *sql.DB) (legacyCollectorSchema, error) {
	tables, err := legacyCollectorTables(ctx, legacy)
	if err != nil {
		return legacyCollectorSchema{}, err
	}
	schema := legacyCollectorSchema{}
	if table, ok := firstLegacyTable(tables, "collector_cursors", "cursors"); ok {
		if err := requireLegacyColumns(ctx, legacy, table, "source_id", "revision", "cursor_json"); err != nil {
			return legacyCollectorSchema{}, err
		}
		schema.cursorsTable = table
	}
	if table, ok := firstLegacyTable(tables, "collector_outbox", "outbox"); ok {
		if err := requireLegacyColumns(ctx, legacy, table, "source_id", "stage_id", "revision", "stage_json"); err != nil {
			return legacyCollectorSchema{}, err
		}
		schema.outboxTable = table
	}
	if table, ok := firstLegacyTable(tables, "collector_quarantine_receipts"); ok {
		if err := requireLegacyColumns(ctx, legacy, table, "receipt_id", "source_id", "receipt_json", "created_at", "delivered_at"); err != nil {
			return legacyCollectorSchema{}, err
		}
		schema.receiptsTable = table
	}
	if schema.cursorsTable == "" && schema.outboxTable == "" && schema.receiptsTable == "" {
		return legacyCollectorSchema{}, errors.New("no recognized collector tables")
	}
	return schema, nil
}

// importLegacyDatabase copies every recognized legacy table inside one state
// transaction. Re-running after a crash before retirement is idempotent: a
// cursor or receipt already present in state.db is kept, and an identical
// pending outbox stage is skipped. A different pending stage for the same
// source is a hard conflict, because picking either would drop durable effects.
func (s *SQLiteCursorStore) importLegacyDatabase(ctx context.Context, legacy *sql.DB, schema legacyCollectorSchema) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classifySQLite(err)
	}
	defer func() { _ = tx.Rollback() }()

	if schema.cursorsTable != "" {
		if err := importLegacyCursors(ctx, tx, legacy, schema.cursorsTable); err != nil {
			return err
		}
	}
	if schema.outboxTable != "" {
		if err := importLegacyOutbox(ctx, tx, legacy, schema.outboxTable); err != nil {
			return err
		}
	}
	if schema.receiptsTable != "" {
		if err := importLegacyQuarantineReceipts(ctx, tx, legacy, schema.receiptsTable); err != nil {
			return err
		}
	}
	return classifySQLite(tx.Commit())
}

func legacyCollectorTables(ctx context.Context, legacy *sql.DB) (map[string]bool, error) {
	rows, err := legacy.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, fmt.Errorf("read legacy collector schema: %w", classifySQLite(err))
	}
	defer rows.Close()
	tables := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, classifySQLite(err)
	}
	return tables, nil
}

func firstLegacyTable(tables map[string]bool, candidates ...string) (string, bool) {
	for _, candidate := range candidates {
		if tables[candidate] {
			return candidate, true
		}
	}
	return "", false
}

func requireLegacyColumns(ctx context.Context, legacy *sql.DB, table string, required ...string) error {
	rows, err := legacy.QueryContext(ctx, "PRAGMA table_info("+quoteSQLiteIdentifier(table)+")")
	if err != nil {
		return fmt.Errorf("inspect legacy table %s: %w", table, classifySQLite(err))
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var (
			position   int
			name       string
			columnType string
			notNull    int
			defaultVal sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&position, &name, &columnType, &notNull, &defaultVal, &primaryKey); err != nil {
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		return classifySQLite(err)
	}
	for _, column := range required {
		if !columns[column] {
			return fmt.Errorf("legacy table %s is missing column %q", table, column)
		}
	}
	return nil
}

func quoteSQLiteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func importLegacyCursors(ctx context.Context, tx *sql.Tx, legacy *sql.DB, table string) error {
	rows, err := legacy.QueryContext(ctx,
		"SELECT source_id, revision, cursor_json FROM "+quoteSQLiteIdentifier(table))
	if err != nil {
		return fmt.Errorf("read legacy cursors: %w", classifySQLite(err))
	}
	defer rows.Close()
	for rows.Next() {
		var sourceID string
		var revision int64
		var raw []byte
		if err := rows.Scan(&sourceID, &revision, &raw); err != nil {
			return err
		}
		if sourceID == "" {
			return errors.New("legacy cursor row has an empty source_id")
		}
		document, changed, err := migrateCursorDocument(raw)
		if err != nil {
			return fmt.Errorf("legacy cursor %s: %w", sourceID, err)
		}
		if !changed {
			document = raw
		}
		var cursor SourceCursor
		if err := json.Unmarshal(document, &cursor); err != nil {
			return fmt.Errorf("legacy cursor %s: %w", sourceID, err)
		}
		if cursor.SourceID != sourceID {
			return fmt.Errorf("legacy cursor %s names source %q", sourceID, cursor.SourceID)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO collector_cursors (source_id, revision, cursor_json) VALUES (?, ?, ?)
			 ON CONFLICT(source_id) DO NOTHING`, sourceID, revision, document); err != nil {
			return classifySQLite(err)
		}
	}
	return classifySQLite(rows.Err())
}

func importLegacyOutbox(ctx context.Context, tx *sql.Tx, legacy *sql.DB, table string) error {
	rows, err := legacy.QueryContext(ctx,
		"SELECT source_id, stage_id, revision, stage_json FROM "+quoteSQLiteIdentifier(table))
	if err != nil {
		return fmt.Errorf("read legacy outbox: %w", classifySQLite(err))
	}
	defer rows.Close()
	for rows.Next() {
		var sourceID, stageID string
		var revision int64
		var raw []byte
		if err := rows.Scan(&sourceID, &stageID, &revision, &raw); err != nil {
			return err
		}
		if sourceID == "" || stageID == "" {
			return errors.New("legacy outbox row has an empty source_id or stage_id")
		}
		document, changed, err := migrateOutboxStageDocument(raw)
		if err != nil {
			return fmt.Errorf("legacy outbox %s: %w", sourceID, err)
		}
		if !changed {
			document = raw
		}
		var stage OutboxStage
		if err := json.Unmarshal(document, &stage); err != nil {
			return fmt.Errorf("legacy outbox %s: %w", sourceID, err)
		}
		if stage.SourceID != sourceID {
			return fmt.Errorf("legacy outbox %s names source %q", sourceID, stage.SourceID)
		}
		if stage.StageID != stageID {
			return fmt.Errorf("legacy outbox %s names stage %q", sourceID, stage.StageID)
		}
		var existingStageID string
		err = tx.QueryRowContext(ctx,
			"SELECT stage_id FROM collector_outbox WHERE source_id = ?", sourceID).Scan(&existingStageID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO collector_outbox (source_id, stage_id, revision, stage_json) VALUES (?, ?, ?, ?)`,
				sourceID, stageID, revision, document); err != nil {
				return classifySQLite(err)
			}
		case err != nil:
			return classifySQLite(err)
		case existingStageID != stageID:
			return fmt.Errorf("pending outbox conflict for source %s: state.db has stage %q, legacy %s has stage %q; resolve before starting the resident daemon",
				sourceID, existingStageID, LegacyCollectorDBName, stageID)
		}
	}
	return classifySQLite(rows.Err())
}

func importLegacyQuarantineReceipts(ctx context.Context, tx *sql.Tx, legacy *sql.DB, table string) error {
	rows, err := legacy.QueryContext(ctx,
		"SELECT receipt_id, source_id, receipt_json, created_at, delivered_at FROM "+quoteSQLiteIdentifier(table))
	if err != nil {
		return fmt.Errorf("read legacy quarantine receipts: %w", classifySQLite(err))
	}
	defer rows.Close()
	for rows.Next() {
		var receiptID, sourceID string
		var raw []byte
		var createdAt string
		var deliveredAt sql.NullString
		if err := rows.Scan(&receiptID, &sourceID, &raw, &createdAt, &deliveredAt); err != nil {
			return err
		}
		if receiptID == "" || sourceID == "" {
			return errors.New("legacy quarantine receipt has an empty receipt_id or source_id")
		}
		var receipt QuarantineReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return fmt.Errorf("legacy quarantine receipt %s: %w", receiptID, err)
		}
		if receipt.ReceiptID != receiptID {
			return fmt.Errorf("legacy quarantine receipt %s names receipt %q", receiptID, receipt.ReceiptID)
		}
		if receipt.SourceID != sourceID {
			return fmt.Errorf("legacy quarantine receipt %s names source %q", receiptID, receipt.SourceID)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO collector_quarantine_receipts (receipt_id, source_id, receipt_json, created_at, delivered_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(receipt_id) DO NOTHING`,
			receiptID, sourceID, raw, createdAt, deliveredAt); err != nil {
			return classifySQLite(err)
		}
	}
	return classifySQLite(rows.Err())
}

// retireLegacyCollectorDB quarantines the migrated database (never deletes it)
// so the cutover evidence survives while no runtime path can reopen it.
func retireLegacyCollectorDB(legacyPath string) error {
	retired := legacyPath + ".migrated-" + time.Now().UTC().Format("20060102T150405.000000000Z")
	if err := os.Rename(legacyPath, retired); err != nil {
		return fmt.Errorf("collector: retire legacy %s: %w", legacyPath, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar := legacyPath + suffix
		if _, err := os.Lstat(sidecar); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("collector: inspect legacy sidecar %s: %w", sidecar, err)
		}
		if err := os.Rename(sidecar, retired+suffix); err != nil {
			return fmt.Errorf("collector: retire legacy sidecar %s: %w", sidecar, err)
		}
	}
	return nil
}
