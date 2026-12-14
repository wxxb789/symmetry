package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func testCursor(sourceID string, offset int64, seq int) SourceCursor {
	return SourceCursor{
		SourceID:        sourceID,
		IncarnationSeq:  1,
		CommittedOffset: offset,
		LastTurnSeq:     seq,
		PrefixSHA256:    "prefix",
		TailSHA256:      "tail",
		RowDigests:      map[string]RowDigest{"row": {Digest: "digest"}},
		Continuation:    json.RawMessage(`{"cursor":1}`),
	}
}

func TestSQLiteCursorStorePersistsCursorAndOutboxAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	ctx := context.Background()

	store, err := openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if err := store.Save(ctx, testCursor("source-a", 10, 2), 0, nil); err != nil {
		t.Fatalf("initial save: %v", err)
	}
	cursor, ok, err := store.Load(ctx, "source-a")
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if cursor.Revision != 1 || cursor.CommittedOffset != 10 || cursor.RowDigests["row"].Digest != "digest" {
		t.Fatalf("unexpected cursor after save: %+v", cursor)
	}

	if err := store.Save(ctx, testCursor("source-a", 20, 3), 0, nil); !errors.Is(err, ErrCursorConflict) {
		t.Fatalf("stale save must conflict, got %v", err)
	}

	next := testCursor("source-a", 20, 3)
	next.Revision = 2
	batches := []EncodedBatch{{BatchID: "batch-1", TurnCount: 1, FirstTurnSeq: 3, LastTurnSeq: 3,
		DecompressedBytes: 10, CompressedBytes: 5, Payload: []byte("payload")}}
	stage := OutboxStage{SourceID: "source-a", StageID: "stage-1", Cursor: next, Batches: batches}

	if err := store.StageOutbox(ctx, stage, 1, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if err := store.Save(ctx, next, 1, nil); !errors.Is(err, ErrOutboxStagePending) {
		t.Fatalf("save with pending stage must fail, got %v", err)
	}
	if err := store.AdvanceOutbox(ctx, "source-a", "stage-1", 1); err != nil {
		t.Fatalf("advance: %v", err)
	}
	pending, ok, err := store.LoadOutbox(ctx, "source-a")
	if err != nil || !ok || pending.Acked != 1 {
		t.Fatalf("load outbox: ok=%v err=%v stage=%+v", ok, err, pending)
	}
	if err := store.SettleOutbox(ctx, pending); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if _, ok, err := store.LoadOutbox(ctx, "source-a"); err != nil || ok {
		t.Fatalf("stage must be removed: ok=%v err=%v", ok, err)
	}

	if _, err := store.Checkpoint(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	cursor, ok, err = reopened.Load(ctx, "source-a")
	if err != nil || !ok {
		t.Fatalf("reload: ok=%v err=%v", ok, err)
	}
	if cursor.Revision != 2 || cursor.CommittedOffset != 20 || cursor.LastTurnSeq != 3 {
		t.Fatalf("restart lost cursor: %+v", cursor)
	}

	wal, err := os.Stat(path + "-wal")
	if err == nil && wal.Size() > 0 {
		checkpointed, cpErr := reopened.Checkpoint(ctx)
		if cpErr != nil || !checkpointed {
			t.Fatalf("wal not truncated: size=%d checkpointed=%v err=%v", wal.Size(), checkpointed, cpErr)
		}
	}
}

func TestSQLiteDiscardOutboxReconcilesAcknowledgedPrefix(t *testing.T) {
	ctx := context.Background()
	store, err := openTestCursorStore(t, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer store.Close()

	if err := store.Save(ctx, testCursor("source-b", 5, 1), 0, nil); err != nil {
		t.Fatalf("save: %v", err)
	}
	next := testCursor("source-b", 50, 9)
	stage := OutboxStage{
		SourceID: "source-b",
		StageID:  "stage-b",
		Cursor:   next,
		Batches:  []EncodedBatch{{BatchID: "batch-b", TurnCount: 1, FirstTurnSeq: 2, LastTurnSeq: 9}},
	}
	if err := store.StageOutbox(ctx, stage, 1, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}

	reconciled := testCursor("source-b", 30, 4)
	if err := store.DiscardOutbox(ctx, "source-b", "stage-b", &reconciled); err != nil {
		t.Fatalf("discard: %v", err)
	}
	cursor, ok, err := store.Load(ctx, "source-b")
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if cursor.CommittedOffset != 30 || cursor.LastTurnSeq != 4 || cursor.Revision != 2 {
		t.Fatalf("reconciled cursor mismatch: %+v", cursor)
	}
	if _, pending, _ := store.LoadOutbox(ctx, "source-b"); pending {
		t.Fatal("stage must be discarded")
	}
}

func TestCollectorSQLitePragmasAndConcurrentWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	var busyTimeout, synchronous, foreignKeys int
	var journalMode string
	if err := store.writeDB.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d err=%v", busyTimeout, err)
	}
	if err := store.writeDB.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil || synchronous != 2 {
		t.Fatalf("synchronous = %d err=%v", synchronous, err)
	}
	if err := store.writeDB.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d err=%v", foreignKeys, err)
	}
	if err := store.writeDB.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil || journalMode != "wal" {
		t.Fatalf("journal_mode = %q err=%v", journalMode, err)
	}

	var wait sync.WaitGroup
	errs := make(chan error, 8)
	for worker := range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			sourceID := fmt.Sprintf("source-%d", worker)
			if err := store.Save(ctx, testCursor(sourceID, int64(worker+1), 1), 0, nil); err != nil {
				errs <- err
			}
		}()
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent save: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	for worker := range 8 {
		sourceID := fmt.Sprintf("source-%d", worker)
		cursor, ok, err := reopened.Load(context.Background(), sourceID)
		if err != nil || !ok || cursor.CommittedOffset != int64(worker+1) {
			t.Fatalf("%s cursor = %+v ok=%v err=%v", sourceID, cursor, ok, err)
		}
	}
}

