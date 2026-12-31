package config_test

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/config"
)

func TestStatePathPrecedence(t *testing.T) {
	xdg, local := t.TempDir(), t.TempDir()
	explicit, err := filepath.Abs("custom.db")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, explicit, xdg, want string
		windowsOnly               bool
	}{
		{name: "explicit path made absolute", explicit: "custom.db", xdg: xdg, want: explicit},
		{name: "XDG_STATE_HOME", xdg: xdg, want: filepath.Join(xdg, "symmetry", "v2", "state.db")},
		{name: "LOCALAPPDATA", want: filepath.Join(local, "symmetry", "v2", "state.db"), windowsOnly: true},
	}
	for _, tc := range cases {
		if tc.windowsOnly && runtime.GOOS != "windows" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", tc.xdg)
			t.Setenv("LOCALAPPDATA", local)
			got, err := config.StatePath(tc.explicit)
			if err != nil || got != tc.want {
				t.Fatalf("StatePath(%q) = %q, %v; want %q", tc.explicit, got, err, tc.want)
			}
		})
	}
}

func TestLoadDefaultsToTheLocalControlURL(t *testing.T) {
	t.Setenv("SYMMETRY_CONTROL_URL", "")
	got, err := config.Load()
	if err != nil || got.ControlURL != "http://127.0.0.1:4000" {
		t.Fatalf("Load = %+v, %v", got, err)
	}
}
