package providers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

func writeSession(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendSession(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func parseProvider(
	t *testing.T,
	provider collector.Provider,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) collector.ParseDelta {
	t.Helper()
	delta, err := provider.ParseIncremental(context.Background(), ref, cursor)
	if err != nil {
		t.Fatal(err)
	}
	return delta
}

func advanceCursor(ref collector.SourceRef, cursor collector.SourceCursor, delta collector.ParseDelta) collector.SourceCursor {
	last := len(delta.Turns)
	if delta.IncarnationSeq == cursor.IncarnationSeq {
		last += cursor.LastTurnSeq
	}
	return collector.SourceCursor{
		SourceID: ref.SourceID,
		IncarnationState: collector.IncarnationState{
			FileID:          delta.FileID,
			IncarnationSeq:  delta.IncarnationSeq,
			CommittedOffset: delta.NextOffset,
			PrefixSHA256:    delta.PrefixSHA256,
			TailSHA256:      delta.TailSHA256,
			LastTurnSeq:     last,
			Continuation:    delta.Continuation,
		},
		RowDigests: delta.RowDigests,
	}
}

func draftWithEntry(drafts []collector.TurnDraft, entryID string) (collector.TurnDraft, bool) {
	for _, draft := range drafts {
		if draft.NativeEntryID == entryID {
			return draft, true
		}
	}
	return collector.TurnDraft{}, false
}

func draftWithRole(drafts []collector.TurnDraft, role collector.Role) (collector.TurnDraft, bool) {
	for _, draft := range drafts {
		if draft.Role == role {
			return draft, true
		}
	}
	return collector.TurnDraft{}, false
}

func refFor(path, sessionID string) collector.SourceRef {
	return collector.SourceRef{
		Kind:            "test",
		SourceID:        "test:" + path,
		Path:            path,
		NativeSessionID: sessionID,
		Binding:         collector.Binding{Origin: collector.OriginSymmetryRun, RepositorySlug: "symmetry"},
	}
}

const claudeFirst = `{"type":"user","uuid":"u1","parentUuid":null,"sessionId":"s1","cwd":"/repo","gitBranch":"main","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hello"}}`

func TestClaudeParserMultiTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	writeSession(t, path,
		claudeFirst,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"s1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","model":"claude-x","content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/repo/a.go"}}]}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"s1","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"package a"}]}]}}`,
		`{"type":"user","uuid":"u3","parentUuid":"u2","sessionId":"other","isCompactSummary":true,"timestamp":"2026-01-01T00:00:03Z","message":{"role":"user","content":"brief"}}`,
	)
	delta := parseProvider(t, Claude{}, refFor(path, "s1"), collector.SourceCursor{})
	if delta.Session == nil || delta.Session.GitBranch != "main" || delta.Session.NativeSessionID != "s1" {
		t.Fatalf("session metadata = %#v", delta.Session)
	}
	if len(delta.Turns) != 5 {
		t.Fatalf("drafts = %d: %#v", len(delta.Turns), delta.Turns)
	}
	call, ok := draftWithEntry(delta.Turns, "t1")
	if !ok || call.Role != collector.RoleToolCall || call.ToolName != "Read" ||
		call.ToolClass != collector.ToolClassFile ||
		len(call.FilesTouched) != 1 || call.FilesTouched[0] != "/repo/a.go" {
		t.Fatalf("tool call = %#v", call)
	}
	result, ok := draftWithRole(delta.Turns, collector.RoleToolResult)
	if !ok || result.ToolName != "Read" || result.Content != "package a" ||
		result.ParentEntryID != "t1" || result.NativeEntryID != "u2:t1" || result.ToolClass != collector.ToolClassFile {
		t.Fatalf("tool result = %#v", result)
	}
	compaction, ok := draftWithRole(delta.Turns, collector.RoleCompaction)
	if !ok || compaction.Content != "brief" || !compaction.NativeSeedHint {
		t.Fatalf("compaction = %#v", compaction)
	}
}

