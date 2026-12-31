package gdd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func checkpoint(repo gitrepo.Repo, branch string, paths ...string) (string, error) {
	return Checkpoint(context.Background(), ExecRunner{}, repo.Dir, branch, "checkpoint", paths)
}

func committed(t *testing.T, repo gitrepo.Repo, oid string) []string {
	t.Helper()
	out := repo.Git(t, "-c", "core.quotepath=false", "diff-tree", "--no-commit-id", "--name-only", "-r", oid)
	return strings.Split(out, "\n")
}

func TestCheckpointCommitsOnlyTheConsentedFiles(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	for _, path := range []string{"plain.txt", "with space.txt", "docs/ünïcode ✓.md", "private.txt"} {
		repo.Write(t, path, "content\n")
	}
	// A consented path may already be staged.
	repo.Git(t, "add", "--", "docs/ünïcode ✓.md")

	oid, err := checkpoint(repo, "symmetry/task-1", "plain.txt", "with space.txt", "docs/ünïcode ✓.md")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := committed(t, repo, oid), []string{"docs/ünïcode ✓.md", "plain.txt", "with space.txt"}; !slices.Equal(got, want) {
		t.Fatalf("committed %q, want %q", got, want)
	}
	if status := repo.Git(t, "status", "--porcelain"); status != "?? private.txt" {
		t.Fatalf("status = %q", status)
	}
}

func TestCheckpointRefusesBeforeTouchingTheRepository(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	repo.Git(t, "branch", "taken")
	repo.Write(t, "wanted.txt", "content\n")
	repo.Write(t, "dir/file.txt", "content\n")
	repo.Write(t, "unrelated.txt", "content\n")
	repo.Git(t, "add", "unrelated.txt")
	head := repo.Head(t)

	for name, path := range map[string]string{
		"unrelated staged file": "wanted.txt", "glob": "*.txt", "pathspec magic": ":(glob)wanted.txt",
		"directory": "dir", "traversal": "../wanted.txt",
	} {
		if _, err := checkpoint(repo, "symmetry/task-1", path); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := checkpoint(repo, "taken", "unrelated.txt"); !errors.Is(err, ErrBranchExists) {
		t.Errorf("existing branch: %v", err)
	}
	if branches := repo.Git(t, "branch", "--format=%(refname:short)"); branches != "main\ntaken" || repo.Git(t, "rev-parse", "taken") != head {
		t.Fatalf("branches = %q", branches)
	}
}
