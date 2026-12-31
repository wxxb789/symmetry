package opencode_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/opencode"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

func TestJSONLRowsDecodeAndReviseIndividually(t *testing.T) {
	t.Parallel()
	const (
		shell   = `{"id":"m1","type":"shell","data":{"command":"ls","output":"a.go","exit":0,"callID":"sh1"}}`
		generic = `{"id":"g1","role":"user","content":"prompt"}`
		reply   = `{"id":"m2","type":"assistant","data":{"content":[{"type":"text","text":"one"},{"type":"tool","id":"c1","name":"read","state":{"status":"completed","input":{"path":"a.go"},"output":"body"}}]}}`
	)
	reader := adaptertest.Open(t, opencode.Collector(), "oc1", shell, generic, reply)
	first := reader.Poll()
	turns := first.Turns
	if len(turns) != 6 {
		t.Fatalf("turns = %+v", turns)
	}
	entry := func(id string) collector.TurnDraft { return adaptertest.Entry(t, turns, id) }
	// The command stays in the payload, where it is scrubbed as structure.
	if call := entry("sh1"); call.ToolName != "bash" || call.ToolClass != collector.ToolClassShell ||
		call.Content != "" || !strings.Contains(string(call.StructuredPayload), `"command":"ls"`) {
		t.Errorf("shell call = %+v", call)
	}
	if result := entry("sh1:result"); result.Content != "a.go" || !strings.Contains(string(result.StructuredPayload), `"exit_code":0`) {
		t.Errorf("shell result = %+v", result)
	}
	if got := entry("g1"); got.Role != collector.RoleUser || got.Content != "prompt" {
		t.Errorf("generic row = %+v", got)
	}
	if call := entry("c1"); call.ToolClass != collector.ToolClassFile || !slices.Equal(call.FilesTouched, []string{"a.go"}) {
		t.Errorf("tool call = %+v", call)
	}
	if result := entry("c1:result"); result.ParentEntryID != "c1" || result.Content != "body" {
		t.Errorf("tool result = %+v", result)
	}

	// An appended row is new work only; an edited row re-emits only itself.
	reader.Append(`{"id":"m3","type":"user","data":{"text":"next"}}`)
	appended := reader.Poll()
	if got := adaptertest.Contents(appended.Turns); appended.Rewritten || !slices.Equal(got, []string{"next"}) {
		t.Fatalf("append = %q", got)
	}
	adaptertest.Write(t, reader.Ref.Path, shell, `{"id":"g1","updated_at":2,"role":"user","content":"edited"}`, reply,
		`{"id":"m3","type":"user","data":{"text":"next"}}`)
	revised := reader.Poll()
	if got := adaptertest.Contents(revised.Turns); revised.Rewritten || !slices.Equal(got, []string{"edited"}) {
		t.Fatalf("revision = %q", got)
	}
}
