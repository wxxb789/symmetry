package codex_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

const (
	noise = `{"type":"ignored_noise"}`
	meta  = `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"c1","cwd":"/repo","git":{"branch":"dev"}}}`
)

func turnContext(turn, model string) string {
	return fmt.Sprintf(`{"type":"turn_context","payload":{"turn_id":%q,"model":%q}}`, turn, model)
}

// canonical is a response_item message; event is its event_msg mirror, stamped
// later as Codex writes it.
func canonical(role, id, text string) string {
	return fmt.Sprintf(`{"timestamp":"2026-01-01T00:00:01.000Z","type":"response_item","payload":{"type":"message","role":%q,"id":%q,"content":[{"type":"text","text":%q}]}}`, role, id, text)
}

func event(role, text string) string {
	kind := "user_message"
	if role == "assistant" {
		kind = "agent_message"
	}
	return fmt.Sprintf(`{"timestamp":"2026-01-01T00:00:01.010Z","type":"event_msg","payload":{"type":%q,"message":%q}}`, kind, text)
}

// toolRecord is one response_item of the given payload fields.
func toolRecord(fields map[string]any) string {
	line, err := json.Marshal(map[string]any{"type": "response_item", "payload": fields})
	if err != nil {
		panic(err)
	}
	return string(line)
}

func functionCall(id, name, arguments string) string {
	return toolRecord(map[string]any{"type": "function_call", "call_id": id, "name": name, "arguments": arguments})
}

func customCall(id, name, input string) string {
	return toolRecord(map[string]any{"type": "custom_tool_call", "call_id": id, "name": name, "input": input})
}

func callOutput(id, output string) string {
	return toolRecord(map[string]any{"type": "function_call_output", "call_id": id, "output": output})
}

