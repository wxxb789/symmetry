package inproc_test

import (
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/inproc"
)

func TestGuardHoldsOneKeyExclusivelyUntilReleased(t *testing.T) {
	t.Parallel()
	guard := inproc.NewGuard()
	release, ok := guard.TryAcquire("a")
	if !ok {
		t.Fatal("first acquire refused")
	}
	if _, ok := guard.TryAcquire("a"); ok {
		t.Fatal("held key acquired again")
	}
	if _, ok := guard.TryAcquire("b"); !ok {
		t.Fatal("an unrelated key was refused")
	}
	release()
	if _, ok := guard.TryAcquire("a"); !ok {
		t.Fatal("released key refused")
	}
	// A second release of the old holder must not free the new one.
	release()
	if _, ok := guard.TryAcquire("a"); ok {
		t.Fatal("a repeated release freed another holder's key")
	}
}

func TestConcurrentAcquiresOfOneKeyHaveOneWinner(t *testing.T) {
	t.Parallel()
	guard := inproc.NewGuard()
	gate := make(chan struct{})
	winners := make(chan func(), 32)
	var wait sync.WaitGroup
	for range cap(winners) {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-gate
			if release, ok := guard.TryAcquire("key"); ok {
				winners <- release
			}
		}()
	}
	close(gate)
	wait.Wait()
	if len(winners) != 1 {
		t.Fatalf("%d winners, want 1", len(winners))
	}
	(<-winners)()
	if _, ok := guard.TryAcquire("key"); !ok {
		t.Fatal("key still held after the winner released it")
	}
}
