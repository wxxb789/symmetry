package providers

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-1: Verify openOpenCodeSQLiteSnapshot binds directly to the SQLite
// driver's live main-database OS file handle identity (via sqlite3_file_control),
// matching the pinned OS regular file and rejecting any identity mismatch.
func TestR3OpenCodeSQLitePinnedDriverHandleIdentity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dbA := filepath.Join(root, "a.db")
	dbB := filepath.Join(root, "b.db")

	for _, p := range []string{dbA, dbB} {
		db, err := sql.Open("sqlite", p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	pinA, infoA, err := collector.OpenRegularFile(dbA)
	if err != nil {
		t.Fatal(err)
	}
	defer pinA.Close()
	idA := collector.FileID(pinA, infoA)
	if idA == "" {
		t.Fatal("expected non-empty OS file ID for dbA")
	}

	pinB, infoB, err := collector.OpenRegularFile(dbB)
	if err != nil {
		t.Fatal(err)
	}
	defer pinB.Close()
	idB := collector.FileID(pinB, infoB)
	if idB == "" || idA == idB {
		t.Fatalf("expected distinct file IDs for dbA and dbB: %q vs %q", idA, idB)
	}

	snap, err := openOpenCodeSQLiteSnapshot(ctx, dbA)
	if err != nil {
		t.Fatalf("openOpenCodeSQLiteSnapshot(dbA) failed: %v", err)
	}
	defer snap.Close()

	// Driver's own live main-DB handle MUST match dbA and MUST NOT match dbB!
	driverID, sameA, err := sqliteMainSameFile(ctx, snap.conn, pinA, infoA, idA)
	if err != nil || !sameA || driverID != idA {
		t.Fatalf("sqliteMainSameFile(dbA) = (%q, %v, %v), want (%q, true, nil)", driverID, sameA, err, idA)
	}
	if _, sameB, err := sqliteMainSameFile(ctx, snap.conn, pinB, infoB, idB); err != nil || sameB {
		t.Fatalf("sqliteMainSameFile(dbB against dbA conn) = (same=%v, err=%v), want (false, nil)", sameB, err)
	}
	if snap.fileID != idA {
		t.Fatalf("snap.fileID = %q, want %q", snap.fileID, idA)
	}
}

// P1-3: Scanning an oversized Codex turn_context (>64 MiB) that flushes an
// older deferred fallback event from page 1 MUST NOT retire/advance past
// older-deferred when that batch receives a terminal upload rejection!
func TestR3Rule3DoesNotRetireOlderDeferredRecord(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r3-p1-3.jsonl")

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeLine := func(s string) {
		if _, werr := f.WriteString(s + "\n"); werr != nil {
			f.Close()
			t.Fatal(werr)
		}
	}
	writeLine(`{"timestamp":"2026-09-07T16:00:00Z","type":"session_meta","payload":{"id":"codex-r3-p1-3","cwd":"` + filepath.ToSlash(root) + `"}}`)
	writeLine(`{"timestamp":"2026-09-07T16:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`)
	for range 2045 {
		writeLine(`{"timestamp":"2026-09-07T16:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (end of page 1): ordinary deferred fallback event in turn t1.
	writeLine(`{"timestamp":"2026-09-07T16:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"older-deferred"}}`)
	if err := f.Sync(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	page1EndInfo, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	page1EndOffset := page1EndInfo.Size()

	// Line #2049 (page 2): >64 MiB oversized turn_context transitioning to t2,
	// which flushes older-deferred without producing any turn of its own.
	if _, err := f.WriteString(`{"timestamp":"2026-09-07T16:00:03Z","type":"turn_context","payload":{"turn_id":"t2","model":"gpt-x","pad":"`); err != nil {
		f.Close()
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("z"), 1<<20)
	for range 65 {
		if _, err := f.Write(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString("\"}}\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	store := collector.NewMemoryCursorStore()
	rejects := 0
	var uploadedTexts []string
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		if rejects == 0 {
			rejects++
			return &collector.PermanentRejectError{Reason: "HTTP 422 rejected older-deferred batch"}
		}
		for _, turn := range dec.Turns {
			uploadedTexts = append(uploadedTexts, turn.ContentText)
		}
		return nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Codex{}},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r3-p1-3",
				WorktreeRoot:   root,
			}, true, nil
		}),
		Scrubber: collector.ScrubberFunc{},
		Uploader: uploader,
		Cursors:  store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sync 1 scans page 1 (buffers older-deferred, commits page1EndOffset),
	// then scans page 2 (oversized turn_context flushes older-deferred).
	// Because older-deferred does NOT originate from the oversized turn_context,
	// terminal rejection MUST return an error, retain the outbox stage, and
	// MUST NOT advance cursor past page1EndOffset!
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 1 (page 1) failed: %v", err)
	}
	// Sync 2 scans page 2 (the >64 MiB oversized turn_context) which flushes
	// older-deferred from page 1. Terminal rejection MUST fail Sync 2, retain
	// the outbox stage, and NOT advance cursor past page1EndOffset!
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("Sync 2 retired older-deferred batch on oversized turn_context scan; expected error")
	}
	refs, err := Codex{}.Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur, ok, err := store.Load(ctx, sourceID)
	if err != nil || !ok {
		t.Fatalf("Load cursor = (%+v, %v, %v)", cur, ok, err)
	}
	if cur.CommittedOffset != page1EndOffset {
		t.Fatalf("cursor advanced from %d to %d despite rejecting older-deferred", page1EndOffset, cur.CommittedOffset)
	}
	if _, pending, _ := store.LoadOutbox(ctx, sourceID); !pending {
		t.Fatal("outbox stage for older-deferred was dropped on terminal rejection")
	}

	// Explicit recovery Flush unblocks the preserved outbox stage and delivers older-deferred!
	if err := engine.Flush(ctx); err != nil {
		t.Fatalf("Flush recovery failed: %v", err)
	}
	if len(uploadedTexts) != 1 || uploadedTexts[0] != "older-deferred" {
		t.Fatalf("uploaded texts = %v, want [older-deferred]", uploadedTexts)
	}
}

// P2-2: ACK 100 of 102 turns from one OpenCode SQLite message -> edit an
// earlier tool output via native SQLite `part` -> revoke -> readmit -> MUST
// emit the revised row (`revised-first-result`) instead of suppressing it under
// a stale SplitRecordCheckpoint!
func TestR3SplitSQLiteRowRevision(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	worktree := filepath.Join(root, "repo")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "opencode-split-rev.db")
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

	t0 := time.Date(2026, 6, 15, 16, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO session (id, directory, title, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
		"oc-split-rev", worktree, "Split Revision", t0, t0,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		"m-split", "oc-split-rev", t0, t0, `{"role":"assistant"}`,
	); err != nil {
		t.Fatal(err)
	}
	// Insert 51 tool parts (51 tool_call + 51 tool_result = 102 turns from ONE
	// logical SQLite message row, splitting across batch 1 (100) + batch 2 (2)).
	for i := range 51 {
		pid := fmt.Sprintf("p-%03d", i)
		output := fmt.Sprintf("part-result-%03d", i)
		if i == 0 {
			output = "original-first-result"
		}
		pdata := fmt.Sprintf(
			`{"type":"tool","id":"call-%03d","name":"read","state":{"status":"completed","input":{"path":"README.md"},"output":%q}}`,
			i, output,
		)
		if _, err := db.ExecContext(ctx,
			`INSERT INTO part (id, session_id, message_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?)`,
			pid, "oc-split-rev", "m-split", t0, t0, pdata,
		); err != nil {
			t.Fatal(err)
		}
	}

	store := collector.NewMemoryCursorStore()
	authorized := true
	currentAuth := collector.Authorization{
		Origin:          collector.OriginSymmetryRun,
		RepositorySlug:  "team/repo",
		RunID:           "run-split-1",
		WorktreeRoot:    worktree,
		AuthFingerprint: strings.Repeat("1", 64),
	}
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		if !authorized {
			return collector.Authorization{}, false, nil
		}
		return currentAuth, true, nil
	})

	var allAcked []collector.CollectedTurn
	failBatch2 := true
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		if failBatch2 && b.FirstTurnSeq == 101 {
			failBatch2 = false
			return errors.New("transient failure on batch 2")
		}
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		allAcked = append(allAcked, dec.Turns...)
		return nil
	})

	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{OpenCode{}},
		Roots:     []string{root},
		Authority: auth,
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sync 1: ACK batch 1 (100 of 102 turns), fail batch 2 transiently.
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected Sync 1 to fail on batch 2")
	}
	if len(allAcked) != 100 {
		t.Fatalf("expected 100 acked turns after Sync 1, got %d", len(allAcked))
	}

	// Edit the earlier tool output via native SQLite `part` (updating p-000).
	if _, err := db.ExecContext(ctx,
		`UPDATE part SET time_updated = ?, data = ? WHERE id = 'p-000'`,
		t0+2000, `{"type":"tool","id":"call-000","name":"read","state":{"status":"completed","input":{"path":"README.md"},"output":"revised-first-result"}}`,
	); err != nil {
		t.Fatal(err)
	}

	// Revoke staged binding -> Sync 2 reconciles partial ACK with SplitRecordCheckpoint
	// bound to the OLD row digest.
	authorized = false
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 2 (revocation) failed: %v", err)
	}

	// Readmit under a new binding -> because the SQLite row digest changed,
	// SplitRecordCheckpoint MUST NOT skip the revised turn!
	authorized = true
	currentAuth.RunID = "run-split-2"
	currentAuth.AuthFingerprint = strings.Repeat("2", 64)
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 3 (readmission) failed: %v", err)
	}

	foundRevised := false
	for _, turn := range allAcked[100:] {
		if strings.Contains(turn.ContentText, "revised-first-result") {
			foundRevised = true
			break
		}
	}
	if !foundRevised {
		t.Fatalf("readmission suppressed revised SQLite row turn 'revised-first-result'; post-readmission count=%d", len(allAcked)-100)
	}
}

