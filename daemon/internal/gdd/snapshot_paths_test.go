package gdd

import (
	"context"
	"runtime"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func TestSnapshotRejectsUnsafeInputs(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	head := repo.Head(t)
	for name, input := range map[string][2]string{
		"traversal run id": {"../run", head},
		"ref as subject":   {"run-1", "HEAD"},
		"short oid":        {"run-1", head[:12]},
	} {
		if checkout, err := Materialize(context.Background(), ExecRunner{}, repo.Dir, input[0], input[1]); err == nil {
			_ = checkout.Cleanup(context.Background())
			t.Errorf("%s was accepted", name)
		}
	}

	for _, path := range []string{
		"../escape", "/absolute", `back\slash`, "a/.git/config", "a/.GIT", "nul", "dir/COM1.txt", "trailing.", "trailing /x", "a:b",
	} {
		if _, err := validateSnapshotRelativePath(path); err == nil {
			t.Errorf("tree path %q was accepted", path)
		}
	}
	if _, err := validateSnapshotRelativePath("dir/console.log"); err != nil {
		t.Error(err)
	}
}

func TestSnapshotRejectsCaseFoldingAliasesOnWindows(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("paths that differ only in case are distinct on this host")
	}
	repo := gitrepo.New(t)
	blob := repo.Git(t, "rev-parse", "HEAD:README.md")
	// The index holds both spellings although the file system cannot.
	repo.Git(t, "config", "core.ignorecase", "false")
	repo.Git(t, "update-index", "--add", "--cacheinfo", "100644,"+blob+",alias.txt")
	repo.Git(t, "update-index", "--add", "--cacheinfo", "100644,"+blob+",ALIAS.txt")
	tree := repo.Git(t, "write-tree")
	subject := repo.Git(t, "commit-tree", tree, "-p", "HEAD", "-m", "alias")
	// Materialize requires a clean source, so return the index to HEAD.
	repo.Git(t, "read-tree", "HEAD")

	if checkout, err := Materialize(context.Background(), ExecRunner{}, repo.Dir, "run-1", subject); err == nil {
		_ = checkout.Cleanup(context.Background())
		t.Fatal("aliasing paths were materialized")
	}
}
