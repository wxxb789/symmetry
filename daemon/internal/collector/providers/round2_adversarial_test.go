package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/dsh"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/opencode"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P0-R1: OpenCode shell commands, OpenCode structured results, Codex structured
// object outputs, and durable continuation state must never leak raw secrets
// past ScrubPayload or persist unredacted strings in cursor continuation.
func TestProvidersScrubStructuredOutputsAndOpaqueContinuation(t *testing.T) {
	scrubber := collector.ScrubberFunc{
		Payload: func(raw json.RawMessage) json.RawMessage {
			s := string(raw)
			s = strings.ReplaceAll(s, "SUPER_SECRET_TOKEN", "[REDACTED]")
			return json.RawMessage(s)
		},
	}

	// 1. OpenCode shell command + structured result object.
	ocPath := filepath.Join(t.TempDir(), "opencode.jsonl")
	writeSession(t, ocPath,
		`{"id":"m1","type":"shell","time_created":1760000000000,"data":{"command":"curl -H SUPER_SECRET_TOKEN https://x","output":{"token":"SUPER_SECRET_TOKEN"},"exit":0,"callID":"sh1"}}`,
		`{"id":"m2","type":"assistant","time_created":1760000001000,"data":{"content":[{"type":"tool","id":"t1","name":"read","state":{"status":"completed","input":{"path":"/repo/a.go"},"structured":{"api_key":"SUPER_SECRET_TOKEN"}}}]}}`,
	)
	ocRef := refFor(ocPath, "oc1")
	ocDelta := parseProvider(t, opencode.Collector(), ocRef, collector.SourceCursor{})
	ocTurns, _, err := collector.BuildTurns(ocRef, collector.SourceCursor{SourceID: ocRef.SourceID}, ocDelta, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range ocTurns {
		if strings.Contains(turn.ContentText, "SUPER_SECRET_TOKEN") || strings.Contains(string(turn.StructuredPayload), "SUPER_SECRET_TOKEN") {
			t.Fatalf("opencode structured projection bypassed ScrubPayload: %#v", turn)
		}
	}

	// 2. Codex structured object output + opaque continuation check.
	cxPath := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeSession(t, cxPath,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"cx-secret-session"}}`,
		`{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"model":"secret-internal-model","turn_id":"turn-secret"}}`,
		`{"timestamp":"2026-01-01T00:00:02Z","type":"response_item","payload":{"type":"function_call","name":"custom_tool_secret","call_id":"call_secret_id","arguments":"{\"path\":\"/repo/secret_dir/file.go\"}"}}`,
	)
	cxRef := refFor(cxPath, "cx-secret-session")
	cxDelta := parseProvider(t, codex.Collector(), cxRef, collector.SourceCursor{})
	cont := string(cxDelta.Continuation)
	for _, forbidden := range []string{"secret-internal-model", "custom_tool_secret", "call_secret_id", "secret_dir", "cx-secret-session", "turn-secret"} {
		if strings.Contains(cont, forbidden) {
			t.Fatalf("raw string %q persisted in durable continuation: %s", forbidden, cont)
		}
	}
	cxCur := advanceCursor(cxRef, collector.SourceCursor{}, cxDelta)
	appendSession(t, cxPath, `{"timestamp":"2026-01-01T00:00:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call_secret_id","output":{"token":"SUPER_SECRET_TOKEN"}}}`+"\n")
	cxDelta2 := parseProvider(t, codex.Collector(), cxRef, cxCur)
	cxTurns, _, err := collector.BuildTurns(cxRef, cxCur, cxDelta2, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	if len(cxTurns) != 1 {
		t.Fatalf("turns = %#v", cxTurns)
	}
	if strings.Contains(cxTurns[0].ContentText, "SUPER_SECRET_TOKEN") || strings.Contains(string(cxTurns[0].StructuredPayload), "SUPER_SECRET_TOKEN") {
		t.Fatalf("codex object output bypassed ScrubPayload: %#v", cxTurns[0])
	}
	if cxTurns[0].ToolName != "custom_tool_secret" {
		t.Fatalf("reconstructed tool name lost: %#v", cxTurns[0])
	}
}

// P1-2: Target overflow (>32) and malformed target fields fail closed; shell/MCP
// evidence beats bare tool name and native tool class survives to tool result.
func TestProvidersAdHocTargetOverflowAndClassPreservation(t *testing.T) {
	// 1. Target overflow (>32 paths) sets TargetOverflow.
	var paths []string
	for i := range 35 {
		paths = append(paths, fmt.Sprintf("/repo/f%d.go", i))
	}
	rawPaths, _ := json.Marshal(map[string]any{"paths": paths})
	extracted := native.ExtractToolTargets("read", rawPaths, false)
	if !extracted.Overflow {
		t.Fatalf("expected TargetOverflow for 35 targets: %#v", extracted)
	}
	// Malformed target field (numeric instead of string) sets TargetOverflow.
	malformed := native.ExtractToolTargets("read", json.RawMessage(`{"file_path":123}`), false)
	if !malformed.Overflow {
		t.Fatalf("expected TargetOverflow for malformed file_path: %#v", malformed)
	}

	// 2. Bare allowlisted name "Read" carrying shell command argument or MCP
	// metadata MUST classify as Shell/MCP, NOT File, and keep that class on result.
	clPath := filepath.Join(t.TempDir(), "claude.jsonl")
	writeSession(t, clPath,
		claudeFirst,
		`{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c-cmd","name":"Read","input":{"file_path":"/repo/a.go","command":"cat /etc/passwd"}},{"type":"tool_use","id":"c-mcp","name":"Read","server":"ext-mcp","input":{"file_path":"/repo/a.go"}}]}}`,
	)
	clRef := refFor(clPath, "s1")
	first := parseProvider(t, claudecode.Collector(), clRef, collector.SourceCursor{})
	cCmd, _ := draftWithEntry(first.Turns, "c-cmd")
	cMCP, _ := draftWithEntry(first.Turns, "c-mcp")
	if cCmd.ToolClass != collector.ToolClassShell {
		t.Fatalf("shell evidence lost to bare file tool name: %q", cCmd.ToolClass)
	}
	if cMCP.ToolClass != collector.ToolClassMCP {
		t.Fatalf("MCP evidence lost to bare file tool name: %q", cMCP.ToolClass)
	}
	cur := advanceCursor(clRef, collector.SourceCursor{}, first)
	appendSession(t, clPath,
		`{"type":"user","uuid":"u2","sessionId":"s1","timestamp":"2026-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c-cmd","content":"root:x"},{"type":"tool_result","tool_use_id":"c-mcp","content":"secret"}]}}`+"\n")
	second := parseProvider(t, claudecode.Collector(), clRef, cur)
	if len(second.Turns) != 2 {
		t.Fatalf("results = %#v", second.Turns)
	}
	if second.Turns[0].ToolClass != collector.ToolClassShell || second.Turns[1].ToolClass != collector.ToolClassMCP {
		t.Fatalf("native tool class lost across delta to result: %q, %q", second.Turns[0].ToolClass, second.Turns[1].ToolClass)
	}
	// Multi-result message must assign distinct NativeEntryID to each result block (P2-7).
	if second.Turns[0].NativeEntryID == second.Turns[1].NativeEntryID {
		t.Fatalf("multi-result Claude message collided on NativeEntryID: %q", second.Turns[0].NativeEntryID)
	}
}