// P2-3: When Codex EOF flush discovers a transient failure reconstructing a
// carried-over current-turn deferred event on page 2, Codex MUST fence BEFORE
// emitting newer same-turn canonical drafts or advancing lastOffset — and after
// recovery MUST emit older-deferred FIRST with the lower turn_seq, followed by
// newer-canonical!
func TestR3CodexEOFFence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r3-eof-fence.jsonl")
	lines := make([]string, 0, 2052)
	lines = append(lines,
		`{"timestamp":"2026-09-07T17:00:00Z","type":"session_meta","payload":{"id":"codex-r3-eof"}}`,
		`{"timestamp":"2026-09-07T17:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T17:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (end of page 1): current-turn deferred event_msg in turn t1.
	lines = append(lines,
		`{"timestamp":"2026-09-07T17:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"older-deferred"}}`,
	)
	// Page 2 (still same turn t1, ends at EOF): a newer canonical response_item.
	lines = append(lines,
		`{"timestamp":"2026-09-07T17:00:03Z","type":"response_item","payload":{"type":"message","id":"msg-newer","role":"assistant","content":[{"type":"output_text","text":"newer-canonical"}]}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r3-eof")

	// Page 1: buffers older-deferred in continuation.
	p1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{SourceID: ref.SourceID})
	if !p1.More || len(p1.Turns) != 0 {
		t.Fatalf("page 1 = more:%v turns:%d", p1.More, len(p1.Turns))
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, p1)

	// Page 2 with transient I/O failure reconstructing older-deferred at EOF:
	// MUST emit 0 turns and hold NextOffset at cur1.CommittedOffset!
	origReadFn := readCodexRecordAtFn
	t.Cleanup(func() { readCodexRecordAtFn = origReadFn })
	readCodexRecordAtFn = func(string, int64, string) ([]byte, error) {
		return nil, errors.New("transient EIO at EOF flush")
	}

	p2 := parseProvider(t, Codex{}, ref, cur1)
	if len(p2.Turns) != 0 {
		t.Fatalf("EOF transient failure emitted newer-canonical ahead of older-deferred: %+v", p2.Turns)
	}
	if p2.NextOffset != cur1.CommittedOffset {
		t.Fatalf("EOF transient failure advanced offset from %d to %d", cur1.CommittedOffset, p2.NextOffset)
	}
	cur2 := advanceCursor(ref, cur1, p2)

	// Restore I/O -> older-deferred MUST emit FIRST (turn_seq 1), then newer-canonical (turn_seq 2)!
	readCodexRecordAtFn = origReadFn
	p3 := parseProvider(t, Codex{}, ref, cur2)
	if len(p3.Turns) != 2 {
		t.Fatalf("recovered poll expected 2 turns, got %d: %+v", len(p3.Turns), p3.Turns)
	}
	if p3.Turns[0].Content != "older-deferred" || p3.Turns[1].Content != "newer-canonical" {
		t.Fatalf("ordering violated after EOF recovery: [0]=%q [1]=%q", p3.Turns[0].Content, p3.Turns[1].Content)
	}
	turns, _, err := collector.BuildTurns(ref, cur2, p3, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].TurnSeq != 1 || turns[1].TurnSeq != 2 ||
		turns[0].ContentText != "older-deferred" || turns[1].ContentText != "newer-canonical" {
		t.Fatalf("turn_seq ordering violated: %+v", turns)
	}
}

type uploaderFunc func(context.Context, collector.EncodedBatch) error

func (f uploaderFunc) Upload(ctx context.Context, batch collector.EncodedBatch) error {
	return f(ctx, batch)
}
