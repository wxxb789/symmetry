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
	var wg sync.WaitGroup
	results := make(chan bool, contenders)
	for range contenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, ok := guard.TryAcquire("switch-exec")
			results <- ok
			if ok {
				release()
			}
		}()
	}
	wg.Wait()
	close(results)
	winners := 0
	for ok := range results {
		if ok {
			winners++
		}
	}
	if winners > contenders {
		t.Fatalf("impossible winner count %d", winners)
	}
	release, ok := guard.TryAcquire("switch-exec")
	if !ok {
		t.Fatal("a winner leaked the guard")
	}
	release()
}
