package copilot_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

const (
	sessionID  = "0c0a0000-0000-4000-8000-000000000031"
	emptyID    = "0c0a0000-0000-4000-8000-000000000032"
	chunkedID  = "0c0a0000-0000-4000-8000-000000000033"
	resumedID  = "0c0a0000-0000-4000-8000-000000000094"
	otherID    = "0c0a0000-0000-4000-8000-000000000095"
	chunkEntry = "0c0a0000-0000-4000-8000-000000000041"
)

func fixture(t testing.TB, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n")), "\n")
}

// open discovers a session written under a session-state root and returns a
// reader over it.
func open(t testing.TB, id string, lines ...string) *adaptertest.Reader {
	t.Helper()
	root := t.TempDir()
	adaptertest.Write(t, filepath.Join(root, "session-state", id, "events.jsonl"), lines...)
	return adaptertest.Read(t, copilot.Collector(), adaptertest.Discover(t, copilot.Collector(), root))
}

func entries(drafts []collector.TurnDraft) []string {
	var ids []string
	for _, draft := range drafts {
		ids = append(ids, draft.NativeEntryID)
	}
	return ids
}

func TestDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	state := filepath.Join(root, "session-state")
	empty := fixture(t, "events-zero-turn.jsonl")
	adaptertest.Write(t, filepath.Join(state, sessionID, "events.jsonl"), fixture(t, "events-session.jsonl")...)
	adaptertest.Write(t, filepath.Join(state, resumedID, "events.jsonl"),
		`{"type":"session.resume","data":{"context":{"cwd":"/work/resumed","branch":"feature"}}}`)
	// None of these establishes a session: a flat file, an empty log, a
	// directory that is not a UUID, and headers naming another session.
	adaptertest.Write(t, filepath.Join(state, emptyID+".jsonl"), empty...)
	adaptertest.Write(t, filepath.Join(state, emptyID, "events.jsonl"))
	adaptertest.Write(t, filepath.Join(state, "not-a-session", "events.jsonl"), empty...)
	adaptertest.Write(t, filepath.Join(state, otherID, "events.jsonl"), empty...)

	refs, err := copilot.Collector().Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string][3]string{}
	for _, ref := range refs {
		found[ref.NativeSessionID] = [3]string{ref.CWD, ref.GitBranch, ref.HarnessVersion}
		if ref.Kind != "copilot" || ref.DiscoveryFileID == "" || ref.DiscoveryHeaderSHA256 == "" {
			t.Errorf("ref lacks its identity: %+v", ref)
		}
	}
	want := map[string][3]string{
		sessionID: {"/work/project", "main", "1.0.125"},
		resumedID: {"/work/resumed", "feature", ""},
	}
	if len(refs) != len(want) || found[sessionID] != want[sessionID] || found[resumedID] != want[resumedID] {
		t.Fatalf("discovered %v, want %v", found, want)
	}
}

