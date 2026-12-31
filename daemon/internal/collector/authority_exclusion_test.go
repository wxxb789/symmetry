package collector

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

// These tests replace $HOME and package seams, so none of them is parallel.

func setHome(t *testing.T, home string) {
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

func nestedRepos(t *testing.T, parent gitrepo.Repo, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.MkdirAll(filepath.Join(parent.Dir, name, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHomeRootAndMultiRepoParentsAreNeverAdHocAdmitted(t *testing.T) {
	for name, tc := range map[string]struct {
		cwd      func(t *testing.T, repo gitrepo.Repo) string
		admitted bool
	}{
		"ordinary checkout": {cwd: func(t *testing.T, repo gitrepo.Repo) string {
			setHome(t, t.TempDir())
			return repo.Dir
		}, admitted: true},
		"one nested repository": {cwd: func(t *testing.T, repo gitrepo.Repo) string {
			setHome(t, t.TempDir())
			nestedRepos(t, repo, "vendored")
			return repo.Dir
		}, admitted: true},
		"multi-repo parent": {cwd: func(t *testing.T, repo gitrepo.Repo) string {
			setHome(t, t.TempDir())
			nestedRepos(t, repo, "a", "b")
			return repo.Dir
		}},
		"enrolled $HOME": {cwd: func(t *testing.T, repo gitrepo.Repo) string {
			setHome(t, repo.Dir)
			return repo.Dir
		}},
		"relative $HOME": {cwd: func(t *testing.T, repo gitrepo.Repo) string {
			t.Chdir(repo.Dir)
			setHome(t, ".")
			return repo.Dir
		}},
		"$HOME through a symlink and dotdot": {cwd: func(t *testing.T, repo gitrepo.Repo) string {
			setHome(t, repo.Dir)
			if err := os.Mkdir(filepath.Join(repo.Dir, "sub"), 0o700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(t.TempDir(), "link")
			symlink(t, filepath.Join(repo.Dir, "sub"), link)
			return link + string(filepath.Separator) + ".."
		}},
	} {
		t.Run(name, func(t *testing.T) {
			repo := checkout(t, originURL)
			cwd := tc.cwd(t, repo)
			if _, ok := authorize(t, enrolled(t, teamRepo), sourceIn(cwd)); ok != tc.admitted {
				t.Fatalf("admitted = %v", ok)
			}
		})
	}
	root := filepath.VolumeName(os.TempDir()) + string(filepath.Separator)
	if state, err := checkAdHocCWDExclusion(root); state != cwdExclusionExcluded || err != nil {
		t.Errorf("filesystem root: %v %v", state, err)
	}
}

func TestUnavailableExclusionProofFailsClosed(t *testing.T) {
	repo := checkout(t, originURL)
	setHome(t, t.TempDir())
	if err := os.Mkdir(filepath.Join(repo.Dir, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	ref := sourceIn(repo.Dir)
	auth, ok := authorize(t, enrolled(t, teamRepo), ref)
	if !ok {
		t.Fatal("control case not admitted")
	}
	broken := errors.New("proof unavailable")
	for name, breakProof := range map[string]func(){
		"$HOME lookup":      func() { userHomeDirFn = func() (string, error) { return "", broken } },
		"empty $HOME":       func() { userHomeDirFn = func() (string, error) { return "", nil } },
		"directory listing": func() { readDirFn = func(string) ([]os.DirEntry, error) { return nil, broken } },
		"child .git stat":   func() { statPathFn = func(string) (fs.FileInfo, error) { return nil, broken } },
	} {
		t.Run(name, func(t *testing.T) {
			home, readDir, stat := userHomeDirFn, readDirFn, statPathFn
			t.Cleanup(func() { userHomeDirFn, readDirFn, statPathFn = home, readDir, stat })
			breakProof()
			authority := enrolled(t, teamRepo)
			if _, admitted, err := authority.Authorize(context.Background(), ref); admitted || err == nil {
				t.Errorf("live admission: admitted=%v err=%v", admitted, err)
			}
			verdict, err := authority.VerifyUnpinnedRediscovery(context.Background(), ref, outboxRef(ref, auth))
			if verdict != OutboxAuthProofMissing || err == nil {
				t.Errorf("rediscovery: %v %v", verdict, err)
			}
		})
	}
}
