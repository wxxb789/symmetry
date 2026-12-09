package collector

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHintWatcherSignalsNestedChangesAndNewDirectories(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	watcher, err := NewHintWatcher([]string{root})
	if err != nil {
		t.Fatalf("watcher: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer watcher.Close()
	watcher.Start(ctx)

	if err := os.WriteFile(filepath.Join(nested, "session.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	select {
	case <-watcher.Hints():
	case <-time.After(5 * time.Second):
		t.Fatal("no hint for nested file write")
	}

	created := filepath.Join(root, "new-dir")
	if err := os.Mkdir(created, 0o755); err != nil {
		t.Fatalf("mkdir new: %v", err)
	}
	if err := os.WriteFile(filepath.Join(created, "later.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write later: %v", err)
	}

	select {
	case <-watcher.Hints():
	case <-time.After(5 * time.Second):
		t.Fatal("no hint for newly created directory")
	}
}
