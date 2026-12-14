package copilot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

const sessionFixtureID = "0c0a0000-0000-4000-8000-000000000031"

func TestDiscoverCopilotEventsJSONL(t *testing.T) {
	root := t.TempDir()
	sessionDir := filepath.Join(root, "session-state", sessionFixtureID)
	writeSession(t, filepath.Join(sessionDir, "events.jsonl"), fixtureLines(t, "events-session.jsonl")...)
	ref := discoverOne(t, root)
	if ref.Kind != collectorKind {
		t.Fatalf("kind = %q", ref.Kind)
	}
	if ref.NativeSessionID != sessionFixtureID {
		t.Fatalf("native session = %q", ref.NativeSessionID)
	}
	if ref.CWD != "/work/project" || ref.GitBranch != "main" {
		t.Fatalf("context = cwd %q branch %q", ref.CWD, ref.GitBranch)
	}
	if ref.HarnessVersion != "1.0.125" {
		t.Fatalf("version = %q", ref.HarnessVersion)
	}
	if ref.DiscoveryFileID == "" || ref.DiscoveryHeaderSHA256 == "" {
		t.Fatal("discovery identity missing")
	}
}

func TestDiscoverRejectsLegacyEmptyAndMismatchedSources(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "session-state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(state, "0c0a0000-0000-4000-8000-000000000099.jsonl")
	writeSession(t, legacy, fixtureLines(t, "events-zero-turn.jsonl")[0])
	writeSession(t, filepath.Join(state, "0c0a0000-0000-4000-8000-000000000098", "events.jsonl"))
	writeSession(t, filepath.Join(state, "not-a-session", "events.jsonl"), fixtureLines(t, "events-zero-turn.jsonl")...)
	writeSession(t, filepath.Join(state, "0c0a0000-0000-4000-8000-000000000097", "events.jsonl"), fixtureLines(t, "events-session.jsonl")...)
	writeSession(t, filepath.Join(state, "0c0a0000-0000-4000-8000-000000000096", "events.jsonl"), `{"type":"session.start","data":{"sessionId":"0c0a0000-0000-4000-8000-000000000095","copilotVersion":"1.0.125","context":{"cwd":"/work/mismatch"}}}`)
	refs, err := Collector().Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 0 {
		t.Fatalf("rejected sources discovered: %+v", refs)
	}
}

func TestDiscoverAcceptsResumableHeader(t *testing.T) {
	root := t.TempDir()
	id := "0c0a0000-0000-4000-8000-000000000094"
	writeSession(t, filepath.Join(root, "session-state", id, "events.jsonl"),
		`{"type":"session.resume","data":{"resumeTime":"2026-12-14T10:00:00.000Z","eventCount":3,"context":{"cwd":"/work/resumed","branch":"feature"}},"id":"00000000-0000-4000-8000-0000000000a1","timestamp":"2026-12-14T10:00:00.000Z","parentId":null}`)
	refs, err := Collector().Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].NativeSessionID != id || refs[0].CWD != "/work/resumed" || refs[0].GitBranch != "feature" {
		t.Fatalf("resume refs = %+v", refs)
	}
}

