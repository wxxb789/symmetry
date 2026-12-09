// Package config resolves daemon-local paths and control endpoints.
package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

const defaultControlURL = "http://127.0.0.1:4000"

// Config is the daemon's machine-local configuration.
type Config struct {
	ControlURL string
	StatePath  string
}

// Load reads environment overrides and resolves the durable state path.
func Load() (Config, error) {
	controlURL := os.Getenv("SYMMETRY_CONTROL_URL")
	if controlURL == "" {
		controlURL = defaultControlURL
	}

	statePath, err := StatePath(os.Getenv("SYMMETRY_STATE_DB"))
	if err != nil {
		return Config{}, err
	}

	return Config{ControlURL: controlURL, StatePath: statePath}, nil
}

// StatePath resolves the v2 state database location.
func StatePath(explicit string) (string, error) {
	if explicit != "" {
		return filepath.Abs(explicit)
	}

	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "symmetry", "v2", "state.db"), nil
	}

	if runtime.GOOS == "windows" {
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			return filepath.Join(local, "symmetry", "v2", "state.db"), nil
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot resolve a state directory: set XDG_STATE_HOME or SYMMETRY_STATE_DB")
	}
	return filepath.Join(home, ".local", "state", "symmetry", "v2", "state.db"), nil
}
