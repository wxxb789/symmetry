package providers

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-5: Real read-only Native OpenCode SQLite adapter (?mode=ro) exercising:
//   - discovery of native *.db / opencode.db databases
//   - strict read-only open (?mode=ro + PRAGMA query_only = ON)
//   - same-timestamp rows (not skipped at watermark boundary)
//   - in-place row updates emitting new immutable turn revisions rather than
//     being skipped or mutating prior turns.
func TestP1_5_OpenCodeNativeSQLiteReadOnlySameTimestampAndInPlaceUpdates(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	worktree := filepath.Join(root, "repo")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "opencode.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	schemaSQL := `
CREATE TABLE session (
	id TEXT PRIMARY KEY,
	directory TEXT,
	title TEXT,
	time_created INTEGER,
	time_updated INTEGER
);
CREATE TABLE message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	time_created INTEGER,
	time_updated INTEGER,
	data TEXT NOT NULL
);
`
	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO session (id, directory, title, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
		"oc-sql-1", worktree, "SQLite Native Session", t0, t0,
	); err != nil {
		t.Fatal(err)
	}
	// Insert two rows with the EXACT same timestamp t0.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		"m1", "oc-sql-1", t0, t0, `{"role":"user","text":"first-same-ts"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		"m2", "oc-sql-1", t0, t0, `{"role":"assistant","text":"second-same-ts"}`,
	); err != nil {
		t.Fatal(err)
	}

	// Verify openOpenCodeSQLiteRO enforces strict read-only access.
	roDB, _, err := openOpenCodeSQLiteRO(ctx, dbPath)
	if err != nil {
		t.Fatalf("openOpenCodeSQLiteRO failed: %v", err)
	}
	if _, werr := roDB.ExecContext(ctx, `INSERT INTO session (id) VALUES ('forbidden')`); werr == nil {
		roDB.Close()
		t.Fatal("read-only OpenCode SQLite connection allowed a write!")
	}
	roDB.Close()

	// Discover via OpenCode provider.
	refs, err := OpenCode{}.Discover(ctx, []string{root})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(refs) != 1 || refs[0].NativeSessionID != "oc-sql-1" || refs[0].CWD != worktree {
		t.Fatalf("unexpected discovered refs: %+v", refs)
	}

	store := collector.NewMemoryCursorStore()
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{OpenCode{}},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-oc-sql",
				WorktreeRoot:   worktree,
			}, true, nil
		}),
		Scrubber: collector.ScrubberFunc{},
		Uploader: uploader,
		Cursors:  store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: emits both same-timestamp rows (m1 and m2).
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("poll 1 failed: %v", err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("poll 1 expected 1 batch, got %d", len(uploader.batches))
	}
	b1, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(b1.Turns) != 2 || b1.Turns[0].ContentText != "first-same-ts" || b1.Turns[1].ContentText != "second-same-ts" {
		t.Fatalf("poll 1 turns = %+v", b1.Turns)
	}

	// Poll 2 (no changes): emits zero duplicate batches.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("poll 2 failed: %v", err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("unchanged poll 2 emitted duplicate batch: total=%d", len(uploader.batches))
	}

	// Insert a third row with the EXACT same timestamp t0 AND update m2 in place
	// with the EXACT same timestamp t0 (stressing the bounded overlap window +
	// (updated_at, row_id, content_sha256) comparison).
	if _, err := db.ExecContext(ctx,
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		"m3", "oc-sql-1", t0, t0, `{"role":"user","text":"third-same-ts"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE message SET data = ? WHERE id = ?`,
		`{"role":"assistant","text":"second-updated-in-place"}`, "m2",
	); err != nil {
		t.Fatal(err)
	}

	// Poll 3: MUST emit BOTH the updated revision of m2 AND the new same-timestamp row m3
	// as brand-new immutable turn_seqs (3 and 4) without re-emitting unchanged m1!
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("poll 3 failed: %v", err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("poll 3 expected 2 total batches, got %d", len(uploader.batches))
	}
	b2, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(b2.Turns) != 2 {
		t.Fatalf("poll 3 expected 2 turns (updated m2 + new m3), got %d: %+v", len(b2.Turns), b2.Turns)
	}
	if b2.Turns[0].TurnSeq != 3 || b2.Turns[1].TurnSeq != 4 {
		t.Fatalf("immutable turn sequences wrong: (%d, %d), want (3, 4)", b2.Turns[0].TurnSeq, b2.Turns[1].TurnSeq)
	}
	got := map[string]string{
		b2.Turns[0].NativeEntryID: b2.Turns[0].ContentText,
		b2.Turns[1].NativeEntryID: b2.Turns[1].ContentText,
	}
	if got["m2"] != "second-updated-in-place" || got["m3"] != "third-same-ts" {
		t.Fatalf("poll 3 emitted wrong revisions: %#v", got)
	}
}

