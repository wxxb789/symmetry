package providers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

const (
	openCodeSQLiteOverlapMS = 5000
	openCodeSQLitePageLimit = 512
	openCodeSQLiteRowBudget = 65536
)

type openCodeSQLiteContinuation struct {
	WatermarkUpdatedMS int64 `json:"wu,omitempty"`
}

func isOpenCodeSQLitePath(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite3")
}

// openCodeSQLiteSnapshot binds a read-only SQLite connection and single
// read-only transaction to the exact OS file identity pinned via an open
// regular-file handle, preventing pathname swap / inode reuse between opening
// and reading session authority metadata + turn rows.
type openCodeSQLiteSnapshot struct {
	db     *sql.DB
	tx     *sql.Tx
	pin    *os.File
	fileID string
}

func (s *openCodeSQLiteSnapshot) Close() {
	if s == nil {
		return
	}
	if s.tx != nil {
		_ = s.tx.Rollback()
	}
	if s.db != nil {
		_ = s.db.Close()
	}
	if s.pin != nil {
		_ = s.pin.Close()
	}
}

func openOpenCodeSQLiteSnapshot(ctx context.Context, path string) (*openCodeSQLiteSnapshot, error) {
	pin, infoBefore, err := collector.OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	fileIDBefore := collector.FileID(pin, infoBefore)

	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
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
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	// Enforce read-only at the SQLite connection level as well.
	if _, err := db.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	// Begin ONE read-only transaction so every metadata/authority check and
	// message/part query sees one consistent SQLite snapshot.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	// Acquire the shared read snapshot immediately by querying PRAGMA
	// database_list and verifying the exact main database file SQLite opened
	// still matches the pinned OS file handle (pin kept open prevents inode
	// reuse across the open window).
	var seq int
	var dbName, dbFile string
	if err := tx.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &dbName, &dbFile); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	checkPath := dbFile
	if checkPath == "" {
		checkPath = abs
	}
	afterFile, infoAfter, err := collector.OpenRegularFile(checkPath)
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	fileIDAfter := collector.FileID(afterFile, infoAfter)
	_ = afterFile.Close()
	if !os.SameFile(infoBefore, infoAfter) || (fileIDBefore != "" && fileIDAfter != "" && fileIDBefore != fileIDAfter) {
		_ = tx.Rollback()
		_ = db.Close()
		_ = pin.Close()
		return nil, collector.ErrSourceIdentityMismatch
	}
	// Force SQLite to acquire the shared read lock on the main database inside
	// tx before returning, binding the snapshot to this exact verified file.
	var schemaVersion int64
	if err := tx.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&schemaVersion); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		_ = pin.Close()
		return nil, err
	}
	return &openCodeSQLiteSnapshot{db: db, tx: tx, pin: pin, fileID: fileIDBefore}, nil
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

func openCodeSQLiteSessionHeaderDigest(sessionID, cwd, title string) string {
	h := sha256.New()
	h.Write([]byte("opencode_sqlite_session\x00"))
	h.Write([]byte(sessionID))
	h.Write([]byte{0})
	h.Write([]byte(cwd))
	h.Write([]byte{0})
	h.Write([]byte(title))
	return hex.EncodeToString(h.Sum(nil))
}

func openCodeSQLiteRowKey(rawRowID string) string {
	h := sha256.New()
	h.Write([]byte("row\x00"))
	h.Write([]byte(rawRowID))
	return hex.EncodeToString(h.Sum(nil))
}

