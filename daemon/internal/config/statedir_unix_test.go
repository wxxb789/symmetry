//go:build !windows

package config_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/testkit"
)

// mkdir creates path with exactly mode, whatever the umask.
func mkdir(t *testing.T, path string, mode fs.FileMode) string {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func symlink(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode() & (fs.ModePerm | fs.ModeSticky)
}

// plantedLink puts a link to another private directory into an owner-only state
// directory, as left behind after the owner repaired a writable one.
func plantedLink(name string) func(t *testing.T, root string) (string, string) {
	return func(t *testing.T, root string) (string, string) {
		dir := mkdir(t, filepath.Join(root, "v2"), 0o700)
		target := mkdir(t, filepath.Join(root, "elsewhere"), 0o700)
		return filepath.Join(dir, "state.db"), symlink(t, target, filepath.Join(dir, name))
	}
}

func TestEnsurePrivateStateDirAcceptsOnlyDirectoriesOthersCannotReplace(t *testing.T) {
	t.Parallel()
	// arrange returns the state path and, for a refusal, the path the error
	// must name. A case without a refusal ends with an owner-only directory.
	for name, test := range map[string]struct {
		arrange func(t *testing.T, root string) (statePath, named string)
		refusal string
	}{
		"missing directories are created owner-only": {
			arrange: func(_ *testing.T, root string) (string, string) {
				return filepath.Join(root, "symmetry", "v2", "state.db"), ""
			},
		},
		"own world-readable directory is tightened": {
			arrange: func(t *testing.T, root string) (string, string) {
				return filepath.Join(mkdir(t, filepath.Join(root, "v2"), 0o755), "state.db"), ""
			},
		},
		"own group-writable state directory": {
			arrange: func(t *testing.T, root string) (string, string) {
				dir := mkdir(t, filepath.Join(root, "v2"), 0o770)
				return filepath.Join(dir, "state.db"), dir
			},
			refusal: "is group- or other-writable (0770)",
		},
		"own other-writable state directory holding a planted runtime link": {
			arrange: func(t *testing.T, root string) (string, string) {
				dir := mkdir(t, filepath.Join(root, "v2"), 0o777)
				symlink(t, mkdir(t, filepath.Join(root, "elsewhere"), 0o700), filepath.Join(dir, "run"))
				return filepath.Join(dir, "state.db"), dir
			},
			refusal: "is group- or other-writable (0777)",
		},
		"sticky world-writable ancestor is accepted": {
			arrange: func(t *testing.T, root string) (string, string) {
				shared := mkdir(t, filepath.Join(root, "shared"), 0o777|fs.ModeSticky)
				return filepath.Join(shared, "v2", "state.db"), ""
			},
		},
		"symlinked ancestor owned by this user is accepted": {
			arrange: func(t *testing.T, root string) (string, string) {
				real := mkdir(t, filepath.Join(root, "real"), 0o755)
				return filepath.Join(symlink(t, real, filepath.Join(root, "link")), "v2", "state.db"), ""
			},
		},
		"symlinked state directory": {
			arrange: func(t *testing.T, root string) (string, string) {
				link := symlink(t, mkdir(t, filepath.Join(root, "real"), 0o700), filepath.Join(root, "v2"))
				return filepath.Join(link, "state.db"), link
			},
			refusal: "is a symlink",
		},
		"group-writable ancestor": {
			arrange: func(t *testing.T, root string) (string, string) {
				shared := mkdir(t, filepath.Join(root, "shared"), 0o770)
				return filepath.Join(mkdir(t, filepath.Join(shared, "v2"), 0o700), "state.db"), shared
			},
			refusal: "without the sticky bit (0770)",
		},
		"other-writable distant ancestor of a missing directory": {
			arrange: func(t *testing.T, root string) (string, string) {
				shared := mkdir(t, filepath.Join(root, "shared"), 0o707)
				return filepath.Join(shared, "symmetry", "v2", "state.db"), shared
			},
			refusal: "without the sticky bit (0707)",
		},
		"symlinked ancestor resolving below a writable directory": {
			arrange: func(t *testing.T, root string) (string, string) {
				shared := mkdir(t, filepath.Join(root, "shared"), 0o770)
				real := mkdir(t, filepath.Join(shared, "real"), 0o700)
				return filepath.Join(symlink(t, real, filepath.Join(root, "link")), "v2", "state.db"), shared
			},
			refusal: "without the sticky bit",
		},
		"symlink that others can retarget": {
			arrange: func(t *testing.T, root string) (string, string) {
				shared := mkdir(t, filepath.Join(root, "shared"), 0o770)
				link := symlink(t, mkdir(t, filepath.Join(root, "real"), 0o700), filepath.Join(shared, "link"))
				return filepath.Join(link, "v2", "state.db"), shared
			},
			refusal: "without the sticky bit",
		},
		"second symlink hop that others can retarget": {
			arrange: func(t *testing.T, root string) (string, string) {
				shared := mkdir(t, filepath.Join(root, "shared"), 0o770)
				middle := symlink(t, mkdir(t, filepath.Join(root, "real"), 0o700), filepath.Join(shared, "middle"))
				return filepath.Join(symlink(t, middle, filepath.Join(root, "link")), "v2", "state.db"), shared
			},
			refusal: "without the sticky bit",
		},
		"relative symlink ancestor is followed": {
			arrange: func(t *testing.T, root string) (string, string) {
				mkdir(t, filepath.Join(root, "real"), 0o755)
				sub := mkdir(t, filepath.Join(root, "sub"), 0o755)
				return filepath.Join(symlink(t, "../real", filepath.Join(sub, "link")), "v2", "state.db"), ""
			},
		},
		"symlink loop ancestor": {
			arrange: func(t *testing.T, root string) (string, string) {
				loop := symlink(t, "loop", filepath.Join(root, "loop"))
				return filepath.Join(loop, "v2", "state.db"), loop
			},
			refusal: "too many symlinks",
		},
		"symlinked database": {
			arrange: func(t *testing.T, root string) (string, string) {
				target := filepath.Join(mkdir(t, filepath.Join(root, "data"), 0o700), "state.db")
				if err := os.WriteFile(target, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				link := symlink(t, target, filepath.Join(mkdir(t, filepath.Join(root, "v2"), 0o700), "state.db"))
				return link, link
			},
			refusal: "is a symlink",
		},
		"dangling database symlink": {
			arrange: func(t *testing.T, root string) (string, string) {
				link := symlink(t, filepath.Join(root, "gone", "state.db"), filepath.Join(root, "state.db"))
				return link, link
			},
			refusal: "is a symlink",
		},
		"shared sticky directory is neither used nor narrowed": {
			arrange: func(t *testing.T, root string) (string, string) {
				shared := mkdir(t, filepath.Join(root, "shared"), 0o777|fs.ModeSticky)
				return filepath.Join(shared, "state.db"), shared
			},
			refusal: "shared sticky directory",
		},
		"planted run link":              {arrange: plantedLink("run"), refusal: "is a symlink"},
		"planted resident link":         {arrange: plantedLink("resident"), refusal: "is a symlink"},
		"planted writer-admission link": {arrange: plantedLink("writer-admission"), refusal: "is a symlink"},
		"planted relay-recovery link":   {arrange: plantedLink("relay-recovery"), refusal: "is a symlink"},
		"planted secrets link":          {arrange: plantedLink("secrets"), refusal: "is a symlink"},
		"planted state.db-wal link":     {arrange: plantedLink("state.db-wal"), refusal: "is a symlink"},
		"planted state.db-shm link":     {arrange: plantedLink("state.db-shm"), refusal: "is a symlink"},
		"planted state.db-journal link": {arrange: plantedLink("state.db-journal"), refusal: "is a symlink"},
		"hard-linked database": {
			arrange: func(t *testing.T, root string) (string, string) {
				dir := mkdir(t, filepath.Join(root, "v2"), 0o700)
				own := filepath.Join(root, "notes.txt")
				if err := os.WriteFile(own, []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
				database := filepath.Join(dir, "state.db")
				if err := os.Link(own, database); err != nil {
					t.Fatal(err)
				}
				return database, database
			},
			refusal: "has 2 hard links",
		},
		"the user's own unrelated link is ignored": {
			arrange: func(t *testing.T, root string) (string, string) {
				statePath, _ := plantedLink("notes")(t, root)
				return statePath, ""
			},
		},
		"state directory path is a file": {
			arrange: func(t *testing.T, root string) (string, string) {
				file := filepath.Join(root, "v2")
				if err := os.WriteFile(file, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(file, "state.db"), file
			},
			refusal: "is not a directory",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			statePath, named := test.arrange(t, testkit.PrivateTempDir(t))
			before := fs.FileMode(0)
			if named != "" {
				before = mode(t, named)
			}
			err := config.EnsurePrivateStateDir(statePath)
			if test.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := mode(t, filepath.Dir(statePath)); got != 0o700 {
					t.Fatalf("state directory mode = %v, want 0700", got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.refusal) || !strings.Contains(err.Error(), filepath.Base(named)) ||
				!strings.Contains(err.Error(), "SYMMETRY_STATE_DB") {
				t.Fatalf("err = %v, want %q naming %s", err, test.refusal, named)
			}
			if after := mode(t, named); after != before {
				t.Fatalf("refused path mode changed from %v to %v", before, after)
			}
			if _, statErr := os.Lstat(filepath.Join(named, "symmetry")); statErr == nil {
				t.Fatal("a directory was created below a refused ancestor")
			}
		})
	}
}

func TestEnsurePrivateStateDirCreatesEveryDirectoryOwnerOnly(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(testkit.PrivateTempDir(t), "symmetry")
	if err := config.EnsurePrivateStateDir(filepath.Join(parent, "v2", "state.db")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{parent, filepath.Join(parent, "v2")} {
		if got := mode(t, dir); got != 0o700 {
			t.Fatalf("%s mode = %v, want 0700", dir, got)
		}
	}
}

// Needs root to hand a directory to another user; the decision tests cover the rule
// without it.
func TestEnsurePrivateStateDirRefusesAnotherUsersDirectory(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("changing a directory owner requires root")
	}
	dir := mkdir(t, filepath.Join(testkit.PrivateTempDir(t), "v2"), 0o700)
	if err := os.Chown(dir, 12345, 12345); err != nil {
		t.Fatal(err)
	}
	err := config.EnsurePrivateStateDir(filepath.Join(dir, "state.db"))
	if err == nil || !strings.Contains(err.Error(), dir+" is owned by uid 12345") {
		t.Fatalf("err = %v", err)
	}
}

// Needs root, like the directory case above.
func TestEnsurePrivateStateDirRefusesAnotherUsersEntriesAndLinks(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("changing a file owner requires root")
	}
	for name, test := range map[string]struct {
		arrange func(t *testing.T, root string) (statePath, foreign string)
		refusal string
	}{
		"runtime directory": {
			arrange: func(t *testing.T, root string) (string, string) {
				dir := mkdir(t, filepath.Join(root, "v2"), 0o700)
				return filepath.Join(dir, "state.db"), mkdir(t, filepath.Join(dir, "run"), 0o700)
			},
			refusal: " is owned by uid 12345",
		},
		"symlinked ancestor": {
			arrange: func(t *testing.T, root string) (string, string) {
				link := symlink(t, mkdir(t, filepath.Join(root, "real"), 0o700), filepath.Join(root, "link"))
				return filepath.Join(link, "v2", "state.db"), link
			},
			refusal: " is a symlink owned by uid 12345",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			statePath, foreign := test.arrange(t, testkit.PrivateTempDir(t))
			if err := os.Lchown(foreign, 12345, 12345); err != nil {
				t.Fatal(err)
			}
			err := config.EnsurePrivateStateDir(statePath)
			if err == nil || !strings.Contains(err.Error(), foreign+test.refusal) {
				t.Fatalf("err = %v, want %s%s", err, foreign, test.refusal)
			}
		})
	}
}
