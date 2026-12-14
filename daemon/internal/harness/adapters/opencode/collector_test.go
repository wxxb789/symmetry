package opencode

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

func TestR2_P1_1_OpenCodeSQLiteSingleReadOnlyTransactionSnapshot(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	worktree := filepath.Join(root, "enrolled-repo")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "opencode-wal.db")
	rwDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rwDB.Close()

	if _, err := rwDB.ExecContext(ctx, `
PRAGMA journal_mode = WAL;
CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER, time_updated INTEGER, data TEXT NOT NULL);
`); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := rwDB.ExecContext(ctx,
		`INSERT INTO session (id, directory, title, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
		"oc-wal-1", worktree, "Enrolled", t0, t0,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := rwDB.ExecContext(ctx,
		`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		"m-before", "oc-wal-1", t0, t0, `{"role":"user","text":"authorized-before-rebind"}`,
	); err != nil {
		t.Fatal(err)
	}

	refs, err := Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	ref := refs[0]

	// Inside the hook right after the session CWD check succeeds (while the
	// read-only tx is still open), commit a concurrent session rebind to an
	// unenrolled directory PLUS a secret message via rwDB.
	delta, err := parseSQLiteWithHook(ctx, ref, collector.SourceCursor{SourceID: ref.SourceID}, func(ctx context.Context) error {
		if _, werr := rwDB.ExecContext(ctx, `UPDATE session SET directory = '/personal/unenrolled' WHERE id = 'oc-wal-1'`); werr != nil {
			return werr
		}
		_, werr := rwDB.ExecContext(ctx,
			`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
			"m-secret", "oc-wal-1", t0+1000, t0+1000, `{"role":"user","text":"secret-after-rebind"}`,
		)
		return werr
	})
	if err != nil {
		t.Fatalf("parseSQLiteWithHook failed: %v", err)
	}
	// Because the read-only tx pinned the snapshot BEFORE the concurrent commit,
	// ONLY m-before is visible — m-secret from the rebound session MUST NOT leak!
	if len(delta.Turns) != 1 || delta.Turns[0].Content != "authorized-before-rebind" {
		t.Fatalf("snapshot isolation violated; turns = %+v", delta.Turns)
	}

	// And the very next parse sees the committed session rebind and aborts with
	// ErrSourceIdentityMismatch!
	if _, err := Collector().ParseIncremental(ctx, ref, collector.SourceCursor{SourceID: ref.SourceID}, nil); !errors.Is(err, collector.ErrSourceIdentityMismatch) {
		t.Fatalf("expected ErrSourceIdentityMismatch after committed session rebind, got %v", err)
	}
}

// P1-5: Modifying ONLY a native `part` row whose parent message's own
// updated_at is older than the watermark-overlap window MUST still be detected
// and emitted because SQL filters & orders on effective timestamp
// max(message.updated_at, max(part.updated_at)).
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

	snap, err := openSQLiteSnapshot(ctx, dbA)
	if err != nil {
		t.Fatalf("openSQLiteSnapshot(dbA) failed: %v", err)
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
