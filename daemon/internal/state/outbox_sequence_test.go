package state

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
)

func TestOutboxSequenceMigrationPreservesReceiptsAndOrder(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	legacy, err := sql.Open("sqlite", sqlitecfg.DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	if _, err := legacy.ExecContext(ctx, `
CREATE TABLE outbox (
  id TEXT PRIMARY KEY, kind TEXT NOT NULL, payload BLOB NOT NULL,
  created_at TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, acked_at TEXT
);
INSERT INTO outbox (id, kind, payload, created_at, attempts, acked_at) VALUES
  ('z-last', 'terminal_transition:run:late',  x'7b7d', '2026-01-01T00:00:00Z', 3, NULL),
  ('z-acked', 'external_effect:archived',    x'0001', '2025-12-31T00:00:00Z', 4, '2026-01-01T00:01:00Z'),
  ('b-first', 'terminal_transition:run:early', x'00ff', '2026-01-01T00:00:00Z', 2, NULL),
  ('k-unrelated', 'external_effect:pending', x'7b7d', '2026-01-01T00:00:00Z', 0, NULL);
`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	open := func() *Store {
		t.Helper()
		store, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.SetOutboxScrubber(func(payload []byte) ([]byte, error) { return payload, nil })
		return store
	}
	checkMigration := func(store *Store) int64 {
		t.Helper()
		first, err := store.PendingOutboxAfter(ctx, 0, 1)
		if err != nil || len(first) != 1 || first[0].ID != "b-first" || first[0].Kind != "terminal_transition:run:early" ||
			!bytes.Equal(first[0].Payload, []byte{0, 255}) || first[0].CreatedAt.Format(time.RFC3339Nano) != "2026-01-01T00:00:00Z" || first[0].Attempts != 2 {
			t.Fatalf("first retained pending receipt changed: %+v err=%v", first, err)
		}
		last, err := store.PendingOutboxByKindPrefixAfter(ctx, "terminal_transition:", first[0].Seq, 1)
		if err != nil || len(last) != 1 || last[0].ID != "z-last" || last[0].Kind != "terminal_transition:run:late" ||
			!bytes.Equal(last[0].Payload, []byte("{}")) || !last[0].CreatedAt.Equal(first[0].CreatedAt) || last[0].Attempts != 3 {
			t.Fatalf("last retained pending receipt changed or was skipped by kind/sequence cursor: %+v err=%v", last, err)
		}
		var kind, created, acked string
		var payload []byte
		var attempts int
		err = store.readDB.QueryRowContext(ctx, `SELECT kind, payload, created_at, attempts, acked_at FROM outbox WHERE id = 'z-acked'`).
			Scan(&kind, &payload, &created, &attempts, &acked)
		if err != nil || kind != "external_effect:archived" || !bytes.Equal(payload, []byte{0, 1}) ||
			created != "2025-12-31T00:00:00Z" || attempts != 4 || acked != "2026-01-01T00:01:00Z" {
			t.Fatalf("acknowledged receipt changed: kind=%s payload=%x created=%s attempts=%d acked=%s err=%v", kind, payload, created, attempts, acked, err)
		}
		return last[0].Seq
	}

	store := open()
	last := checkMigration(store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	if reopened := checkMigration(store); reopened != last {
		t.Fatalf("last sequence changed on reopen: %d -> %d", last, reopened)
	}
	// Even when all old rows are gone, the next append must not reuse a sequence.
	if _, err := store.writeDB.ExecContext(ctx, `DELETE FROM outbox`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	if err := store.EnqueueOutbox(ctx, "a-new", "terminal_transition:run:new", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	next, err := store.PendingOutboxAfter(ctx, last, 1)
	if err != nil || len(next) != 1 || next[0].ID != "a-new" {
		t.Fatalf("empty outbox reused a purged sequence: previous=%d page=%+v err=%v", last, next, err)
	}
}
