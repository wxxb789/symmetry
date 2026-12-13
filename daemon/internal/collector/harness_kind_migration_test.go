package collector

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

// A collector.db written before the `claude` -> `claude_code` cutover keeps the retired
// identity inside its cursor and its staged batch, which would fail Draft 2020-12
// validation on every upload attempt. The startup migration must rewrite only the harness
// identity and leave already-canonical bytes untouched.
func TestSQLiteCursorStoreMigratesLegacyClaudeHarnessKind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collector.db")
	ctx := context.Background()

	store, err := OpenSQLiteCursorStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	legacyCursor := testCursor("source-legacy", 5, 2)
	legacyCursor.Session = &CollectedSession{HarnessKind: "claude", NativeSessionID: "sess-legacy"}
	legacyCursor.Continuation = json.RawMessage(`{"harness_kind":"claude"}`)
	insertCursorDocument(t, store, legacyCursor)

	legacyStage := OutboxStage{
		SourceID: "source-legacy",
		StageID:  "stage-legacy",
		Batches:  []EncodedBatch{},
		BatchWatermarks: []BatchWatermark{{
			HasOffset: true,
			Offset:    10,
			Session:   &CollectedSession{HarnessKind: "claude", NativeSessionID: "sess-legacy"},
		}},
	}
	insertStageDocument(t, store, legacyStage)

	canonicalCursor := testCursor("source-canonical", 5, 2)
	canonicalCursor.Session = &CollectedSession{HarnessKind: "claude_code", NativeSessionID: "sess-canonical"}
	insertCursorDocument(t, store, canonicalCursor)
	before := readStoredDocument(t, store, "collector_cursors", "cursor_json", "source-canonical")

	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err = OpenSQLiteCursorStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	migratedCursor, ok, err := store.Load(ctx, "source-legacy")
	if err != nil || !ok {
		t.Fatalf("load migrated cursor: ok=%v err=%v", ok, err)
	}
	if migratedCursor.Session == nil || migratedCursor.Session.HarnessKind != canonicalHarnessKind {
		t.Fatalf("cursor session harness kind = %+v, want %s", migratedCursor.Session, canonicalHarnessKind)
	}
	if string(migratedCursor.Continuation) != `{"harness_kind":"claude_code"}` {
		t.Fatalf("cursor continuation = %s, want the canonical harness kind", migratedCursor.Continuation)
	}

	migratedStage, ok, err := store.LoadOutbox(ctx, "source-legacy")
	if err != nil || !ok {
		t.Fatalf("load migrated stage: ok=%v err=%v", ok, err)
	}
	if len(migratedStage.BatchWatermarks) != 1 || migratedStage.BatchWatermarks[0].Session == nil {
		t.Fatalf("stage watermarks lost: %+v", migratedStage.BatchWatermarks)
	}
	if kind := migratedStage.BatchWatermarks[0].Session.HarnessKind; kind != canonicalHarnessKind {
		t.Fatalf("stage watermark harness kind = %q, want %s", kind, canonicalHarnessKind)
	}

	rewritten := readStoredDocument(t, store, "collector_outbox", "stage_json", "source-legacy")
	if after := readStoredDocument(t, store, "collector_cursors", "cursor_json", "source-canonical"); string(after) != string(before) {
		t.Fatalf("canonical cursor was rewritten: %s -> %s", before, after)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err = OpenSQLiteCursorStore(path)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	defer store.Close()
	if again := readStoredDocument(t, store, "collector_outbox", "stage_json", "source-legacy"); string(again) != string(rewritten) {
		t.Fatalf("migration is not idempotent: %s -> %s", rewritten, again)
	}
	if after := readStoredDocument(t, store, "collector_cursors", "cursor_json", "source-canonical"); string(after) != string(before) {
		t.Fatalf("second run rewrote a canonical cursor: %s -> %s", before, after)
	}
}

func insertCursorDocument(t *testing.T, store *SQLiteCursorStore, cursor SourceCursor) {
	t.Helper()
	cursor.Revision = 0
	raw, err := json.Marshal(cursor)
	if err != nil {
		t.Fatalf("marshal cursor fixture: %v", err)
	}
	_, err = store.writeDB.ExecContext(context.Background(),
		"INSERT INTO collector_cursors (source_id, revision, cursor_json) VALUES (?, ?, ?)", cursor.SourceID, 0, raw)
	if err != nil {
		t.Fatalf("insert legacy cursor: %v", err)
	}
}

func insertStageDocument(t *testing.T, store *SQLiteCursorStore, stage OutboxStage) {
	t.Helper()
	stage.Revision = 0
	raw, err := json.Marshal(stage)
	if err != nil {
		t.Fatalf("marshal stage fixture: %v", err)
	}
	_, err = store.writeDB.ExecContext(context.Background(),
		"INSERT INTO collector_outbox (source_id, stage_id, revision, stage_json) VALUES (?, ?, ?, ?)",
		stage.SourceID, stage.StageID, 0, raw)
	if err != nil {
		t.Fatalf("insert legacy stage: %v", err)
	}
}

func readStoredDocument(t *testing.T, store *SQLiteCursorStore, table, column, sourceID string) []byte {
	t.Helper()
	var raw []byte
	if err := store.readDB.QueryRowContext(context.Background(),
		"SELECT "+column+" FROM "+table+" WHERE source_id = ?", sourceID).Scan(&raw); err != nil {
		t.Fatalf("read %s.%s: %v", table, column, err)
	}
	return raw
}
