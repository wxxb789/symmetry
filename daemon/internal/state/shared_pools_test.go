package state_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// The collector shares the state pools: its saves and the outbox writes contend
// for the same database and must all commit.
func TestCollectorSavesShareTheStatePools(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	write, read := store.Pools()
	cursors, err := collector.OpenCursorStore(collector.Pools{Write: write, Read: read, Path: store.Path()})
	must(t, err)

	const sources = 8
	errs := make([]error, 2*sources)
	var group sync.WaitGroup
	for i := range sources {
		group.Go(func() {
			errs[i] = cursors.Save(ctx, collector.SourceCursor{SourceID: fmt.Sprintf("source-%d", i)}, 0, nil)
		})
		group.Go(func() { errs[sources+i] = store.EnqueuePreScrubbedOutbox(ctx, effect(fmt.Sprintf("e%d", i))) })
	}
	group.Wait()

	must(t, errors.Join(errs...))
	for i := range sources {
		if _, found, err := cursors.Load(ctx, fmt.Sprintf("source-%d", i)); err != nil || !found {
			t.Fatalf("source %d: found=%v err=%v", i, found, err)
		}
	}
}
