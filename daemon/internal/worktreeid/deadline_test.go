package worktreeid

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

// exec reports a Git child its context killed as an exit status, which hid
// expired evidence deadlines. It is not parallel: a hanging git leads PATH.
func TestGitKilledByItsDeadlineReportsTheDeadline(t *testing.T) {
	childproc.InstallOnPath(t, "git", childproc.Script{Hang: true})
	dir := t.TempDir()
	for name, call := range map[string]func(context.Context) error{
		"resolve": func(ctx context.Context) error { _, err := Resolve(ctx, dir); return err },
		"status":  func(ctx context.Context) error { _, err := ReadOnlyGitStatus(ctx, dir); return err },
		"diff":    func(ctx context.Context) error { _, err := ReadOnlyGitDiff(ctx, dir); return err },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		err := call(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s error = %v", name, err)
		}
	}
}
