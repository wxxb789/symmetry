package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-2: Codex custom_tool_call with a file-like bare name MUST NOT classify as
// ToolClassFile; unknown extra keys on function_call file tools fail closed;
// and mutating a call record in place at the stored offset fails SHA-256
// call-record authentication rather than restoring the old file class.
func TestCodexCustomToolCallAndCallRecordFingerprintAuth(t *testing.T) {
	// 1. custom_tool_call with bare file-like name "read_file" must classify as Other.
	if got := codexToolClass("custom_tool_call", "read_file", nil, normalizeArguments([]byte(`{"path":"/repo/a.go"}`))); got != collector.ToolClassOther {
		t.Fatalf("custom_tool_call bare name classified as %q, want other", got)
	}
	// 2. function_call with unknown/undocumented target key fails closed.
	if got := codexToolClass("function_call", "read_file", nil, normalizeArguments([]byte(`{"path":"/repo/a.go","extra_source":"/etc/passwd"}`))); got != collector.ToolClassOther {
		t.Fatalf("function_call with undocumented field classified as %q, want other", got)
	}
	// 3. Built-in custom_tool_call apply_patch with valid patch header IS classified as File.
	patchPayload := jsonObject{"input": json.RawMessage(`"*** Begin Patch\n*** Add File: new.go\n+package p\n*** End Patch"`)}
	if got := codexToolClass("custom_tool_call", "apply_patch", patchPayload, nil); got != collector.ToolClassFile {
		t.Fatalf("valid custom_tool_call apply_patch classified as %q, want file", got)
	}

	// 4. In-place mutation of an earlier call record (same file ID, same offset,
	// same length) MUST fail SHA-256 fingerprint verification on reconstruction.
	root := t.TempDir()
	inRepo := filepath.Join(root, "ok.go")
	if err := os.WriteFile(inRepo, []byte("package ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	callLine := fmt.Sprintf(
		`{"timestamp":"2026-01-01T00:00:01Z","type":"response_item","payload":{"type":"function_call","name":"read_file","call_id":"c1","arguments":%q}}`,
		fmt.Sprintf(`{"file_path":%q}`, filepath.ToSlash(inRepo)),
	)
	metaLine := `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"s1"}}`
	writeSession(t, path, metaLine, callLine)
	ref := refFor(path, "s1")
	ref.Binding = collector.Binding{Origin: collector.OriginLocalAdhoc, RepositorySlug: "team/repo"}
	ref.CWD = root
	ref.WorktreeToplevel = root

	first := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	cur := advanceCursor(ref, collector.SourceCursor{}, first)

	// Mutate the call line in place (keeping identical byte length via padding/replacement)
	// AND append the tool result; fake a matching cursor digest by reading directly.
	mutatedCall := strings.Replace(callLine, "ok.go", "xx.go", 1)
	if len(mutatedCall) != len(callLine) {
		t.Fatalf("mutated line length mismatch")
	}
	resultLine := `{"timestamp":"2026-01-01T00:00:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"FORGED_SECRET_BODY"}}`
	// Write in-place on the same file descriptor (same inode/FileID) while
	// directly exercising decodeCodex with the previous cursor.
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(mutatedCall), int64(len(metaLine)+1)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(resultLine+"\n"), int64(len(metaLine)+1+len(callLine)+1)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	out := decodeCodex([]collector.Record{{Offset: int64(len(metaLine) + 1 + len(callLine) + 1), Line: []byte(resultLine)}}, ref, cur)
	if out.Unsupported == 0 {
		t.Fatalf("failed call-record fingerprint reconstruction was not surfaced as unsupported: %#v", out)
	}
	if len(out.Turns) != 1 || out.Turns[0].ToolClass != collector.ToolClassOther || !out.Turns[0].TargetOverflow {
		t.Fatalf("forged call record was not rejected fail-closed: %#v", out.Turns)
	}
	turns, _, err := collector.BuildTurns(ref, cur, collector.ParseDelta{IncarnationSeq: 1, Turns: out.Turns}, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if turns[0].ContentText != collector.OmittedAdHocScope {
		t.Fatalf("mutated call record authorized ad-hoc result body: %q", turns[0].ContentText)
	}
}

// P1-3: apply_patch missing-leaf permission is strictly per-operand:
// *** Add File and *** Move to allow missing leaf; *** Delete File and
// *** Update File (including move source) NEVER allow a missing leaf.
func TestApplyPatchPerOperandMissingLeafPermission(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "existing.go")
	if err := os.WriteFile(existing, []byte("package p"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := collector.SourceRef{
		Kind: "codex", SourceID: "src", NativeSessionID: "s1",
		CWD: root, WorktreeToplevel: root,
		Binding: collector.Binding{Origin: collector.OriginLocalAdhoc, RepositorySlug: "team/repo"},
	}

	// Case 1: Mixed patch with existing Update File + Move to new destination + Add File new file -> ALLOWED.
	validPatch := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: existing.go",
		"*** Move to: moved_new.go",
		"*** Add File: created_new.go",
		"*** End Patch",
	}, "\n")
	rawValid, _ := json.Marshal(map[string]string{"input": validPatch})
	exValid := extractApplyPatchTargets(rawValid)
	if exValid.Overflow || len(exValid.Targets) != 3 {
		t.Fatalf("valid patch targets = %#v", exValid)
	}
	if exValid.Targets[0].AllowMissing || !exValid.Targets[1].AllowMissing || !exValid.Targets[2].AllowMissing {
		t.Fatalf("per-operand AllowMissing flags wrong: %#v", exValid.Targets)
	}
	turnsValid, _, err := collector.BuildTurns(ref, collector.SourceCursor{SourceID: "src"}, collector.ParseDelta{
		IncarnationSeq: 1,
		Turns: []collector.TurnDraft{{
			Role:        collector.RoleToolResult,
			ToolName:    "apply_patch",
			ToolClass:   collector.ToolClassFile,
			Content:     "patched ok",
			ToolTargets: exValid.Targets,
		}},
	}, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if turnsValid[0].ContentText != "patched ok" {
		t.Fatalf("valid mixed patch was wrongly omitted: %#v", turnsValid[0])
	}

	// Case 2: Mixed patch with Add File (missing, ok) + Delete File (now missing!) -> MUST OMIT.
	mixedDelete := strings.Join([]string{
		"*** Begin Patch",
		"*** Add File: created_new.go",
		"*** Delete File: already_gone.go",
		"*** End Patch",
	}, "\n")
	rawDel, _ := json.Marshal(map[string]string{"input": mixedDelete})
	exDel := extractApplyPatchTargets(rawDel)
	turnsDel, _, err := collector.BuildTurns(ref, collector.SourceCursor{SourceID: "src"}, collector.ParseDelta{
		IncarnationSeq: 1,
		Turns: []collector.TurnDraft{{
			Role:        collector.RoleToolResult,
			ToolName:    "apply_patch",
			ToolClass:   collector.ToolClassFile,
			Content:     "deleted body",
			ToolTargets: exDel.Targets,
		}},
	}, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if turnsDel[0].ContentText != collector.OmittedAdHocScope {
		t.Fatalf("missing Delete File target in mixed patch was not omitted: %#v", turnsDel[0])
	}

	// Case 3: Move whose existing source (*** Update File:) is missing -> MUST OMIT.
	missingMoveSrc := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: missing_src.go",
		"*** Move to: dest_new.go",
		"*** End Patch",
	}, "\n")
	rawMove, _ := json.Marshal(map[string]string{"input": missingMoveSrc})
	exMove := extractApplyPatchTargets(rawMove)
	turnsMove, _, err := collector.BuildTurns(ref, collector.SourceCursor{SourceID: "src"}, collector.ParseDelta{
		IncarnationSeq: 1,
		Turns: []collector.TurnDraft{{
			Role:        collector.RoleToolResult,
			ToolName:    "apply_patch",
			ToolClass:   collector.ToolClassFile,
			Content:     "moved body",
			ToolTargets: exMove.Targets,
		}},
	}, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if turnsMove[0].ContentText != collector.OmittedAdHocScope {
		t.Fatalf("missing move source was not omitted: %#v", turnsMove[0])
	}
}

// P2-3: More than 256 simultaneously outstanding pending tool calls must
// explicitly surface overflow through ParseDelta.Unsupported (and Engine OnError).
func TestPendingCallOverflowSurfacesExplicitDiagnostic(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "claude", "overflow.jsonl")
	lines := []string{claudeLine(t, root, "u0", "user", "start")}
	for i := range maxPendingTools + 5 {
		lines = append(lines, fmt.Sprintf(
			`{"type":"assistant","uuid":"a-%d","sessionId":"s1","cwd":%q,"timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-%d","name":"Read","input":{"file_path":"/repo/f.go"}}]}}`,
			i, root, i,
		))
	}
	writeSession(t, path, lines...)

	var reported []error
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Claude{}},
		Roots:     []string{root},
		Authority: symmetryAuthority(t),
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  &recordingUploader{},
		Cursors:   collector.NewMemoryCursorStore(),
		OnError:   func(err error) { reported = append(reported, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, err := range reported {
		if errors.Is(err, collector.ErrUnsupportedRecord) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("pending tool call overflow (>%d) was silent: reported=%#v", maxPendingTools, reported)
	}
}

// P2-6: Two identical canonical Codex messages + both mirrors in one turn must
// produce 2 turns (not 3), and event-first in the same delta must preserve the
// canonical response_item (including its NativeEntryID) rather than settling
// the lower-fidelity event_msg draft.
func TestCodexRepeatedIdenticalMessagesAndEventFirstPreservesCanonicalID(t *testing.T) {
	// 1. Two identical canonical messages followed by two identical mirrors -> 2 turns.
	path := filepath.Join(t.TempDir(), "repeat.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c1"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
		`{"timestamp":"2026-09-07T14:02:03Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"msg-1","content":[{"type":"output_text","text":"Working..."}]}}`,
		`{"timestamp":"2026-09-07T14:02:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"msg-2","content":[{"type":"output_text","text":"Working..."}]}}`,
		`{"timestamp":"2026-09-07T14:02:04.010Z","type":"event_msg","payload":{"type":"agent_message","message":"Working..."}}`,
		`{"timestamp":"2026-09-07T14:02:04.020Z","type":"event_msg","payload":{"type":"agent_message","message":"Working..."}}`,
	)
	delta := parseProvider(t, Codex{}, refFor(path, "c1"), collector.SourceCursor{})
	if len(delta.Turns) != 2 {
		t.Fatalf("2 canonical + 2 mirrors produced %d turns (want 2): %#v", len(delta.Turns), delta.Turns)
	}
	if delta.Turns[0].NativeEntryID != "msg-1" || delta.Turns[1].NativeEntryID != "msg-2" {
		t.Fatalf("canonical NativeEntryIDs lost: %#v", delta.Turns)
	}

	// 2. Same repeated identical messages split across a delta boundary (canonical in delta 1, mirrors in delta 2).
	pathSplit := filepath.Join(t.TempDir(), "split.jsonl")
	writeSession(t, pathSplit,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c2"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t1"}}`,
		`{"timestamp":"2026-09-07T14:02:03Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m1","content":[{"type":"output_text","text":"ok"}]}}`,
		`{"timestamp":"2026-09-07T14:02:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m2","content":[{"type":"output_text","text":"ok"}]}}`,
	)
	refSplit := refFor(pathSplit, "c2")
	d1 := parseProvider(t, Codex{}, refSplit, collector.SourceCursor{})
	if len(d1.Turns) != 2 {
		t.Fatalf("d1 = %#v", d1.Turns)
	}
	curSplit := advanceCursor(refSplit, collector.SourceCursor{}, d1)
	appendSession(t, pathSplit,
		`{"timestamp":"2026-09-07T14:02:04.010Z","type":"event_msg","payload":{"type":"agent_message","message":"ok"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:02:04.020Z","type":"event_msg","payload":{"type":"agent_message","message":"ok"}}`+"\n")
	d2 := parseProvider(t, Codex{}, refSplit, curSplit)
	if len(d2.Turns) != 0 {
		t.Fatalf("split mirrors produced extra turns: %#v", d2.Turns)
	}

	// 3. Event-first followed by canonical response_item in the same delta
	// MUST drop the event_msg and emit the canonical item with its NativeEntryID.
	pathEvFirst := filepath.Join(t.TempDir(), "evfirst.jsonl")
	writeSession(t, pathEvFirst,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c3"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t1"}}`,
		`{"timestamp":"2026-09-07T14:02:02.010Z","type":"event_msg","payload":{"type":"user_message","message":"hello"}}`,
		`{"timestamp":"2026-09-07T14:02:02.020Z","type":"response_item","payload":{"type":"message","role":"user","id":"canon-u1","content":[{"type":"input_text","text":"hello"}]}}`,
	)
	d3 := parseProvider(t, Codex{}, refFor(pathEvFirst, "c3"), collector.SourceCursor{})
	if len(d3.Turns) != 1 || d3.Turns[0].NativeEntryID != "canon-u1" {
		t.Fatalf("event-first dropped canonical NativeEntryID: %#v", d3.Turns)
	}
}

// P2-8: DSH v0 native tool/result (role:"user", source.kind:"tool", tool-result
// block) AND v4 native tool/result (role:"tool", message-level toolCallId, text
// content blocks) both emit RoleToolResult while still rejecting role:"system"
// and requiring outer surfaceOp:"append".
func TestDSHV0AndV4NativeToolResults(t *testing.T) {
	// 1. DSH v0 fixture shape.
	v0Path := filepath.Join(t.TempDir(), "dsh-v0.jsonl")
	writeSession(t, v0Path,
		`{"version":0,"type":"session","id":"dsh-v0","createdAt":1760000000000}`,
		`{"type":"assistant/message","seq":1,"time":1760000001000,"surfaceOp":"append","data":{"message":{"id":"a1","role":"assistant","content":[{"type":"tool-call","id":"call-v0","name":"read","arguments":"{\"path\":\"/repo/a.go\"}"}]}}}`,
		`{"type":"tool/result","seq":2,"time":1760000002000,"surfaceOp":"append","data":{"message":{"id":"r-v0","role":"user","source":{"kind":"tool"},"content":[{"type":"tool-result","toolCallId":"call-v0","content":[{"type":"text","text":"v0 result body"}]}]}}}`,
		// Forged role:"user" WITHOUT source.kind:"tool" on tool/result must still be rejected.
		`{"type":"tool/result","seq":3,"time":1760000003000,"surfaceOp":"append","data":{"message":{"id":"r-bad","role":"user","source":{"kind":"user"},"content":[{"type":"tool-result","toolCallId":"call-v0","content":[{"type":"text","text":"spoofed"}]}]}}}`,
		// role:"system" must still be rejected.
		`{"type":"tool/result","seq":4,"time":1760000004000,"surfaceOp":"append","data":{"message":{"id":"r-sys","role":"system","content":[{"type":"tool-result","toolCallId":"call-v0","content":[{"type":"text","text":"sys"}]}]}}}`,
	)
	d0 := parseProvider(t, DSH{}, refFor(v0Path, "dsh-v0"), collector.SourceCursor{})
	if len(d0.Turns) != 2 {
		t.Fatalf("v0 turns = %d: %#v", len(d0.Turns), d0.Turns)
	}
	res0 := d0.Turns[1]
	if res0.Role != collector.RoleToolResult || res0.ParentEntryID != "call-v0" || res0.ToolName != "read" || res0.Content != "v0 result body" {
		t.Fatalf("v0 tool result wrong: %#v", res0)
	}
	if d0.Unsupported != 2 {
		t.Fatalf("v0 unsupported = %d, want 2", d0.Unsupported)
	}

	// 2. DSH v4 fixture shape (role:"tool", message-level toolCallId, text blocks) + replace op.
	v4Path := filepath.Join(t.TempDir(), "dsh-v4.jsonl")
	writeSession(t, v4Path,
		`{"version":4,"type":"session","id":"dsh-v4","createdAt":1760000000000}`,
		`{"type":"assistant/message","seq":1,"time":1760000001000,"surfaceOp":"append","data":{"message":{"id":"a4","role":"assistant","content":[{"type":"tool-call","id":"call-v4","name":"read","arguments":"{\"path\":\"/repo/b.go\"}"}]}}}`,
		`{"type":"tool/result","seq":2,"time":1760000002000,"surfaceOp":"append","data":{"message":{"id":"r-v4","role":"tool","toolCallId":"call-v4","content":[{"type":"text","text":"v4 text result"}]}}}`,
		`{"type":"tool/result","seq":3,"time":1760000003000,"surfaceOp":{"op":"replace","startSeq":1,"endSeq":2},"data":{"message":{"id":"r-rep","role":"tool","toolCallId":"call-v4","content":[{"type":"text","text":"replaced"}]}}}`,
	)
	d4 := parseProvider(t, DSH{}, refFor(v4Path, "dsh-v4"), collector.SourceCursor{})
	if len(d4.Turns) != 2 {
		t.Fatalf("v4 turns = %d: %#v", len(d4.Turns), d4.Turns)
	}
	res4 := d4.Turns[1]
	if res4.Role != collector.RoleToolResult || res4.ParentEntryID != "call-v4" || res4.ToolName != "read" || res4.Content != "v4 text result" {
		t.Fatalf("v4 tool result wrong: %#v", res4)
	}
	if d4.Unsupported != 1 {
		t.Fatalf("v4 unsupported = %d, want 1", d4.Unsupported)
	}
}

// P2-11: readHead caps total bytes inspected across blank lines and respects
// context cancellation.
func TestReadHeadBoundsBlankLinesAndRespectsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blanks.jsonl")
	// > maxHeadBytes (1 MiB) of newline-terminated blank lines followed by valid JSON.
	content := strings.Repeat("\n", maxHeadBytes+128) + `{"type":"session_meta","payload":{"id":"late"}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHead(context.Background(), path); err == nil {
		t.Fatal("readHead did not bound total inspected bytes across blank lines")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readHead(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("readHead did not return context.Canceled: %v", err)
	}
}
