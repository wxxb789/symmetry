//go:build !windows

package state

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit"
)

func TestOpenRefusesAStateDirectoryOthersCanReplace(t *testing.T) {
	t.Parallel()
	shared := filepath.Join(testkit.PrivateTempDir(t), "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o770); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(shared, "v2", "state.db")
	store, err := Open(path)
	if err == nil {
		_ = store.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "shared is group- or other-writable without the sticky bit") {
		t.Fatalf("Open = %v, want an unsafe directory refusal", err)
	}
	if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Open created state below the unsafe directory: %v", err)
	}
}

// ".." after a symlink means one directory to filepath.Abs and another to the
// kernel. Only the one the guard judged may be opened.
func TestOpenUsesThePathTheGuardJudged(t *testing.T) {
	t.Parallel()
	private := testkit.PrivateTempDir(t)
	shared := filepath.Join(testkit.PrivateTempDir(t), "shared")
	for _, dir := range []string{shared, filepath.Join(shared, "sub")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(shared, "sub"), filepath.Join(private, "link")); err != nil {
		t.Fatal(err)
	}
	// Not filepath.Join, which would remove the "..".
	store, err := Open(private + "/link/../state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if want := filepath.Join(private, "state.db"); store.Path() != want {
		t.Fatalf("Path = %s, want %s", store.Path(), want)
	}
	entries, err := os.ReadDir(shared)
	if err != nil || len(entries) != 1 {
		t.Fatalf("Open wrote into the shared directory: %v %v", entries, err)
	}
}
