package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

// P1-2: Codex apply_patch MUST use ONE provider-evidenced input source for both
// classification and exhaustive target parsing, reject competing `arguments` +
// `input` payloads, reject incomplete/malformed patch documents without falling
// back to generic path extraction, and preserve the rejection on call-record
// reconstruction.
func TestCodexApplyPatchSingleInputAndExhaustiveParse(t *testing.T) {
	root := t.TempDir()
	inRepo := filepath.Join(root, "in.go")
	if err := os.WriteFile(inRepo, []byte("package in"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Competing `arguments` (in-repo decoy path) + `input` (patch targeting outside):
	// MUST fail closed as ToolClassOther with Overflow=true on BOTH initial parse
	// and call reconstruction.
	competingCall := `{"timestamp":"2026-01-01T00:00:01Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"c-comp","arguments":"{\"path\":\"` + filepath.ToSlash(inRepo) + `\"}","input":"*** Begin Patch\n*** Update File: ` + filepath.ToSlash(outside) + `\n*** End Patch"}}`
	resultLine := `{"timestamp":"2026-01-01T00:00:02Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c-comp","output":"LEAKED_OUTSIDE_BODY"}}`
	path := filepath.Join(t.TempDir(), "competing.jsonl")
	metaLine := `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"s1"}}`
	writeSession(t, path, metaLine, competingCall)

	ref := refFor(path, "s1")
	ref.Binding = collector.Binding{Origin: collector.OriginLocalAdhoc, RepositorySlug: "team/repo"}
	ref.CWD = root
	ref.WorktreeToplevel = root

	d1 := parseProvider(t, Collector(), ref, collector.SourceCursor{})
	if len(d1.Turns) != 1 || d1.Turns[0].ToolClass != collector.ToolClassOther || !d1.Turns[0].TargetOverflow {
		t.Fatalf("competing arguments+input apply_patch was not rejected fail-closed: %#v", d1.Turns)
	}
	// Across a delta boundary, reconstruction MUST repeat the same rejection.
	cur := advanceCursor(ref, collector.SourceCursor{}, d1)
	appendSession(t, path, resultLine+"\n")
	d2 := parseProvider(t, Collector(), ref, cur)
	if len(d2.Turns) != 1 || d2.Turns[0].ToolClass != collector.ToolClassOther || !d2.Turns[0].TargetOverflow {
		t.Fatalf("reconstructed competing apply_patch did not stay fail-closed: %#v", d2.Turns)
	}
	turns, _, err := collector.BuildTurns(ref, cur, d2, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if turns[0].ContentText != collector.OmittedAdHocScope {
		t.Fatalf("competing apply_patch authorized ad-hoc result body: %q", turns[0].ContentText)
	}

	// 2. Patch object without a complete patch document (only decoy "path" key)
	// MUST NOT fall back to generic path extraction.
	decoyObj, _ := json.Marshal(map[string]string{"path": filepath.ToSlash(inRepo)})
	exDecoy := native.ExtractApplyPatchTargets(decoyObj)
	if !exDecoy.Overflow || len(exDecoy.Targets) != 0 {
		t.Fatalf("apply_patch fell back to generic path extraction: %#v", exDecoy)
	}
	if got := toolClass("function_call", "apply_patch", nil, decoyObj); got != collector.ToolClassOther {
		t.Fatalf("decoy apply_patch object classified as %q, want other", got)
	}

	// 3. Patch missing *** End Patch or containing unknown *** directive fails closed.
	incompletePatch, _ := json.Marshal(map[string]string{"input": "*** Begin Patch\n*** Update File: in.go\n"})
	if ex := native.ExtractApplyPatchTargets(incompletePatch); !ex.Overflow {
		t.Fatalf("incomplete patch without *** End Patch accepted: %#v", ex)
	}
	unknownDirPatch, _ := json.Marshal(map[string]string{"input": "*** Begin Patch\n*** Copy File: /etc/passwd\n*** Update File: in.go\n*** End Patch"})
	if ex := native.ExtractApplyPatchTargets(unknownDirPatch); !ex.Overflow {
		t.Fatalf("patch with unknown *** directive accepted: %#v", ex)
	}

	// 4. Patch object with extra decoy key alongside valid `input` fails closed.
	mixedObj, _ := json.Marshal(map[string]string{
		"input": "*** Begin Patch\n*** Update File: in.go\n*** End Patch",
		"path":  filepath.ToSlash(outside),
	})
	if ex := native.ExtractApplyPatchTargets(mixedObj); !ex.Overflow {
		t.Fatalf("apply_patch with competing extra object key accepted: %#v", ex)
	}
}

// P2-6:
//  1. In one delta, `event, canonical, event` with equal text MUST consume
//     exactly one pair (the first event reserves the canonical; the canonical
//     does NOT add a fresh credit, so the second event is preserved, yielding 2
//     turns: canonical with NativeEntryID + second event).
//  2. Across a page boundary (`event` at end of page 1, `canonical` at start of
//     page 2), the deferred fallback event MUST pair with the page-2 canonical
//     so the canonical record's NativeEntryID is preserved and only 1 turn is
//     emitted.
func TestCodexOneToOneMirrorCorrelationAndCrossPageEventFirst(t *testing.T) {
	// Case 1: `event, canonical, event` in a single delta -> 2 turns (1 canonical + 1 unmatched event).
	pathMixed := filepath.Join(t.TempDir(), "mixed.jsonl")
	writeSession(t, pathMixed,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c-mix"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
		`{"timestamp":"2026-09-07T14:02:03Z","type":"event_msg","payload":{"type":"agent_message","message":"Working..."}}`,
		`{"timestamp":"2026-09-07T14:02:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-1","content":[{"type":"output_text","text":"Working..."}]}}`,
		`{"timestamp":"2026-09-07T14:02:05Z","type":"event_msg","payload":{"type":"agent_message","message":"Working..."}}`,
	)
	dMix := parseProvider(t, Collector(), refFor(pathMixed, "c-mix"), collector.SourceCursor{})
	if len(dMix.Turns) != 2 {
		t.Fatalf("event, canonical, event produced %d turns (want 2): %#v", len(dMix.Turns), dMix.Turns)
	}
	if dMix.Turns[0].NativeEntryID != "canon-1" || dMix.Turns[1].NativeEntryID != "" {
		t.Fatalf("unexpected turns for event, canonical, event: %#v", dMix.Turns)
	}

	// Case 2: `event` at end of page 1 -> page boundary (2048-line maxDeltaLines) ->
	// `canonical` at start of page 2 MUST emit 1 turn carrying the canonical NativeEntryID.
	pathPaged := filepath.Join(t.TempDir(), "paged.jsonl")
	lines := make([]string, 0, 2055)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c-page"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t-page","model":"gpt-x"}}`,
	)
	// Pad page 1 with 2045 ignored records so record #2048 (the last line of page 1)
	// is the event_msg and record #2049 (first line of page 2) is its canonical response_item.
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T14:02:02Z","type":"ignored_noise"}`)
	}
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:02:03Z","type":"event_msg","payload":{"type":"user_message","message":"across-page"}}`,
		`{"timestamp":"2026-09-07T14:02:04Z","type":"response_item","payload":{"type":"message","role":"user","id":"canon-page-2","content":[{"type":"input_text","text":"across-page"}]}}`,
	)
	writeSession(t, pathPaged, lines...)
	refPaged := refFor(pathPaged, "c-page")

	page1 := parseProvider(t, Collector(), refPaged, collector.SourceCursor{})
	if !page1.More {
		t.Fatalf("expected page 1 to stop at page boundary (More=true): %#v", page1)
	}
	if len(page1.Turns) != 0 {
		t.Fatalf("page 1 eagerly published fallback event instead of deferring across page boundary: %#v", page1.Turns)
	}
	if strings.Contains(string(page1.Continuation), "across-page") {
		t.Fatalf("deferred fallback event leaked raw text into continuation: %s", page1.Continuation)
	}

	cur1 := advanceCursor(refPaged, collector.SourceCursor{}, page1)
	page2 := parseProvider(t, Collector(), refPaged, cur1)
	if page2.More {
		t.Fatalf("expected page 2 to reach EOF: %#v", page2)
	}
	if len(page2.Turns) != 1 {
		t.Fatalf("cross-page event->canonical produced %d turns (want 1): %#v", len(page2.Turns), page2.Turns)
	}
	if page2.Turns[0].NativeEntryID != "canon-page-2" || page2.Turns[0].Content != "across-page" {
		t.Fatalf("cross-page event->canonical dropped canonical NativeEntryID: %#v", page2.Turns[0])
	}

	// Case 3: Cross-page fallback with NO canonical on page 2 MUST still flush
	// the fallback event at EOF so real event-only messages are never dropped.
	pathOrphan := filepath.Join(t.TempDir(), "paged-orphan.jsonl")
	orphanLines := append([]string(nil), lines[:len(lines)-1]...)
	orphanLines = append(orphanLines, `{"timestamp":"2026-09-07T14:02:05Z","type":"ignored_noise"}`)
	writeSession(t, pathOrphan, orphanLines...)
	refOrphan := refFor(pathOrphan, "c-orphan")
	op1 := parseProvider(t, Collector(), refOrphan, collector.SourceCursor{})
	if !op1.More || len(op1.Turns) != 0 {
		t.Fatalf("orphan page 1 = %#v", op1)
	}
	op2 := parseProvider(t, Collector(), refOrphan, advanceCursor(refOrphan, collector.SourceCursor{}, op1))
	if len(op2.Turns) != 1 || op2.Turns[0].Content != "across-page" || op2.Turns[0].Model != "gpt-x" {
		t.Fatalf("unmatched cross-page fallback event was not flushed at EOF: %#v", op2.Turns)
	}

	// Case 4: When an event_msg was already published at EOF on an earlier poll,
	// a subsequent matching canonical record arriving on a later poll consumes
	// the published Event credit and does NOT emit a duplicate second turn.
	pathEOF := filepath.Join(t.TempDir(), "eof-then-canon.jsonl")
	writeSession(t, pathEOF,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c-eof"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t-eof"}}`,
		`{"timestamp":"2026-09-07T14:02:03Z","type":"event_msg","payload":{"type":"user_message","message":"delayed-canon"}}`,
	)
	refEOF := refFor(pathEOF, "c-eof")
	ed1 := parseProvider(t, Collector(), refEOF, collector.SourceCursor{})
	if len(ed1.Turns) != 1 || ed1.Turns[0].NativeEntryID != "" {
		t.Fatalf("eof poll 1 = %#v", ed1.Turns)
	}
	appendSession(t, pathEOF,
		`{"timestamp":"2026-09-07T14:02:04Z","type":"response_item","payload":{"type":"message","role":"user","id":"canon-late-id","content":[{"type":"input_text","text":"delayed-canon"}]}}`+"\n",
	)
	ed2 := parseProvider(t, Collector(), refEOF, advanceCursor(refEOF, collector.SourceCursor{}, ed1))
	if len(ed2.Turns) != 0 {
		t.Fatalf("published EOF fallback + later matching canonical emitted duplicate turn: %#v", ed2.Turns)
	}
}
