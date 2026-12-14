package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

func TestP2_3_CodexDeferredReconstructionPreservesTransientAndReportsTerminal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-deferred-recon.jsonl")
	lines := make([]string, 0, 2052)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-p2-3"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T14:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (last line of page 1): deferred event_msg that stays in continuation.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"deferred-must-not-drop"}}`,
	)
	// Page 2: next turn boundary flushes the pending event via reconstruction.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"turn_context","payload":{"turn_id":"t2","model":"gpt-x"}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-p2-3")

	// Page 1: puts event_msg into opaque pending continuation.
	p1 := parseProvider(t, Collector(), ref, collector.SourceCursor{})
	if !p1.More || len(p1.Turns) != 0 {
		t.Fatalf("page 1 expected More=true and 0 turns: more=%v turns=%d", p1.More, len(p1.Turns))
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, p1)

	// Subcase A: Transient I/O failure during reconstruction on page 2 MUST
	// keep the pending checkpoint in continuation so a subsequent poll recovers it!
	origReadFn := collector.ReadRecordAtFn
	t.Cleanup(func() { collector.ReadRecordAtFn = origReadFn })
	collector.ReadRecordAtFn = func(string, int64, string) ([]byte, error) {
		return nil, errors.New("transient EIO reading transcript")
	}
	p2Transient := parseProvider(t, Collector(), ref, cur1)
	if len(p2Transient.Turns) != 0 || p2Transient.Unsupported != 0 {
		t.Fatalf("transient failure should defer retry without dropping: turns=%d unsupported=%d", len(p2Transient.Turns), p2Transient.Unsupported)
	}
	if p2Transient.NextOffset != cur1.CommittedOffset {
		t.Fatalf("transient failure advanced offset from %d to %d", cur1.CommittedOffset, p2Transient.NextOffset)
	}
	cur2 := advanceCursor(ref, cur1, p2Transient)
	if len(cur2.Deferred) != 1 || cur2.Deferred[0].Group == "" {
		t.Fatalf("transient reconstruction failure dropped pending checkpoint: %+v", cur2.Deferred)
	}

	// Restore I/O and poll again -> pending event is reconstructed and emitted!
	collector.ReadRecordAtFn = origReadFn
	p3Recovered := parseProvider(t, Collector(), ref, cur2)
	if len(p3Recovered.Turns) != 1 || p3Recovered.Turns[0].Content != "deferred-must-not-drop" {
		t.Fatalf("recovered poll did not emit preserved deferred event: %+v", p3Recovered.Turns)
	}

	// Subcase B: Terminal mismatch (corrupted/mismatched record hash) MUST
	// report diagnostic via ParseDelta.Unsupported rather than silently dropping.
	collector.ReadRecordAtFn = func(string, int64, string) ([]byte, error) {
		return []byte(`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"tampered"}}`), nil
	}
	p2Terminal := parseProvider(t, Collector(), ref, cur1)
	if len(p2Terminal.Turns) != 0 || p2Terminal.Unsupported != 1 {
		t.Fatalf("terminal hash mismatch expected turns=0 unsupported=1, got turns=%d unsupported=%d",
			len(p2Terminal.Turns), p2Terminal.Unsupported)
	}
}