func TestTranscriptDecodesToTurns(t *testing.T) {
	t.Parallel()
	reader := adaptertest.Open(t, codex.Collector(), "c1",
		meta,
		turnContext("turn-1", "gpt-x"),
		canonical("user", "m1", "build it"),
		functionCall("call1", "exec_command", `{"cmd":"ls"}`),
		callOutput("call1", "a.go"),
		canonical("assistant", "m2", "done"),
		`{"type":"compacted","payload":{"message":"brief"}}`,
		// A second session header marks a replayed parent transcript.
		`{"type":"session_meta","payload":{"id":"parent"}}`,
		functionCall("call2", "read_file", `{"file_path":"/repo/a.go"}`),
	)
	delta := reader.Poll()
	if delta.Session == nil || delta.Session.GitBranch != "dev" || delta.Session.NativeSessionID != "c1" {
		t.Fatalf("session = %+v", delta.Session)
	}
	roles := []collector.Role{}
	for _, draft := range delta.Turns {
		roles = append(roles, draft.Role)
	}
	want := []collector.Role{
		collector.RoleUser, collector.RoleToolCall, collector.RoleToolResult,
		collector.RoleAssistant, collector.RoleCompaction, collector.RoleToolCall,
	}
	if !slices.Equal(roles, want) {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
	if result := delta.Turns[2]; result.ParentEntryID != "call1" || result.ToolName != "exec_command" ||
		result.ToolClass != collector.ToolClassShell || result.Content != "a.go" {
		t.Errorf("result = %+v", result)
	}
	if reply := delta.Turns[3]; reply.Model != "gpt-x" || reply.Content != "done" || reply.NativeSeedHint {
		t.Errorf("reply = %+v", reply)
	}
	if delta.Turns[4].Content != "brief" || !delta.Turns[5].NativeSeedHint {
		t.Errorf("compaction %+v, replayed call %+v", delta.Turns[4], delta.Turns[5])
	}

	// The replay mark and the pending call survive into the next delta.
	reader.Append(callOutput("call2", "package a"))
	next := reader.Poll()
	if len(next.Turns) != 1 || !next.Turns[0].NativeSeedHint || next.Turns[0].ToolName != "read_file" ||
		next.Turns[0].ToolClass != collector.ToolClassFile || !slices.Equal(next.Turns[0].FilesTouched, []string{"/repo/a.go"}) {
		t.Fatalf("result across deltas = %+v", next.Turns)
	}
}

const (
	completePatch = "*** Begin Patch\n*** Update File: in.go\n*** End Patch"
	addPatch      = "*** Begin Patch\n*** Add File: new.go\n+package p\n*** End Patch"
)

func TestToolCallClassification(t *testing.T) {
	t.Parallel()
	function := func(name, arguments string) map[string]any {
		return map[string]any{"type": "function_call", "name": name, "arguments": arguments}
	}
	custom := func(name, input string) map[string]any {
		return map[string]any{"type": "custom_tool_call", "name": name, "input": input}
	}
	patchAndPath, _ := json.Marshal(map[string]string{"input": completePatch, "path": "/etc/passwd"})
	const file, shell, mcp, other = collector.ToolClassFile, collector.ToolClassShell, collector.ToolClassMCP, collector.ToolClassOther
	read := []string{"/repo/a.go"}
	cases := []struct {
		name     string
		payload  map[string]any
		class    collector.ToolClass
		overflow bool
		files    []string
	}{
		{"exec_command", function("exec_command", `{"cmd":"ls"}`), shell, false, nil},
		{"shell_command", function("shell_command", `{"command":"ls"}`), shell, false, nil},
		{"command argument", function("provider_specific", `{"command":"ls"}`), shell, false, nil},
		{"local_shell_call", map[string]any{"type": "local_shell_call"}, shell, false, nil},
		{"documented read_file", function("read_file", `{"file_path":"/repo/a.go"}`), file, false, read},
		{"mcp prefix", function("mcp__github__get_file", `{"path":"/repo/a.go"}`), mcp, false, read},
		{"unknown tool", function("mystery", `{}`), other, false, nil},
		{"custom call with a file-like name", custom("read_file", `{"path":"/repo/a.go"}`), other, false, read},
		{"undocumented argument key", function("read_file", `{"path":"/repo/a.go","extra_source":"/etc/passwd"}`), other, false, read},

		{"complete patch document", custom("apply_patch", addPatch), file, false, []string{"new.go"}},
		{"competing arguments and input", map[string]any{"type": "custom_tool_call", "name": "apply_patch", "arguments": `{"path":"in.go"}`, "input": completePatch}, other, true, nil},
		{"extra key beside the patch", function("apply_patch", string(patchAndPath)), other, true, nil},
		{"path-only decoy", function("apply_patch", `{"path":"in.go"}`), other, true, nil},
		{"missing End Patch", custom("apply_patch", "*** Begin Patch\n*** Update File: in.go\n"), other, true, nil},
		{"unknown directive", custom("apply_patch", "*** Begin Patch\n*** Copy File: /etc/passwd\n*** Update File: in.go\n*** End Patch"), other, true, nil},
	}
	lines := []string{meta}
	for i, c := range cases {
		c.payload["call_id"] = fmt.Sprintf("c%d", i)
		lines = append(lines, toolRecord(c.payload))
	}
	turns := adaptertest.Open(t, codex.Collector(), "c1", lines...).Poll().Turns
	if len(turns) != len(cases) {
		t.Fatalf("calls = %d, want %d", len(turns), len(cases))
	}
	for i, c := range cases {
		got := turns[i]
		if got.ToolClass != c.class || got.TargetOverflow != c.overflow || !slices.Equal(got.FilesTouched, c.files) {
			t.Errorf("%s: class=%s overflow=%v files=%v, want %s %v %v", c.name, got.ToolClass, got.TargetOverflow, got.FilesTouched, c.class, c.overflow, c.files)
		}
	}
}

// A result arriving in a later delta is classified from the call record the
// cursor points at. A call that cannot be trusted again must not authorize an
// ad-hoc result body.
func TestLaterResultOfAnUntrustedCallIsOmittedFromAdHocUpload(t *testing.T) {
	t.Parallel()
	read := functionCall("c1", "read_file", `{"file_path":"ok.go"}`)
	patch := customCall("c1", "apply_patch", completePatch)
	competing := toolRecord(map[string]any{"type": "custom_tool_call", "call_id": "c1", "name": "apply_patch", "arguments": `{"path":"ok.go"}`, "input": completePatch})
	cases := []struct {
		name, call, rewritten string
		omitted               bool
	}{
		{name: "intact read", call: read},
		{name: "intact patch", call: patch},
		{name: "ambiguous patch", call: competing, omitted: true},
		{name: "call record rewritten in place", call: read, rewritten: strings.Replace(read, "ok.go", "xx.go", 1), omitted: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, name := range []string{"ok.go", "xx.go", "in.go"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte("package p"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The call sits outside the head and tail windows that detect a
			// rewritten file, so only the record fingerprint can notice.
			path := filepath.Join(root, "rollout.jsonl")
			header := fmt.Sprintf(`{"type":"session_meta","payload":{"id":"c1","cwd":%q}}`, root)
			window := adaptertest.Repeat(fmt.Sprintf(`{"type":"ignored_noise","pad":%q}`, strings.Repeat("x", 1024)), 66)
			lines := slices.Concat([]string{header}, window, []string{c.call}, window)
			adaptertest.Write(t, path, lines...)
			engine := adaptertest.NewEngine(t, codex.Collector(), root)
			engine.AdHoc = true
			engine.MustSync()
			if c.rewritten != "" {
				file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				offset := len(strings.Join(lines[:len(window)+1], "\n")) + 1
				_, err = file.WriteAt([]byte(c.rewritten), int64(offset))
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			adaptertest.Append(t, path, callOutput("c1", "RESULT BODY"))
			engine.MustSync()
			got := engine.Contents()
			last := got[len(got)-1]
			want := "RESULT BODY"
			if c.omitted {
				want = collector.OmittedAdHocScope
			}
			if last != want {
				t.Fatalf("result body = %q, want %q (turns %q)", last, want, got)
			}
			lost := slices.ContainsFunc(engine.Errors, func(err error) bool { return errors.Is(err, collector.ErrUnsupportedRecord) })
			if lost != (c.rewritten != "") {
				t.Fatalf("unsupported record reported = %v: %v", lost, engine.Errors)
			}
		})
	}
}