func TestSessionLogDecodesToTurns(t *testing.T) {
	t.Parallel()
	reader := open(t, sessionID, fixture(t, "events-session.jsonl")...)
	var turns []collector.TurnDraft
	delta := reader.Poll()
	for turns = delta.Turns; delta.More; turns = append(turns, delta.Turns...) {
		delta = reader.Poll()
	}

	session := delta.Session
	if session == nil || session.NativeSessionID != sessionID || session.GitBranch != "main" ||
		!session.StartedAt.Equal(time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("session = %+v", session)
	}
	roles := []collector.Role{}
	for _, turn := range turns {
		roles = append(roles, turn.Role)
	}
	const user, assistant, call, result = collector.RoleUser, collector.RoleAssistant, collector.RoleToolCall, collector.RoleToolResult
	want := []collector.Role{
		user, assistant, call, call, call, result, result, result, assistant, assistant,
		user, user, assistant, collector.RoleCompaction,
	}
	if !slices.Equal(roles, want) {
		t.Fatalf("roles = %v, want %v", roles, want)
	}

	entry := func(id string) collector.TurnDraft { return adaptertest.Entry(t, turns, id) }
	if first := entry("0c0a0000-0000-4000-8000-000000000020"); first.Content != "I'll inspect the file." ||
		first.Model != "gpt-6.2-sol" || first.ParentEntryID != "0c0a0000-0000-4000-8000-000000000010" {
		t.Errorf("assistant = %+v", first)
	}
	for id, class := range map[string]collector.ToolClass{
		"call-edit": collector.ToolClassFile, "call-bash": collector.ToolClassShell, "call-mcp": collector.ToolClassMCP,
	} {
		if got := entry(id).ToolClass; got != class {
			t.Errorf("%s class = %q, want %q", id, got, class)
		}
	}
	if files := entry("call-edit").FilesTouched; !slices.Equal(files, []string{"src/app.ts"}) {
		t.Errorf("edit files = %v", files)
	}
	if edit := entry("00000000-0000-4000-8000-000000000007:call-edit"); edit.ParentEntryID != "call-edit" ||
		!strings.Contains(edit.Content, "+++ b/src/app.ts") {
		t.Errorf("edit result = %+v", edit)
	}
	for id, want := range map[string]string{
		"00000000-0000-4000-8000-000000000008:call-bash": `"is_error":true`,
		"00000000-0000-4000-8000-000000000009:call-mcp":  `{"ok":true}`,
		"0c0a0000-0000-4000-8000-000000000011":           `"autopilot_continuation":true`,
		"0c0a0000-0000-4000-8000-000000000012":           `"agent_id":"sub-1"`,
	} {
		if payload := string(entry(id).StructuredPayload); !strings.Contains(payload, want) {
			t.Errorf("%s payload = %s, want %s", id, payload, want)
		}
	}
	if entry("0c0a0000-0000-4000-8000-000000000021#0").Content != "First half. " ||
		entry("0c0a0000-0000-4000-8000-000000000021#1").Content != "Second half." {
		t.Errorf("chunk turns = %v", adaptertest.Contents(turns))
	}
	if entry("00000000-0000-4000-8000-000000000011").Content != "Compacted summary." {
		t.Errorf("compaction = %v", adaptertest.Contents(turns))
	}
}

func TestZeroTurnSessionKeepsIdentityAndModelForLaterTurns(t *testing.T) {
	t.Parallel()
	reader := open(t, emptyID, fixture(t, "events-zero-turn.jsonl")...)
	first := reader.Poll()
	if len(first.Turns) != 0 || first.Session == nil || first.Session.NativeSessionID != emptyID ||
		first.Session.StartedAt.IsZero() || first.Session.GitBranch != "main" || first.Session.HarnessVersion != "1.0.125" {
		t.Fatalf("zero-turn scan = %v, session %+v", first.Turns, first.Session)
	}
	if strings.Contains(string(first.Continuation), "gpt-6.2-sol") {
		t.Fatalf("continuation holds the model name: %s", first.Continuation)
	}
	reader.Append(`{"type":"assistant.message","data":{"messageId":"later","content":"Answer."},"timestamp":"2026-12-14T09:01:01.000Z"}`)
	second := reader.Poll()
	if len(second.Turns) != 1 || second.Turns[0].Model != "gpt-6.2-sol" {
		t.Fatalf("later turns = %+v", second.Turns)
	}
	if second.Session == nil || second.Session.NativeSessionID != emptyID || !second.Session.StartedAt.Equal(first.Session.StartedAt) {
		t.Fatalf("session changed: %+v", second.Session)
	}
}

func TestToolStartWithoutRequestIsOneCall(t *testing.T) {
	t.Parallel()
	start := `{"type":"tool.execution_start","data":{"toolCallId":"c1","toolName":"bash","arguments":{"command":"ls"}}}`
	reader := open(t, chunkedID, fixture(t, "events-chunked.jsonl")[0], start, start)
	if turns := reader.Poll().Turns; len(turns) != 1 || turns[0].Role != collector.RoleToolCall {
		t.Fatalf("turns = %+v", turns)
	}
	// The result arrives in a later delta and still knows its call.
	reader.Append(`{"type":"tool.execution_complete","data":{"toolCallId":"c1","success":true,"result":"ok"}}`)
	turns := reader.Poll().Turns
	if len(turns) != 1 || turns[0].ToolName != "bash" || turns[0].ToolClass != collector.ToolClassShell {
		t.Fatalf("result = %+v", turns)
	}
}
