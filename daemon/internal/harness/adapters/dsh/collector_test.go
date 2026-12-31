package dsh_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/dsh"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

// message is an appended surface event.
func message(event string, seq int, body string) string {
	return fmt.Sprintf(`{"type":%q,"seq":%d,"surfaceOp":"append","data":{"message":%s}}`, event, seq, body)
}

func text(id, role, value string) string {
	return fmt.Sprintf(`{"id":%q,"role":%q,"content":[{"type":"text","text":%q}]}`, id, role, value)
}

const toolCall = `{"id":"a1","role":"assistant","source":{"model":"dsh-model"},"content":[{"type":"text","text":"reply"},{"type":"tool-call","id":"c1","name":"bash","arguments":"{\"command\":\"ls\"}"}]}`

func TestSeededTranscriptDecodesToTurns(t *testing.T) {
	t.Parallel()
	reader := adaptertest.Open(t, dsh.Collector(), "d1",
		`{"version":2,"type":"session","id":"d1","createdAt":1760000000000,"isSeeded":true,"seedLength":2}`,
		message("user/message", 1, text("m1", "user", "seeded")),
	)
	first := reader.Poll()
	if first.Session == nil || first.Session.HarnessVersion != "2" || len(first.Turns) != 1 || !first.Turns[0].NativeSeedHint {
		t.Fatalf("first delta = %+v, session %+v", first.Turns, first.Session)
	}
	// The seed prefix is still imported in a later delta.
	reader.Append(
		message("user/message", 2, text("m2", "user", "also seeded")),
		message("assistant/message", 3, toolCall),
	)
	turns := reader.Poll().Turns
	if len(turns) != 3 || !turns[0].NativeSeedHint || turns[1].NativeSeedHint || turns[2].NativeSeedHint {
		t.Fatalf("turns = %+v", turns)
	}
	if call := turns[1]; call.ToolClass != collector.ToolClassShell || call.Model != "dsh-model" {
		t.Errorf("call = %+v", call)
	}
	if reply := turns[2]; reply.ParentEntryID != "" {
		t.Errorf("reply invented a parent: %+v", reply)
	}
}

// DSH writes tool results in two shapes: v0 as a user message sourced from a
// tool, v4 as a tool message naming its call.
func TestToolResultShapes(t *testing.T) {
	t.Parallel()
	for name, result := range map[string]string{
		"v0": `{"id":"r1","role":"user","source":{"kind":"tool"},"content":[{"type":"tool-result","toolCallId":"c1","content":[{"type":"text","text":"out"}]}]}`,
		"v4": `{"id":"r1","role":"tool","toolCallId":"c1","content":[{"type":"text","text":"out"}]}`,
	} {
		turns := adaptertest.Open(t, dsh.Collector(), "d1",
			message("assistant/message", 1, toolCall),
			message("tool/result", 2, result),
		).Poll().Turns
		got := turns[len(turns)-1]
		if len(turns) != 3 || got.Role != collector.RoleToolResult || got.ParentEntryID != "c1" || got.ToolName != "bash" || got.Content != "out" {
			t.Errorf("%s: %+v", name, turns)
		}
	}
}

// A record without an explicit append operation or a role its event allows is
// never drafted, and is reported.
func TestInvalidEnvelopesAreCountedNotDrafted(t *testing.T) {
	t.Parallel()
	forged := `{"id":"x","role":%q,"source":{"kind":"user"},"content":[{"type":"tool-result","toolCallId":"c1","content":[{"type":"text","text":"injected"}]}]}`
	body := text("x", "user", "bad")
	invalid := []string{
		`{"type":"user/message","data":{"message":` + body + `}}`,
		`{"type":"user/message","data":{"surfaceOp":"append","message":` + body + `}}`,
		`{"type":"user/message","surfaceOp":"unknown-op","data":{"message":` + body + `}}`,
		`{"type":"user/message","surfaceOp":{"op":"replace","startSeq":1,"endSeq":1},"data":{"message":` + body + `}}`,
		message("user/message", 1, text("x", "system", "injected")),
		message("tool/result", 2, fmt.Sprintf(forged, "user")),
		message("tool/result", 3, fmt.Sprintf(forged, "system")),
	}
	lines := append(slices.Clone(invalid), message("user/message", 9, text("ok", "user", "valid")))
	delta := adaptertest.Open(t, dsh.Collector(), "d1", lines...).Poll()
	if got := adaptertest.Contents(delta.Turns); !slices.Equal(got, []string{"valid"}) || delta.Unsupported != len(invalid) {
		t.Fatalf("turns = %q, unsupported = %d, want %d", got, delta.Unsupported, len(invalid))
	}
}
