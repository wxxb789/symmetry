//go:build !windows

package worktreeid

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func TestAnExecutableBitEditIsReported(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	repo.Git(t, "config", "core.filemode", "true")
	if err := os.Chmod(filepath.Join(repo.Dir, "README.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	status, diff := statusAndDiff(t, repo.Dir)
	if !strings.Contains(status, "README.md") || !strings.Contains(diff, "new mode 100755") {
		t.Fatalf("mode change hidden: status %q, diff %q", status, diff)
	}
}
