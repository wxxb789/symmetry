package scrubber_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

// Not parallel: it compares timings, so it runs before the parallel tests.
func TestLargeChunkIntoAWithheldSpanCostsLinearTime(t *testing.T) {
	fastest := func(size int) time.Duration {
		chunk := []byte(strings.Repeat("b", size))
		best := time.Duration(math.MaxInt64)
		for range 3 {
			stream := scrubber.NewStreamScrubber(nil)
			stream.Feed([]byte("https://user:" + overflow))
			start := time.Now()
			out, _ := stream.Feed(chunk)
			best = min(best, time.Since(start))
			if len(out) != 0 {
				t.Fatalf("withheld span emitted %d bytes", len(out))
			}
		}
		return best
	}
	const small, growth = 32 << 10, 16
	base := max(fastest(small), time.Millisecond)
	// Linear work grows about 16x, per-byte compaction about 256x.
	if large := fastest(growth * small); large > 6*growth*base {
		t.Fatalf("%dx the input cost %v against %v", growth, large, base)
	}
}
