package collector

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
)

// openTestCursorStore owns a standalone pair of SQLite pools for one collector
// test. Production always shares the resident state database pools instead.
func openTestCursorStore(t *testing.T, path string) (*SQLiteCursorStore, error) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	write, err := sql.Open("sqlite", sqlitecfg.DSN(path))
	if err != nil {
		return nil, err
	}
	write.SetMaxOpenConns(1)
	read, err := sql.Open("sqlite", sqlitecfg.ReadDSN(path))
	if err != nil {
		_ = write.Close()
		return nil, err
	}
	read.SetMaxOpenConns(4)
	store, err := OpenCursorStore(Pools{Write: write, Read: read, Path: path, Owned: true})
	if err != nil {
		_ = write.Close()
		_ = read.Close()
		return nil, err
	}
	return store, nil
}
