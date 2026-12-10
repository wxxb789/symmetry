// Package proc terminates supervised process trees and proves they are gone.
package proc

import (
	"context"
	"errors"
	"os"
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
	// Env replaces the inherited environment when non-nil.
	Env []string
	// Stdin optionally provides an inheritable stdin pipe to the child process
	// (used for native prompt/steer control bridges).
	Stdin *os.File
	// Stdout and Stderr receive child output. The caller keeps the read ends;
	// the write ends are inherited by the child and closed in the parent once it
	// is created, so end-of-file means no supervised member still holds them.
	Stdout *os.File
	Stderr *os.File
	// StartContext optionally bounds process creation and startup failure
	// cleanup to the caller's deadline.
	StartContext context.Context
}

// pollInterval is the bounded wait granularity used while proving tree disappearance.
const pollInterval = 50 * time.Millisecond

func waitUntilGone(ctx context.Context, gone func() bool, limit time.Duration) error {
	if gone() {
		return nil
	}
	if limit <= 0 {
		return ErrTreeStillRunning
	}

	deadline := time.Now().Add(limit)
	for {
		if gone() {
			return nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ErrTreeStillRunning
		}
		sleep := pollInterval
		if remaining < sleep {
			sleep = remaining
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sleep):
		}
	}
}
