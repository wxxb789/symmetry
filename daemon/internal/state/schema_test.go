package state_test

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestReopenPreservesData(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	store := statetest.OpenAt(t, path)
	must(t, store.SetMetaValue(ctx, "key", "value"))
	must(t, store.Close())

	value, found, err := statetest.OpenAt(t, path).MetaValue(ctx, "key")
	must(t, err)
	if !found || value != "value" {
		t.Fatalf("after reopen: %q found=%v", value, found)
	}
}

func TestConcurrentFirstOpensSucceed(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	errs := make([]error, 6)
	var group sync.WaitGroup
	for i := range errs {
		group.Go(func() {
			store, err := state.Open(path)
			if err == nil {
				err = store.Close()
			}
			errs[i] = err
		})
	}
	group.Wait()

	must(t, errors.Join(errs...))
}

// dump renders every table definition and meta row of a database file.
func dump(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	var out []string
	queries := []string{`SELECT name || ' ' || COALESCE(sql, '') FROM sqlite_master ORDER BY name`}
	var hasMeta bool
	must(t, db.QueryRow(`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE name = 'meta')`).Scan(&hasMeta))
	if hasMeta {
		queries = append(queries, `SELECT key || '=' || value FROM meta ORDER BY key`)
	}
	for _, query := range queries {
		rows, err := db.Query(query)
		must(t, err)
		for rows.Next() {
			var line string
			must(t, rows.Scan(&line))
			out = append(out, line)
		}
		must(t, rows.Err())
	}
	return out
}

func TestOpenRefusesAnotherSchemaWithoutChangingIt(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"other version": `UPDATE meta SET value = '0' WHERE key = 'schema_version'`,
		"no version":    `DELETE FROM meta WHERE key = 'schema_version'`,
		"no meta table": `DROP TABLE meta`,
	}
	for name, alter := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
			store := statetest.OpenAt(t, path)
			write, _ := store.Pools()
			_, err := write.ExecContext(ctx, alter)
			must(t, err)
			must(t, store.Close())
			before := dump(t, path)

			_, err = state.Open(path)

			if !errors.Is(err, state.ErrSchemaMismatch) {
				t.Fatalf("err = %v, want ErrSchemaMismatch", err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("delete the state directory %s", filepath.Dir(path))) {
				t.Fatalf("error does not tell the operator what to delete: %v", err)
			}
			if after := dump(t, path); !slices.Equal(before, after) {
				t.Fatalf("refused database changed:\n%v\n%v", before, after)
			}
		})
	}
}
