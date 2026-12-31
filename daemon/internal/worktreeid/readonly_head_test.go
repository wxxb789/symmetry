package worktreeid

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

// unborn points HEAD at a branch that has no commit yet.
func unborn(t *testing.T) gitrepo.Repo {
	t.Helper()
	repo := gitrepo.New(t)
	repo.Git(t, "symbolic-ref", "HEAD", "refs/heads/fresh")
	return repo
}

func TestReadOnlyGitHeadReportsCommitAndBranch(t *testing.T) {
	t.Parallel()
	attached := gitrepo.New(t)
	detached := gitrepo.New(t)
	detached.Git(t, "checkout", "-q", "--detach")
	for name, test := range map[string]struct {
		repo         gitrepo.Repo
		head, branch string
	}{
		"attached": {attached, attached.Head(t), "main"},
		"detached": {detached, detached.Head(t), ""},
		"unborn":   {unborn(t), "", "fresh"},
	} {
		head, branch, err := ReadOnlyGitHead(context.Background(), resolve(t, test.repo.Dir))
		if err != nil || head != test.head || branch != test.branch {
			t.Errorf("%s: head = %q, branch = %q, err = %v; want %q, %q", name, head, branch, err, test.head, test.branch)
		}
	}
	if _, _, err := ReadOnlyGitHead(context.Background(), Identity{}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("unresolved identity: %v, want ErrInvalidArgument", err)
	}
}

func TestStatusWorksOnAnUnbornBranch(t *testing.T) {
	t.Parallel()
	repo := unborn(t)
	repo.Write(t, "draft.txt", "hello\n")
	status, err := ReadOnlyGitStatus(context.Background(), repo.Dir)
	if err != nil || !strings.Contains(string(status), "draft.txt") {
		t.Fatalf("status = %q, %v", status, err)
	}
}

// Only a genuinely missing branch counts as unborn; anything else wrong with
// HEAD is an error.
func TestABrokenHeadIsNotTreatedAsUnborn(t *testing.T) {
	t.Parallel()
	for name, head := range map[string]string{
		"corrupt content":    "not-a-valid-ref-or-oid\n",
		"ref lookup failure": "ref: refs/heads/main/sub\n", // main is a file, so the lookup itself errors
		"outside refs/heads": "ref: refs/tags/not-a-branch\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := gitrepo.New(t)
			repo.Write(t, ".git/HEAD", head)
			if spec, err := resolveShadowHead(context.Background(), repo.Dir); err == nil {
				t.Fatalf("resolved HEAD to %q, want an error", spec)
			}
		})
	}
}
