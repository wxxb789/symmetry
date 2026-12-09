package config

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStatePathPrefersExplicit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "xdg"))
	explicit := filepath.Join(t.TempDir(), "custom", "state.db")

	path, err := StatePath(explicit)
	if err != nil {
		t.Fatalf("state path: %v", err)
	}
	if !filepath.IsAbs(path) || !strings.HasSuffix(path, "state.db") {
		t.Fatalf("unexpected path %q", path)
	}
}

func TestStatePathUsesXDG(t *testing.T) {
	xdg := filepath.Join(t.TempDir(), "state-home")
	t.Setenv("XDG_STATE_HOME", xdg)

	path, err := StatePath("")
	if err != nil {
		t.Fatalf("state path: %v", err)
	}
	want := filepath.Join(xdg, "symmetry", "v2", "state.db")
	if path != want {
		t.Fatalf("expected %q, got %q", want, path)
	}
}

func TestStatePathWindowsLocalAppData(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only state fallback")
	}
	local := filepath.Join(t.TempDir(), "local-app-data")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("LOCALAPPDATA", local)

	path, err := StatePath("")
	if err != nil {
		t.Fatalf("state path: %v", err)
	}
	want := filepath.Join(local, "symmetry", "v2", "state.db")
	if path != want {
		t.Fatalf("expected %q, got %q", want, path)
	}
}

func TestLoadDefaultsControlURL(t *testing.T) {
	t.Setenv("SYMMETRY_CONTROL_URL", "")
	t.Setenv("SYMMETRY_STATE_DB", filepath.Join(t.TempDir(), "state.db"))

	loaded, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.ControlURL != "http://127.0.0.1:4000" {
		t.Fatalf("unexpected control URL %q", loaded.ControlURL)
	}
}
