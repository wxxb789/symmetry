// Package proc terminates supervised process trees and proves they are gone.
package proc

import (
	"context"
	"errors"
	"time"
)

// ErrUnmanagedProcess reports a root that was not started through StartTree, so its
// descendants cannot be proven terminated. The caller must keep the physical writer fenced.
var ErrUnmanagedProcess = errors.New("process was not started with StartTree; descendants cannot be proven stopped")

// ErrTreeStillRunning reports that the whole tree did not disappear within the grace period.
var ErrTreeStillRunning = errors.New("process tree is still running")

// Spec is the minimal supervised process description.
type Spec struct {
	Path string
	Args []string
	Dir  string
}

// pollInterval is the bounded wait granularity used while proving tree disappearance.
const pollInterval = 50 * time.Millisecond

func waitUntilGone(ctx context.Context, gone func() bool, limit time.Duration) error {
	if gone() {
		return nil
	}

	deadline := time.Now().Add(limit)
	for {
		if gone() {
			return nil
		}
		if !time.Now().Before(deadline) {
			return ErrTreeStillRunning
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
