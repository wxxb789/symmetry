package config_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/testkit"
)

func TestVerifyPrivateStateDirReportsAMissingDirectoryWithoutCreatingIt(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(testkit.PrivateTempDir(t), "absent", "v2")
	if err := config.VerifyPrivateStateDir(filepath.Join(dir, "state.db")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("verification created a directory: %v", err)
	}
}
