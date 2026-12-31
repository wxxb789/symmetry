package collector

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestWritesInNestedAndNewDirectoriesEmitHints(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	watcher, err := NewHintWatcher([]string{root})
	if err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}
	defer watcher.Close()
	watcher.Start(ctx)
	hint := func(what string) {
		t.Helper()
		select {
		case <-watcher.Hints():
		case <-ctx.Done():
			t.Fatalf("no hint for %s", what)
		}
	}
	writeFile(t, filepath.Join(nested, "s.jsonl"), "x")
	hint("a nested write")

	created := filepath.Join(root, "new")
	if err := os.Mkdir(created, 0o700); err != nil {
		t.Fatal(err)
	}
	for !slices.Contains(watcher.watcher.WatchList(), created) {
		hint("a new directory")
	}
	select {
	case <-watcher.Hints():
	default:
	}
	writeFile(t, filepath.Join(created, "s.jsonl"), "x")
	hint("a write in the new directory")
}