func TestClaudeParserHoldsPartialLineUntilNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	writeSession(t, path, claudeFirst)
	assistant := `{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"s1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":"later"}}`
	appendSession(t, path, assistant)
	ref := refFor(path, "s1")
	first := parseProvider(t, Claude{}, ref, collector.SourceCursor{})
	if len(first.Turns) != 1 {
		t.Fatalf("first parse drafts = %d", len(first.Turns))
	}
	cursor := advanceCursor(ref, collector.SourceCursor{}, first)
	second := parseProvider(t, Claude{}, ref, cursor)
	if len(second.Turns) != 0 || second.NextOffset != first.NextOffset || second.Rewritten {
		t.Fatalf("partial line must be ignored: %#v", second)
	}
	appendSession(t, path, "\n")
	third := parseProvider(t, Claude{}, ref, cursor)
	if len(third.Turns) != 1 || third.Turns[0].NativeEntryID != "a1" || third.Rewritten {
		t.Fatalf("completed line not emitted once: %#v", third)
	}
	fourth := parseProvider(t, Claude{}, ref, advanceCursor(ref, cursor, third))
	if len(fourth.Turns) != 0 {
		t.Fatalf("duplicate emission: %#v", fourth.Turns)
	}
}

func TestClaudeResultResolvesCallAcrossDeltas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	writeSession(t, path,
		claudeFirst,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"s1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/repo/a.go"}}]}}`,
	)
	ref := refFor(path, "s1")
	first := parseProvider(t, Claude{}, ref, collector.SourceCursor{})
	if len(first.Continuation) == 0 {
		t.Fatal("pending call state was not persisted with the delta")
	}
	cursor := advanceCursor(ref, collector.SourceCursor{}, first)
	appendSession(t, path, `{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"s1","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"package a"}]}]}}`+"\n")
	second := parseProvider(t, Claude{}, ref, cursor)
	if len(second.Turns) != 1 {
		t.Fatalf("drafts = %#v", second.Turns)
	}
	result := second.Turns[0]
	if result.ToolName != "Read" || result.ToolClass != collector.ToolClassFile ||
		len(result.ToolTargets) != 1 || result.ToolTargets[0].Path != "/repo/a.go" {
		t.Fatalf("result lost its call context across deltas: %#v", result)
	}
}

func TestCodexParserMultiTurnAndImportedReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"c1","cwd":"/repo","git":{"branch":"dev"}}}`,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"model":"gpt-x","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"build it"}]}}`,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"event_msg","payload":{"type":"user_message","message":"build it"}}`,
		`{"timestamp":"2026-01-01T00:00:03Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"call1","arguments":"{\"command\":\"ls\"}"}}`,
		`{"timestamp":"2026-01-01T00:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call1","output":"a.go"}}`,
		`{"timestamp":"2026-01-01T00:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m2","content":[{"type":"output_text","text":"done"}]}}`,
		`{"timestamp":"2026-01-01T00:00:09Z","type":"event_msg","payload":{"type":"agent_message","message":"event reply"}}`,
		`{"timestamp":"2026-01-01T00:00:06Z","type":"session_meta","payload":{"id":"c2"}}`,
		`{"timestamp":"2026-01-01T00:00:07Z","type":"response_item","payload":{"type":"message","role":"user","id":"m3","content":[{"type":"input_text","text":"parent history"}]}}`,
		`{"timestamp":"2026-01-01T00:00:08Z","type":"compacted","payload":{"message":"summary"}}`,
	)
	delta := parseProvider(t, Codex{}, refFor(path, "c1"), collector.SourceCursor{})
	if delta.Session == nil || delta.Session.GitBranch != "dev" || delta.Session.NativeSessionID != "c1" {
		t.Fatalf("session = %#v", delta.Session)
	}
	if len(delta.Turns) != 7 {
		t.Fatalf("drafts = %d: %#v", len(delta.Turns), delta.Turns)
	}
	for _, draft := range delta.Turns {
		if draft.Role == collector.RoleUser && draft.Content == "build it" && !draft.NativeSeedHint {
			break
		}
	}
	assistant, _ := draftWithRole(delta.Turns, collector.RoleAssistant)
	if assistant.Model != "gpt-x" || assistant.Content != "done" || assistant.NativeSeedHint {
		t.Fatalf("assistant = %#v", assistant)
	}
	result, _ := draftWithRole(delta.Turns, collector.RoleToolResult)
	if result.ToolName != "exec_command" || result.ToolClass != collector.ToolClassShell ||
		result.Content != "a.go" || result.ParentEntryID != "call1" {
		t.Fatalf("tool result = %#v", result)
	}
	call, ok := draftWithEntry(delta.Turns, "call1")
	if !ok || call.ToolClass != collector.ToolClassShell {
		t.Fatalf("codex shell spelling was not classified: %#v", call)
	}
	imported, ok := draftWithEntry(delta.Turns, "m3")
	if !ok || !imported.NativeSeedHint {
		t.Fatalf("replayed parent turn not marked imported: %#v", imported)
	}
	compaction, _ := draftWithRole(delta.Turns, collector.RoleCompaction)
	if compaction.Content != "summary" || !compaction.NativeSeedHint {
		t.Fatalf("compaction = %#v", compaction)
	}
}

func TestCodexDeduplicatesRepresentationsAcrossDeltas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"c1"}}`,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"event_msg","payload":{"type":"user_message","message":"continue"}}`,
	)
	ref := refFor(path, "c1")
	first := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(first.Turns) != 1 {
		t.Fatalf("event prompt = %#v", first.Turns)
	}
	cursor := advanceCursor(ref, collector.SourceCursor{}, first)
	appendSession(t, path,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}}`+"\n"+
			`{"timestamp":"2026-01-01T00:00:03Z","type":"turn_context","payload":{"turn_id":"turn-2"}}`+"\n"+
			`{"timestamp":"2026-01-01T00:00:04Z","type":"event_msg","payload":{"type":"user_message","message":"continue"}}`+"\n",
	)
	second := parseProvider(t, Codex{}, ref, cursor)
	if len(second.Turns) != 1 {
		t.Fatalf("canonical replay was not deduplicated: %#v", second.Turns)
	}
	if second.Turns[0].Content != "continue" {
		t.Fatalf("second turn = %#v", second.Turns[0])
	}
	third := parseProvider(t, Codex{}, ref, advanceCursor(ref, cursor, second))
	if len(third.Turns) != 0 {
		t.Fatalf("stable file re-emitted: %#v", third.Turns)
	}
}

func TestPiFamilyParserMultiTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeSession(t, path,
		`{"type":"session","id":"p1","cwd":"/repo","timestamp":"2026-01-01T00:00:00Z","title":"work","version":3}`,
		`{"type":"model_change","id":"mc","timestamp":"2026-01-01T00:00:01Z","modelId":"pi-model"}`,
		`{"type":"message","id":"u1","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-01-01T00:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"hi"},{"type":"toolCall","id":"tc1","name":"read","arguments":{"path":"/repo/x.go"}}]}}`,
		`{"type":"message","id":"r1","parentId":"a1","timestamp":"2026-01-01T00:00:04Z","message":{"role":"toolResult","toolCallId":"tc1","content":[{"type":"text","text":"data"}]}}`,
		`{"type":"compaction","id":"cmp","parentId":"r1","timestamp":"2026-01-01T00:00:05Z","summary":"sum"}`,
	)
	delta := parseProvider(t, PiFamily{KindName: "omp"}, refFor(path, "p1"), collector.SourceCursor{})
	if delta.Session == nil || delta.Session.HarnessKind != "omp" || delta.Session.Title != "work" {
		t.Fatalf("session = %#v", delta.Session)
	}
	if len(delta.Turns) != 5 {
		t.Fatalf("drafts = %d: %#v", len(delta.Turns), delta.Turns)
	}
	call, ok := draftWithEntry(delta.Turns, "tc1")
	if !ok || call.ToolName != "read" || call.Model != "pi-model" || len(call.FilesTouched) != 1 ||
		call.ToolClass != collector.ToolClassFile {
		t.Fatalf("tool call = %#v", call)
	}
	result, _ := draftWithRole(delta.Turns, collector.RoleToolResult)
	if result.ToolName != "read" || result.Content != "data" || result.NativeEntryID != "r1" ||
		result.ParentEntryID != "tc1" {
		t.Fatalf("tool result = %#v", result)
	}
	compaction, _ := draftWithRole(delta.Turns, collector.RoleCompaction)
	if compaction.Content != "sum" {
		t.Fatalf("compaction = %#v", compaction)
	}
}

