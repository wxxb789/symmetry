package opencode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

const (
	sqliteOverlapMS = 5000
	sqlitePageLimit = 512
)

// sqliteContinuation is the decoder-independent source watermark persisted by
// the engine-owned row ledger.
type sqliteContinuation struct {
	WatermarkUpdatedMS int64 `json:"wu,omitempty"`
}

func isSQLitePath(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite3")
}

// sqliteSnapshot binds a read-only SQLite connection and single read-only
// transaction to the exact OS file identity pinned via an open regular-file
// handle, preventing pathname swap / inode reuse between opening and reading
// session authority metadata + turn rows.
type sqliteSnapshot struct {
	db     *sql.DB
	conn   *sql.Conn
	tx     *sql.Tx
	pin    *os.File
	fileID string
}

func (s *sqliteSnapshot) Close() {
	if s == nil {
		return
	}
	if s.tx != nil {
		_ = s.tx.Rollback()
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	if s.db != nil {
		_ = s.db.Close()
	}
	if s.pin != nil {
		_ = s.pin.Close()
	}
}

func openSQLiteSnapshot(ctx context.Context, path string) (*sqliteSnapshot, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	pin, infoBefore, err := collector.OpenRegularFile(abs)
	if err != nil {
		return nil, err
	}
	fileIDBefore := collector.FileID(pin, infoBefore)
	if fileIDBefore == "" {
		_ = pin.Close()
		return nil, errors.New("collector: pinned sqlite file identity unavailable")
	}

	// Construct a strict read-only SQLite URI (`?mode=ro`) using forward slashes
	// so Windows drive paths work cleanly with modernc.org/sqlite.
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashed,
		RawQuery: "mode=ro&_busy_timeout=5000",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		_ = pin.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	// Enforce read-only at the SQLite connection level as well.
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		_ = conn.Close()
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	// Begin ONE read-only transaction so every metadata/authority check and
	// message/part query sees one consistent SQLite snapshot.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = conn.Close()
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	// Force SQLite to acquire the shared read lock on the main database inside
	// tx BEFORE inspecting the driver's main-database OS handle so the file
	// descriptor is guaranteed opened and locked for this exact transaction.
	var schemaVersion int64
	if err := tx.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schemaVersion); err != nil {
		_ = tx.Rollback()
		_ = conn.Close()
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	// P1-1: Prove on the SQLite driver's own live main-database OS handle
	// (via sqlite3_file_control on conn) that SQLite opened the EXACT same
	// physical file pinned by Go (no pathname re-open TOCTOU).
	driverFileID, sameFile, err := sqliteMainSameFile(ctx, conn, pin, infoBefore, fileIDBefore)
	if err != nil {
		_ = tx.Rollback()
		_ = conn.Close()
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	if !sameFile {
		_ = tx.Rollback()
		_ = conn.Close()
		_ = db.Close()
		_ = pin.Close()
		return nil, collector.ErrSourceIdentityMismatch
	}
	return &sqliteSnapshot{db: db, conn: conn, tx: tx, pin: pin, fileID: driverFileID}, nil
}

type sqliteQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func sqliteTableExists(ctx context.Context, q sqliteQueryer, name string) bool {
	var found string
	err := q.QueryRowContext(ctx,
		"SELECT name FROM sqlite_master WHERE type = 'table' AND lower(name) = lower(?)",
		name,
	).Scan(&found)
	return err == nil && found != ""
}

func sqliteTableColumns(ctx context.Context, q sqliteQueryer, table string) map[string]bool {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err == nil {
			cols[strings.ToLower(name)] = true
		}
	}
	return cols
}

func sessionHeaderDigest(sessionID, cwd, title string) string {
	h := sha256.New()
	h.Write([]byte("opencode_sqlite_session\x00"))
	h.Write([]byte(sessionID))
	h.Write([]byte{0})
	h.Write([]byte(cwd))
	h.Write([]byte{0})
	h.Write([]byte(title))
	return hex.EncodeToString(h.Sum(nil))
}

func discoverSQLite(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	refs := make([]collector.SourceRef, 0)
	seen := make(map[string]struct{})
	var errs []error

	inspectDB := func(path string) {
		if ctx.Err() != nil {
			return
		}
		if !isSQLitePath(path) {
			return
		}
		snap, err := openSQLiteSnapshot(ctx, path)
		if err != nil {
			return
		}
		defer snap.Close()

		if !sqliteTableExists(ctx, snap.tx, "session") {
			return
		}
		hasMessage := sqliteTableExists(ctx, snap.tx, "message")
		hasPart := sqliteTableExists(ctx, snap.tx, "part")
		if !hasMessage && !hasPart {
			return
		}

		absolute, err := filepath.Abs(path)
		if err != nil {
			absolute = path
		}
		canonical := absolute
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil && resolved != "" {
			canonical = resolved
		}
		modifiedAt := time.Time{}
		if info, err := os.Stat(absolute); err == nil {
			modifiedAt = info.ModTime().UTC()
		}

		sessCols := sqliteTableColumns(ctx, snap.tx, "session")
		dirExpr := "''"
		switch {
		case sessCols["directory"]:
			dirExpr = "COALESCE(directory, '')"
		case sessCols["worktree"]:
			dirExpr = "COALESCE(worktree, '')"
		case sessCols["cwd"]:
			dirExpr = "COALESCE(cwd, '')"
		}
		titleExpr := "''"
		if sessCols["title"] {
			titleExpr = "COALESCE(title, '')"
		}
		createdExpr := "0"
		switch {
		case sessCols["time_created"]:
			createdExpr = "COALESCE(time_created, 0)"
		case sessCols["created_at"]:
			createdExpr = "COALESCE(created_at, 0)"
		}

		query := fmt.Sprintf(
			"SELECT id, %s, %s, %s FROM session ORDER BY id ASC",
			dirExpr, titleExpr, createdExpr,
		)
		rows, err := snap.tx.QueryContext(ctx, query)
		if err != nil {
			return
		}
		defer rows.Close()

		for rows.Next() {
			var sessionID, cwd, title string
			var created int64
			if err := rows.Scan(&sessionID, &cwd, &title, &created); err != nil {
				continue
			}
			sessionID = strings.TrimSpace(sessionID)
			if sessionID == "" {
				continue
			}
			sourceID := native.OpaqueSourceID("opencode", canonical+"#"+sessionID)
			if _, ok := seen[sourceID]; ok {
				continue
			}
			seen[sourceID] = struct{}{}
			mod := modifiedAt
			if created > 0 {
				if ts := native.NormalizeMillisTime(created); !ts.IsZero() {
					mod = ts
				}
			}
			refs = append(refs, collector.SourceRef{
				Kind:                  "opencode",
				SourceID:              sourceID,
				Path:                  absolute,
				NativeSessionID:       sessionID,
				CWD:                   strings.TrimSpace(cwd),
				DiscoveryFileID:       snap.fileID,
				DiscoveryHeaderSHA256: sessionHeaderDigest(sessionID, strings.TrimSpace(cwd), strings.TrimSpace(title)),
				ModifiedAt:            mod,
			})
		}
	}

	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return refs, err
		}
		info, err := os.Stat(root)
		if err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		if !info.IsDir() {
			if info.Mode().IsRegular() {
				inspectDB(root)
			}
			continue
		}
		walkErr := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if entry.IsDir() {
				switch entry.Name() {
				case ".git", "node_modules":
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type().IsRegular() && isSQLitePath(path) {
				inspectDB(path)
			}
			return nil
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return refs, ctxErr
		}
		if walkErr != nil {
			errs = append(errs, walkErr)
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].SourceID < refs[j].SourceID })
	return refs, errors.Join(errs...)
}

