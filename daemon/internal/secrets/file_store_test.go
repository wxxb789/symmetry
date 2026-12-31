package secrets_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
)

// assertStoreLifecycle exercises set, get, rotate and delete through two store
// instances, so values must persist outside the instance that wrote them.
func assertStoreLifecycle(t *testing.T, key string, open func() secrets.Store) {
	t.Helper()
	ctx := context.Background()
	get := func(want string, wantFound bool) {
		t.Helper()
		got, found, err := open().Get(ctx, key)
		if err != nil || got != want || found != wantFound {
			t.Fatalf("Get = %q, %v, %v; want %q, %v", got, found, err, want, wantFound)
		}
	}
	get("", false)
	for _, secret := range []string{"first-token", "rotated-token"} {
		if err := open().Set(ctx, key, secret); err != nil {
			t.Fatalf("Set: %v", err)
		}
		get(secret, true)
	}
	for range 2 {
		if err := open().Delete(ctx, key); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		get("", false)
	}
}

func openFileStore(t *testing.T, dir string) *secrets.FileStore {
	t.Helper()
	store, err := secrets.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	return store
}

func singleFile(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("directory entries = %v, %v; want one secret file", entries, err)
	}
	return filepath.Join(dir, entries[0].Name())
}

func TestFileStoreKeepsOneOwnerOnlyFilePerReference(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "secrets")
	assertStoreLifecycle(t, "symmetryd/lifecycle", func() secrets.Store { return openFileStore(t, dir) })

	store := openFileStore(t, dir)
	for _, secret := range []string{"first", "second"} {
		if err := store.Set(context.Background(), "symmetryd/mode", secret); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(singleFile(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestFileStoreRejectsASecretMovedUnderAnotherReference(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// The file of each reference, written alone to find its slot.
	slot := func(key string) (*secrets.FileStore, string) {
		dir := t.TempDir()
		store := openFileStore(t, dir)
		if err := store.Set(ctx, key, "secret of "+key); err != nil {
			t.Fatal(err)
		}
		return store, singleFile(t, dir)
	}
	victim, victimPath := slot("symmetryd/a")
	_, foreignPath := slot("symmetryd/b")
	if err := os.Rename(foreignPath, victimPath); err != nil {
		t.Fatal(err)
	}
	got, found, err := victim.Get(ctx, "symmetryd/a")
	if err == nil || found || got != "" {
		t.Fatalf("Get = %q, %v, %v; want the foreign file rejected", got, found, err)
	}
}

func TestRefBindsControlURLAndInstance(t *testing.T) {
	t.Parallel()
	base := secrets.Ref("https://control.example", "instance-1")
	if !strings.HasPrefix(base, "symmetryd/") || base != secrets.Ref("https://control.example", "instance-1") {
		t.Fatalf("Ref = %q, want a stable symmetryd/ reference", base)
	}
	if base == secrets.Ref("https://other.example", "instance-1") || base == secrets.Ref("https://control.example", "instance-2") {
		t.Fatal("Ref does not depend on both the Control URL and the instance")
	}
}
