package sqlitecfg_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
)

func open(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestDSNsPinThePragmasOnTheLiteralPath(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "a b#c%20d.db")
	for name, dsn := range map[string]string{"write": sqlitecfg.DSN(path), "read": sqlitecfg.ReadDSN(path)} {
		db := open(t, dsn)
		for pragma, want := range map[string]string{
			"busy_timeout": "5000", "journal_mode": "wal", "synchronous": "2", "foreign_keys": "1",
		} {
			var got any
			if err := db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil {
				t.Fatalf("%s %s: %v", name, pragma, err)
			}
			if fmt.Sprint(got) != want {
				t.Errorf("%s DSN: %s = %v, want %s", name, pragma, got, want)
			}
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database is not at the literal path: %v", err)
	}
}

func TestOnlyWriteTransactionsTakeTheWriteLockAtBegin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	cases := []struct {
		name  string
		dsn   string
		locks bool
	}{
		{"write", sqlitecfg.DSN(path), true},
		{"read", sqlitecfg.ReadDSN(path), false},
	}
	for _, tc := range cases {
		tx, err := open(t, tc.dsn).BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("%s: begin: %v", tc.name, err)
		}
		// A probe that does not wait sees whether the write lock is taken.
		probe, err := open(t, "file:"+filepath.ToSlash(path)+"?_pragma=busy_timeout(0)").Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = probe.ExecContext(ctx, "BEGIN IMMEDIATE")
		if (err != nil) != tc.locks {
			t.Errorf("%s DSN: probe BEGIN IMMEDIATE = %v, want locked=%v", tc.name, err, tc.locks)
		}
		if err == nil {
			_, _ = probe.ExecContext(ctx, "ROLLBACK")
		}
		_ = probe.Close()
		_ = tx.Rollback()
	}
}