func TestPiResultResolvesCallAcrossDeltas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeSession(t, path,
		`{"type":"session","id":"p1","cwd":"/repo","timestamp":"2026-01-01T00:00:00Z"}`,
		`{"type":"message","id":"a1","timestamp":"2026-01-01T00:00:03Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc1","name":"read","arguments":{"path":"/repo/x.go"}}]}}`,
	)
	ref := refFor(path, "p1")
	first := parseProvider(t, PiFamily{KindName: "omp"}, ref, collector.SourceCursor{})
	cursor := advanceCursor(ref, collector.SourceCursor{}, first)
	appendSession(t, path, `{"type":"message","id":"r1","parentId":"a1","timestamp":"2026-01-01T00:00:04Z","message":{"role":"toolResult","toolCallId":"tc1","content":[{"type":"text","text":"data"}]}}`+"\n")
	second := parseProvider(t, PiFamily{KindName: "omp"}, ref, cursor)
	if len(second.Turns) != 1 || second.Turns[0].ToolName != "read" ||
		len(second.Turns[0].ToolTargets) != 1 {
		t.Fatalf("call context lost across deltas: %#v", second.Turns)
	}
}

func TestDSHParserSeedPrefixAndToolCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeSession(t, path,
		`{"version":2,"type":"session","id":"d1","createdAt":1760000000000,"cwd":"/repo","isSeeded":true,"seedLength":2}`,
		`{"type":"user/message","seq":2,"time":1760000002000,"surfaceOp":"append","data":{"message":{"id":"m1","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"seeded prompt"}]}}}`,
		`{"type":"user/message","seq":3,"time":1760000003000,"surfaceOp":"append","data":{"message":{"id":"m2","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"new prompt"}]}}}`,
		`{"type":"assistant/message","seq":4,"time":1760000004000,"surfaceOp":"append","data":{"message":{"id":"m3","role":"assistant","source":{"kind":"model","model":"dsh-model","provider":"deepseek"},"content":[{"type":"text","text":"reply"},{"type":"tool-call","id":"c1","name":"bash","arguments":"{\"command\":\"ls\"}"}]}}}`,
		`{"type":"tool/result","seq":5,"time":1760000005000,"surfaceOp":"append","data":{"message":{"id":"m4","role":"tool","source":{"kind":"tool"},"content":[{"type":"tool-result","toolCallId":"c1","content":[{"type":"text","text":"out"}]}]}}}`,
	)
	delta := parseProvider(t, DSH{}, refFor(path, "d1"), collector.SourceCursor{})
	if delta.Session == nil || delta.Session.HarnessVersion != "2" || delta.Session.NativeSessionID != "d1" {
		t.Fatalf("session = %#v", delta.Session)
	}
	if len(delta.Turns) != 5 {
		t.Fatalf("drafts = %d: %#v", len(delta.Turns), delta.Turns)
	}
	for _, draft := range delta.Turns {
		if draft.NativeEntryID == "m1" && !draft.NativeSeedHint {
			t.Fatalf("seeded turn not marked: %#v", draft)
		}
		if draft.NativeEntryID == "m2" && draft.NativeSeedHint {
			t.Fatalf("own turn marked imported: %#v", draft)
		}
	}
	call, ok := draftWithEntry(delta.Turns, "c1")
	if !ok || call.ToolName != "bash" || call.Model != "dsh-model" || call.ToolClass != collector.ToolClassShell {
		t.Fatalf("tool call = %#v", call)
	}
	result, ok := draftWithEntry(delta.Turns, "m4:c1")
	if !ok || result.ToolName != "bash" || result.Content != "out" || result.ParentEntryID != "c1" {
		t.Fatalf("tool result = %#v", result)
	}
	text, ok := draftWithEntry(delta.Turns, "m3")
	if !ok || text.ParentEntryID != "" || text.Role != collector.RoleAssistant {
		t.Fatalf("message ancestry invented a self-link: %#v", text)
	}
}

func TestDSHReplacementEventsAreNotAppended(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeSession(t, path,
		`{"version":2,"type":"session","id":"d1","createdAt":1760000000000}`,
		`{"type":"user/message","seq":1,"time":1760000001000,"surfaceOp":{"op":"replace","startSeq":1,"endSeq":1},"data":{"message":{"id":"m1","role":"user","content":[{"type":"text","text":"replaced"}]}}}`,
		`{"type":"user/message","seq":2,"time":1760000002000,"surfaceOp":"append","data":{"message":{"id":"m2","role":"user","content":[{"type":"text","text":"appended"}]}}}`,
		`{"type":"user/message","seq":3,"time":1760000003000,"surfaceOp":"unknown-op","data":{"message":{"id":"m3","role":"user","content":[{"type":"text","text":"unknown"}]}}}`,
	)
	delta := parseProvider(t, DSH{}, refFor(path, "d1"), collector.SourceCursor{})
	if len(delta.Turns) != 1 || delta.Turns[0].NativeEntryID != "m2" {
		t.Fatalf("replacement/unknown operations were appended: %#v", delta.Turns)
	}
	if delta.Unsupported != 2 {
		t.Fatalf("unsupported records were silent: %d", delta.Unsupported)
	}
}

