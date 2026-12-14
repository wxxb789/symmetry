package copilot

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

func TestChunkedResponseDefersAndMaterializes(t *testing.T) {
	lines := fixtureLines(t, "events-chunked.jsonl")
	ref := testRef(filepath.Join(t.TempDir(), "events.jsonl"), "0c0a0000-0000-4000-8000-000000000033")
	decoded, steps := decodeLines(t, ref, collector.SourceCursor{}, lines, false)
	chunk0 := steps[2]
	if len(chunk0.Drafts) != 0 || len(chunk0.Defer) != 1 || chunk0.Flush != nil {
		t.Fatalf("chunk0 step = %+v", chunk0)
	}
	chunk1 := steps[3]
	if len(chunk1.Drafts) != 0 || len(chunk1.Defer) != 1 || chunk1.Flush == nil {
		t.Fatalf("chunk1 step = %+v", chunk1)
	}
	if strings.Contains(string(chunk0.Defer[0].Payload), "patch") || strings.Contains(chunk0.Defer[0].Key, "patch") {
		t.Fatalf("deferred payload leaked transcript text: %+v", chunk0.Defer[0])
	}
	first, err := decoded.Materialize(chunk0.Defer[0], []byte(lines[2]))
	if err != nil {
		t.Fatalf("materialize chunk0: %v", err)
	}
	if first.Draft.Content != "The patch adds" || first.Draft.NativeEntryID != "0c0a0000-0000-4000-8000-000000000041#0" {
		t.Fatalf("chunk0 draft = %+v", first.Draft)
	}
	second, err := decoded.Materialize(chunk1.Defer[0], []byte(lines[3]))
	if err != nil {
		t.Fatalf("materialize chunk1: %v", err)
	}
	if second.Draft.Content != " a retry." || second.Draft.NativeEntryID != "0c0a0000-0000-4000-8000-000000000041#1" {
		t.Fatalf("chunk1 draft = %+v", second.Draft)
	}
	single, err := decoded.Finish(true, collector.DecodeRecordContext{})
	if err != nil || single.Flush != nil {
		t.Fatalf("hasMore finish = %+v, %v", single, err)
	}
	finished, err := decoded.Finish(false, collector.DecodeRecordContext{})
	if err != nil || finished.Flush == nil || !finished.Flush.All {
		t.Fatalf("scan-end finish = %+v, %v", finished, err)
	}
}

func TestChunkedDeferredQueueSurvivesPollBoundary(t *testing.T) {
	lines := fixtureLines(t, "events-chunked.jsonl")
	noise := `{"type":"hook.start","data":{"hookInvocationId":"h","hookType":"preToolUse"},"id":"00000000-0000-4000-8000-0000000000c0","timestamp":"2026-12-14T10:00:02.500Z","parentId":null}`
	paged := make([]string, 0, 2049)
	paged = append(paged, lines[0], lines[1], lines[2])
	for range 2045 {
		paged = append(paged, noise)
	}
	paged = append(paged, lines[3])
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000033", "events.jsonl")
	writeSession(t, path, paged...)
	ref := discoverOne(t, root)

	first := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
	if !first.More {
		t.Fatal("first page did not stop at the local line budget")
	}
	if len(first.Turns) != 1 || first.Turns[0].Role != collector.RoleUser {
		t.Fatalf("first page turns = %+v", first.Turns)
	}
	if len(first.Deferred) != 1 || first.Deferred[0].Group != chunkGroup {
		t.Fatalf("first page deferred = %+v", first.Deferred)
	}
	cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)
	if cursor.LastTurnSeq != 1 || len(cursor.Deferred) != 1 {
		t.Fatalf("first cursor = %+v", cursor.IncarnationState)
	}

	second := parseProvider(t, ref, cursor)
	if len(second.Turns) != 2 {
		t.Fatalf("second page turns = %d, want 2", len(second.Turns))
	}
	if second.Turns[0].Content != "The patch adds" || second.Turns[0].Role != collector.RoleAssistant {
		t.Fatalf("second page turn 0 = %+v", second.Turns[0])
	}
	if second.Turns[1].Content != " a retry." || second.Turns[1].Role != collector.RoleAssistant {
		t.Fatalf("second page turn 1 = %+v", second.Turns[1])
	}
	if len(second.Deferred) != 0 {
		t.Fatalf("second page deferred = %+v", second.Deferred)
	}
	turns, state, err := collector.BuildTurns(ref, cursor, second, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].TurnSeq != 2 || turns[1].TurnSeq != 3 || state.LastTurnSeq != 3 {
		t.Fatalf("resumed turns = %+v state=%+v", turns, state)
	}
}

func TestChunkedPartialAtScanEndIsFlushedByProvider(t *testing.T) {
	lines := fixtureLines(t, "events-chunked.jsonl")
	root := t.TempDir()
	writeSession(t, filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000033", "events.jsonl"), lines[0], lines[1], lines[2])
	ref := discoverOne(t, root)
	delta := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
	if len(delta.Turns) != 2 {
		t.Fatalf("partial chunk scan turns = %d, want 2", len(delta.Turns))
	}
	if delta.Turns[1].Content != "The patch adds" {
		t.Fatalf("partial chunk content = %+v", delta.Turns[1])
	}
	if len(delta.Deferred) != 0 {
		t.Fatalf("partial chunk left queued at scan end: %+v", delta.Deferred)
	}
}

func TestMaterializeRejectsTamperedOrTruncatedRecord(t *testing.T) {
	lines := fixtureLines(t, "events-chunked.jsonl")
	ref := testRef(filepath.Join(t.TempDir(), "events.jsonl"), "0c0a0000-0000-4000-8000-000000000033")
	decoded, steps := decodeLines(t, ref, collector.SourceCursor{}, lines, false)
	segment := steps[2].Defer[0]
	cases := map[string]struct {
		segment collector.DeferredSegment
		line    []byte
	}{
		"different chunk": {segment: segment, line: []byte(lines[3])},
		"invalid json":    {segment: segment, line: []byte("not json")},
		"empty payload":   {segment: collector.DeferredSegment{Group: chunkGroup}, line: []byte(lines[2])},
		"wrong type":      {segment: segment, line: []byte(`{"type":"user.message","data":{"messageId":"0c0a0000-0000-4000-8000-000000000041"}}`)},
	}
	for name, testCase := range cases {
		if _, err := decoded.Materialize(testCase.segment, testCase.line); !errors.Is(err, collector.ErrDeferredTerminal) {
			t.Fatalf("%s: materialize error = %v, want ErrDeferredTerminal", name, err)
		}
	}
}
