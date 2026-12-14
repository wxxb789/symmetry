package opencode

import (
	"bytes"
	"context"
	"database/sql"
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

	// Verify openSQLiteSnapshot enforces strict read-only access.
	snap, err := openSQLiteSnapshot(ctx, dbPath)
	if err != nil {
		t.Fatalf("openSQLiteSnapshot failed: %v", err)
	}
	if _, werr := snap.tx.ExecContext(ctx, `INSERT INTO session (id) VALUES ('forbidden')`); werr == nil {
		snap.Close()
		t.Fatal("read-only OpenCode SQLite connection allowed a write!")
	}
	snap.Close()

	// Discover via OpenCode provider.
	refs, err := Collector().Discover(ctx, []string{root})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(refs) != 1 || refs[0].NativeSessionID != "oc-sql-1" || refs[0].CWD != worktree {
		t.Fatalf("unexpected discovered refs: %+v", refs)
	}

	store := collector.NewMemoryCursorStore()
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Collector()},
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
func TestR2_P1_5_OpenCodeSQLiteAgedMessagePartUpdateDetected(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	worktree := filepath.Join(root, "repo")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "opencode-parts.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, `
CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER, time_updated INTEGER, data TEXT NOT NULL);
CREATE TABLE part (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, message_id TEXT NOT NULL, time_created INTEGER, time_updated INTEGER, data TEXT NOT NULL);
`); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO session (id, directory, title, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
		"oc-part-1", worktree, "Part Update Session", t0, t0,
	); err != nil {
		t.Fatal(err)
	}
	// Commit message m1 (with part p1) at t0.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		"m1", "oc-part-1", t0, t0, `{"role":"assistant"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO part (id, session_id, message_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?)`,
		"p1", "oc-part-1", "m1", t0, t0, `{"type":"text","text":"part-v1"}`,
	); err != nil {
		t.Fatal(err)
	}
	// Commit another message m2 at t0 + 20s so the watermark advances to t0+20s
	// (meaning m1's own time_updated = t0 is strictly outside the 5s overlap window!).
	tWatermark := t0 + 20_000
	if _, err := db.ExecContext(ctx,
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		"m2", "oc-part-1", tWatermark, tWatermark, `{"role":"user","text":"later-msg"}`,
	); err != nil {
		t.Fatal(err)
	}

	refs, err := Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	ref := refs[0]

	// Poll 1 commits m1 (with part-v1) and m2 (watermark = t0+20s).
	d1, err := Collector().ParseIncremental(ctx, ref, collector.SourceCursor{SourceID: ref.SourceID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(d1.Turns) != 2 {
		t.Fatalf("poll 1 expected 2 turns, got %d: %+v", len(d1.Turns), d1.Turns)
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, d1)

	// Now edit ONLY part p1 at watermark + 1s while leaving m1.time_updated at t0!
	if _, err := db.ExecContext(ctx,
		`UPDATE part SET time_updated = ?, data = ? WHERE id = 'p1'`,
		tWatermark+1000, `{"type":"text","text":"part-v2-edited"}`,
	); err != nil {
		t.Fatal(err)
	}

	// Poll 2 MUST detect the updated part p1 and emit the updated m1 turn!
	d2, err := Collector().ParseIncremental(ctx, ref, cur1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(d2.Turns) != 1 || d2.Turns[0].Content != "part-v2-edited" {
		t.Fatalf("poll 2 missed aged-message part update: turns = %+v", d2.Turns)
	}
}

// P2-3: When reconstructing an older deferred Codex event fails with a
// transient I/O error while a newer turn exists, Codex MUST fence progress so
// the newer turn is NOT emitted ahead of the older deferred event. Once I/O
// recovers, the older deferred event emits FIRST with the lower turn_seq,
// followed by the newer turn!

type recordingUploader struct {
	batches []collector.EncodedBatch
}

func (r *recordingUploader) Upload(_ context.Context, batch collector.EncodedBatch) error {
	r.batches = append(r.batches, batch)
	return nil
}

func advanceCursor(ref collector.SourceRef, cursor collector.SourceCursor, delta collector.ParseDelta) collector.SourceCursor {
	last := len(delta.Turns)
	if delta.IncarnationSeq == cursor.IncarnationSeq {
		last += cursor.LastTurnSeq
	}
	return collector.SourceCursor{
		SourceID: ref.SourceID,
		IncarnationState: collector.IncarnationState{
			FileID:          delta.FileID,
			IncarnationSeq:  delta.IncarnationSeq,
			CommittedOffset: delta.NextOffset,
			PrefixSHA256:    delta.PrefixSHA256,
			TailSHA256:      delta.TailSHA256,
			LastTurnSeq:     last,
			Continuation:    delta.Continuation,
			Deferred:        delta.Deferred,
		},
		RowDigests: delta.RowDigests,
	}
}

func refFor(path, sessionID string) collector.SourceRef {
	return collector.SourceRef{
		Kind:            "opencode",
		SourceID:        "test:" + path,
		Path:            path,
		NativeSessionID: sessionID,
		Binding:         collector.Binding{Origin: collector.OriginSymmetryRun, RepositorySlug: "symmetry"},
	}
}
