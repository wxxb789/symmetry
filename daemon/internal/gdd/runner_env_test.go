package gdd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

// A writer agent can plant a hook that a later checkpoint runs. It is not
// parallel because the tokens must be ambient in the process environment.
func TestCheckpointHooksNeverSeePublicationCredentials(t *testing.T) {
	keys := []string{"SYMMETRY_GDD_GITHUB_TOKEN", "SYMMETRY_GDD_ISOLATED_TOKEN_FILE", "GH_TOKEN"}
	for _, key := range keys {
		t.Setenv(key, "secret-"+key)
	}
	gitrepo.IsolateEnv(t)
	repo := gitrepo.New(t)
	hook := filepath.Join(repo.Dir, ".git", "hooks", "post-checkout")
	if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nenv > .git/hook-env\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	repo.Write(t, "deliverable.txt", "work\n")
	if _, err := checkpoint(repo, "gdd/hooked", "deliverable.txt"); err != nil {
		t.Fatal(err)
	}
	seen, err := os.ReadFile(filepath.Join(repo.Dir, ".git", "hook-env"))
	if err != nil {
		t.Fatalf("the hook did not run: %v", err)
	}
	for _, key := range keys {
		if strings.Contains(string(seen), "secret-"+key) {
			t.Errorf("the hook received %s", key)
		}
	}
}
