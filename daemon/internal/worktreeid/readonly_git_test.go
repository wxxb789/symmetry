package worktreeid

import (
	"context"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func statusAndDiff(t *testing.T, dir string) (string, string) {
	t.Helper()
	status, err := ReadOnlyGitStatus(context.Background(), dir)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	diff, err := ReadOnlyGitDiff(context.Background(), dir)
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	return string(status), string(diff)
}

func TestStatusAndDiffReportWorkingTreeChanges(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	repo.Write(t, "README.md", "changed\n")
	repo.Write(t, "new.txt", "new\n")
	status, diff := statusAndDiff(t, repo.Dir)
	if !strings.Contains(status, "README.md") || !strings.Contains(status, "new.txt") {
		t.Fatalf("status = %q, want both changes", status)
	}
	if !strings.Contains(diff, "-template") || !strings.Contains(diff, "+changed") {
		t.Fatalf("diff = %q, want the edit", diff)
	}
}
