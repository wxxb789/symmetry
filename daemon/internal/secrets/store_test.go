package secrets

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFileStoreRoundTripAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("new file store: %v", err)
	}

	ctx := context.Background()
	ref := Ref("https://control.example.test", "0193ac10-1234-7abc-8def-0123456789ab")

	if _, found, err := store.Get(ctx, ref); err != nil || found {
		t.Fatalf("unexpected initial read: found=%v err=%v", found, err)
	}
	if err := store.Set(ctx, ref, "sym_inst_secret"); err != nil {
		t.Fatalf("set: %v", err)
	}

	secret, found, err := store.Get(ctx, ref)
	if err != nil || !found || secret != "sym_inst_secret" {
		t.Fatalf("get: secret=%q found=%v err=%v", secret, found, err)
	}

	if runtime.GOOS != "windows" {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir: %v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("expected exactly one secret file, found %d", len(entries))
		}
		info, err := entries[0].Info()
		if err != nil {
			t.Fatalf("stat secret: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 secret permissions, got %v", info.Mode().Perm())
		}
		content, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
		if err != nil {
			t.Fatalf("read secret: %v", err)
		}
		if strings.Contains(string(content), ref+"\nsym_inst_secret") == false {
			t.Fatalf("secret file lost its bound reference: %q", string(content))
		}
	}

	if err := store.Set(ctx, ref, "rotated"); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	secret, _, err = store.Get(ctx, ref)
	if err != nil || secret != "rotated" {
		t.Fatalf("rotated read: secret=%q err=%v", secret, err)
	}

	if err := store.Delete(ctx, ref); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, found, err := store.Get(ctx, ref); err != nil || found {
		t.Fatalf("expected deletion: found=%v err=%v", found, err)
	}
}

func TestFileStoreRejectsSwappedReferenceFile(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("new file store: %v", err)
	}

	ctx := context.Background()
	if err := store.Set(ctx, "ref-one", "one"); err != nil {
		t.Fatalf("set: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}

	if err := os.Rename(filepath.Join(dir, entries[0].Name()), store.path("ref-two")); err != nil {
		t.Fatalf("swap: %v", err)
	}

	_, _, err = store.Get(ctx, "ref-two")
	if err == nil {
		t.Fatal("expected a bound-reference mismatch error")
	}
}

func TestRefBindsControlAndInstance(t *testing.T) {
	first := Ref("https://control.example.test", "instance-a")
	second := Ref("https://control.example.test", "instance-b")
	third := Ref("https://other.example.test", "instance-a")

	if first == second || first == third {
		t.Fatal("reference must bind both control URL and instance identity")
	}
	if !strings.HasPrefix(first, "symmetryd/") {
		t.Fatalf("unexpected reference %q", first)
	}
}

func TestDefaultStoreIsInjectable(t *testing.T) {
	var _ Store = Default()
	var _ Store = (*FileStore)(nil)
}

func TestWindowsCredentialManagerRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows Credential Manager witness runs on Windows only")
	}

	ctx := context.Background()
	store := Default()
	ref := Ref("https://control.test.local", "0193ac10-test-cred-mgr-roundtrip")
	t.Cleanup(func() { _ = store.Delete(ctx, ref) })

	if err := store.Set(ctx, ref, "sym_inst_windows_credman_secret"); err != nil {
		t.Fatalf("CredWriteW Set failed: %v", err)
	}

	// Re-instantiate Default() to prove persistence outside process memory.
	reloaded, found, err := Default().Get(ctx, ref)
	if err != nil || !found || reloaded != "sym_inst_windows_credman_secret" {
		t.Fatalf("CredReadW Get mismatch: secret=%q found=%v err=%v", reloaded, found, err)
	}

	if err := Default().Delete(ctx, ref); err != nil {
		t.Fatalf("CredDeleteW Delete failed: %v", err)
	}
	if _, found, err := Default().Get(ctx, ref); err != nil || found {
		t.Fatalf("expected credential deleted: found=%v err=%v", found, err)
	}
}
