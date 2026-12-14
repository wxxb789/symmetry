package inproc

import (
	"sync"
	"testing"
)

func TestTryAcquireIsExclusiveAndReleaseIsIdempotent(t *testing.T) {
	guard := NewGuard()
	release, ok := guard.TryAcquire("merge-apply:proposal-1")
	if !ok {
		t.Fatal("first acquisition was refused")
	}
	if _, second := guard.TryAcquire("merge-apply:proposal-1"); second {
		t.Fatal("second acquisition of the same key succeeded")
	}
	other, ok := guard.TryAcquire("merge-apply:proposal-2")
	if !ok {
		t.Fatal("an independent key was refused")
	}
	other()
	release()
	release()
	again, ok := guard.TryAcquire("merge-apply:proposal-1")
	if !ok {
		t.Fatal("key stayed locked after release")
	}
	again()
}

func TestConcurrentWinnersAreExactlyOne(t *testing.T) {
	guard := NewGuard()
	const contenders = 32
	gate := make(chan struct{})
	hold := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan bool, contenders)
	for range contenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			release, ok := guard.TryAcquire("switch-exec")
			results <- ok
			if ok {
				<-hold
				release()
			}
		}()
	}
	close(gate)
	winners := 0
	for range contenders {
		if <-results {
			winners++
		}
	}
	close(hold)
	wg.Wait()
	close(results)
	if winners != 1 {
		t.Fatalf("winner count = %d, want 1", winners)
	}
	release, ok := guard.TryAcquire("switch-exec")
	if !ok {
		t.Fatal("a winner leaked the guard")
	}
	release()
}