// P2-3: Preserve opaque pending checkpoint on transient Codex reconstruction
// failure (retrying cleanly on the next poll), and report a diagnostic via
// ParseDelta.Unsupported on terminal hash/identity mismatch instead of silently
// dropping the deferred event.
func TestP2_3_CodexDeferredReconstructionPreservesTransientAndReportsTerminal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-deferred-recon.jsonl")
	lines := make([]string, 0, 2052)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-p2-3"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T14:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (last line of page 1): deferred event_msg that stays in continuation.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"deferred-must-not-drop"}}`,
	)
	// Page 2: next turn boundary flushes the pending event via reconstruction.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"turn_context","payload":{"turn_id":"t2","model":"gpt-x"}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-p2-3")

	// Page 1: puts event_msg into opaque pending continuation.
	p1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if !p1.More || len(p1.Turns) != 0 {
		t.Fatalf("page 1 expected More=true and 0 turns: more=%v turns=%d", p1.More, len(p1.Turns))
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, p1)

	// Subcase A: Transient I/O failure during reconstruction on page 2 MUST
	// keep the pending checkpoint in continuation so a subsequent poll recovers it!
	origReadFn := readCodexRecordAtFn
	t.Cleanup(func() { readCodexRecordAtFn = origReadFn })
	readCodexRecordAtFn = func(string, int64, string) ([]byte, error) {
		return nil, errors.New("transient EIO reading transcript")
	}
	p2Transient := parseProvider(t, Codex{}, ref, cur1)
	if len(p2Transient.Turns) != 0 || p2Transient.Unsupported != 0 {
		t.Fatalf("transient failure should defer retry without dropping: turns=%d unsupported=%d", len(p2Transient.Turns), p2Transient.Unsupported)
	}
	cur2 := advanceCursor(ref, cur1, p2Transient)
	var savedAfterTransient codexContinuation
	decodeContinuation(cur2, &savedAfterTransient)
	if savedAfterTransient.Messages == nil || len(savedAfterTransient.Messages.Pending) != 1 {
		t.Fatalf("transient reconstruction failure dropped pending checkpoint: %+v", savedAfterTransient.Messages)
	}

	// Restore I/O and poll again -> pending event is reconstructed and emitted!
	readCodexRecordAtFn = origReadFn
	p3Recovered := parseProvider(t, Codex{}, ref, cur2)
	if len(p3Recovered.Turns) != 1 || p3Recovered.Turns[0].Content != "deferred-must-not-drop" {
		t.Fatalf("recovered poll did not emit preserved deferred event: %+v", p3Recovered.Turns)
	}

	// Subcase B: Terminal mismatch (corrupted/mismatched record hash) MUST
	// report diagnostic via ParseDelta.Unsupported rather than silently dropping.
	readCodexRecordAtFn = func(string, int64, string) ([]byte, error) {
		return []byte(`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"tampered"}}`), nil
	}
	p2Terminal := parseProvider(t, Codex{}, ref, cur1)
	if len(p2Terminal.Turns) != 0 || p2Terminal.Unsupported != 1 {
		t.Fatalf("terminal hash mismatch expected turns=0 unsupported=1, got turns=%d unsupported=%d",
			len(p2Terminal.Turns), p2Terminal.Unsupported)
	}
}
