//go:build unix

package harnesssync

import (
	"syscall"
	"testing"
)

// A FIFO is neither a link nor a directory, and opening one without a writer
// blocks, which stalled the heartbeat that runs drift detection.
func TestFIFOsInsideManagedTreesAreRefused(t *testing.T) {
	t.Parallel()
	assertEntryRefused(t, func(t *testing.T, path string) {
		if err := syscall.Mkfifo(path, 0o644); err != nil {
			t.Fatal(err)
		}
	})
}
