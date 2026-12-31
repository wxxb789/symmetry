package claudecode_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

func record(kind, uuid, content, extra string) string {
	return fmt.Sprintf(`{"type":%q,"uuid":%q,"sessionId":"s1",%s"timestamp":"2026-01-01T00:00:00Z","message":{"role":%q,"model":"claude-x","content":%s}}`,
		kind, uuid, extra, kind, content)
}

func TestTranscriptDecodesToTurns(t *testing.T) {
	t.Parallel()
	reader := adaptertest.Open(t, claudecode.Collector(), "s1",
		record("user", "u1", `"hello"`, `"gitBranch":"main",`),
		record("assistant", "a1", `[{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/repo/a.go"}}]`, ""),
		record("user", "u2", `[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"package a"}]}]`, ""),
		record("assistant", "a2", `[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"ls"}}]`, ""),
		`{"type":"user","uuid":"u3","sessionId":"other","isCompactSummary":true,"message":{"role":"user","content":"brief"}}`,
	)
	delta := reader.Poll()
	if delta.Session == nil || delta.Session.GitBranch != "main" || delta.Session.NativeSessionID != "s1" {
		t.Fatalf("session = %+v", delta.Session)
	}
	roles := []collector.Role{}
	for _, turn := range delta.Turns {
		roles = append(roles, turn.Role)
	}
	const user, assistant, call, result = collector.RoleUser, collector.RoleAssistant, collector.RoleToolCall, collector.RoleToolResult
	want := []collector.Role{user, call, assistant, result, call, collector.RoleCompaction}
	if !slices.Equal(roles, want) {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
	if read := adaptertest.Entry(t, delta.Turns, "t1"); read.ToolClass != collector.ToolClassFile ||
		read.Model != "claude-x" || !slices.Equal(read.FilesTouched, []string{"/repo/a.go"}) {
		t.Errorf("call = %+v", read)
	}
	if got := adaptertest.Entry(t, delta.Turns, "u2:t1"); got.ToolName != "Read" || got.ParentEntryID != "t1" || got.Content != "package a" {
		t.Errorf("result = %+v", got)
	}
	// A record naming another session is replayed history.
	if brief := delta.Turns[5]; brief.Content != "brief" || !brief.NativeSeedHint {
		t.Errorf("compaction = %+v", brief)
	}

	// The call's context survives to a result in a later delta.
	reader.Append(record("user", "u4", `[{"type":"tool_result","tool_use_id":"t2","content":"a.go"}]`, ""))
	next := reader.Poll().Turns
	if len(next) != 1 || next[0].ToolName != "Bash" || next[0].ToolClass != collector.ToolClassShell {
		t.Fatalf("later result = %+v", next)
	}
}

// Every collector walks the same roots, so Claude claims only headers that
// Claude writes.
func TestDiscoveryClaimsOnlyClaudeHeaders(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, header := range map[string]string{
		"claude/main.jsonl":      record("user", "u1", `"hello"`, ""),
		"claude/agent-a1.jsonl":  `{"type":"user","sessionId":"s1","isSidechain":true,"agentId":"a1"}`,
		"claude/agent-own.jsonl": `{"type":"user","isSidechain":true,"agentId":"task-1"}`,
		"pi/pi-1.jsonl":          `{"type":"session","id":"pi-1","timestamp":"2026-01-01T00:00:00Z","title":"pi"}`,
		"omp/omp-1.jsonl":        `{"type":"session","id":"omp-1","title":"omp"}`,
		"omo/omo-1.jsonl":        `{"type":"session","id":"omo-1","title":"omo"}`,
		"codex/c-1.jsonl":        `{"type":"session_meta","payload":{"id":"codex-1"}}`,
		"opencode/oc-1.jsonl":    `{"session_id":"oc-1","role":"user","content":"hello"}`,
	} {
		adaptertest.Write(t, filepath.Join(root, filepath.FromSlash(name)), header)
	}
	refs, err := claudecode.Collector().Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	for _, ref := range refs {
		owners[filepath.Base(ref.Path)] = ref.OwnerSessionID
	}
	if len(refs) != 3 || owners["main.jsonl"] != "s1" || owners["agent-a1.jsonl"] != "s1" || owners["agent-own.jsonl"] != "agent-own" {
		t.Fatalf("claimed sources and owners = %v", owners)
	}
	ids := map[string]bool{}
	for _, ref := range refs {
		ids[ref.NativeSessionID] = true
	}
	if len(ids) != len(refs) {
		t.Fatalf("main and sidechain sessions collide: %v", ids)
	}
}