// A collector lease on the resident state pools must never truncate the WAL or
// close the shared handles: the state owner alone truncates on shutdown, and an
// explicit checkpoint is PASSIVE so it cannot starve run stop-receipt writes.
func TestSharedCollectorStoreKeepsWalAndPoolsUnderReader(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	defer store.Close()
	write, read := store.Pools()
	shared, err := OpenCursorStore(Pools{Write: write, Read: read, Path: path})
	if err != nil {
		t.Fatalf("open shared collector store: %v", err)
	}
	if err := shared.Save(ctx, testCursor("source-shared", 1, 1), 0, nil); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Pin a read transaction so a TRUNCATE checkpoint would have to wait or
	// fail; a PASSIVE checkpoint still returns promptly.
	reader, err := read.Conn(ctx)
	if err != nil {
		t.Fatalf("read conn: %v", err)
	}
	defer reader.Close()
	rows, err := reader.QueryContext(ctx, `SELECT source_id FROM collector_cursors`)
	if err != nil {
		t.Fatalf("pin reader: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("pinned reader saw no rows: %v", rows.Err())
	}

	checkpointed, err := shared.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("shared checkpoint under a pinned reader: %v", err)
	}
	_ = checkpointed

	// Closing the lease leaves both shared pools usable and must not surface a
	// checkpoint failure from the pinned reader as a collector error.
	if err := shared.Close(); err != nil {
		t.Fatalf("shared close under a pinned reader: %v", err)
	}
	_ = rows.Close()
	_ = reader.Close()

	if _, err := write.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('shared-lease-probe', '1') ON CONFLICT (key) DO UPDATE SET value = '1'`); err != nil {
		t.Fatalf("shared pools were closed by the collector lease: %v", err)
	}
	probeRows, err := read.QueryContext(ctx, `SELECT source_id FROM collector_cursors`)
	if err != nil {
		t.Fatalf("shared read pool was closed by the collector lease: %v", err)
	}
	_ = probeRows.Close()
}

func TestSharedCheckpointSerializesWithConcurrentSaves(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	defer store.Close()
	write, read := store.Pools()
	shared, err := OpenCursorStore(Pools{Write: write, Read: read, Path: path})
	if err != nil {
		t.Fatalf("open shared collector store: %v", err)
	}
	defer shared.Close()

	var wait sync.WaitGroup
	errs := make(chan error, 64)
	for worker := range 16 {
		wait.Add(3)
		go func() {
			defer wait.Done()
			// Concurrent run stop-receipt writes use the same single-writer pool.
			if _, err := write.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, '1') ON CONFLICT (key) DO UPDATE SET value = '1'`, fmt.Sprintf("receipt-%d", worker)); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wait.Done()
			if _, err := shared.Checkpoint(ctx); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wait.Done()
			if err := shared.Save(ctx, testCursor(fmt.Sprintf("source-%d", worker), int64(worker+1), 1), 0, nil); err != nil {
				errs <- err
			}
		}()
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("shared checkpoint saturated the writer: %v", err)
	}
}
