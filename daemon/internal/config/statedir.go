package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// privateStateHint ends every refusal with the fix that works on any host.
const privateStateHint = "or set SYMMETRY_STATE_DB to a file in a private directory"

// EnsurePrivateStateDir guards the directory that holds the state database at
// statePath. That directory also holds the lock files and the IPC runtime
// directory, so another local user who can write or rename it can forge all of
// them. A missing directory is created owner-only; one that another local user
// could tamper with is refused. So is one they can write right now, rather than
// narrowed: whatever they already planted inside would stay trusted. A symlinked
// database is refused too, and so is any entry the daemon opens there that is a
// link, another user's, or a second hard link to a file: it may outlive the
// directory's repair.
//
// Call it before opening any state, lock or IPC file.
func EnsurePrivateStateDir(statePath string) error {
	return guardStateDir(statePath, true)
}

// VerifyPrivateStateDir is EnsurePrivateStateDir for a process that must not
// create state. It creates nothing, though it may still drop other users' read
// access. A missing directory is reported as fs.ErrNotExist.
func VerifyPrivateStateDir(statePath string) error {
	return guardStateDir(statePath, false)
}

func guardStateDir(statePath string, create bool) error {
	absolute, err := filepath.Abs(statePath)
	if err != nil {
		return fmt.Errorf("resolve state database path: %w", err)
	}
	if err := privateDir(filepath.Dir(absolute), create); err != nil {
		return err
	}

	// SQLite follows a symlinked database, and each link in such a chain could be
	// retargeted by whoever can write the directory that holds it.
	info, err := os.Lstat(absolute)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect state database: %w", err)
	}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("state database %s is a symlink; point SYMMETRY_STATE_DB at the real file in a private directory", absolute)
	}
	return checkStateEntries(absolute)
}

// stateEntries names every entry the daemon creates or opens beside the state
// database. A new one must be added here, or another user who could once write
// the directory can plant it and have it trusted after the directory is repaired.
func stateEntries(database string) []string {
	return []string{
		database, database + "-wal", database + "-shm", database + "-journal",
		"run", "resident", "writer-admission", "relay-recovery", "secrets",
	}
}

// databaseFile reports whether name is one of SQLite's files for database. Each
// of them has exactly one link when the daemon created it; a second link is a
// copy of the user's own file that someone else put here.
func databaseFile(database, name string) bool {
	return name == database || strings.HasPrefix(name, database+"-")
}