// sqliteSource opens one stable SQLite generation for the engine-owned row
// ledger.
type sqliteSource struct{}

func (sqliteSource) OpenGeneration(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor) (collector.SnapshotGeneration, error) {
	return openSQLiteGeneration(ctx, ref, cursor, nil)
}

type sqliteGeneration struct {
	snap            *sqliteSnapshot
	rows            []collector.SnapshotRow
	baseWatermarkMS int64
	session         *collector.CollectedSession
	fileID          string
	closed          bool
}

func (g *sqliteGeneration) Rows(context.Context) ([]collector.SnapshotRow, error) { return g.rows, nil }

func (g *sqliteGeneration) PageRows() int { return sqlitePageLimit }

// PageBytes is unlimited: the native source orders one deterministic page of
// rows, exactly as the previous SQLite-specific scan did.
func (g *sqliteGeneration) PageBytes() int64 { return -1 }

func (g *sqliteGeneration) Continuation(committed []collector.SnapshotRow) json.RawMessage {
	maxUpdated := g.baseWatermarkMS
	for _, row := range committed {
		if updatedMS, err := strconv.ParseInt(row.Version, 10, 64); err == nil && updatedMS > maxUpdated {
			maxUpdated = updatedMS
		}
	}
	return native.EncodeContinuation(sqliteContinuation{WatermarkUpdatedMS: maxUpdated})
}

