package collector

import (
	"bytes"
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

	store, err := openTestCursorStore(t, path)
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

	store, err = openTestCursorStore(t, path)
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

	store, err = openTestCursorStore(t, path)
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

// A retained outbox batch carries its request as gzip-compressed base64 JSON, so the
// document-level rewrite never reaches the harness identity inside it. Without decoding the
// payload the staged batch keeps failing local ACK validation after every restart.
func TestSQLiteCursorStoreMigratesLegacyClaudeStagedBatchPayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collector.db")
	ctx := context.Background()

	store, err := openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	batch := legacyClaudeBatch(t)
	insertStageDocument(t, store, OutboxStage{
		SourceID:   "source-legacy",
		StageID:    "stage-legacy",
		BaseCursor: SourceCursor{SourceID: "source-legacy"},
		Cursor:     SourceCursor{SourceID: "source-legacy"},
		Batches:    []EncodedBatch{batch},
		Blocked:    &OutboxBlock{Kind: "rejected", Status: 400, BatchID: batch.BatchID},
	})
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err = openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	stage, ok, err := store.LoadOutbox(ctx, "source-legacy")
	if err != nil || !ok {
		t.Fatalf("load migrated stage: ok=%v err=%v", ok, err)
	}
	if len(stage.Batches) != 1 {
		t.Fatalf("staged batches = %d, want 1", len(stage.Batches))
	}
	migrated := stage.Batches[0]
	raw, err := validateEncodedBatch(migrated)
	if err != nil {
		t.Fatalf("migrated batch is not a valid encoded batch: %v", err)
	}
	if _, err := decodeExpectedRequestForAck(raw, migrated); err != nil {
		t.Fatalf("migrated batch still fails local ACK decoding: %v", err)
	}
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode migrated request: %v", err)
	}
	if err := generatedSchema(t, "archive-ingest-request").Validate(document); err != nil {
		t.Fatalf("migrated batch fails the Draft 2020-12 archive ingest schema: %v", err)
	}
	decoded, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(migrated.Payload))
	if err != nil {
		t.Fatalf("decode migrated request strictly: %v", err)
	}
	if got := decoded.Sessions[0].HarnessKind; got != canonicalHarnessKind {
		t.Fatalf("migrated harness kind = %q, want %s", got, canonicalHarnessKind)
	}
	// The batch id is the digest of its wire sessions, so rewriting the harness identity must
	// re-derive it; metadata and payload have to agree for local ACK decoding to pass.
	if migrated.BatchID != decoded.BatchID || migrated.BatchID == batch.BatchID {
		t.Fatalf("batch id %q does not follow the rewritten payload %q (was %q)",
			migrated.BatchID, decoded.BatchID, batch.BatchID)
	}
	if stage.Blocked == nil || stage.Blocked.BatchID != migrated.BatchID {
		t.Fatalf("blocked batch id = %+v, want the rewritten batch id %q", stage.Blocked, migrated.BatchID)
	}
	if migrated.DecompressedBytes != len(raw) || migrated.CompressedBytes != len(migrated.Payload) {
		t.Fatalf("batch byte counts = %d/%d, want %d/%d",
			migrated.DecompressedBytes, migrated.CompressedBytes, len(raw), len(migrated.Payload))
	}
	rewritten := readStoredDocument(t, store, "collector_outbox", "stage_json", "source-legacy")
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	store, err = openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	defer store.Close()
	if again := readStoredDocument(t, store, "collector_outbox", "stage_json", "source-legacy"); string(again) != string(rewritten) {
		t.Fatalf("payload migration is not idempotent: %s -> %s", rewritten, again)
	}
}

func legacyClaudeBatch(t *testing.T) EncodedBatch {
	t.Helper()
	sessions := []byte(`[{"harness_kind":"claude","native_session_id":"sess-legacy","origin":"symmetry_run",` +
		`"started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:01Z","turns":[{` +
		`"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi",` +
		`"content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]`)
	batchID := computeBatchUUID(DefaultInstanceID, sessions)
	request := []byte(`{"schema_version":"` + ArchiveIngestSchemaVersion + `","batch_id":"` + batchID +
		`","instance_id":"` + DefaultInstanceID + `","sessions":` + string(sessions) + `}`)
	compressed, err := compressPayload(request)
	if err != nil {
		t.Fatalf("compress legacy batch: %v", err)
	}
	return EncodedBatch{
		BatchID:           batchID,
		IncarnationSeq:    1,
		TurnCount:         1,
		FirstTurnSeq:      1,
		LastTurnSeq:       1,
		DecompressedBytes: len(request),
		CompressedBytes:   len(compressed),
		Payload:           compressed,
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