// P1-1: Verify OpenCode SQLite reads session/CWD authority check and
// message/part rows inside ONE consistent read-only SQLite transaction snapshot
// (WAL mode): a concurrent session rebind + newly committed message after the
// session check MUST NOT leak into the in-flight snapshot parse!
func TestR2_P2_3_CodexFencesProgressOnTransientDeferredFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-fence-order.jsonl")
	lines := make([]string, 0, 2054)
	lines = append(lines,
		`{"timestamp":"2026-09-07T15:00:00Z","type":"session_meta","payload":{"id":"codex-fence"}}`,
		`{"timestamp":"2026-09-07T15:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T15:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (end of page 1): older deferred event_msg in turn t1.
	lines = append(lines,
		`{"timestamp":"2026-09-07T15:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"older-deferred-turn"}}`,
	)
	// Page 2: turn boundary t2 + a newer canonical response_item message!
	lines = append(lines,
		`{"timestamp":"2026-09-07T15:00:03Z","type":"turn_context","payload":{"turn_id":"t2","model":"gpt-x"}}`,
		`{"timestamp":"2026-09-07T15:00:04Z","type":"response_item","payload":{"type":"message","id":"msg-newer","role":"assistant","content":[{"type":"output_text","text":"newer-canonical-turn"}]}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-fence")

	// Page 1 buffers the older deferred event in continuation.
	p1 := parseProvider(t, Collector(), ref, collector.SourceCursor{SourceID: ref.SourceID})
	if !p1.More || len(p1.Turns) != 0 {
		t.Fatalf("page 1 = more:%v turns:%d", p1.More, len(p1.Turns))
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, p1)

	// Fail I/O while reconstructing the older deferred event on page 2.
	origReadFn := collector.ReadRecordAtFn
	t.Cleanup(func() { collector.ReadRecordAtFn = origReadFn })
	collector.ReadRecordAtFn = func(string, int64, string) ([]byte, error) {
		return nil, errors.New("transient EIO")
	}

	p2 := parseProvider(t, Collector(), ref, cur1)
	if len(p2.Turns) != 0 {
		t.Fatalf("newer turn emitted ahead of failed older deferred event: %+v", p2.Turns)
	}
	if p2.NextOffset != cur1.CommittedOffset || p2.More {
		t.Fatalf("fenced parse did not hold offset/stop poll: next=%d cur=%d more=%v", p2.NextOffset, cur1.CommittedOffset, p2.More)
	}
	cur2 := advanceCursor(ref, cur1, p2)

	// Restore I/O -> older deferred event MUST emit FIRST, then newer canonical turn!
	collector.ReadRecordAtFn = origReadFn
	p3 := parseProvider(t, Collector(), ref, cur2)
	if len(p3.Turns) != 2 {
		t.Fatalf("recovered poll expected 2 ordered turns, got %d: %+v", len(p3.Turns), p3.Turns)
	}
	if p3.Turns[0].Content != "older-deferred-turn" || p3.Turns[1].Content != "newer-canonical-turn" {
		t.Fatalf("turn ordering violated after recovery: [0]=%q [1]=%q", p3.Turns[0].Content, p3.Turns[1].Content)
	}
	turns, _, err := collector.BuildTurns(ref, cur2, p3, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].TurnSeq != 1 || turns[1].TurnSeq != 2 ||
		turns[0].ContentText != "older-deferred-turn" || turns[1].ContentText != "newer-canonical-turn" {
		t.Fatalf("monotonic turn_seq violated: %+v", turns)
	}
}
func TestR3Rule3DoesNotRetireOlderDeferredRecord(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r3-p1-3.jsonl")

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeLine := func(s string) {
		if _, werr := f.WriteString(s + "\n"); werr != nil {
			f.Close()
			t.Fatal(werr)
		}
	}
	writeLine(`{"timestamp":"2026-09-07T16:00:00Z","type":"session_meta","payload":{"id":"codex-r3-p1-3","cwd":"` + filepath.ToSlash(root) + `"}}`)
	writeLine(`{"timestamp":"2026-09-07T16:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`)
	for range 2045 {
		writeLine(`{"timestamp":"2026-09-07T16:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (end of page 1): ordinary deferred fallback event in turn t1.
	writeLine(`{"timestamp":"2026-09-07T16:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"older-deferred"}}`)
	if err := f.Sync(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	page1EndInfo, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	page1EndOffset := page1EndInfo.Size()

	// Line #2049 (page 2): >64 MiB oversized turn_context transitioning to t2,
	// which flushes older-deferred without producing any turn of its own.
	if _, err := f.WriteString(`{"timestamp":"2026-09-07T16:00:03Z","type":"turn_context","payload":{"turn_id":"t2","model":"gpt-x","pad":"`); err != nil {
		f.Close()
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("z"), 1<<20)
	for range 65 {
		if _, err := f.Write(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString("\"}}\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	store := collector.NewMemoryCursorStore()
	rejects := 0
	var uploadedTexts []string
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		if rejects == 0 {
			rejects++
			return &collector.PermanentRejectError{Reason: "HTTP 422 rejected older-deferred batch"}
		}
		for _, turn := range dec.Turns {
			uploadedTexts = append(uploadedTexts, turn.ContentText)
		}
		return nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Collector()},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r3-p1-3",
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

	// Sync 1 scans page 1 (buffers older-deferred, commits page1EndOffset),
	// then scans page 2 (oversized turn_context flushes older-deferred).
	// Because older-deferred does NOT originate from the oversized turn_context,
	// terminal rejection MUST return an error, retain the outbox stage, and
	// MUST NOT advance cursor past page1EndOffset!
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 1 (page 1) failed: %v", err)
	}
	// Sync 2 scans page 2 (the >64 MiB oversized turn_context) which flushes
	// older-deferred from page 1. Terminal rejection MUST fail Sync 2, retain
	// the outbox stage, and NOT advance cursor past page1EndOffset!
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("Sync 2 retired older-deferred batch on oversized turn_context scan; expected error")
	}
	refs, err := Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur, ok, err := store.Load(ctx, sourceID)
	if err != nil || !ok {
		t.Fatalf("Load cursor = (%+v, %v, %v)", cur, ok, err)
	}
	if cur.CommittedOffset != page1EndOffset {
		t.Fatalf("cursor advanced from %d to %d despite rejecting older-deferred", page1EndOffset, cur.CommittedOffset)
	}
	if _, pending, _ := store.LoadOutbox(ctx, sourceID); !pending {
		t.Fatal("outbox stage for older-deferred was dropped on terminal rejection")
	}

	// Explicit recovery Flush unblocks the preserved outbox stage and delivers older-deferred!
	if err := engine.Flush(ctx); err != nil {
		t.Fatalf("Flush recovery failed: %v", err)
	}
	if len(uploadedTexts) != 1 || uploadedTexts[0] != "older-deferred" {
		t.Fatalf("uploaded texts = %v, want [older-deferred]", uploadedTexts)
	}
}

// P2-2: ACK 100 of 102 turns from one OpenCode SQLite message -> edit an
// earlier tool output via native SQLite `part` -> revoke -> readmit -> MUST
// emit the revised row (`revised-first-result`) instead of suppressing it under
// a stale SplitRecordCheckpoint!
func TestR3CodexEOFFence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-r3-eof-fence.jsonl")
	lines := make([]string, 0, 2052)
	lines = append(lines,
		`{"timestamp":"2026-09-07T17:00:00Z","type":"session_meta","payload":{"id":"codex-r3-eof"}}`,
		`{"timestamp":"2026-09-07T17:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T17:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (end of page 1): current-turn deferred event_msg in turn t1.
	lines = append(lines,
		`{"timestamp":"2026-09-07T17:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"older-deferred"}}`,
	)
	// Page 2 (still same turn t1, ends at EOF): a newer canonical response_item.
	lines = append(lines,
		`{"timestamp":"2026-09-07T17:00:03Z","type":"response_item","payload":{"type":"message","id":"msg-newer","role":"assistant","content":[{"type":"output_text","text":"newer-canonical"}]}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-r3-eof")

	// Page 1: buffers older-deferred in continuation.
	p1 := parseProvider(t, Collector(), ref, collector.SourceCursor{SourceID: ref.SourceID})
	if !p1.More || len(p1.Turns) != 0 {
		t.Fatalf("page 1 = more:%v turns:%d", p1.More, len(p1.Turns))
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, p1)

	// Page 2 with transient I/O failure reconstructing older-deferred at EOF:
	// MUST emit 0 turns and hold NextOffset at cur1.CommittedOffset!
	origReadFn := collector.ReadRecordAtFn
	t.Cleanup(func() { collector.ReadRecordAtFn = origReadFn })
	collector.ReadRecordAtFn = func(string, int64, string) ([]byte, error) {
		return nil, errors.New("transient EIO at EOF flush")
	}

	p2 := parseProvider(t, Collector(), ref, cur1)
	if len(p2.Turns) != 0 {
		t.Fatalf("EOF transient failure emitted newer-canonical ahead of older-deferred: %+v", p2.Turns)
	}
	if p2.NextOffset != cur1.CommittedOffset {
		t.Fatalf("EOF transient failure advanced offset from %d to %d", cur1.CommittedOffset, p2.NextOffset)
	}
	cur2 := advanceCursor(ref, cur1, p2)

	// Restore I/O -> older-deferred MUST emit FIRST (turn_seq 1), then newer-canonical (turn_seq 2)!
	collector.ReadRecordAtFn = origReadFn
	p3 := parseProvider(t, Collector(), ref, cur2)
	if len(p3.Turns) != 2 {
		t.Fatalf("recovered poll expected 2 turns, got %d: %+v", len(p3.Turns), p3.Turns)
	}
	if p3.Turns[0].Content != "older-deferred" || p3.Turns[1].Content != "newer-canonical" {
		t.Fatalf("ordering violated after EOF recovery: [0]=%q [1]=%q", p3.Turns[0].Content, p3.Turns[1].Content)
	}
	turns, _, err := collector.BuildTurns(ref, cur2, p3, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].TurnSeq != 1 || turns[1].TurnSeq != 2 ||
		turns[0].ContentText != "older-deferred" || turns[1].ContentText != "newer-canonical" {
		t.Fatalf("turn_seq ordering violated: %+v", turns)
	}
}

type uploaderFunc func(context.Context, collector.EncodedBatch) error

func (f uploaderFunc) Upload(ctx context.Context, batch collector.EncodedBatch) error {
	return f(ctx, batch)
}
func TestCodexCustomToolCallAndCallRecordFingerprintAuth(t *testing.T) {
	// 1. custom_tool_call with bare file-like name "read_file" must classify as Other.
	if got := toolClass("custom_tool_call", "read_file", nil, native.NormalizeArguments([]byte(`{"path":"/repo/a.go"}`))); got != collector.ToolClassOther {
		t.Fatalf("custom_tool_call bare name classified as %q, want other", got)
	}
	// 2. function_call with unknown/undocumented target key fails closed.
	if got := toolClass("function_call", "read_file", nil, native.NormalizeArguments([]byte(`{"path":"/repo/a.go","extra_source":"/etc/passwd"}`))); got != collector.ToolClassOther {
		t.Fatalf("function_call with undocumented field classified as %q, want other", got)
	}
	// 3. Built-in custom_tool_call apply_patch with valid patch header IS classified as File.
	patchPayload := native.JSONObject{"input": json.RawMessage(`"*** Begin Patch\n*** Add File: new.go\n+package p\n*** End Patch"`)}
	if got := toolClass("custom_tool_call", "apply_patch", patchPayload, nil); got != collector.ToolClassFile {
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

	first := parseProvider(t, Collector(), ref, collector.SourceCursor{})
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

	out := decodeRecordsForTest(t, ref, cur, []collector.Record{{Offset: int64(len(metaLine) + 1 + len(callLine) + 1), Line: []byte(resultLine)}})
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
			if got := toolClass(testCase.payloadTyp, testCase.toolName, nil, native.NormalizeArguments([]byte(testCase.arguments))); got != testCase.want {
				t.Fatalf("toolClass(%q, %q) = %q, want %q", testCase.payloadTyp, testCase.toolName, got, testCase.want)
			}
		})
	}
}

// Verify Rule 2 end-to-end with Codex + Engine: a single Codex transcript line
// exceeding the 64 MiB local threshold is NOT pre-skipped; it is read,
// decoded, scrubbed/truncated to per-field caps (<= 32 KB content_text), and
func writeR6CodexOversizedFixture(
	t *testing.T,
	path, root, sessionID string,
	olderFallbackText string,
	oversizedFallbackText string,
	successorText string,
) (headerEndOffset int64, oversizedEndOffset int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeLine := func(s string) {
		if _, werr := f.WriteString(s + "\n"); werr != nil {
			f.Close()
			t.Fatal(werr)
		}
	}
	writeLine(`{"timestamp":"2026-09-09T10:00:00Z","type":"session_meta","payload":{"id":"` + sessionID + `","cwd":"` + filepath.ToSlash(root) + `"}}`)
	writeLine(`{"timestamp":"2026-09-09T10:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`)
	if olderFallbackText != "" {
		writeLine(`{"timestamp":"2026-09-09T10:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"` + olderFallbackText + `"}}`)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	headerEndOffset = info.Size()

	if _, err := f.WriteString(`{"timestamp":"2026-09-09T10:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"` + oversizedFallbackText + `","pad":"`); err != nil {
		f.Close()
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("z"), 1<<20)
	for range 65 {
		if _, err := f.Write(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString("\"}}\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	overInfo, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	oversizedEndOffset = overInfo.Size()

	writeLine(`{"timestamp":"2026-09-09T10:00:04Z","type":"response_item","payload":{"type":"message","id":"msg-succ","role":"assistant","content":[{"type":"output_text","text":"` + successorText + `"}]}}`)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return headerEndOffset, oversizedEndOffset
}

// P1 (a): Headers + ordinary same-turn fallback + 65 MiB fallback in same turn
// + canonical successor present from the start; when all uploads succeed, turns
// MUST ACK in strict FIFO order [older, oversized, successor] with monotonic
// turn_seq 1, 2, 3.
func TestR6OversizedCodexFallbackPreservesFIFOOrder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r6-p1-fifo.jsonl")
	writeR6CodexOversizedFixture(t, path, root, "codex-r6-p1-fifo", "older", "oversized", "successor")

	store := collector.NewMemoryCursorStore()
	type ackedTurn struct {
		seq  int
		text string
	}
	var acked []ackedTurn
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			acked = append(acked, ackedTurn{seq: turn.TurnSeq, text: turn.ContentText})
		}
		return nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Collector()},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r6-p1-fifo",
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

	for poll := 1; poll <= 4; poll++ {
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("Poll %d failed: %v", poll, err)
		}
	}

	want := []ackedTurn{
		{seq: 1, text: "older"},
		{seq: 2, text: "oversized"},
		{seq: 3, text: "successor"},
	}
	if !reflect.DeepEqual(acked, want) {
		t.Fatalf("ACKed turns = %+v, want %+v", acked, want)
	}
}

// P1 (b): When reconstructing the older same-turn pending fallback hits a
// transient I/O error before the 65 MiB same-turn fallback, progress MUST fence
// cleanly and MUST NOT ACK "oversized" ahead of "older". Once the transient
// error clears, turns ACK strictly in FIFO order [older, oversized, successor].
func TestR6OversizedCodexFallbackFencesOnOlderTransientIO(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r6-p1-transient.jsonl")
	headerEndOffset, _ := writeR6CodexOversizedFixture(t, path, root, "codex-r6-p1-transient", "older", "oversized", "successor")

	store := collector.NewMemoryCursorStore()
	var acked []string
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			acked = append(acked, turn.ContentText)
		}
		return nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Collector()},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r6-p1-transient",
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

	// Poll 1: consumes headers + ordinary fallback "older" (pending) and stops
	// before the 65 MiB line.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 1 failed: %v", err)
	}
	refs, err := Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur1, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur1.CommittedOffset != headerEndOffset {
		t.Fatalf("after Poll 1 cursor = %+v, want offset %d", cur1, headerEndOffset)
	}

	// Inject transient I/O error on reading the older pending fallback record.
	origRead := collector.ReadRecordAtFn
	t.Cleanup(func() { collector.ReadRecordAtFn = origRead })
	injectTransient := true
	collector.ReadRecordAtFn = func(p string, offset int64, expectedFileID string) ([]byte, error) {
		if injectTransient && p == path && offset > 0 && offset < headerEndOffset {
			return nil, errors.New("injected transient EIO on older fallback")
		}
		return origRead(p, offset, expectedFileID)
	}

	// Poll 2: MUST fence without emitting or ACKing "oversized" ahead of "older".
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 2 failed: %v", err)
	}
	if len(acked) != 0 {
		t.Fatalf("Poll 2 ACKed %v during transient older fallback I/O error, want []", acked)
	}
	cur2, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur2.CommittedOffset != headerEndOffset {
		t.Fatalf("after fenced Poll 2 cursor = %+v, want offset %d", cur2, headerEndOffset)
	}

	// Clear transient I/O error -> subsequent polls MUST ACK strictly [older, oversized, successor].
	injectTransient = false
	for poll := 3; poll <= 6; poll++ {
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("Poll %d failed: %v", poll, err)
		}
	}
	want := []string{"older", "oversized", "successor"}
	if !reflect.DeepEqual(acked, want) {
		t.Fatalf("recovered ACKed turns = %v, want %v", acked, want)
	}
}

// P2: Terminal rejection (0 ACKs) of an isolated 65 MiB fallback MUST NOT
// persist PublishedEvents credit for the unACKed fallback, so a subsequent
// canonical response_item with identical role, turn, and text is NOT suppressed
// and uploads/ACKs cleanly.
func TestR6OversizedFallbackTerminalRejectDoesNotSuppressSameTextCanonical(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r6-p2-same-text.jsonl")
	headerEndOffset, oversizedEndOffset := writeR6CodexOversizedFixture(
		t,
		path,
		root,
		"codex-r6-p2-same-text",
		"",
		"same-text-answer",
		"same-text-answer",
	)

	store := collector.NewMemoryCursorStore()
	var reported []error
	var attemptedIDs []string
	var acked []struct {
		seq     int
		entryID string
		text    string
	}
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			attemptedIDs = append(attemptedIDs, turn.NativeEntryID)
			if turn.NativeEntryID == "" {
				return &collector.PermanentRejectError{Reason: "HTTP 422 rejected fallback without native entry ID"}
			}
		}
		for _, turn := range dec.Turns {
			acked = append(acked, struct {
				seq     int
				entryID string
				text    string
			}{seq: turn.TurnSeq, entryID: turn.NativeEntryID, text: turn.ContentText})
		}
		return nil
	})

	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Collector()},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r6-p2",
				WorktreeRoot:   root,
			}, true, nil
		}),
		Scrubber: collector.ScrubberFunc{},
		Uploader: uploader,
		Cursors:  store,
		OnError:  func(err error) { reported = append(reported, err) },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: headers only.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 1 failed: %v", err)
	}
	refs, err := Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur1, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur1.CommittedOffset != headerEndOffset {
		t.Fatalf("after Poll 1 cursor = %+v, want offset %d", cur1, headerEndOffset)
	}

	// Poll 2: isolated 65 MiB fallback attempted alone -> terminally rejected ->
	// retires cleanly to oversizedEndOffset with LastTurnSeq=0 and NO credit.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 2 failed: %v", err)
	}
	if len(reported) != 1 || !collector.IsTerminalReject(reported[0]) {
		t.Fatalf("expected 1 terminal reject report on Poll 2, got %#v", reported)
	}
	if !reflect.DeepEqual(attemptedIDs, []string{""}) {
		t.Fatalf("Poll 2 attempted native entry IDs = %q, want [\"\"]", attemptedIDs)
	}
	cur2, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur2.CommittedOffset != oversizedEndOffset || cur2.LastTurnSeq != 0 {
		t.Fatalf("after Poll 2 cursor = %+v, want offset=%d LastTurnSeq=0", cur2, oversizedEndOffset)
	}

	// Poll 3: same-text canonical response_item MUST NOT be suppressed; it MUST
	// upload and ACK at turn_seq=1 with native_entry_id="msg-succ".
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 3 failed: %v", err)
	}
	if len(acked) != 1 || acked[0].seq != 1 || acked[0].entryID != "msg-succ" || acked[0].text != "same-text-answer" {
		t.Fatalf("Poll 3 ACKed = %+v, want [{seq:1 entryID:msg-succ text:same-text-answer}]", acked)
	}
}