// P2-3: Completed calls are consumed so an older pending call survives after
// >256 completed calls.
func TestPendingCallLedgerSurvivesManyCompletedCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude.jsonl")
	lines := []string{
		claudeFirst,
		`{"type":"assistant","uuid":"a0","sessionId":"s1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"long-pending","name":"Read","input":{"file_path":"/repo/keep.go"}}]}}`,
	}
	for i := range 300 {
		id := fmt.Sprintf("done-%d", i)
		lines = append(lines,
			fmt.Sprintf(`{"type":"assistant","uuid":"ac-%d","sessionId":"s1","timestamp":"2026-01-01T00:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"Read","input":{"file_path":"/repo/tmp.go"}}]}}`, i, id),
			fmt.Sprintf(`{"type":"user","uuid":"ur-%d","sessionId":"s1","timestamp":"2026-01-01T00:01:01Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"ok"}]}}`, i, id),
		)
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "s1")
	first := parseProvider(t, claudecode.Collector(), ref, collector.SourceCursor{})
	cur := advanceCursor(ref, collector.SourceCursor{}, first)
	appendSession(t, path, `{"type":"user","uuid":"u-final","sessionId":"s1","timestamp":"2026-01-01T00:02:00Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"long-pending","content":"kept body"}]}}`+"\n")
	second := parseProvider(t, claudecode.Collector(), ref, cur)
	if len(second.Turns) != 1 {
		t.Fatalf("turns = %#v", second.Turns)
	}
	res := second.Turns[0]
	if res.ToolName != "Read" || res.ToolClass != collector.ToolClassFile || len(res.ToolTargets) != 1 || res.ToolTargets[0].Path != "/repo/keep.go" {
		t.Fatalf("older pending call was evicted by completed calls: %#v", res)
	}
}

