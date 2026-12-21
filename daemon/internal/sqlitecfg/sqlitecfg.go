// Package sqlitecfg owns the daemon's SQLite connection policy.
package sqlitecfg

import (
	"path/filepath"
	"strings"
)

const pragmas = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)"

// DSN returns the write-pool DSN. WAL plus synchronous=FULL keeps acknowledged
// writes durable across an OS crash, while _txlock=immediate upgrades every
// write transaction before it touches a page so two writers cannot deadlock in
// the read-to-write upgrade path.
func DSN(path string) string {
	return base(path) + pragmas + "&_txlock=immediate"
}

// ReadDSN returns the read-pool DSN. Read transactions stay deferred so a
// pinned reader never takes the write lock that _txlock=immediate would take.
func ReadDSN(path string) string {
	return base(path) + pragmas
}

// ReadOnlyWALDSN returns a strict read-only SQLite URI DSN (`mode=ro`) with
// `query_only=ON` and NO `journal_mode(WAL)` pragma so inspecting an existing
// database (including committed-but-uncheckpointed `-wal` frames) never opens
// a write transaction, creates a missing file, mutates schema, or checkpoints
// away WAL evidence.
func ReadOnlyWALDSN(path string) string {
	return base(path) + "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(ON)"
}

// SnapshotReadOnlyDSN returns a query-only DSN (`query_only=ON`, no `mode=ro`)
// used exclusively on a private ephemeral copy of `state.db` + `state.db-wal`
// inside a temporary directory so SQLite can rebuild `-shm` from scratch and
// faithfully replay committed-but-uncheckpointed WAL frames even when `-shm`
// was absent or stale on the source host, without ever mutating SQL tables or
// touching the real daemon directory.
func SnapshotReadOnlyDSN(path string) string {
	return base(path) + "_pragma=busy_timeout(5000)&_pragma=query_only(ON)"
}

// filenameEscape percent-encodes the characters SQLite's URI parser treats as
// a fragment, query, or escape delimiter so a path containing them stays one
// literal filename. `%` must come first or the escapes would be re-escaped.
var filenameEscape = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

func base(path string) string {
	return "file:" + filenameEscape.Replace(filepath.ToSlash(path)) + "?"
}
