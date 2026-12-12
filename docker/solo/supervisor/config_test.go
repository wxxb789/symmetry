package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfigRejectsOperatorDatabaseSettings(t *testing.T) {
	for _, name := range databaseSettings {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(map[string]string{name: "operator-value"})
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("loadConfig accepted %s: %v", name, err)
			}
		})
	}
	if _, err := loadConfig(map[string]string{"DATABASE_URL": "  "}); err != nil {
		t.Fatalf("loadConfig rejected a blank DATABASE_URL: %v", err)
	}
}

func TestLoadConfigUsesVersionedDataDirectoryAndDefaultPort(t *testing.T) {
	cfg, err := loadConfig(map[string]string{})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Port != "4000" {
		t.Fatalf("default port = %q, want 4000", cfg.Port)
	}
	if want := filepath.Join(volumeRoot, "pgdata", pgMajor); cfg.PGDataDir != want {
		t.Fatalf("PGDataDir = %q, want %q", cfg.PGDataDir, want)
	}
	if want := filepath.Join(volumeRoot, "run"); cfg.SocketDir != want {
		t.Fatalf("SocketDir = %q, want %q", cfg.SocketDir, want)
	}
}

func TestLoadConfigRejectsInvalidPort(t *testing.T) {
	for _, value := range []string{"0", "-1", "65536", "4000x", "http"} {
		if _, err := loadConfig(map[string]string{"PORT": value}); err == nil {
			t.Fatalf("loadConfig accepted PORT=%q", value)
		}
	}
	if cfg, err := loadConfig(map[string]string{"PORT": " 8080 "}); err != nil || cfg.Port != "8080" {
		t.Fatalf("loadConfig PORT=8080 = %q, %v", cfg.Port, err)
	}
}