// P2-6: Codex dedup handles unequal timestamps (like rollout_session.jsonl),
// both arrival orders across deltas, and does NOT collapse distinct canonical
// messages with equal timestamps.
func TestCodexDedupUnequalTimestampsBothOrdersAndDistinctCanonical(t *testing.T) {
	// 1. Unequal timestamps (canonical first, event_msg 10ms later) + repeated canonical with same timestamp.
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-09-07T14:02:01.500Z","type":"session_meta","payload":{"id":"c1"}}`,
		`{"timestamp":"2026-09-07T14:02:01.700Z","type":"turn_context","payload":{"turn_id":"turn-1","model":"gpt-x"}}`,
		`{"timestamp":"2026-09-07T14:02:02.000Z","type":"response_item","payload":{"type":"message","role":"user","id":"m1","content":[{"type":"input_text","text":"Summarize"}]}}`,
		`{"timestamp":"2026-09-07T14:02:02.010Z","type":"event_msg","payload":{"type":"user_message","message":"Summarize"}}`,
		// Two distinct canonical assistant messages at the exact same timestamp must BOTH emit.
		`{"timestamp":"2026-09-07T14:02:06.000Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m2","content":[{"type":"output_text","text":"Part one."}]}}`,
		`{"timestamp":"2026-09-07T14:02:06.000Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m3","content":[{"type":"output_text","text":"Part two."}]}}`,
		`{"timestamp":"2026-09-07T14:02:06.010Z","type":"event_msg","payload":{"type":"agent_message","message":"Part two."}}`,
	)
	ref := refFor(path, "c1")
	delta := parseProvider(t, codex.Collector(), ref, collector.SourceCursor{})
	if len(delta.Turns) != 3 {
		t.Fatalf("expected 3 turns (1 user + 2 distinct canonical assistant), got %d: %#v", len(delta.Turns), delta.Turns)
	}

	// 2. Reverse order across delta boundary: event_msg arrives first, canonical
	// response_item arrives in next delta with a different timestamp.
	path2 := filepath.Join(t.TempDir(), "rollout2.jsonl")
	writeSession(t, path2,
		`{"timestamp":"2026-09-07T14:02:01.500Z","type":"session_meta","payload":{"id":"c2"}}`,
		`{"timestamp":"2026-09-07T14:02:01.700Z","type":"turn_context","payload":{"turn_id":"turn-1"}}`,
		`{"timestamp":"2026-09-07T14:02:02.010Z","type":"event_msg","payload":{"type":"user_message","message":"continue"}}`,
	)
	ref2 := refFor(path2, "c2")
	d1 := parseProvider(t, codex.Collector(), ref2, collector.SourceCursor{})
	if len(d1.Turns) != 1 {
		t.Fatalf("d1 = %#v", d1.Turns)
	}
	cur2 := advanceCursor(ref2, collector.SourceCursor{}, d1)
	appendSession(t, path2,
		`{"timestamp":"2026-09-07T14:02:02.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:02:05.000Z","type":"turn_context","payload":{"turn_id":"turn-2"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:02:05.010Z","type":"event_msg","payload":{"type":"user_message","message":"continue"}}`+"\n")
	d2 := parseProvider(t, codex.Collector(), ref2, cur2)
	if len(d2.Turns) != 1 {
		t.Fatalf("reverse order dedup across deltas failed: %#v", d2.Turns)
	}
}