func (g *sqliteGeneration) Session() *collector.CollectedSession { return g.session }

func (g *sqliteGeneration) FileID() string { return g.fileID }

func (g *sqliteGeneration) Prunable() bool { return false }

func (g *sqliteGeneration) Close() error {
	if g.closed {
		return nil
	}
	g.closed = true
	g.snap.Close()
	return nil
}

type sqliteRow struct {
	rowID      string
	updatedMS  int64
	recordLine []byte
}

func openSQLiteGeneration(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	afterSessionCheck func(ctx context.Context) error,
) (*sqliteGeneration, error) {
	snap, err := openSQLiteSnapshot(ctx, ref.Path)
	if err != nil {
		return nil, err
	}
	generation := &sqliteGeneration{snap: snap}
	ok := false
	defer func() {
		if !ok {
			snap.Close()
		}
	}()

	// P1-1: Verify discovery binding on the pinned SQLite handle & session row
	// inside the single read-only transaction snapshot.
	if ref.DiscoveryFileID != "" && snap.fileID != "" && snap.fileID != ref.DiscoveryFileID {
		return nil, collector.ErrSourceIdentityMismatch
	}
	sessCols := sqliteTableColumns(ctx, snap.tx, "session")
	dirExpr := "''"
	switch {
	case sessCols["directory"]:
		dirExpr = "COALESCE(directory, '')"
	case sessCols["worktree"]:
		dirExpr = "COALESCE(worktree, '')"
	case sessCols["cwd"]:
		dirExpr = "COALESCE(cwd, '')"
	}
	titleExpr := "''"
	if sessCols["title"] {
		titleExpr = "COALESCE(title, '')"
	}
	createdExpr := "0"
	switch {
	case sessCols["time_created"]:
		createdExpr = "COALESCE(time_created, 0)"
	case sessCols["created_at"]:
		createdExpr = "COALESCE(created_at, 0)"
	}

	var liveCWD, liveTitle string
	var sessCreated int64
	if err := snap.tx.QueryRowContext(ctx,
		fmt.Sprintf("SELECT %s, %s, %s FROM session WHERE id = ?", dirExpr, titleExpr, createdExpr),
		ref.NativeSessionID,
	).Scan(&liveCWD, &liveTitle, &sessCreated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, collector.ErrSourceIdentityMismatch
		}
		return nil, err
	}
	liveDigest := sessionHeaderDigest(ref.NativeSessionID, strings.TrimSpace(liveCWD), strings.TrimSpace(liveTitle))
	if ref.DiscoveryHeaderSHA256 != "" && liveDigest != ref.DiscoveryHeaderSHA256 {
		return nil, collector.ErrSourceIdentityMismatch
	}

	if afterSessionCheck != nil {
		if err := afterSessionCheck(ctx); err != nil {
			return nil, err
		}
	}

	var cont sqliteContinuation
	native.DecodeContinuation(cursor, &cont)

	// Bounded overlap window: always look back sqliteOverlapMS behind the last
	// committed watermark so same-timestamp rows and in-place row updates (with
	// identical or closely-spaced updated_at) are rescanned and compared by
	// (updated_at, row_id, content_sha256).
	windowStart := cont.WatermarkUpdatedMS - sqliteOverlapMS
	if windowStart < 0 {
		windowStart = 0
	}

	rows, err := loadSQLiteRows(ctx, snap.tx, ref.NativeSessionID, windowStart)
	if err != nil {
		return nil, err
	}

	generation.rows = make([]collector.SnapshotRow, 0, len(rows))
	for _, row := range rows {
		generation.rows = append(generation.rows, collector.SnapshotRow{
			ID:      row.rowID,
			Version: fmt.Sprintf("%013d", row.updatedMS),
			Line:    row.recordLine,
		})
	}

	session := &collector.CollectedSession{
		HarnessKind:     "opencode",
		NativeSessionID: ref.NativeSessionID,
	}
	if title := strings.TrimSpace(liveTitle); title != "" {
		session.Title = title
	}
	if sessCreated > 0 {
		session.StartedAt = native.NormalizeMillisTime(sessCreated)
	}
	generation.session = session
	generation.baseWatermarkMS = cont.WatermarkUpdatedMS
	generation.fileID = snap.fileID
	ok = true
	return generation, nil
}

