package state_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func effect(id string) state.OutboxItem {
	return state.OutboxItem{ID: id, Kind: "terminal", Payload: []byte(`{"id":"` + id + `"}`)}
}

func TestOutboxRowIdentityIsImmutableAndAckIsIdempotent(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	must(t, store.EnqueuePreScrubbedOutbox(ctx, effect("e1")))
	must(t, store.EnqueuePreScrubbedOutbox(ctx, effect("e1")))

	otherKind, otherPayload := effect("e1"), effect("e1")
	otherKind.Kind, otherPayload.Payload = "stop_proof", []byte(`{}`)
	for name, item := range map[string]state.OutboxItem{"kind": otherKind, "payload": otherPayload} {
		if err := store.EnqueuePreScrubbedOutbox(ctx, item); !errors.Is(err, state.ErrOutboxConflict) {
			t.Fatalf("reused id with another %s: err = %v, want ErrOutboxConflict", name, err)
		}
	}
	// A conflicting half rolls the whole pair back.
	if err := store.EnqueuePreScrubbedOutboxPair(ctx, effect("e2"), otherKind); !errors.Is(err, state.ErrOutboxConflict) {
		t.Fatalf("conflicting pair: err = %v", err)
	}
	if got := pendingIDs(t, store); !slices.Equal(got, []string{"e1"}) {
		t.Fatalf("pending = %v", got)
	}

	must(t, store.AckOutbox(ctx, "e1"))
	must(t, store.AckOutbox(ctx, "e1"))
	count, err := store.PendingOutboxCount(ctx)
	must(t, err)
	if count != 0 {
		t.Fatalf("pending count after ack = %d", count)
	}
}

func TestOutboxSequenceSurvivesReopenAndIsNeverReused(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	store := statetest.OpenAt(t, path)
	for _, id := range []string{"z", "a", "m"} {
		must(t, store.EnqueuePreScrubbedOutbox(ctx, effect(id)))
	}
	before, err := store.PendingOutboxAfter(ctx, 0, 10)
	must(t, err)
	// Delete the newest row: a plain rowid would hand its number out again.
	write, _ := store.Pools()
	_, err = write.ExecContext(ctx, `DELETE FROM outbox WHERE id = 'm'`)
	must(t, err)
	must(t, store.Close())

	reopened := statetest.OpenAt(t, path)
	must(t, reopened.EnqueuePreScrubbedOutbox(ctx, effect("n")))
	after, err := reopened.PendingOutboxAfter(ctx, 0, 10)
	must(t, err)

	if got := pendingIDs(t, reopened); !slices.Equal(got, []string{"z", "a", "n"}) {
		t.Fatalf("order = %v", got)
	}
	if after[0].Seq != before[0].Seq || after[1].Seq != before[1].Seq || after[2].Seq <= before[2].Seq {
		t.Fatalf("sequence moved or was reused: before %+v after %+v", before, after)
	}
	rest, err := reopened.PendingOutboxAfter(ctx, after[0].Seq, 1)
	must(t, err)
	if len(rest) != 1 || rest[0].ID != "a" {
		t.Fatalf("page after first row = %+v", rest)
	}
}

func TestOutboxInsertsFailClosedWithoutAScrubber(t *testing.T) {
	t.Parallel()
	inserts := map[string]func(*state.Store) error{
		"single": func(s *state.Store) error { return s.EnqueuePreScrubbedOutbox(ctx, effect("e1")) },
		"pair":   func(s *state.Store) error { return s.EnqueuePreScrubbedOutboxPair(ctx, effect("e1"), effect("e2")) },
		"turn fallback": func(s *state.Store) error {
			return s.ReplaceTurnOutbox(ctx, "refused", effect("e1"))
		},
	}
	for name, insert := range inserts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := statetest.Open(t)
			store.SetOutboxScrubber(nil)

			if err := insert(store); !errors.Is(err, state.ErrOutboxScrubberRequired) {
				t.Fatalf("err = %v, want ErrOutboxScrubberRequired", err)
			}
			if got := pendingIDs(t, store); len(got) != 0 {
				t.Fatalf("rows written without a scrubber: %v", got)
			}
		})
	}
}

func TestConcurrentEnqueuesAllPersist(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	const writers = 16
	errs := make([]error, writers)
	var group sync.WaitGroup
	for i := range writers {
		group.Go(func() { errs[i] = store.EnqueuePreScrubbedOutbox(ctx, effect(fmt.Sprintf("e%d", i))) })
	}
	group.Wait()

	must(t, errors.Join(errs...))
	if got := len(pendingIDs(t, store)); got != writers {
		t.Fatalf("persisted %d of %d rows", got, writers)
	}
}