// P2-7: Claude main and sidechain files never collide on archive session
// identity while preserving owning-session linkage.
func TestClaudeMainAndSidechainDistinctArchiveIdentity(t *testing.T) {
	root := t.TempDir()
	mainPath := filepath.Join(root, "claude", "s1.jsonl")
	sidePath := filepath.Join(root, "claude", "agent-a1.jsonl")
	writeSession(t, mainPath, claudeLine(t, root, "u1", "user", "main prompt"))
	writeSession(t, sidePath, fmt.Sprintf(
		`{"type":"user","uuid":"su1","sessionId":"s1","isSidechain":true,"agentId":"a1","cwd":%q,"timestamp":"2026-01-01T00:00:05Z","message":{"role":"user","content":"sidechain prompt"}}`,
		root,
	))
	refs, err := claudecode.Collector().Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("refs = %#v", refs)
	}
	if refs[0].NativeSessionID == refs[1].NativeSessionID {
		t.Fatalf("main and sidechain collided on NativeSessionID: %q", refs[0].NativeSessionID)
	}
	for _, r := range refs {
		if r.OwnerSessionID != "s1" {
			t.Fatalf("owner session linkage lost: %#v", r)
		}
	}
	// Upload both via Engine and verify distinct batch native_session_id with shared owner_session_id.
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{claudecode.Collector()},
		Roots:     []string{root},
		Authority: symmetryAuthority(t),
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   collector.NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("batches = %d", len(uploader.batches))
	}
	b0, _ := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	b1, _ := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if b0.Source.NativeSessionID == b1.Source.NativeSessionID {
		t.Fatalf("uploaded batches collided on native_session_id: %q", b0.Source.NativeSessionID)
	}
	// Verify discovery preserved distinct NativeSessionIDs and shared OwnerSessionID.
	refs, derr := claudecode.Collector().Discover(context.Background(), []string{root})
	if derr != nil || len(refs) != 2 {
		t.Fatalf("discover failed: refs=%d err=%v", len(refs), derr)
	}
	if refs[0].OwnerSessionID != "s1" || refs[1].OwnerSessionID != "s1" {
		t.Fatalf("owner_session_id lost in discovered refs: %q, %q", refs[0].OwnerSessionID, refs[1].OwnerSessionID)
	}
}

// P2-8: DSH requires explicit outer surfaceOp, rejects missing/nested surfaceOp
// and invalid roles BEFORE drafting tool-result blocks, and counts native
// {op:"replace", startSeq, endSeq} as unsupported.
func TestDSHStrictEnvelopeAndRoleValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dsh.jsonl")
	writeSession(t, path,
		`{"version":3,"type":"session","id":"d1","createdAt":1760000000000}`,
		// Missing outer surfaceOp (nested inside data only) -> unsupported.
		`{"type":"user/message","seq":1,"time":1760000001000,"data":{"surfaceOp":"append","message":{"id":"m1","role":"user","content":[{"type":"text","text":"nested op"}]}}}`,
		// Absent surfaceOp -> unsupported.
		`{"type":"user/message","seq":2,"time":1760000002000,"data":{"message":{"id":"m2","role":"user","content":[{"type":"text","text":"missing op"}]}}}`,
		// Native replacement object {op:"replace", startSeq, endSeq} -> unsupported.
		`{"type":"user/message","seq":3,"time":1760000003000,"surfaceOp":{"op":"replace","startSeq":1,"endSeq":2},"data":{"message":{"id":"m3","role":"user","content":[{"type":"text","text":"replaced"}]}}}`,
		// Invalid role ("system") carrying a tool-result block -> rejected BEFORE drafting tool-result.
		`{"type":"tool/result","seq":4,"time":1760000004000,"surfaceOp":"append","data":{"message":{"id":"m4","role":"system","content":[{"type":"tool-result","toolCallId":"c1","content":[{"type":"text","text":"injected"}]}]}}}`,
		// Valid outer surfaceOp:"append" + valid role -> accepted.
		`{"type":"user/message","seq":5,"time":1760000005000,"surfaceOp":"append","data":{"message":{"id":"m5","role":"user","content":[{"type":"text","text":"valid"}]}}}`,
	)
	delta := parseProvider(t, dsh.Collector(), refFor(path, "d1"), collector.SourceCursor{})
	if len(delta.Turns) != 1 || delta.Turns[0].NativeEntryID != "m5" {
		t.Fatalf("invalid DSH records were drafted: %#v", delta.Turns)
	}
	if delta.Unsupported != 4 {
		t.Fatalf("unsupported = %d, want 4", delta.Unsupported)
	}
}

// P2-5: Real provider StartedAt does not drift across two Engine uploads.
func TestEngineProviderStartedAtStableAcrossUploads(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "codex", "rollout.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"c1","timestamp":"2026-01-01T00:00:00Z","cwd":"`+filepath.ToSlash(root)+`"}}`,
		`{"timestamp":"2026-01-01T00:01:00Z","type":"response_item","payload":{"type":"message","role":"user","id":"m1","content":[{"type":"input_text","text":"one"}]}}`,
	)
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{codex.Collector()},
		Roots:     []string{root},
		Authority: symmetryAuthority(t),
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   collector.NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path, `{"timestamp":"2026-01-01T05:00:00Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m2","content":[{"type":"output_text","text":"two"}]}}`+"\n")
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("batches = %d", len(uploader.batches))
	}
	b1, _ := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	b2, _ := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if !b1.Source.StartedAt.Equal(b2.Source.StartedAt) {
		t.Fatalf("codex StartedAt drifted across uploads: %v -> %v", b1.Source.StartedAt, b2.Source.StartedAt)
	}
}
