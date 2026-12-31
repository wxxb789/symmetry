package gitrepo_test

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func TestRepositoriesAreCleanCommittableAndIndependent(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		open  func(testing.TB) gitrepo.Repo
		idLen int
	}{
		{"sha1", gitrepo.New, 40},
		{"sha256", gitrepo.NewSHA256, 64},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			first, second := test.open(t), test.open(t)
			head := first.Head(t)
			if status := first.Git(t, "status", "--porcelain"); status != "" || len(head) != test.idLen {
				t.Fatalf("new repository: head %q, status %q", head, status)
			}
			first.Write(t, "dir/file", "change\n")
			if first.Commit(t, "change") == head || second.Head(t) != head {
				t.Fatal("commit did not move only its own repository")
			}
		})
	}
}
