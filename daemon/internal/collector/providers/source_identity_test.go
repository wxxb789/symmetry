package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// legacyClaudeSourceID recomputes the durable key a pre-cutover build wrote for a Claude
// transcript: the `source` / `claude` / canonical-path seed independent of the current
// production derivation. Persisted collector_cursors and collector_outbox rows still hold
// exactly this string.
func legacyClaudeSourceID(canonicalPath string) string {
	sum := sha256.Sum256([]byte("source\x00claude\x00" + canonicalPath))
	return "claude:" + hex.EncodeToString(sum[:])
}

func canonicalSourcePath(t *testing.T, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func syncClaudeEngine(t *testing.T, root string, cursors collector.CursorStore, uploader collector.Uploader) {
	t.Helper()
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{claudecode.Collector()},
		Roots:     []string{root},
		Authority: symmetryAuthority(t),
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   cursors,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeDiscoveryKeepsPreCutoverSourceID(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "s1.jsonl")
	writeSession(t, path, claudeLine(t, root, "u1", "user", "prompt"))

	refs, err := claudecode.Collector().Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 {
		t.Fatalf("discovered %d sources, want 1", len(refs))
	}
	if got := refs[0].Kind; got != "claude_code" {
		t.Fatalf("wire harness kind = %q, want claude_code", got)
	}
	if got, want := refs[0].SourceID, legacyClaudeSourceID(canonicalSourcePath(t, path)); got != want {
		t.Fatalf("durable source id = %q, want the pre-cutover key %q", got, want)
	}
}

func TestEngineResumesPreCutoverClaudeCursor(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "s1.jsonl")
	writeSession(t, path,
		claudeLine(t, root, "u1", "user", "prompt"),
		claudeLine(t, root, "a1", "assistant", "answer"),
	)
	ctx := context.Background()

	store := collector.NewMemoryCursorStore()
	first := &recordingUploader{}
	syncClaudeEngine(t, root, store, first)
	if len(first.batches) != 1 {
		t.Fatalf("first sync uploaded %d batches, want 1", len(first.batches))
	}

	key := legacyClaudeSourceID(canonicalSourcePath(t, path))
	cursor, ok, err := store.Load(ctx, key)
	if err != nil || !ok {
		t.Fatalf("pre-cutover cursor %q is not reusable: ok=%v err=%v", key, ok, err)
	}
	if cursor.CommittedOffset <= 0 {
		t.Fatalf("committed offset = %d, want the consumed transcript", cursor.CommittedOffset)
	}

	restored := collector.NewMemoryCursorStore()
	if err := restored.Save(ctx, cursor, 0, nil); err != nil {
		t.Fatalf("restore pre-cutover cursor: %v", err)
	}
	resumed := &recordingUploader{}
	syncClaudeEngine(t, root, restored, resumed)
	if len(resumed.batches) != 0 {
		t.Fatalf("resumed sync re-read %d batches from offset 0", len(resumed.batches))
	}
}