func TestDecodeFullSessionAndBuildTurns(t *testing.T) {
	root := t.TempDir()
	writeSession(t, filepath.Join(root, "session-state", sessionFixtureID, "events.jsonl"), fixtureLines(t, "events-session.jsonl")...)
	ref := discoverOne(t, root)
	delta := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
	if delta.Session == nil {
		t.Fatal("session metadata missing")
	}
	if delta.Session.NativeSessionID != sessionFixtureID || delta.Session.GitBranch != "main" {
		t.Fatalf("session = %+v", delta.Session)
	}
	if delta.Session.StartedAt.IsZero() || !delta.Session.StartedAt.Equal(time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("started at = %v", delta.Session.StartedAt)
	}
	if len(delta.Turns) != 14 {
		t.Fatalf("turns = %d, want 14", len(delta.Turns))
	}
	if len(delta.Deferred) != 0 {
		t.Fatalf("deferred queue not flushed: %+v", delta.Deferred)
	}
	roles := make([]collector.Role, 0, len(delta.Turns))
	for _, draft := range delta.Turns {
		roles = append(roles, draft.Role)
	}
	wantRoles := []collector.Role{
		collector.RoleUser,
		collector.RoleAssistant,
		collector.RoleToolCall, collector.RoleToolCall, collector.RoleToolCall,
		collector.RoleToolResult, collector.RoleToolResult, collector.RoleToolResult,
		collector.RoleAssistant, collector.RoleAssistant,
		collector.RoleUser, collector.RoleUser, collector.RoleAssistant,
		collector.RoleCompaction,
	}
	if !sameRoles(roles, wantRoles) {
		t.Fatalf("roles = %v", roles)
	}
	edit := draftByEntry(t, delta.Turns, "call-edit")
	if edit.ToolClass != collector.ToolClassFile || !sameStrings(edit.FilesTouched, []string{"src/app.ts"}) {
		t.Fatalf("edit call = %+v", edit)
	}
	bash := draftByEntry(t, delta.Turns, "call-bash")
	if bash.ToolClass != collector.ToolClassShell {
		t.Fatalf("bash class = %q", bash.ToolClass)
	}
	mcp := draftByEntry(t, delta.Turns, "call-mcp")
	if mcp.ToolClass != collector.ToolClassMCP {
		t.Fatalf("mcp class = %q", mcp.ToolClass)
	}
	assistant := draftByEntry(t, delta.Turns, "0c0a0000-0000-4000-8000-000000000020")
	if assistant.Role != collector.RoleAssistant || assistant.Content != "I'll inspect the file." || assistant.Model != "gpt-6.2-sol" {
		t.Fatalf("assistant = %+v", assistant)
	}
	if assistant.ParentEntryID != "0c0a0000-0000-4000-8000-000000000010" {
		t.Fatalf("assistant parent = %q", assistant.ParentEntryID)
	}
	editResult := draftByEntry(t, delta.Turns, "00000000-0000-4000-8000-000000000007:call-edit")
	if !strings.Contains(editResult.Content, "+++ b/src/app.ts") || editResult.ParentEntryID != "call-edit" {
		t.Fatalf("edit result = %+v", editResult)
	}
	bashResult := draftByEntry(t, delta.Turns, "00000000-0000-4000-8000-000000000008:call-bash")
	if bashResult.Content != "1 failing" || !strings.Contains(string(bashResult.StructuredPayload), `"is_error":true`) {
		t.Fatalf("bash result = %+v payload=%s", bashResult, bashResult.StructuredPayload)
	}
	mcpResult := draftByEntry(t, delta.Turns, "00000000-0000-4000-8000-000000000009:call-mcp")
	if string(mcpResult.StructuredPayload) != `{"ok":true}` {
		t.Fatalf("empty successful result payload = %s", mcpResult.StructuredPayload)
	}
	chunk0 := draftByEntry(t, delta.Turns, "0c0a0000-0000-4000-8000-000000000021#0")
	chunk1 := draftByEntry(t, delta.Turns, "0c0a0000-0000-4000-8000-000000000021#1")
	if chunk0.Content != "First half. " || chunk1.Content != "Second half." {
		t.Fatalf("chunks = %q / %q", chunk0.Content, chunk1.Content)
	}
	autopilot := draftByEntry(t, delta.Turns, "0c0a0000-0000-4000-8000-000000000011")
	if !strings.Contains(string(autopilot.StructuredPayload), `"autopilot_continuation":true`) {
		t.Fatalf("autopilot payload = %s", autopilot.StructuredPayload)
	}
	subagent := draftByEntry(t, delta.Turns, "0c0a0000-0000-4000-8000-000000000012")
	if !strings.Contains(string(subagent.StructuredPayload), `"agent_id":"sub-1"`) {
		t.Fatalf("subagent payload = %s", subagent.StructuredPayload)
	}
	if compaction := draftByEntry(t, delta.Turns, "00000000-0000-4000-8000-000000000011"); compaction.Role != collector.RoleCompaction || compaction.Content != "Compacted summary." {
		t.Fatalf("compaction = %+v", compaction)
	}

	turns, state, err := collector.BuildTurns(ref, collector.SourceCursor{SourceID: ref.SourceID}, delta, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != len(delta.Turns) || state.IncarnationSeq != 1 {
		t.Fatalf("built turns = %d, state = %+v", len(turns), state)
	}
	for index, turn := range turns {
		if turn.TurnSeq != index+1 || turn.ContentSHA256 == "" {
			t.Fatalf("turn %d = %+v", index, turn)
		}
	}
	turnsAgain, _, err := collector.BuildTurns(ref, collector.SourceCursor{SourceID: ref.SourceID}, delta, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	for index := range turns {
		if turns[index].ContentSHA256 != turnsAgain[index].ContentSHA256 || turns[index].ContentText != turnsAgain[index].ContentText {
			t.Fatalf("nondeterministic turn %d", index)
		}
	}
}

func TestZeroTurnSessionPersistsAndMaterializesLater(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000032", "events.jsonl")
	writeSession(t, path, fixtureLines(t, "events-zero-turn.jsonl")...)
	ref := discoverOne(t, root)
	first := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
	if len(first.Turns) != 0 {
		t.Fatalf("zero-turn session emitted %d turns", len(first.Turns))
	}
	if first.Session == nil || first.Session.NativeSessionID != "0c0a0000-0000-4000-8000-000000000032" {
		t.Fatalf("zero-turn session = %+v", first.Session)
	}
	if first.Session.StartedAt.IsZero() || first.Session.GitBranch != "main" || first.Session.HarnessVersion != "1.0.125" {
		t.Fatalf("zero-turn metadata = %+v", first.Session)
	}
	started := first.Session.StartedAt
	if !strings.Contains(string(first.Continuation), `"m":"gpt-6.2-sol"`) {
		t.Fatalf("model continuation = %s", first.Continuation)
	}
	cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)

	appendSession(t, path, strings.Join([]string{
		`{"type":"user.message","data":{"content":"Now ask.","messageId":"0c0a0000-0000-4000-8000-000000000060"},"id":"00000000-0000-4000-8000-000000000061","timestamp":"2026-12-14T09:01:00.000Z","parentId":"00000000-0000-4000-8000-000000000023"}`,
		`{"type":"assistant.message","data":{"messageId":"0c0a0000-0000-4000-8000-000000000062","content":"Answer.","originatingMessageId":"0c0a0000-0000-4000-8000-000000000060"},"id":"00000000-0000-4000-8000-000000000063","timestamp":"2026-12-14T09:01:01.000Z","parentId":"00000000-0000-4000-8000-000000000061"}`,
	}, "\n")+"\n")
	second := parseProvider(t, ref, cursor)
	if len(second.Turns) != 2 {
		t.Fatalf("later turns = %d, want 2", len(second.Turns))
	}
	assistant := draftByEntry(t, second.Turns, "0c0a0000-0000-4000-8000-000000000062")
	if assistant.Model != "gpt-6.2-sol" {
		t.Fatalf("continuation model lost: %+v", assistant)
	}
	if second.Session == nil || !second.Session.StartedAt.Equal(started) || second.Session.NativeSessionID != first.Session.NativeSessionID {
		t.Fatalf("session identity changed: %+v", second.Session)
	}
}

func TestDecoderDraftsCarryNoEngineCheckpoints(t *testing.T) {
	ref := testRef(filepath.Join(t.TempDir(), "events.jsonl"), sessionFixtureID)
	_, steps := decodeLines(t, ref, collector.SourceCursor{}, fixtureLines(t, "events-session.jsonl"), false)
	drafts := 0
	for _, step := range steps {
		for _, draft := range step.Drafts {
			drafts++
			if draft.SourceOffsetEnd != 0 || draft.SourcePrefixSHA256 != "" || draft.SourceTailSHA256 != "" ||
				draft.SourceRecordDigest != "" || draft.OriginOffsetEnd != 0 || draft.RecordContinuation != nil ||
				draft.DeferredCheckpoint || draft.RecordSession != nil || draft.SnapshotRowKey != "" ||
				draft.SnapshotRowDigest != "" {
				t.Fatalf("decoder leaked engine checkpoint fields: %+v", draft)
			}
		}
	}
	if drafts == 0 {
		t.Fatal("no drafts decoded")
	}
}

func TestOversizedChunkedRecordIsNotDeferred(t *testing.T) {
	lines := fixtureLines(t, "events-chunked.jsonl")
	ref := testRef(filepath.Join(t.TempDir(), "events-chunked.jsonl"), "0c0a0000-0000-4000-8000-000000000033")
	_, steps := decodeLines(t, ref, collector.SourceCursor{}, lines, true)
	chunk0 := steps[2]
	if len(chunk0.Defer) != 0 {
		t.Fatalf("isolated oversized record deferred: %+v", chunk0.Defer)
	}
	if len(chunk0.Drafts) != 1 || chunk0.Drafts[0].Content != "The patch adds" {
		t.Fatalf("isolated oversized drafts = %+v", chunk0.Drafts)
	}
}

func sameRoles(got, want []collector.Role) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

func draftByEntry(t *testing.T, drafts []collector.TurnDraft, entryID string) collector.TurnDraft {
	t.Helper()
	for _, draft := range drafts {
		if draft.NativeEntryID == entryID {
			return draft
		}
	}
	t.Fatalf("missing draft %q in %d drafts", entryID, len(drafts))
	return collector.TurnDraft{}
}

func TestDecodeToolStartFallbackAndDuplicate(t *testing.T) {
	ref := testRef(filepath.Join(t.TempDir(), "events.jsonl"), sessionFixtureID)
	lines := []string{
		`{"type":"session.start","data":{"sessionId":"` + sessionFixtureID + `","version":1,"producer":"copilot-agent","copilotVersion":"1.0.125","startTime":"2026-12-14T08:00:00.000Z","context":{"cwd":"/work/project"}},"id":"00000000-0000-4000-8000-0000000000b1","timestamp":"2026-12-14T08:00:00.000Z","parentId":null}`,
		`{"type":"tool.execution_start","data":{"toolCallId":"call-fallback","toolName":"bash","arguments":{"command":"ls"}},"id":"00000000-0000-4000-8000-0000000000b2","timestamp":"2026-12-14T08:00:01.000Z","parentId":"00000000-0000-4000-8000-0000000000b1"}`,
		`{"type":"tool.execution_start","data":{"toolCallId":"call-fallback","toolName":"bash"},"id":"00000000-0000-4000-8000-0000000000b4","timestamp":"2026-12-14T08:00:01.500Z","parentId":"00000000-0000-4000-8000-0000000000b2"}`,
		`{"type":"tool.execution_complete","data":{"toolCallId":"call-fallback","success":true,"result":{"content":"ok"}},"id":"00000000-0000-4000-8000-0000000000b3","timestamp":"2026-12-14T08:00:02.000Z","parentId":"00000000-0000-4000-8000-0000000000b4"}`,
	}
	_, steps := decodeLines(t, ref, collector.SourceCursor{}, lines, false)
	if len(steps[1].Drafts) != 1 || steps[1].Drafts[0].Role != collector.RoleToolCall {
		t.Fatalf("fallback call = %+v", steps[1].Drafts)
	}
	if len(steps[2].Drafts) != 0 {
		t.Fatalf("duplicate call emitted: %+v", steps[2].Drafts)
	}
	if len(steps[3].Drafts) != 1 || steps[3].Drafts[0].ToolName != "bash" || steps[3].Drafts[0].ToolClass != collector.ToolClassShell {
		t.Fatalf("fallback result = %+v", steps[3].Drafts)
	}
}

func TestStructuredPayloadOnlyContainsMetadata(t *testing.T) {
	ref := testRef(filepath.Join(t.TempDir(), "events.jsonl"), sessionFixtureID)
	_, steps := decodeLines(t, ref, collector.SourceCursor{}, fixtureLines(t, "events-session.jsonl"), false)
	for _, step := range steps {
		for _, draft := range step.Drafts {
			if len(draft.StructuredPayload) == 0 {
				continue
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal(draft.StructuredPayload, &object); err != nil {
				t.Fatalf("structured payload is not an object: %s", draft.StructuredPayload)
			}
		}
	}
}
