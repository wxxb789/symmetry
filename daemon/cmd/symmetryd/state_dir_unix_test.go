//go:build !windows

package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit"
)

func TestServeRefusesStateBelowAGroupWritableDirectory(t *testing.T) {
	t.Parallel()
	shared := filepath.Join(testkit.PrivateTempDir(t), "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(shared, "v2")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o770); err != nil {
		t.Fatal(err)
	}

	err := runServe(testContext(t), []string{"--state", filepath.Join(dir, "state.db")}, io.Discard)
	// The path is not compared whole: a symlinked temp root is reported resolved.
	if err == nil || !strings.Contains(err.Error(), "without the sticky bit (0770)") ||
		!strings.Contains(err.Error(), "/shared is group- or other-writable") {
		t.Fatalf("err = %v, want the actionable refusal", err)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("serve touched the refused state directory: %v %v", entries, readErr)
	}
	if _, err := os.Lstat(filepath.Join(dir, "state.db")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("state.db exists: %v", err)
	}
}

// The thin client must refuse before it connects to a socket in the directory.
func TestRuntimeCommandRefusesASymlinkedStateDirectory(t *testing.T) {
	t.Parallel()
	real := testkit.PrivateTempDir(t)
	link := filepath.Join(testkit.PrivateTempDir(t), "v2")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	err := runViaResident(testContext(t), []string{"worktree", "status", "--state", filepath.Join(link, "state.db")}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "is a symlink") || strings.Contains(err.Error(), "not running") {
		t.Fatalf("err = %v, want the symlink refusal", err)
	}
}

// A runtime link left in a repaired directory would redirect every connection.
func TestEveryEntryPointRefusesAPlantedRuntimeLink(t *testing.T) {
	t.Parallel()
	dir := testkit.PrivateTempDir(t)
	if err := os.Symlink(testkit.PrivateTempDir(t), filepath.Join(dir, "run")); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "state.db")
	for name, run := range map[string]func() error{
		"client": func() error {
			return runViaResident(testContext(t), []string{"worktree", "status", "--state", statePath}, nil, io.Discard, io.Discard)
		},
		"status": func() error { return runStatus(testContext(t), []string{"--state", statePath}, io.Discard) },
		"serve":  func() error { return runServe(testContext(t), []string{"--state", statePath}, io.Discard) },
	} {
		err := run()
		if err == nil || !strings.Contains(err.Error(), "/run is a symlink") || strings.Contains(err.Error(), "not running") {
			t.Errorf("%s: err = %v, want the planted link refusal", name, err)
		}
	}
	if _, err := os.Lstat(statePath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("state.db exists: %v", err)
	}
}
