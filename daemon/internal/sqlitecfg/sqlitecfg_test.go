package sqlitecfg

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestDSNsPinDurabilityAndImmediateWrites(t *testing.T) {
	writeDSN := DSN("C:/state/state.db")
	for _, pragma := range []string{
		"_pragma=busy_timeout(5000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(FULL)",
		"_pragma=foreign_keys(ON)",
		"_txlock=immediate",
	} {
		if !strings.Contains(writeDSN, pragma) {
			t.Fatalf("write DSN %q is missing %q", writeDSN, pragma)
		}
	}
	if !strings.HasPrefix(writeDSN, "file:C:/state/state.db?") {
		t.Fatalf("DSN path is not slash-normalized: %q", writeDSN)
	}

	readDSN := ReadDSN("C:/state/state.db")
	if strings.Contains(readDSN, "_txlock") {
		t.Fatalf("read DSN must stay deferred: %q", readDSN)
	}
	for _, pragma := range []string{"_pragma=busy_timeout(5000)", "_pragma=journal_mode(WAL)", "_pragma=synchronous(FULL)", "_pragma=foreign_keys(ON)"} {
		if !strings.Contains(readDSN, pragma) {
			t.Fatalf("read DSN %q is missing %q", readDSN, pragma)
		}
	}
}

// A database path may legally contain SQLite URI delimiters; the DSN must
// escape them so the file is created at the literal path with every pinned
// pragma actually applied.
func TestDSNEscapesUriDelimitersInTheDatabasePath(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "state dir #1 100%")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(directory, "state.db")

	db, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE probe (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file was not created at the literal path: %v", err)
	}

	for _, tc := range []struct{ pragma, want string }{
		{pragma: "journal_mode", want: "wal"},
		{pragma: "synchronous", want: "2"},
		{pragma: "busy_timeout", want: "5000"},
		{pragma: "foreign_keys", want: "1"},
	} {
		var got string
		if err := db.QueryRow("PRAGMA " + tc.pragma).Scan(&got); err != nil {
			t.Fatalf("pragma %s: %v", tc.pragma, err)
		}
		if !strings.EqualFold(got, tc.want) {
			t.Fatalf("pragma %s = %q, want %q", tc.pragma, got, tc.want)
		}
	}
}
