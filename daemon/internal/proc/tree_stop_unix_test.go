//go:build !windows

package proc_test

import (
	"context"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

// immune ignores SIGTERM in both the leader and a member.
var immune = childproc.Script{
	IgnoreTerm: true,
	Grandchild: &childproc.Script{IgnoreTerm: true, Hang: true},
	Hang:       true,
}

func TestStopEscalatesToSIGKILLAfterGrace(t *testing.T) {
	t.Parallel()
	tree, gone := startFamily(t, immune)
	ctx, cancel := context.WithTimeout(context.Background(), guard)
	defer cancel()
	if err := tree.Stop(ctx, 100*time.Millisecond); err != nil {
		t.Fatalf("stop: %v", err)
	}
	requireGone(t, gone)
}

func TestStopKillsBeforeAContextDeadlineShorterThanGrace(t *testing.T) {
	t.Parallel()
	tree, gone := startFamily(t, immune)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	// The deadline may expire before the group is reaped, so the error is not
	// asserted: delivering SIGKILL before returning is the contract.
	_ = tree.Stop(ctx, time.Minute)
	if elapsed := time.Since(started); elapsed > guard {
		t.Fatalf("stop took %s, want the context deadline to clamp grace", elapsed)
	}
	requireGone(t, gone)
}