func TestDSHRejectsUnknownMessageRoles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeSession(t, path,
		`{"version":2,"type":"session","id":"d1","createdAt":1760000000000}`,
		`{"type":"user/message","seq":1,"time":1760000001000,"data":{"message":{"id":"m1","role":"system","content":[{"type":"text","text":"injected"}]}}}`,
	)
	delta := parseProvider(t, DSH{}, refFor(path, "d1"), collector.SourceCursor{})
	if len(delta.Turns) != 0 {
		t.Fatalf("unknown role was mapped to a turn: %#v", delta.Turns)
	}
}

func TestOpenCodeMutableRowRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.jsonl")
	first := `{"id":"m1","type":"user","time_created":1760000000000,"data":{"text":"hello"}}`
	second := `{"id":"m2","type":"assistant","time_created":1760000001000,"data":{"model":{"id":"oc-model"},"content":[{"type":"text","text":"one"}]}}`
	writeSession(t, path, first, second)
	ref := refFor(path, "oc1")
	initial := parseProvider(t, OpenCode{}, ref, collector.SourceCursor{})
	if initial.Rewritten || initial.IncarnationSeq != 1 || len(initial.Turns) != 2 || len(initial.RowDigests) != 2 {
		t.Fatalf("initial = %#v", initial)
	}
	cursor := advanceCursor(ref, collector.SourceCursor{}, initial)
	updated := `{"id":"m2","updated_at":1760000002000,"type":"assistant","time_created":1760000001000,"data":{"model":{"id":"oc-model"},"content":[{"type":"text","text":"two changed"}]}}`
	writeSession(t, path, first, updated)
	revision := parseProvider(t, OpenCode{}, ref, cursor)
	if revision.Rewritten {
		t.Fatalf("a row revision must not replay the whole snapshot: %#v", revision)
	}
	if len(revision.Turns) != 1 || revision.Turns[0].Content != "two changed" {
		t.Fatalf("revision = %#v", revision.Turns)
	}
}

func TestOpenCodeAppendWithoutRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.jsonl")
	first := `{"id":"m1","type":"user","time_created":1760000000000,"data":{"text":"hello"}}`
	writeSession(t, path, first)
	ref := refFor(path, "oc1")
	initial := parseProvider(t, OpenCode{}, ref, collector.SourceCursor{})
	cursor := advanceCursor(ref, collector.SourceCursor{}, initial)
	appendSession(t, path, `{"id":"m2","type":"user","time_created":1760000002000,"data":{"text":"next"}}`+"\n")
	appended := parseProvider(t, OpenCode{}, ref, cursor)
	if appended.Rewritten || len(appended.Turns) != 1 || appended.Turns[0].Content != "next" {
		t.Fatalf("append = %#v", appended)
	}
}

func TestOpenCodeShellAndGenericFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.jsonl")
	writeSession(t, path,
		`{"id":"m1","type":"shell","time_created":1760000000000,"data":{"command":"ls","output":"a.go","exit":0,"callID":"sh1"}}`,
		`{"id":"g1","role":"user","content":"generic prompt","timestamp":"2026-01-01T00:00:00Z"}`,
	)
	delta := parseProvider(t, OpenCode{}, refFor(path, "oc1"), collector.SourceCursor{})
	call, ok := draftWithEntry(delta.Turns, "sh1")
	if !ok || call.ToolName != "bash" || call.Content != "" || !strings.Contains(string(call.StructuredPayload), `"command":"ls"`) || call.ToolClass != collector.ToolClassShell {
		t.Fatalf("shell call = %#v", call)
	}
	result, ok := draftWithEntry(delta.Turns, "sh1:result")
	if !ok || result.ToolName != "bash" || result.Content != "a.go" ||
		!strings.Contains(string(result.StructuredPayload), "exit_code") {
		t.Fatalf("shell result = %#v", result)
	}
	generic, ok := draftWithEntry(delta.Turns, "g1")
	if !ok || generic.Role != collector.RoleUser || generic.Content != "generic prompt" {
		t.Fatalf("generic fallback = %#v", generic)
	}
}

