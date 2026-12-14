package providers

import (
	"context"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"os"
	"path/filepath"
	"testing"
)

// Every provider receives the same discovery roots, so Claude must claim only
// headers it actually writes; otherwise a Pi/OMP/OmO/Codex/OpenCode transcript in
// a shared root is archived a second time under a Claude session identity.
func TestClaudeDiscoverClaimsOnlyClaudeHeaders(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	claudePath := filepath.Join(root, "claude", "main.jsonl")
	piPath := filepath.Join(root, "pi", "pi-1.jsonl")
	codexPath := filepath.Join(root, "codex", "codex-1.jsonl")
	opencodePath := filepath.Join(root, "opencode", "oc-1.jsonl")

	for _, dir := range []string{claudePath, piPath, codexPath, opencodePath} {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeSession(t, claudePath, `{"type":"user","uuid":"u1","sessionId":"claude-s1","cwd":"/repo","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hello"}}`)
	writeSession(t, piPath, `{"type":"session","id":"pi-1","timestamp":"2026-01-01T00:00:00Z","cwd":"/repo","title":"pi session"}`)
	writeSession(t, codexPath, `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"codex-1","cwd":"/repo"}}`)
	writeSession(t, opencodePath, `{"session_id":"oc-1","time_created":"2026-01-01T00:00:00Z","role":"user","content":"hello"}`)

	refs, err := claudecode.Collector().Discover(ctx, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 {
		t.Fatalf("Claude discovered %d sources, want 1: %#v", len(refs), refs)
	}
	if refs[0].NativeSessionID != "claude-s1" {
		t.Fatalf("Claude source id = %q, want %q", refs[0].NativeSessionID, "claude-s1")
	}
}

// Sidechain transcripts carry `agentId`/`isSidechain` instead of a main
// `sessionId`; they stay claimable so switches never lose their provenance.
func TestClaudeDiscoverKeepsSidechainSources(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	sidechain := filepath.Join(root, "claude", "agent-task-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(sidechain), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSession(t, sidechain, `{"type":"user","uuid":"u1","isSidechain":true,"agentId":"task-1","cwd":"/repo","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"sub"}}`)

	refs, err := claudecode.Collector().Discover(ctx, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 {
		t.Fatalf("Claude discovered %d sidechain sources, want 1: %#v", len(refs), refs)
	}
	if refs[0].OwnerSessionID != "agent-task-1" {
		t.Fatalf("sidechain owner session = %q, want filename fallback", refs[0].OwnerSessionID)
	}
}
