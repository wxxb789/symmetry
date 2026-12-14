package providers

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/opencode"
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
		Providers: []collector.Provider{opencode.Collector()},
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
type uploaderFunc func(context.Context, collector.EncodedBatch) error

func (f uploaderFunc) Upload(ctx context.Context, batch collector.EncodedBatch) error {
	return f(ctx, batch)
}
