package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// serve must absorb a sibling collector.db before opening state.db, and a
// corrupt legacy database must stop startup instead of silently orphaning
// durable collector state.
func TestRunServeFailsClosedOnCorruptLegacyCollectorDB(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.db")
	legacyPath := filepath.Join(dir, collector.LegacyCollectorDBName)
	if err := os.WriteFile(legacyPath, []byte("corrupt legacy collector database"), 0o600); err != nil {
		t.Fatalf("write corrupt legacy database: %v", err)
	}

	err := runServe(context.Background(), []string{"--state", statePath}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("serve error = %v, want a legacy migration failure", err)
	}
	if _, statErr := os.Stat(legacyPath); statErr != nil {
		t.Fatalf("corrupt legacy database was touched: %v", statErr)
	}
	if _, statErr := os.Stat(statePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("serve created state.db before rejecting the legacy database: %v", statErr)
	}
}
