package providers_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
	"github.com/wxxb789/symmetry/daemon/internal/collector/providers"
)

const copilotSession = "0c0a0000-0000-4000-8000-000000000031"

func TestEveryProviderDiscoversItsOwnTranscripts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, root, "claude/any-name.jsonl", claude("claude-1", "/w", "user", "hi"))
	write(t, root, "codex/rollout.jsonl", codexMeta("codex-1", "/w"))
	write(t, root, "copilot/"+copilotSession+"/events.jsonl", obj{"type": "session.start", "id": "00000000-0000-4000-8000-000000000001",
		"data": obj{"sessionId": copilotSession, "context": obj{"cwd": "/w"}}})
	for _, home := range []string{"pi", "omp", "omo"} {
		write(t, root, "."+home+"/sessions/s.jsonl", piSession(home+"-1", "/w"))
	}
	write(t, root, "dsh/s.jsonl", obj{"type": "session", "version": 2, "id": "dsh-1", "createdAt": 1760000000000})
	write(t, root, "opencode/rows.jsonl", openCodeRow("m1", "user", obj{"text": "hi"}))
	if err := os.MkdirAll(filepath.Join(root, "claude", "directory.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"claude_code": "claude-1", "codex": "codex-1", "copilot": copilotSession, "pi": "pi-1",
		"omp": "omp-1", "omo": "omo-1", "dsh": "dsh-1", "opencode": "rows",
	}
	for _, provider := range providers.All() {
		refs, err := provider.Discover(context.Background(), []string{root})
		if err != nil {
			t.Fatalf("%s: %v", provider.Kind(), err)
		}
		var ids []string
		for _, ref := range refs {
			ids = append(ids, ref.NativeSessionID)
			if ref.Kind != provider.Kind() || ref.Binding != (collector.Binding{}) || ref.WorktreeToplevel != "" {
				t.Errorf("%s: discovery inferred provenance: %+v", provider.Kind(), ref)
			}
		}
		if !slices.Contains(ids, want[provider.Kind()]) {
			t.Errorf("%s: discovered %v", provider.Kind(), ids)
		}
		// OpenCode's loose row shape also claims the Copilot header, which
		// yields no turns under its decoder.
		if provider.Kind() != "opencode" && len(ids) != 1 {
			t.Errorf("%s: discovered %v", provider.Kind(), ids)
		}
	}
}

func TestSourceIDsAreOpaqueAndResumeAcrossEngines(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, root, "project-x/session.jsonl", claude("s", root, "user", "hi"))
	e := newEnv(t, root)
	e.sync()
	canonical, err := filepath.EvalSymlinks(filepath.Join(root, "project-x", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	sourceID := native.OpaqueSourceID("claude_code", canonical)
	digest, ok := strings.CutPrefix(sourceID, "claude_code:")
	if !ok || len(digest) != 64 || strings.Contains(sourceID, "project-x") {
		t.Fatalf("source id = %q", sourceID)
	}
	if _, found, err := e.store.Load(context.Background(), sourceID); err != nil || !found {
		t.Fatalf("no cursor under the source id: %v %v", found, err)
	}
	e.sync()
	if len(e.wire.attempts) != 1 {
		t.Fatalf("uploads = %d", len(e.wire.attempts))
	}
}