func TestDiscoveryUsesLoggedSessionIdentityAndReceipt(t *testing.T) {
	root := t.TempDir()
	claudePath := filepath.Join(root, "claude", "main.jsonl")
	writeSession(t, claudePath, claudeFirst)
	sha := strings.Repeat("a", 64)
	marker := `{"switch_id":"sw1","seeded_target_session_id":"s1","sha256":"` + sha + `"}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(claudePath), ".symmetry-switch-marker.json"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err := Claude{}.Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	// Discovery attaches only the untrusted marker candidate; SeedLineage stays nil until verified.
	if len(refs) != 1 || refs[0].NativeSessionID != "s1" || refs[0].Seed != nil ||
		refs[0].SwitchMarker == nil || refs[0].SwitchMarker.SwitchID != "sw1" || refs[0].SwitchMarker.SHA256 != sha {
		t.Fatalf("claude discovery = %#v", refs)
	}
	if refs[0].Binding.Origin != "" {
		t.Fatalf("discovery inferred an origin from the pathname: %#v", refs[0].Binding)
	}
	store := collector.MemorySwitchReceiptStore{Receipts: map[string]collector.SwitchReceipt{
		"sw1": {
			SwitchID:              "sw1",
			SeededTargetSessionID: "s1",
			MarkerSHA256:          sha,
			SourceSessionID:       "old",
			SourceIncarnationSeq:  1,
			TargetUpToTurnSeq:     2,
		},
	}}
	lineage, verified, err := collector.VerifySwitchMarker(context.Background(), refs[0].SwitchMarker, refs[0].NativeSessionID, store)
	if err != nil || !verified || lineage.UpToTurnSeq != 2 || lineage.SourceSessionID != "old" {
		t.Fatalf("verified lineage = %#v ok=%v err=%v", lineage, verified, err)
	}

	unverified := `{"switch_id":"sw1","seeded_target_session_id":"s1"}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(claudePath), ".symmetry-switch-marker.json"), []byte(unverified), 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err = Claude{}.Discover(context.Background(), []string{root})
	if err != nil || len(refs) != 1 || refs[0].Seed != nil || refs[0].SwitchMarker != nil {
		t.Fatalf("unverified receipt granted ancestry: %#v, %v", refs, err)
	}
}

func TestDiscoveryFindsProviderShapes(t *testing.T) {
	root := t.TempDir()
	codexPath := filepath.Join(root, "codex", "rollout.jsonl")
	writeSession(t, codexPath, `{"type":"session_meta","payload":{"id":"c1","cwd":"/repo"}}`)
	refs, err := Codex{}.Discover(context.Background(), []string{root})
	if err != nil || len(refs) != 1 || refs[0].NativeSessionID != "c1" {
		t.Fatalf("codex discovery = %#v, %v", refs, err)
	}

	dshPath := filepath.Join(root, "dsh", "session.jsonl")
	writeSession(t, dshPath, `{"version":2,"type":"session","id":"d1","createdAt":1760000000000}`)
	refs, err = DSH{}.Discover(context.Background(), []string{root})
	if err != nil || len(refs) != 1 || refs[0].NativeSessionID != "d1" {
		t.Fatalf("dsh discovery = %#v, %v", refs, err)
	}

	opencodePath := filepath.Join(root, "opencode", "rows.jsonl")
	writeSession(t, opencodePath, `{"id":"m1","type":"user","time_created":1760000000000,"data":{"text":"hi"}}`)
	refs, err = OpenCode{}.Discover(context.Background(), []string{root})
	if err != nil || len(refs) != 1 || refs[0].NativeSessionID != "rows" {
		t.Fatalf("opencode discovery = %#v, %v", refs, err)
	}
}

func TestDiscoverySkipsNonRegularEntries(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "claude", "not-a-file.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	refs, err := Claude{}.Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 0 {
		t.Fatalf("non-regular entry discovered: %#v", refs)
	}
}

