package pi_test

import (
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/pi"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

// OMP and OmO share this decoder under their own kind.
func TestTranscriptDecodesToTurns(t *testing.T) {
	t.Parallel()
	reader := adaptertest.Open(t, pi.Collector("omp"), "p1",
		`{"type":"session","id":"p1","timestamp":"2026-01-01T00:00:00Z","title":"work"}`,
		`{"type":"model_change","id":"mc","modelId":"pi-model"}`,
		`{"type":"message","id":"u1","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
		`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"hi"},{"type":"toolCall","id":"tc1","name":"read","arguments":{"path":"/repo/x.go"}}]}}`,
		`{"type":"message","id":"r1","message":{"role":"toolResult","toolCallId":"tc1","content":[{"type":"text","text":"data"}]}}`,
		`{"type":"message","id":"a2","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc2","name":"bash","arguments":{"command":"ls"}}]}}`,
		`{"type":"compaction","id":"cmp","summary":"sum"}`,
	)
	delta := reader.Poll()
	if delta.Session == nil || delta.Session.HarnessKind != "omp" || delta.Session.Title != "work" {
		t.Fatalf("session = %+v", delta.Session)
	}
	ids := []string{}
	for _, turn := range delta.Turns {
		ids = append(ids, turn.NativeEntryID)
	}
	if want := []string{"u1", "tc1", "a1", "r1", "tc2", "cmp"}; !slices.Equal(ids, want) {
		t.Fatalf("entries = %v, want %v", ids, want)
	}
	if call := delta.Turns[1]; call.Role != collector.RoleToolCall || call.ToolClass != collector.ToolClassFile ||
		call.Model != "pi-model" || !slices.Equal(call.FilesTouched, []string{"/repo/x.go"}) {
		t.Errorf("call = %+v", call)
	}
	if result := delta.Turns[3]; result.Role != collector.RoleToolResult || result.ToolName != "read" ||
		result.ParentEntryID != "tc1" || result.Content != "data" {
		t.Errorf("result = %+v", result)
	}
	if delta.Turns[5].Role != collector.RoleCompaction || delta.Turns[5].Content != "sum" {
		t.Errorf("compaction = %+v", delta.Turns[5])
	}

	reader.Append(`{"type":"message","id":"r2","message":{"role":"toolResult","toolCallId":"tc2","content":"a.go"}}`)
	next := reader.Poll().Turns
	if len(next) != 1 || next[0].ToolName != "bash" || next[0].ToolClass != collector.ToolClassShell {
		t.Fatalf("result across deltas = %+v", next)
	}
}
