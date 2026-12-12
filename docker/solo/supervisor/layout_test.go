package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnsureLayoutCreatesPrivateDataDirectory(t *testing.T) {
	root := t.TempDir()
	cfg := config{
		VolumeRoot: root,
		PGDataDir:  filepath.Join(root, "pgdata", pgMajor),
		SocketDir:  filepath.Join(root, "run"),
	}
	if err := ensureLayout(cfg); err != nil {
		t.Fatalf("ensureLayout: %v", err)
	}
	for _, dir := range []string{cfg.PGDataDir, cfg.SocketDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s mode = %o, want 0700", dir, info.Mode().Perm())
		}
	}
}

func TestEnsurePasswordGeneratesHexSecretOnceAndReusesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), passwordName)
	first, err := ensurePassword(path)
	if err != nil {
		t.Fatalf("ensurePassword: %v", err)
	}
	if _, err := hex.DecodeString(first); err != nil || len(first) != 64 {
		t.Fatalf("password %q is not 32 hex-encoded bytes", first)
	}
	second, err := ensurePassword(path)
	if err != nil {
		t.Fatalf("second ensurePassword: %v", err)
	}
	if second != first {
		t.Fatalf("ensurePassword regenerated %q instead of reusing %q", second, first)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat password file: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("password mode = %o, want 0600", info.Mode().Perm())
	}
}

func TestEnsurePasswordRejectsEmptyStoredSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), passwordName)
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatalf("write password file: %v", err)
	}
	if _, err := ensurePassword(path); err == nil {
		t.Fatal("ensurePassword accepted an empty stored password")
	}
}