type observingCodexProvider struct {
	Provider
	calls []struct {
		start      int64
		next       int64
		budgetStop bool
		isolated   bool
	}
}

func (p *observingCodexProvider) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	budget *collector.PollBudget,
) (collector.ParseDelta, error) {
	delta, err := p.Provider.ParseIncremental(ctx, ref, cursor, budget)
	if err == nil {
		p.calls = append(p.calls, struct {
			start      int64
			next       int64
			budgetStop bool
			isolated   bool
		}{
			start:      cursor.CommittedOffset,
			next:       delta.NextOffset,
			budgetStop: delta.LocalBudgetStopped,
			isolated:   delta.OversizedSingleLine,
		})
	}
	return delta, err
}

// R7 P2: Flushing older same-turn pending work ahead of an isolated >64 MiB
// fallback line MUST keep LocalBudgetStopped=true so Poll 2 ACKs only "older"
// (retaining offset before the 65 MiB line without scanning it twice in one
// Sync), and Poll 3 processes "oversized" cleanly.
func TestR7PreOversizedFlushHonorsPollStop(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r7-p2-poll-stop.jsonl")
	headerEndOffset, oversizedEndOffset := writeR6CodexOversizedFixture(
		t,
		path,
		root,
		"codex-r7-p2-poll-stop",
		"older",
		"oversized",
		"successor",
	)

	store := collector.NewMemoryCursorStore()
	prov := &observingCodexProvider{}
	type ackedTurn struct {
		seq  int
		text string
	}
	var acked []ackedTurn
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			acked = append(acked, ackedTurn{seq: turn.TurnSeq, text: turn.ContentText})
		}
		return nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{prov},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r7-p2",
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

	refs, err := Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID

	// Poll 1: headers + older pending fallback; stops before the 65 MiB line.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 1 failed: %v", err)
	}
	cur1, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur1.CommittedOffset != headerEndOffset {
		t.Fatalf("after Poll 1 cursor = %+v, want offset %d", cur1, headerEndOffset)
	}
	if len(acked) != 0 {
		t.Fatalf("Poll 1 ACKed %+v, want []", acked)
	}

	// Poll 2: flushes "older" at pre-oversized checkpoint, keeps LocalBudgetStopped=true
	// (one ParseIncremental call only), leaves offset at headerEndOffset.
	callsBeforePoll2 := len(prov.calls)
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 2 failed: %v", err)
	}
	poll2Calls := prov.calls[callsBeforePoll2:]
	if len(poll2Calls) != 1 {
		t.Fatalf("Poll 2 ParseIncremental calls = %+v (count %d), want 1 call honoring LocalBudgetStopped", poll2Calls, len(poll2Calls))
	}
	if poll2Calls[0].start != headerEndOffset || poll2Calls[0].next != headerEndOffset || !poll2Calls[0].budgetStop || poll2Calls[0].isolated {
		t.Fatalf("Poll 2 delta summary = %+v, want {start:%d next:%d budgetStop:true isolated:false}", poll2Calls[0], headerEndOffset, headerEndOffset)
	}
	wantPoll2 := []ackedTurn{{seq: 1, text: "older"}}
	if !reflect.DeepEqual(acked, wantPoll2) {
		t.Fatalf("after Poll 2 ACKed = %+v, want %+v", acked, wantPoll2)
	}
	cur2, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur2.CommittedOffset != headerEndOffset || cur2.LastTurnSeq != 1 {
		t.Fatalf("after Poll 2 cursor = %+v, want offset=%d LastTurnSeq=1", cur2, headerEndOffset)
	}

	// Poll 3: isolated 65 MiB fallback is scanned once and ACKs at turn_seq=2.
	callsBeforePoll3 := len(prov.calls)
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 3 failed: %v", err)
	}
	poll3Calls := prov.calls[callsBeforePoll3:]
	if len(poll3Calls) != 1 {
		t.Fatalf("Poll 3 ParseIncremental calls = %+v (count %d), want 1", poll3Calls, len(poll3Calls))
	}
	if poll3Calls[0].start != headerEndOffset || poll3Calls[0].next != oversizedEndOffset || !poll3Calls[0].budgetStop || !poll3Calls[0].isolated {
		t.Fatalf("Poll 3 delta summary = %+v, want {start:%d next:%d budgetStop:true isolated:true}", poll3Calls[0], headerEndOffset, oversizedEndOffset)
	}
	wantPoll3 := []ackedTurn{{seq: 1, text: "older"}, {seq: 2, text: "oversized"}}
	if !reflect.DeepEqual(acked, wantPoll3) {
		t.Fatalf("after Poll 3 ACKed = %+v, want %+v", acked, wantPoll3)
	}
	cur3, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur3.CommittedOffset != oversizedEndOffset || cur3.LastTurnSeq != 2 {
		t.Fatalf("after Poll 3 cursor = %+v, want offset=%d LastTurnSeq=2", cur3, oversizedEndOffset)
	}

	// Poll 4: canonical successor ACKs at turn_seq=3.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 4 failed: %v", err)
	}
	wantPoll4 := []ackedTurn{
		{seq: 1, text: "older"},
		{seq: 2, text: "oversized"},
		{seq: 3, text: "successor"},
	}
	if !reflect.DeepEqual(acked, wantPoll4) {
		t.Fatalf("after Poll 4 ACKed = %+v, want %+v", acked, wantPoll4)
	}
}