func TestDiscoverySeparatesPiFamilyHomes(t *testing.T) {
	root := t.TempDir()
	piPath := filepath.Join(root, ".pi", "sessions", "pi.jsonl")
	ompPath := filepath.Join(root, ".omp", "sessions", "omp.jsonl")
	writeSession(t, piPath, `{"type":"session","id":"p1","cwd":"/repo","timestamp":"2026-01-01T00:00:00Z"}`)
	writeSession(t, ompPath, `{"type":"session","id":"o1","cwd":"/repo","timestamp":"2026-01-01T00:00:00Z"}`)
	piRefs, err := PiFamily{KindName: "pi"}.Discover(context.Background(), []string{root})
	if err != nil || len(piRefs) != 1 || piRefs[0].NativeSessionID != "p1" {
		t.Fatalf("pi discovery = %#v, %v", piRefs, err)
	}
	ompRefs, err := PiFamily{KindName: "omp"}.Discover(context.Background(), []string{root})
	if err != nil || len(ompRefs) != 1 || ompRefs[0].NativeSessionID != "o1" {
		t.Fatalf("omp discovery = %#v, %v", ompRefs, err)
	}
	omoRefs, err := PiFamily{KindName: "omo"}.Discover(context.Background(), []string{root})
	if err != nil || len(omoRefs) != 0 {
		t.Fatalf("omo discovery = %#v, %v", omoRefs, err)
	}
}

