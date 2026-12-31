package proc_test

import (
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

// A tree must inherit only its own stdio. A handle leaked into a sibling keeps
// the other tree's stream open after that tree is gone.
func TestConcurrentlyStartedTreesDoNotHoldEachOthersStreams(t *testing.T) {
	t.Parallel()
	const trees = 8
	var started sync.WaitGroup
	gone := make([]<-chan struct{}, trees)
	for index := range trees {
		started.Go(func() {
			// Every other tree outlives its neighbours.
			_, exited := startFamily(t, childproc.Script{Stdout: "ready\n", Hang: index%2 == 0})
			if index%2 != 0 {
				gone[index] = exited
			}
		})
	}
	started.Wait()
	for _, exited := range gone {
		if exited != nil {
			requireGone(t, exited)
		}
	}
}
