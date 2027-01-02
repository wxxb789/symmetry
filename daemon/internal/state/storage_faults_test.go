package state

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit"
)

func openFaultStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(testkit.PrivateTempDir(t), "private", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetOutboxScrubber(func(p []byte) ([]byte, error) { return p, nil })
	return store
}

// fillDisk caps the database at its current size and returns the genuine
// driver error of the first write that no longer fits.
func fillDisk(t *testing.T, store *Store) error {
	t.Helper()
	var pages int
	if err := store.writeDB.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	var limit int
	if err := store.writeDB.QueryRow(`PRAGMA max_page_count = ` + strconv.Itoa(pages)).Scan(&limit); err != nil {
		t.Fatal(err)
	}
	_, full := store.writeDB.Exec(`INSERT INTO meta (key, value) VALUES ('fill', zeroblob(65536))`)
	if full == nil {
		t.Fatal("database did not fill up")
	}
	return full
}

func TestSQLiteFullSurfacesAsDiskFull(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openFaultStore(t)
	full := fillDisk(t, store)

	large := OutboxItem{ID: "e1", Kind: "terminal", Payload: make([]byte, 64<<10)}
	if err := store.EnqueuePreScrubbedOutbox(ctx, large); !errors.Is(err, ErrDiskFull) {
		t.Errorf("enqueue: err = %v, want ErrDiskFull", err)
	}

	// Reads cannot fill a disk themselves: fail the query and the row iteration
	// of the read pool with the driver's own error.
	for stage, fault := range map[string]faultConnector{"query": {queryErr: full}, "iteration": {rowsErr: full}} {
		original := store.readDB
		store.readDB = sql.OpenDB(fault)
		if _, err := store.PendingOutboxAfter(ctx, 0, 1); !errors.Is(err, ErrDiskFull) {
			t.Errorf("pending rows, %s: err = %v, want ErrDiskFull", stage, err)
		}
		if _, err := store.PendingOutboxCount(ctx); !errors.Is(err, ErrDiskFull) {
			t.Errorf("pending count, %s: err = %v, want ErrDiskFull", stage, err)
		}
		_ = store.readDB.Close()
		store.readDB = original
	}
}

func TestCheckpointReportsAPinnedReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openFaultStore(t)

	reader, err := store.readDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var count int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM meta`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetaValue(ctx, "after", "snapshot"); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Checkpoint(ctx); !errors.Is(err, ErrCheckpointBusy) {
		t.Fatalf("pinned checkpoint: err = %v, want ErrCheckpointBusy", err)
	}
	if err := reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Checkpoint(ctx); err != nil {
		t.Fatalf("checkpoint after release: %v", err)
	}
}

type faultConnector struct{ queryErr, rowsErr error }

func (c faultConnector) Connect(context.Context) (driver.Conn, error) { return faultConn{c}, nil }
func (c faultConnector) Driver() driver.Driver                        { return nil }

type faultConn struct{ faultConnector }

func (faultConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (faultConn) Close() error                        { return nil }
func (faultConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c faultConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return faultRows{c.rowsErr}, c.queryErr
}

type faultRows struct{ err error }

func (faultRows) Columns() []string           { return []string{"column"} }
func (faultRows) Close() error                { return nil }
func (r faultRows) Next([]driver.Value) error { return r.err }