func TestCodexImportedFlagSurvivesDeltaBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"c1"}}`,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"response_item","payload":{"type":"message","role":"user","id":"m1","content":[{"type":"input_text","text":"own"}]}}`,
	)
	ref := refFor(path, "c1")
	first := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	cursor := advanceCursor(ref, collector.SourceCursor{}, first)
	appendSession(t, path,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"session_meta","payload":{"id":"c2"}}`+"\n"+
			`{"timestamp":"2026-01-01T00:00:03Z","type":"response_item","payload":{"type":"message","role":"user","id":"m3","content":[{"type":"input_text","text":"parent history"}]}}`+"\n",
	)
	second := parseProvider(t, Codex{}, ref, cursor)
	if len(second.Turns) != 1 || !second.Turns[0].NativeSeedHint {
		t.Fatalf("foreign-session flag lost across the delta: %#v", second.Turns)
	}
}

func TestCodexToolResultResolvesCallAcrossDeltas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"c1"}}`,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"response_item","payload":{"type":"function_call","name":"read_file","call_id":"call1","arguments":"{\"file_path\":\"/repo/a.go\"}"}}`,
	)
	ref := refFor(path, "c1")
	first := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	cursor := advanceCursor(ref, collector.SourceCursor{}, first)
	appendSession(t, path, `{"timestamp":"2026-01-01T00:00:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call1","output":"package a"}}`+"\n")
	second := parseProvider(t, Codex{}, ref, cursor)
	if len(second.Turns) != 1 || second.Turns[0].ToolName != "read_file" ||
		second.Turns[0].ToolClass != collector.ToolClassFile ||
		len(second.Turns[0].ToolTargets) != 1 || second.Turns[0].ToolTargets[0].Path != "/repo/a.go" {
		t.Fatalf("call context lost across the delta: %#v", second.Turns)
	}
}

func TestDSHSeedHeaderSurvivesDeltaBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeSession(t, path,
		`{"version":2,"type":"session","id":"d1","createdAt":1760000000000,"isSeeded":true,"seedLength":3}`,
		`{"type":"user/message","seq":1,"time":1760000001000,"surfaceOp":"append","data":{"message":{"id":"m1","role":"user","content":[{"type":"text","text":"seeded"}]}}}`,
	)
	ref := refFor(path, "d1")
	first := parseProvider(t, DSH{}, ref, collector.SourceCursor{})
	if len(first.Turns) != 1 || !first.Turns[0].NativeSeedHint {
		t.Fatalf("first delta seed flag = %#v", first.Turns)
	}
	cursor := advanceCursor(ref, collector.SourceCursor{}, first)
	appendSession(t, path, `{"type":"user/message","seq":2,"time":1760000002000,"surfaceOp":"append","data":{"message":{"id":"m2","role":"user","content":[{"type":"text","text":"still seeded"}]}}}`+"\n")
	second := parseProvider(t, DSH{}, ref, cursor)
	if len(second.Turns) != 1 || !second.Turns[0].NativeSeedHint {
		t.Fatalf("seed header lost across the delta: %#v", second.Turns)
	}
}

func TestCodexToolClassification(t *testing.T) {
	cases := []struct {
		name       string
		payloadTyp string
		toolName   string
		arguments  string
		want       collector.ToolClass
	}{
		{name: "exec_command", toolName: "exec_command", arguments: `{"cmd":"ls"}`, want: collector.ToolClassShell},
		{name: "shell_command", toolName: "shell_command", arguments: `{"command":"ls"}`, want: collector.ToolClassShell},
		{name: "bare shell by argument", toolName: "provider_specific", arguments: `{"command":"ls"}`, want: collector.ToolClassShell},
		{name: "local shell call type", payloadTyp: "local_shell_call", toolName: "", want: collector.ToolClassShell},
		{name: "read_file", toolName: "read_file", arguments: `{"file_path":"/repo/a.go"}`, want: collector.ToolClassFile},
		{name: "bare mcp", toolName: "mcp__github__get_file", arguments: `{"path":"/repo/a.go"}`, want: collector.ToolClassMCP},
		{name: "unknown", toolName: "mystery", want: collector.ToolClassOther},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := codexToolClass(testCase.payloadTyp, testCase.toolName, nil, normalizeArguments([]byte(testCase.arguments))); got != testCase.want {
				t.Fatalf("codexToolClass(%q, %q) = %q, want %q", testCase.payloadTyp, testCase.toolName, got, testCase.want)
			}
		})
	}
}

// Verify Rule 2 end-to-end with Codex + Engine: a single Codex transcript line
// exceeding the 64 MiB local threshold is NOT pre-skipped; it is read,
// decoded, scrubbed/truncated to per-field caps (<= 32 KB content_text), and
// uploaded cleanly within the <= 2 MB wire batch cap.
func TestCodexSingleLineExceeding64MiBThresholdProcessesAndTruncatesCleanly(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping >64 MiB single-line allocation test in -short mode")
	}
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-oversized-65m.jsonl")

	header := `{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-65m","cwd":"` + filepath.ToSlash(root) + `"}}` + "\n"
	// Build a single valid JSONL line > 64 MiB (65 MiB payload).
	bigText := strings.Repeat("a", 65*1024*1024)
	bigLine := `{"timestamp":"2026-09-07T14:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"big-1","content":[{"type":"output_text","text":"` + bigText + `"}]}}` + "\n"
	afterLine := `{"timestamp":"2026-09-07T14:00:02Z","type":"response_item","payload":{"type":"message","role":"user","id":"after-1","content":[{"type":"input_text","text":"after-oversized"}]}}` + "\n"

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []string{header, bigLine, afterLine} {
		if _, err := f.WriteString(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	store := collector.NewMemoryCursorStore()
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Codex{}},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-65m",
				WorktreeRoot:   root,
			}, true, nil
		}),
		Scrubber: collector.ScrubberFunc{},
		Uploader: uploader,
		Cursors:  store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("first engine.Sync (header + threshold stop) failed: %v", err)
	}
	// P2-1: Poll 1 stops at the 64 MiB threshold before the 65 MiB line (only header committed).
	if len(uploader.batches) != 0 {
		t.Fatalf("poll 1 uploaded %d batches before oversized line, want 0", len(uploader.batches))
	}
	// Poll 2 processes the isolated 65 MiB single line (Rule 2) and stops.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("second engine.Sync (65 MiB oversized line) failed: %v", err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("poll 2 expected 1 uploaded batch (oversized line isolated), got %d", len(uploader.batches))
	}
	// Poll 3 processes the trailing successor line.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("third engine.Sync (trailing line) failed: %v", err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("expected 2 uploaded batches across polls (oversized line + trailing line), got %d", len(uploader.batches))
	}
	var gotBig, gotAfter bool
	for _, b := range uploader.batches {
		if b.DecompressedBytes > collector.MaxBatchDecompressedBytes {
			t.Fatalf("decompressed batch %d > %d", b.DecompressedBytes, collector.MaxBatchDecompressedBytes)
		}
		if b.CompressedBytes > collector.MaxBatchCompressedBytes {
			t.Fatalf("compressed batch %d > %d", b.CompressedBytes, collector.MaxBatchCompressedBytes)
		}
		dec, err := collector.DecodeBoundedIngestBatch(strings.NewReader(string(b.Payload)))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			if turn.NativeEntryID == "big-1" {
				gotBig = true
				if len(turn.ContentText) > collector.MaxContentTextBytes || len(turn.ContentText) != collector.MaxContentTextBytes {
					t.Fatalf("oversized turn not truncated cleanly to %d bytes: len=%d", collector.MaxContentTextBytes, len(turn.ContentText))
				}
			}
			if turn.NativeEntryID == "after-1" && turn.ContentText == "after-oversized" {
				gotAfter = true
			}
		}
	}
	if !gotBig || !gotAfter {
		t.Fatalf("missing turns: gotBig=%v gotAfter=%v", gotBig, gotAfter)
	}
}
