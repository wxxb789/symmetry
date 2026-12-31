package worktreeid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func resolve(t *testing.T, dir string) Identity {
	t.Helper()
	identity, err := Resolve(context.Background(), dir)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", dir, err)
	}
	return identity
}

// directoryAlias links to target, falling back to a junction for Windows
// accounts that may not create symlinks.
func directoryAlias(t *testing.T, target string) string {
	t.Helper()
	alias := filepath.Join(t.TempDir(), "alias")
	err := os.Symlink(target, alias)
	if err != nil && runtime.GOOS == "windows" {
		err = exec.Command("cmd", "/c", "mklink", "/J", alias, target).Run()
	}
	if err != nil {
		t.Fatalf("create directory alias: %v", err)
	}
	return alias
}

func TestAliasesOfOneWorktreeShareOneIdentity(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	repo.Write(t, "sub/file", "x")
	root := resolve(t, repo.Dir)

	prefix := "posix:"
	if runtime.GOOS == "windows" {
		prefix = "win:"
	}
	for _, id := range []string{root.ToplevelFSID, root.GitDirFSID, root.CommonDirFSID} {
		if !strings.HasPrefix(id, prefix) {
			t.Fatalf("filesystem id %q, want prefix %q", id, prefix)
		}
	}
	if root.WorktreeID != DeriveWorktreeID(root.GitDirFSID, root.ToplevelFSID) {
		t.Fatalf("worktree id %q is not derived from %+v", root.WorktreeID, root)
	}
	for name, dir := range map[string]string{
		"subdirectory": filepath.Join(repo.Dir, "sub"),
		"linked alias": directoryAlias(t, repo.Dir),
	} {
		if got := resolve(t, dir); got != root {
			t.Errorf("%s resolved to %+v, want %+v", name, got, root)
		}
	}
}

func TestALinkedWorktreeIsADistinctIdentity(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Git(t, "worktree", "add", "-q", linked)
	main, other := resolve(t, repo.Dir), resolve(t, linked)
	if main.WorktreeID == other.WorktreeID || main.GitDirFSID == other.GitDirFSID || main.ToplevelFSID == other.ToplevelFSID {
		t.Fatalf("linked worktree shares identity: %+v / %+v", main, other)
	}
	if main.CommonDirFSID != other.CommonDirFSID {
		t.Fatalf("one repository, two common dirs: %s / %s", main.CommonDirFSID, other.CommonDirFSID)
	}
}

func TestDeriveWorktreeIDHashesBothFilesystemIDs(t *testing.T) {
	t.Parallel()
	sum := sha256.Sum256([]byte("git-dir\x00top-level"))
	if got, want := DeriveWorktreeID("git-dir", "top-level"), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("id = %s, want %s", got, want)
	}
	if DeriveWorktreeID("git-dir", "top-level") == DeriveWorktreeID("git-dir", "other") {
		t.Fatal("different top levels collided")
	}
}

func TestUnusableInputsFailClosed(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	resolveErr := func(ctx context.Context, dir string) error { _, err := Resolve(ctx, dir); return err }
	statusErr := func(ctx context.Context, dir string) error { _, err := ReadOnlyGitStatus(ctx, dir); return err }
	plain := t.TempDir()
	for name, test := range map[string]struct {
		call func(context.Context, string) error
		ctx  context.Context
		dir  string
		want error
	}{
		"not a repository":   {resolveErr, context.Background(), plain, ErrNotRepository},
		"missing path":       {resolveErr, context.Background(), filepath.Join(plain, "absent"), ErrNotRepository},
		"a file":             {resolveErr, context.Background(), file, ErrNotRepository},
		"nil context":        {resolveErr, nil, plain, ErrInvalidArgument},
		"blank directory":    {resolveErr, context.Background(), "  ", ErrInvalidArgument},
		"status nil context": {statusErr, nil, plain, ErrInvalidArgument},
		"status blank":       {statusErr, context.Background(), "", ErrInvalidArgument},
	} {
		if err := test.call(test.ctx, test.dir); !errors.Is(err, test.want) {
			t.Errorf("%s: error = %v, want %v", name, err, test.want)
		}
	}
}
