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

	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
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

// Not parallel: it sets SYMMETRY_CONTROL_URL. Every check precedes any
// credential-store read.
func TestRuntimeRefusesAForeignControlSecretReferenceOrScope(t *testing.T) {
	p, other := newPlane(t), newPlane(t)
	for name, test := range map[string]struct {
		controlURL, secretRef string
		forgedScope           bool
		want                  string
		wantErr               error
	}{
		"other control": {controlURL: other.URL(), want: "does not match enrolled control URL"},
		"foreign ref":   {controlURL: p.URL(), secretRef: "symmetry/foreign", want: "does not match bound ref"},
		// Binding the scope also arms the store's fence for the resident runtime.
		"forged scope": {controlURL: p.URL(), forgedScope: true, wantErr: state.ErrEnrollmentScopeMismatch},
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
			if test.forgedScope {
				write, _ := store.Pools()
				if _, err := write.Exec(`UPDATE enrollment SET scope = 'forged' WHERE id = 1`); err != nil {
					t.Fatal(err)
				}
			}
			_, err := openRuntimeAt(context.Background(), store.Path())
			if err == nil || !strings.Contains(err.Error(), test.want) || (test.wantErr != nil && !errors.Is(err, test.wantErr)) {
				t.Fatalf("err = %v", err)
			}
			if len(p.Calls())+len(other.Calls()) != 0 {
				t.Fatal("a request was sent")
			}
		})
	}
}

// storeCredential rebinds the enrollment of store to the real credential
// reference of controlURL and, unless token is empty, stores token under it.
func storeCredential(t *testing.T, store *state.Store, controlURL, token string) {
	t.Helper()
	ctx := context.Background()
	enrollment, err := store.Enrollment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	enrollment.SecretRef = secrets.Ref(controlURL, enrollment.InstanceID)
	if err := store.SaveEnrollment(ctx, *enrollment); err != nil {
		t.Fatal(err)
	}
	if token == "" {
		return
	}
	// On Windows this is the real Credential Manager; elsewhere it is the file
	// store TestMain opted into.
	if err := secrets.Default().Set(ctx, enrollment.SecretRef, token); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := secrets.Default().Delete(context.Background(), enrollment.SecretRef); err != nil {
			t.Errorf("delete test credential: %v", err)
		}
	})
}

// Not parallel: it sets SYMMETRY_CONTROL_URL.
func TestACredentialThatIsNotTheEnrolledOneNeverReachesControl(t *testing.T) {
	for name, test := range map[string]struct{ token, want string }{
		"missing":       {"", "instance credential is missing"},
		"another token": {"another-instance-token", "instance credential does not match the enrolled identity"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlane(t)
			t.Setenv("SYMMETRY_CONTROL_URL", p.URL())
			store := statetest.Open(t)
			statetest.Enroll(t, store, p.URL())
			storeCredential(t, store, p.URL(), test.token)
			// A pending receipt gives recover something it must not send.
			receipts := &outbox.Outbox{Store: store}
			if _, err := receipts.Journal(context.Background(), terminalReceipt(t, newUUID())); err != nil {
				t.Fatal(err)
			}

			_, openErr := openRuntimeAt(context.Background(), store.Path())
			var out strings.Builder
			recoverErr := run([]string{"recover", "--state", store.Path()}, &out, &out)

			for _, err := range []error{openErr, recoverErr} {
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("err = %v", err)
				}
			}
			if calls := p.Calls(); len(calls) != 0 {
				t.Fatalf("sent %d requests", len(calls))
			}
		})
	}
}

// Not parallel: it sets SYMMETRY_CONTROL_URL.
func TestRecoverDeliversPendingReceiptsAndReleasesStoppedWriters(t *testing.T) {
	f := newStoppedWriter(t)
	t.Setenv("SYMMETRY_CONTROL_URL", f.URL())
	storeCredential(t, f.rt.store, f.URL(), statetest.InstanceToken)
	runID := newUUID()
	if _, err := f.rt.outbox().Journal(context.Background(), terminalReceipt(t, runID)); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := run([]string{"recover", "--state", f.rt.store.Path()}, &out, &out); err != nil {
		t.Fatalf("recover: %v\n%s", err, out.String())
	}

	sent := f.terminals()
	if len(sent) != 1 || !strings.Contains(sent[0].Path, runID) || sent[0].Token != statetest.InstanceToken {
		t.Fatalf("terminals = %+v", sent)
	}
	if releases, pending := len(f.Calls("/worktree-claims/release")), f.pendingReleases(t); releases != 1 || pending != 0 {
		t.Fatalf("releases sent = %d, still pending = %d", releases, pending)
	}
	for _, line := range []string{"recovered 1 effect(s): 0 replayed, 0 still pending", "replayed 1 worktree release(s)"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output lacks %q: %s", line, out.String())
		}
	}
}
