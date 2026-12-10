//go:build !windows && !linux && !darwin

package providers

import (
	"context"
	"database/sql"
	"errors"
	"os"
)

// On platforms where the driver's underlying main-database OS handle identity
// cannot be proved directly, fail closed and withhold rather than trusting a
// pathname-only check.
func sqliteMainFileID(_ context.Context, _ *sql.Conn) (string, error) {
	return "", errors.New("collector: sqlite main-file identity proof unavailable on this platform")
}

func sqliteMainSameFile(_ context.Context, _ *sql.Conn, _ *os.File, _ os.FileInfo, _ string) (string, bool, error) {
	return "", false, errors.New("collector: sqlite main-file identity proof unavailable on this platform")
}
