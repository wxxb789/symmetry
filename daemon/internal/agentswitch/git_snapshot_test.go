package agentswitch

import (
	"context"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func TestGitStatusContentDigestSeesEditsToAnAlreadyDirtyFile(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	repo.Write(t, "README.md", "first edit\n")
	before, err := GitStatus(context.Background(), repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	repo.Write(t, "README.md", "second edit\n")
	after, err := GitStatus(context.Background(), repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.HEAD != before.HEAD || after.StatusSHA256 != before.StatusSHA256 {
		t.Fatalf("precondition: HEAD or porcelain status changed: %+v -> %+v", before, after)
	}
	if after.ContentSHA256 == before.ContentSHA256 {
		t.Fatal("content digest did not change")
	}
}
