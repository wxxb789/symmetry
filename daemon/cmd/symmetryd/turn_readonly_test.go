package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A write in the snapshot is refused by the OS, or caught by the post-turn
// digest where the directory mode is not enforced.
func TestReadOnlyTurnCannotReachTheLiveCheckout(t *testing.T) {
	t.Parallel()
	f := newRunFixture(t, "readonly")
	script := append(agent{"write README.md EVIL", "write evil.txt EVIL"}, codexTurn(codexReply("done"))...)
	_, err := f.runTurn(t, []string{"codex", "exec", "--sandbox", "read-only", "--json", "--model", script.encode()}, nil)
	if err != nil && !strings.Contains(err.Error(), "readonly boundary violation") {
		t.Fatal(err)
	}
	if got := f.repo.Git(t, "status", "--porcelain"); got != "" {
		t.Fatalf("live checkout changed: %s", got)
	}
	if content, _ := os.ReadFile(filepath.Join(f.repo.Dir, "README.md")); string(content) != "template\n" {
		t.Fatalf("README = %q", content)
	}
	if state := f.end(t).State; err != nil && state != "failed" {
		t.Fatalf("mutated snapshot ended %s", state)
	}
}

func TestMutatedReadOnlySnapshotIsDetected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	before, err := hashTreeReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	created, _ := hashTreeReadOnly(dir)
	if err := os.WriteFile(filepath.Join(dir, "new"), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	edited, _ := hashTreeReadOnly(dir)
	if before == created || created == edited {
		t.Fatalf("digest ignores a mutation: %s %s %s", before, created, edited)
	}
}