func discoverOpenCodeSQLite(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	refs := make([]collector.SourceRef, 0)
	seen := make(map[string]struct{})
	var errs []error

	inspectDB := func(path string) {
		if ctx.Err() != nil {
			return
		}
		if !isOpenCodeSQLitePath(path) {
			return
		}
		snap, err := openOpenCodeSQLiteSnapshot(ctx, path)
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
			sourceID := opaqueSourceID("opencode", canonical+"#"+sessionID)
			if _, ok := seen[sourceID]; ok {
				continue
			}
			seen[sourceID] = struct{}{}
			mod := modifiedAt
			if created > 0 {
				if ts := normalizeMillisTime(created); !ts.IsZero() {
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
				DiscoveryHeaderSHA256: openCodeSQLiteSessionHeaderDigest(sessionID, strings.TrimSpace(cwd), strings.TrimSpace(title)),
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
			if entry.Type().IsRegular() && isOpenCodeSQLitePath(path) {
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

type openCodeSQLiteRow struct {
	rowID       string
	updatedMS   int64
	createdMS   int64
	contentHash string
	recordLine  []byte
}

func parseOpenCodeSQLite(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	return parseOpenCodeSQLiteWithHook(ctx, ref, cursor, nil)
}

func parseOpenCodeSQLiteWithHook(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	afterSessionCheck func(ctx context.Context) error,
) (collector.ParseDelta, error) {
	snap, err := openOpenCodeSQLiteSnapshot(ctx, ref.Path)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	defer snap.Close()

	// P1-1: Verify discovery binding on the pinned SQLite handle & session row
	// inside the single read-only transaction snapshot.
	if ref.DiscoveryFileID != "" && snap.fileID != "" && snap.fileID != ref.DiscoveryFileID {
		return collector.ParseDelta{}, collector.ErrSourceIdentityMismatch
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
			return collector.ParseDelta{}, collector.ErrSourceIdentityMismatch
		}
		return collector.ParseDelta{}, err
	}
	liveDigest := openCodeSQLiteSessionHeaderDigest(ref.NativeSessionID, strings.TrimSpace(liveCWD), strings.TrimSpace(liveTitle))
	if ref.DiscoveryHeaderSHA256 != "" && liveDigest != ref.DiscoveryHeaderSHA256 {
		return collector.ParseDelta{}, collector.ErrSourceIdentityMismatch
	}

	if afterSessionCheck != nil {
		if err := afterSessionCheck(ctx); err != nil {
			return collector.ParseDelta{}, err
		}
	}

	var cont openCodeSQLiteContinuation
	decodeContinuation(cursor, &cont)

	// Bounded overlap window: always look back openCodeSQLiteOverlapMS behind
	// the last committed watermark so same-timestamp rows and in-place row
	// updates (with identical or closely-spaced updated_at) are rescanned and
	// compared by (updated_at, row_id, content_sha256).
	windowStart := cont.WatermarkUpdatedMS - openCodeSQLiteOverlapMS
	if windowStart < 0 {
		windowStart = 0
	}

	rows, err := loadOpenCodeSQLiteRows(ctx, snap.tx, ref.NativeSessionID, windowStart)
	if err != nil {
		return collector.ParseDelta{}, err
	}

	committed := maps.Clone(cursor.RowDigests)
	if committed == nil {
		committed = make(map[string]collector.RowDigest, len(rows))
	}

	incarnation := cursor.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}

	changed := make([]openCodeSQLiteRow, 0, len(rows))
	maxUpdated := cont.WatermarkUpdatedMS
	for _, r := range rows {
		key := openCodeSQLiteRowKey(r.rowID)
		if prev, seen := committed[key]; seen && prev.Digest == r.contentHash {
			if r.updatedMS > maxUpdated {
				maxUpdated = r.updatedMS
			}
			continue
		}
		changed = append(changed, r)
	}

	// Sort deterministically by (updated_at, row_id, content_sha256).
	sort.Slice(changed, func(i, j int) bool {
		if changed[i].updatedMS != changed[j].updatedMS {
			return changed[i].updatedMS < changed[j].updatedMS
		}
		if changed[i].rowID != changed[j].rowID {
			return changed[i].rowID < changed[j].rowID
		}
		return changed[i].contentHash < changed[j].contentHash
	})

	more := false
	if len(changed) > openCodeSQLitePageLimit {
		changed = changed[:openCodeSQLitePageLimit]
		more = true
	}

	records := make([]collector.Record, 0, len(changed))
	for _, r := range changed {
		key := openCodeSQLiteRowKey(r.rowID)
		if _, exists := committed[key]; !exists && len(committed) >= openCodeSQLiteRowBudget {
			return collector.ParseDelta{}, fmt.Errorf("%w: exceeds %d active rows", collector.ErrSnapshotBudgetExceeded, openCodeSQLiteRowBudget)
		}
		committed[key] = collector.RowDigest{Digest: r.contentHash}
		if r.updatedMS > maxUpdated {
			maxUpdated = r.updatedMS
		}
		records = append(records, collector.Record{
			Line:      r.recordLine,
			RowKey:    key,
			RowDigest: r.contentHash,
		})
	}

	drafts, session := decodeOpenCode(records, ref, cursor)
	if session == nil {
		session = newCollectedSession("opencode", ref)
	}
	if liveTitle != "" {
		session.Title = strings.TrimSpace(liveTitle)
	}
	if (cursor.Session == nil || cursor.Session.StartedAt.IsZero()) && sessCreated > 0 {
		if ts := normalizeMillisTime(sessCreated); !ts.IsZero() && (session.StartedAt.IsZero() || ts.Before(session.StartedAt)) {
			session.StartedAt = ts
		}
	}

	nextCont := openCodeSQLiteContinuation{WatermarkUpdatedMS: maxUpdated}
	return collector.ParseDelta{
		Session:        session,
		IncarnationSeq: incarnation,
		Turns:          drafts,
		FileID:         snap.fileID,
		More:           more,
		RowDigests:     committed,
		Continuation:   encodeContinuation(nextCont),
		FallbackTime:   session.StartedAt,
	}, nil
}

func loadOpenCodeSQLiteRows(
	ctx context.Context,
	q sqliteQueryer,
	sessionID string,
	windowStartMS int64,
) ([]openCodeSQLiteRow, error) {
	hasMessage := sqliteTableExists(ctx, q, "message")
	hasPart := sqliteTableExists(ctx, q, "part")

	// Prefer native `message` table (with optional joined `part` rows when
	// present); fall back to `part` alone if only `part` exists.
	var out []openCodeSQLiteRow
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
			line, contentHash, ok := synthesizeOpenCodeRowJSON(id, sessionID, createdMS, updatedMS, dataStr, partsByMsg[id])
			if !ok {
				continue
			}
			out = append(out, openCodeSQLiteRow{
				rowID:       "msg:" + id,
				updatedMS:   updatedMS,
				createdMS:   createdMS,
				contentHash: contentHash,
				recordLine:  line,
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
			line, contentHash, ok := synthesizeOpenCodeRowJSON(id, sessionID, createdMS, updatedMS, dataStr, nil)
			if !ok {
				continue
			}
			out = append(out, openCodeSQLiteRow{
				rowID:       "part:" + id,
				updatedMS:   updatedMS,
				createdMS:   createdMS,
				contentHash: contentHash,
				recordLine:  line,
			})
		}
		if err := pRows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func synthesizeOpenCodeRowJSON(
	id, sessionID string,
	createdMS, updatedMS int64,
	dataStr string,
	parts []json.RawMessage,
) ([]byte, string, bool) {
	dataBytes := []byte(strings.TrimSpace(dataStr))
	if len(dataBytes) == 0 || !json.Valid(dataBytes) {
		return nil, "", false
	}
	var dataMap map[string]any
	if err := json.Unmarshal(dataBytes, &dataMap); err != nil {
		return nil, "", false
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
		return nil, "", false
	}
	sum := sha256.Sum256(line)
	return line, hex.EncodeToString(sum[:]), true
}

func normalizeMillisTime(raw int64) time.Time {
	if raw <= 0 {
		return time.Time{}
	}
	if raw > 1e12 {
		return validRFC3339Time(time.UnixMilli(raw).UTC())
	}
	return validRFC3339Time(time.Unix(raw, 0).UTC())
}
