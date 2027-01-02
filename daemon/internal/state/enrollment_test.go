package state_test

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestEnrollmentSurvivesRestartWithoutTheToken(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	store := statetest.OpenAt(t, path)
	saved := statetest.Enroll(t, store, controlURL)

	write, _ := store.Pools()
	rows, err := write.QueryContext(ctx, `SELECT name FROM pragma_table_info('enrollment')`)
	must(t, err)
	var columns []string
	for rows.Next() {
		var name string
		must(t, rows.Scan(&name))
		columns = append(columns, name)
	}
	must(t, rows.Err())
	for _, name := range columns {
		if name == "instance_token" || name == "token" {
			t.Fatalf("enrollment has a token column: %v", columns)
		}
	}
	if !slices.Contains(columns, "secret_ref") || !slices.Contains(columns, "token_sha256") {
		t.Fatalf("enrollment columns = %v", columns)
	}

	assertNoToken := func() {
		t.Helper()
		for _, file := range []string{path, path + "-wal"} {
			raw, err := os.ReadFile(file)
			if os.IsNotExist(err) {
				continue
			}
			must(t, err)
			if bytes.Contains(raw, []byte(statetest.InstanceToken)) {
				t.Fatalf("%s contains the instance token", filepath.Base(file))
			}
		}
	}
	assertNoToken()
	must(t, store.Close())
	assertNoToken()

	got, err := statetest.OpenAt(t, path).Enrollment(ctx)
	must(t, err)
	if !reflect.DeepEqual(*got, saved) {
		t.Fatalf("enrollment after restart = %+v, want %+v", *got, saved)
	}
}

func TestMetaValueRoundTrip(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	if _, found, err := store.MetaValue(ctx, "absent"); err != nil || found {
		t.Fatalf("absent key: found=%v err=%v", found, err)
	}
	must(t, store.SetMetaValue(ctx, "key", "old"))
	must(t, store.SetMetaValue(ctx, "key", "new"))
	value, found, err := store.MetaValue(ctx, "key")
	must(t, err)
	if !found || value != "new" {
		t.Fatalf("value = %q found=%v", value, found)
	}
}
