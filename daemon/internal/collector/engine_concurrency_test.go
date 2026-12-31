package collector

import (
	"context"
	"errors"
	"testing"
)

// gate blocks every upload until released and announces the first one.
type gate struct{ entered, release chan struct{} }

func newGate(r *rig) gate {
	g := gate{entered: make(chan struct{}), release: make(chan struct{})}
	r.uploader.fail = func(n int, _ EncodedBatch) error {
		if n == 1 {
			close(g.entered)
		}
		<-g.release
		return nil
	}
	return g
}

func background(run func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- run() }()
	return done
}

func TestConcurrentSyncsAreSerializedAndCancellableWhileWaiting(t *testing.T) {
	t.Parallel()
	r := newRig(t, newSource(t, "s", user("one")))
	g := newGate(r)
	engine := r.engine()
	ctx := context.Background()
	first := background(func() error { return engine.Sync(ctx) })
	<-g.entered

	cancelled, cancel := context.WithCancel(ctx)
	waiting := background(func() error { return engine.Sync(cancelled) })
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: %v", err)
	}

	second := background(func() error { return engine.Sync(ctx) })
	close(g.release)
	if err := errors.Join(<-first, <-second); err != nil {
		t.Fatal(err)
	}
	if n := r.uploader.attemptCount(); n != 1 {
		t.Fatalf("uploads = %d, want 1", n)
	}
}

func TestSyncStopsBetweenSourcesWhenCancelled(t *testing.T) {
	t.Parallel()
	r := newRig(t, newSource(t, "a", user("one")), newSource(t, "b", user("two")))
	ctx, cancel := context.WithCancel(context.Background())
	r.uploader.fail = func(int, EncodedBatch) error { cancel(); return nil }
	if err := r.engine().Sync(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync: %v", err)
	}
	if parsed := r.provider.parsedSources(); len(parsed) != 1 {
		t.Fatalf("parsed after cancellation: %v", parsed)
	}
}

func TestInFlightUploadIsNeitherDisturbedNorBlocksDiscovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	slow := newSource(t, "a", user("slow"))
	r := newRig(t, slow)
	g := newGate(r)
	engine := r.engine()
	if err := engine.DiscoverAndStage(ctx); err != nil {
		t.Fatal(err)
	}
	upload := background(func() error { return engine.UploadPending(ctx) })
	<-g.entered
	before, _ := r.stage(slow.SourceID)

	// Discovery keeps staging other sources, and leaves the held one alone
	// even though its binding has meanwhile been revoked.
	other := newSource(t, "b", user("fresh"))
	r.provider.add(other)
	r.auth.revoke()
	if err := engine.DiscoverAndStage(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.stage(other.SourceID); !ok {
		t.Fatal("other source was not staged while an upload was stalled")
	}
	after, ok := r.stage(slow.SourceID)
	if !ok || after.StageID != before.StageID || after.Blocked != nil {
		t.Fatalf("in-flight stage disturbed: %+v", after)
	}
	close(g.release)
	if err := <-upload; err != nil {
		t.Fatal(err)
	}
	if cursor, ok := r.cursor(slow.SourceID); !ok || cursor.LastTurnSeq != 1 {
		t.Fatalf("in-flight stage did not settle: %+v", cursor)
	}
}