func loadSQLiteRows(
	ctx context.Context,
	q sqliteQueryer,
	sessionID string,
	windowStartMS int64,
) ([]sqliteRow, error) {
	hasMessage := sqliteTableExists(ctx, q, "message")
	hasPart := sqliteTableExists(ctx, q, "part")

	// Prefer native `message` table (with optional joined `part` rows when
	// present); fall back to `part` alone if only `part` exists.
	var out []sqliteRow
	if hasMessage {
		msgCols := sqliteTableColumns(ctx, q, "message")
		sessCol := "session_id"
		if !msgCols["session_id"] && msgCols["sessionid"] {
			sessCol = "sessionID"
		}
		updatedCol := "COALESCE(time_updated, time_created, 0)"
		switch {
		case msgCols["time_updated"] && msgCols["time_created"]:
			updatedCol = "COALESCE(m.time_updated, m.time_created, 0)"
		case msgCols["updated_at"] && msgCols["created_at"]:
			updatedCol = "COALESCE(m.updated_at, m.created_at, 0)"
		case msgCols["updated_at"]:
			updatedCol = "COALESCE(m.updated_at, 0)"
		case msgCols["time_created"]:
			updatedCol = "COALESCE(m.time_created, 0)"
		}
		createdCol := "0"
		switch {
		case msgCols["time_created"]:
			createdCol = "COALESCE(m.time_created, 0)"
		case msgCols["created_at"]:
			createdCol = "COALESCE(m.created_at, 0)"
		}
		dataCol := "''"
		if msgCols["data"] {
			dataCol = "COALESCE(m.data, '')"
		}

		// Load parts per message_id if a `part` table exists, so messages whose
		// text/tool blocks live in `part` also update their content_sha256 when
		// any part updates in place.
		partsByMsg := make(map[string][]json.RawMessage)
		effectiveExpr := updatedCol
		if hasPart {
			partCols := sqliteTableColumns(ctx, q, "part")
			pSessCol := "session_id"
			if !partCols["session_id"] && partCols["sessionid"] {
				pSessCol = "sessionID"
			}
			pMsgCol := "message_id"
			if !partCols["message_id"] && partCols["messageid"] {
				pMsgCol = "messageID"
			}
			pUpdCol := "0"
			switch {
			case partCols["time_updated"] && partCols["time_created"]:
				pUpdCol = "COALESCE(p.time_updated, p.time_created, 0)"
			case partCols["time_updated"]:
				pUpdCol = "COALESCE(p.time_updated, 0)"
			case partCols["updated_at"] && partCols["created_at"]:
				pUpdCol = "COALESCE(p.updated_at, p.created_at, 0)"
			case partCols["updated_at"]:
				pUpdCol = "COALESCE(p.updated_at, 0)"
			case partCols["time_created"]:
				pUpdCol = "COALESCE(p.time_created, 0)"
			case partCols["created_at"]:
				pUpdCol = "COALESCE(p.created_at, 0)"
			}
			// P1-5: Filter and order on the effective timestamp
			// max(message.updated, max(part.updated)) directly in SQL so a
			// part edit within the overlap window is never filtered out when
			// the parent message's own timestamp is older.
			effectiveExpr = fmt.Sprintf(
				"MAX(%s, COALESCE((SELECT MAX(%s) FROM part p WHERE p.%s = m.id), %s))",
				updatedCol, pUpdCol, pMsgCol, updatedCol,
			)
			pQuery := fmt.Sprintf(
				"SELECT p.%s, COALESCE(p.data, '') FROM part p WHERE p.%s = ? ORDER BY p.id ASC",
				pMsgCol, pSessCol,
			)
			if pRows, perr := q.QueryContext(ctx, pQuery, sessionID); perr == nil {
				for pRows.Next() {
					var msgID, pData string
					if pRows.Scan(&msgID, &pData) == nil && strings.TrimSpace(pData) != "" {
						partsByMsg[msgID] = append(partsByMsg[msgID], json.RawMessage(pData))
					}
				}
				pRows.Close()
			}
		}

		query := fmt.Sprintf(
			"SELECT m.id, %s AS eff_updated, %s, %s FROM message m WHERE m.%s = ? AND (%s >= ? OR ? = 0) ORDER BY eff_updated ASC, m.id ASC",
			effectiveExpr, createdCol, dataCol, sessCol, effectiveExpr,
		)
		mRows, err := q.QueryContext(ctx, query, sessionID, windowStartMS, windowStartMS)
		if err != nil {
			return nil, err
		}
		defer mRows.Close()

		for mRows.Next() {
			var id, dataStr string
			var updatedMS, createdMS int64
			if err := mRows.Scan(&id, &updatedMS, &createdMS, &dataStr); err != nil {
				return nil, err
			}
			line, ok := synthesizeRowJSON(id, sessionID, createdMS, updatedMS, dataStr, partsByMsg[id])
			if !ok {
				continue
			}
			out = append(out, sqliteRow{
				rowID:      "msg:" + id,
				updatedMS:  updatedMS,
				recordLine: line,
			})
		}
		if err := mRows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}

	if hasPart {
		partCols := sqliteTableColumns(ctx, q, "part")
		pSessCol := "session_id"
		if !partCols["session_id"] && partCols["sessionid"] {
			pSessCol = "sessionID"
		}
		updatedCol := "0"
		if partCols["time_updated"] {
			updatedCol = "COALESCE(time_updated, time_created, 0)"
		} else if partCols["updated_at"] {
			updatedCol = "COALESCE(updated_at, 0)"
		}
		createdCol := "0"
		if partCols["time_created"] {
			createdCol = "COALESCE(time_created, 0)"
		} else if partCols["created_at"] {
			createdCol = "COALESCE(created_at, 0)"
		}
		query := fmt.Sprintf(
			"SELECT id, %s, %s, COALESCE(data, '') FROM part WHERE %s = ? AND (%s >= ? OR ? = 0) ORDER BY %s ASC, id ASC",
			updatedCol, createdCol, pSessCol, updatedCol, updatedCol,
		)
		pRows, err := q.QueryContext(ctx, query, sessionID, windowStartMS, windowStartMS)
		if err != nil {
			return nil, err
		}
		defer pRows.Close()
		for pRows.Next() {
			var id, dataStr string
			var updatedMS, createdMS int64
			if err := pRows.Scan(&id, &updatedMS, &createdMS, &dataStr); err != nil {
				return nil, err
			}
			line, ok := synthesizeRowJSON(id, sessionID, createdMS, updatedMS, dataStr, nil)
			if !ok {
				continue
			}
			out = append(out, sqliteRow{
				rowID:      "part:" + id,
				updatedMS:  updatedMS,
				recordLine: line,
			})
		}
		if err := pRows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func synthesizeRowJSON(
	id, sessionID string,
	createdMS, updatedMS int64,
	dataStr string,
	parts []json.RawMessage,
) ([]byte, bool) {
	dataBytes := []byte(strings.TrimSpace(dataStr))
	if len(dataBytes) == 0 || !json.Valid(dataBytes) {
		return nil, false
	}
	var dataMap map[string]any
	if err := json.Unmarshal(dataBytes, &dataMap); err != nil {
		return nil, false
	}
	if len(parts) > 0 && dataMap["content"] == nil && dataMap["text"] == nil {
		blocks := make([]any, 0, len(parts))
		for _, p := range parts {
			var blk any
			if json.Unmarshal(p, &blk) == nil {
				blocks = append(blocks, blk)
			}
		}
		if len(blocks) > 0 {
			dataMap["content"] = blocks
		}
	}
	envelope := map[string]any{
		"id":           id,
		"sessionID":    sessionID,
		"time_created": createdMS,
		"time_updated": updatedMS,
		"data":         dataMap,
	}
	if role, ok := dataMap["role"].(string); ok && role != "" {
		envelope["type"] = role
	}
	line, err := json.Marshal(envelope)
	if err != nil {
		return nil, false
	}
	return line, true
}

// hookedSource injects a test hook between the pinned session check and the row
// read without weakening the production transaction boundary.
type hookedSource struct {
	hook func(ctx context.Context) error
}

func (s hookedSource) OpenGeneration(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor) (collector.SnapshotGeneration, error) {
	return openSQLiteGeneration(ctx, ref, cursor, s.hook)
}

// parseSQLiteWithHook runs the engine-owned snapshot poll with an optional
// post-session-check hook.
func parseSQLiteWithHook(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, hook func(ctx context.Context) error) (collector.ParseDelta, error) {
	return collector.DecodeSnapshotSource(ctx, ref, cursor, hookedSource{hook: hook}, decoder{})
}
