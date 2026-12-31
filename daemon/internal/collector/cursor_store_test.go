package collector

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func at(sourceID string, offset int64) SourceCursor {
	return SourceCursor{SourceID: sourceID, IncarnationState: IncarnationState{IncarnationSeq: 1, CommittedOffset: offset}}
}

func twoBatchStage(sourceID string) OutboxStage {
	return OutboxStage{
		SourceID: sourceID, StageID: "stage-" + sourceID, Cursor: at(sourceID, 200),
		Batches: []EncodedBatch{{BatchID: "b1", LastTurnSeq: 1}, {BatchID: "b2", LastTurnSeq: 2}},
	}
}

func staged(t *testing.T, store CursorStore, sourceID string) OutboxStage {
	t.Helper()
	stage := twoBatchStage(sourceID)
	if err := store.StageOutbox(context.Background(), stage, 0, nil); err != nil {
		t.Fatal(err)
	}
	return stage
}

func TestCursorStoreRejectsStaleAndStagedWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newCursorStore(t)
	if err := store.Save(ctx, at("saved", 10), 0, nil); err != nil {
		t.Fatal(err)
	}
	staged(t, store, "pending")

	for _, tc := range []struct {
		name  string
		write func() error
		want  error
	}{
		{"save at a stale revision", func() error { return store.Save(ctx, at("saved", 99), 0, nil) }, ErrCursorConflict},
		{"stage at a stale revision", func() error { return store.StageOutbox(ctx, twoBatchStage("saved"), 0, nil) }, ErrCursorConflict},
		{"save while staged", func() error { return store.Save(ctx, at("pending", 99), 0, nil) }, ErrOutboxStagePending},
		{"second stage for the reserved revision", func() error {
			second := twoBatchStage("pending")
			second.StageID = "other"
			return store.StageOutbox(ctx, second, 0, nil)
		}, ErrOutboxStagePending},
	} {
		if err := tc.write(); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if cursor, _, _ := store.Load(ctx, "saved"); cursor.CommittedOffset != 10 || cursor.Revision != 1 {
		t.Fatalf("saved cursor changed: %+v", cursor)
	}
	if _, ok, _ := store.LoadOutbox(ctx, "saved"); ok {
		t.Fatal("a refused stage was persisted")
	}
	if _, ok, _ := store.Load(ctx, "pending"); ok {
		t.Fatal("a refused save created a cursor")
	}
	if stage, _, _ := store.LoadOutbox(ctx, "pending"); stage.StageID != "stage-pending" {
		t.Fatalf("pending stage replaced: %+v", stage)
	}
}

func TestStageMutationsRequireTheirStageID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newCursorStore(t)
	before := staged(t, store, "s")
	mutations := map[string]func(stageID string) error{
		"mark in flight":  func(id string) error { return store.MarkOutboxInFlight(ctx, "s", id, OutboxInFlight{BatchID: "b1"}) },
		"clear in flight": func(id string) error { return store.ClearOutboxInFlight(ctx, "s", id) },
		"advance":         func(id string) error { return store.AdvanceOutbox(ctx, "s", id, 1) },
		"block":           func(id string) error { return store.MarkOutboxBlocked(ctx, "s", id, OutboxBlock{Kind: "x"}) },
		"unblock":         func(id string) error { return store.ClearOutboxBlock(ctx, "s", id) },
		"settle": func(id string) error {
			stage := before
			stage.StageID = id
			return store.SettleOutbox(ctx, stage)
		},
		"discard":          func(id string) error { return store.DiscardOutbox(ctx, "s", id, nil) },
		"discard if acked": func(id string) error { return store.DiscardOutboxIfAcked(ctx, "s", id, 0, nil) },
	}
	for name, mutate := range mutations {
		for _, id := range []string{"", "wrong"} {
			if err := mutate(id); !errors.Is(err, ErrOutboxStageMismatch) {
				t.Errorf("%s with stage id %q: %v", name, id, err)
			}
		}
	}
	after, ok, err := store.LoadOutbox(ctx, "s")
	if err != nil || !ok || after.Acked != 0 || after.InFlightBatch != nil || after.Blocked != nil {
		t.Fatalf("stage changed: %+v %v %v", after, ok, err)
	}
	if err := store.DiscardOutbox(ctx, "no-stage", "anything", nil); err != nil {
		t.Fatalf("discarding a source without a stage: %v", err)
	}
}

func TestOutboxProgressAndSettlementSurviveReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	state := statetest.Open(t)
	path := state.Path()
	open := func() *SQLiteCursorStore {
		write, read := state.Pools()
		store, err := OpenCursorStore(Pools{Write: write, Read: read, Path: path})
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	reopen := func() *SQLiteCursorStore {
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}
		state = statetest.OpenAt(t, path)
		return open()
	}

	store := open()
	if err := store.Save(ctx, at("s", 100), 0, nil); err != nil {
		t.Fatal(err)
	}
	stage := twoBatchStage("s")
	if err := store.StageOutbox(ctx, stage, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkOutboxInFlight(ctx, "s", stage.StageID, OutboxInFlight{BatchID: "b1"}); err != nil {
		t.Fatal(err)
	}
	if err := store.AdvanceOutbox(ctx, "s", stage.StageID, 1); err != nil {
		t.Fatal(err)
	}
	if advanced, _, _ := store.LoadOutbox(ctx, "s"); advanced.InFlightBatch != nil {
		t.Fatal("advancing kept the in-flight marker")
	}
	if err := store.MarkOutboxInFlight(ctx, "s", stage.StageID, OutboxInFlight{BatchIndex: 1, BatchID: "b2"}); err != nil {
		t.Fatal(err)
	}

	store = reopen()
	got, ok, err := store.LoadOutbox(ctx, "s")
	if err != nil || !ok || got.Acked != 1 || got.Revision != 1 || len(got.Batches) != 2 ||
		got.InFlightBatch == nil || got.InFlightBatch.BatchID != "b2" {
		t.Fatalf("reopened stage: %+v %v %v", got, ok, err)
	}
	if cursor, _, _ := store.Load(ctx, "s"); cursor.CommittedOffset != 100 || cursor.Revision != 1 {
		t.Fatalf("cursor moved before settlement: %+v", cursor)
	}
	if err := store.SettleOutbox(ctx, got); err != nil {
		t.Fatal(err)
	}

	store = reopen()
	if _, ok, _ := store.LoadOutbox(ctx, "s"); ok {
		t.Fatal("settled stage still present")
	}
	if cursor, _, _ := store.Load(ctx, "s"); cursor.CommittedOffset != 200 || cursor.Revision != 2 {
		t.Fatalf("settled cursor: %+v", cursor)
	}
}

func TestDiscardCommitsReconciledCursorAndRefusesStaleSnapshots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newCursorStore(t)

	reconciled := at("s", 150)
	stage := staged(t, store, "s")
	if err := store.AdvanceOutbox(ctx, "s", stage.StageID, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.DiscardOutboxIfAcked(ctx, "s", stage.StageID, 0, &reconciled); !errors.Is(err, ErrOutboxStageMismatch) {
		t.Fatalf("discard from a stale Acked count: %v", err)
	}
	if err := store.MarkOutboxInFlight(ctx, "s", stage.StageID, OutboxInFlight{BatchID: "b2"}); err != nil {
		t.Fatal(err)
	}
	if err := store.DiscardOutboxIfAcked(ctx, "s", stage.StageID, 1, &reconciled); !errors.Is(err, ErrOutboxStageMismatch) {
		t.Fatalf("discard with an unresolved upload: %v", err)
	}
	if _, ok, _ := store.Load(ctx, "s"); ok {
		t.Fatal("a refused discard committed the cursor")
	}
	if err := store.ClearOutboxInFlight(ctx, "s", stage.StageID); err != nil {
		t.Fatal(err)
	}
	if err := store.DiscardOutboxIfAcked(ctx, "s", stage.StageID, 1, &reconciled); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.LoadOutbox(ctx, "s"); ok {
		t.Fatal("discarded stage still present")
	}
	if cursor, _, _ := store.Load(ctx, "s"); cursor.CommittedOffset != 150 || cursor.Revision != 1 {
		t.Fatalf("reconciled cursor: %+v", cursor)
	}
}

func TestCheckpointNeverBlocksReadersOrWriters(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store := newCursorStore(t)
	if err := store.Save(ctx, at("s", 1), 0, nil); err != nil {
		t.Fatal(err)
	}
	reader, err := store.readDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var n int
	if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM collector_cursors").Scan(&n); err != nil {
		t.Fatal(err)
	}

	writes := make(chan error, 1)
	go func() {
		var errs []error
		for i := range 10 {
			errs = append(errs, store.Save(ctx, at("w"+itoa(i), 1), 0, nil))
		}
		writes <- errors.Join(errs...)
	}()
	for range 10 {
		if _, err := store.Checkpoint(ctx); err != nil {
			t.Fatalf("checkpoint under a pinned reader: %v", err)
		}
	}
	if err := <-writes; err != nil {
		t.Fatalf("writes during checkpoints: %v", err)
	}
	if info, err := os.Stat(store.Path() + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("the WAL was truncated by a collector checkpoint: %v", err)
	}
	// The shared pools stay open and the pinned snapshot stays readable.
	if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM collector_cursors").Scan(&n); err != nil || n != 1 {
		t.Fatalf("pinned reader: n=%d err=%v", n, err)
	}
}
