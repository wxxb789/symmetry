package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestForeignSchemaStateIsRefusedAndLeftUntouched(t *testing.T) {
	t.Parallel()
	for name, statement := range map[string]string{
		"unknown version": `UPDATE meta SET value = '999999' WHERE key = 'schema_version'`,
		"missing version": `DELETE FROM meta WHERE key = 'schema_version'`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := statetest.Open(t)
			path := store.Path()
			write, _ := store.Pools()
			if _, err := write.Exec(statement); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			legacy := filepath.Join(filepath.Dir(path), "collector.db")
			if err := os.WriteFile(legacy, []byte("not a database"), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			_, openErr := openRuntimeAt(context.Background(), path)
			serveErr := runServe(testContext(t), []string{"--state", path}, io.Discard)
			for _, err := range []error{openErr, serveErr} {
				if !errors.Is(err, state.ErrSchemaMismatch) || !strings.Contains(err.Error(), filepath.Base(filepath.Dir(path))) {
					t.Fatalf("err = %v", err)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("state.db was modified or removed: %v", err)
			}
		})
	}
}

// Not parallel: it sets SYMMETRY_CONTROL_URL. Both checks precede any
// credential-store read.
func TestRuntimeRefusesAForeignControlOrSecretReference(t *testing.T) {
	p, other := newPlane(t), newPlane(t)
	for name, test := range map[string]struct {
		controlURL, secretRef, want string
	}{
		"other control": {other.URL(), "", "does not match enrolled control URL"},
		"foreign ref":   {p.URL(), "symmetry/foreign", "does not match bound ref"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SYMMETRY_CONTROL_URL", test.controlURL)
			store := statetest.Open(t)
			enrollment := statetest.Enroll(t, store, p.URL())
			if test.secretRef != "" {
				enrollment.SecretRef = test.secretRef
				if err := store.SaveEnrollment(context.Background(), enrollment); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := openRuntimeAt(context.Background(), store.Path()); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v", err)
			}
			if len(p.Calls())+len(other.Calls()) != 0 {
				t.Fatal("a request was sent")
			}
		})
	}
}
