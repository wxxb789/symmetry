package copilot

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

func TestChunkedResponseDefersAndMaterializes(t *testing.T) {
	lines := fixtureLines(t, "events-chunked.jsonl")
	ref := testRef(filepath.Join(t.TempDir(), "events.jsonl"), "0c0a0000-0000-4000-8000-000000000033")
	decoded := newSession(ref, collector.SourceCursor{}, false)
	var steps []collector.DecodeStep
	queue := &testDeferredView{}
	for _, line := range lines {
		step, err := decoded.Decode(collector.Record{Line: []byte(line)}, collector.DecodeRecordContext{Deferred: queue})
		if err != nil {
			t.Fatal(err)
		}
		queue.count += len(step.Defer)
		steps = append(steps, step)
	}
	chunk0 := steps[2]
	if len(chunk0.Drafts) != 0 || len(chunk0.Defer) != 1 || chunk0.Flush != nil {
		t.Fatalf("chunk0 step = %+v", chunk0)
	}
	chunk1 := steps[3]
	if len(chunk1.Drafts) != 0 || len(chunk1.Defer) != 0 || chunk1.Flush == nil || !chunk1.HoldAfterFlush {
		t.Fatalf("chunk1 step = %+v", chunk1)
	}
	chunk1Emitted, err := decoded.Decode(collector.Record{Line: []byte(lines[3])}, collector.DecodeRecordContext{Deferred: &testDeferredView{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunk1Emitted.Drafts) != 1 || chunk1Emitted.Drafts[0].Content != " a retry." || chunk1Emitted.Drafts[0].NativeEntryID != "0c0a0000-0000-4000-8000-000000000041#1" {
		t.Fatalf("chunk1 replayed draft = %+v", chunk1Emitted)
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
	const deferredMessageID = "0c0a0000-0000-4000-8000-000000000041"
	if strings.Contains(string(first.Continuation), deferredMessageID) {
		t.Fatalf("raw message id leaked into continuation: %s", first.Continuation)
	}
	wantPendingHash := native.OpaqueKey("copilot-message", strings.ToLower(deferredMessageID))
	if !strings.Contains(string(first.Continuation), wantPendingHash) {
		t.Fatalf("pending chunk hash missing from continuation: %s", first.Continuation)
	}
	cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)
	if cursor.LastTurnSeq != 1 || len(cursor.Deferred) != 1 {
		t.Fatalf("first cursor = %+v", cursor.IncarnationState)
	}

	second := parseProvider(t, ref, cursor)
	if !second.More || len(second.Turns) != 1 {
		t.Fatalf("second page (pre-final-chunk flush) = more:%v turns:%+v", second.More, second.Turns)
	}
	if second.Turns[0].Content != "The patch adds" || second.Turns[0].Role != collector.RoleAssistant {
		t.Fatalf("second page turn 0 = %+v", second.Turns[0])
	}
	if len(second.Deferred) != 0 {
		t.Fatalf("second page deferred = %+v", second.Deferred)
	}
	turns2, state2, err := collector.BuildTurns(ref, cursor, second, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns2) != 1 || turns2[0].TurnSeq != 2 || state2.LastTurnSeq != 2 {
		t.Fatalf("resumed flushed chunk = %+v state=%+v", turns2, state2)
	}

	cursor2 := advanceCursor(ref, cursor, second)
	third := parseProvider(t, ref, cursor2)
	if third.More || len(third.Turns) != 1 {
		t.Fatalf("third page = more:%v turns:%+v", third.More, third.Turns)
	}
	if third.Turns[0].Content != " a retry." || third.Turns[0].NativeEntryID != "0c0a0000-0000-4000-8000-000000000041#1" {
		t.Fatalf("third page turn = %+v", third.Turns[0])
	}
	turns3, state3, err := collector.BuildTurns(ref, cursor2, third, collector.ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns3) != 1 || turns3[0].TurnSeq != 3 || state3.LastTurnSeq != 3 {
		t.Fatalf("final chunk turns = %+v state=%+v", turns3, state3)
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

func TestChunkedPartialAckDoesNotReplayFinalChunk(t *testing.T) {
	lines := fixtureLines(t, "events-chunked.jsonl")
	root := t.TempDir()
	writeSession(t, filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000033", "events.jsonl"), lines...)
	ref := discoverOne(t, root)

	// First pass flushes chunk0 at the pre-chunk1 checkpoint and holds chunk1.
	first := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
	if !first.More || len(first.Turns) != 2 {
		t.Fatalf("first pass = more:%v turns:%+v", first.More, first.Turns)
	}
	if first.Turns[0].Role != collector.RoleUser || first.Turns[1].NativeEntryID != "0c0a0000-0000-4000-8000-000000000041#0" {
		t.Fatalf("first pass turns = %+v", first.Turns)
	}
	// Resume from the exact flushed checkpoint (simulating partial ACK after chunk0).
	cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)
	second := parseProvider(t, ref, cursor)
	if second.More || len(second.Turns) != 1 || second.Turns[0].NativeEntryID != "0c0a0000-0000-4000-8000-000000000041#1" {
		t.Fatalf("resumed pass = more:%v turns:%+v", second.More, second.Turns)
	}
}

func TestDeferredChunkFlushesBeforeFollowingTurnRecords(t *testing.T) {
	base := fixtureLines(t, "events-chunked.jsonl")[:3]
	const chunkEntry = "0c0a0000-0000-4000-8000-000000000041#0"
	cases := []struct {
		name      string
		line      string
		wantRole  collector.Role
		wantEntry string
	}{
		{
			name:      "user message",
			line:      `{"type":"user.message","data":{"content":"Interrupted prompt.","messageId":"0c0a0000-0000-4000-8000-000000000050"},"id":"00000000-0000-4000-8000-000000000050","timestamp":"2026-12-14T10:00:02.100Z","parentId":null}`,
			wantRole:  collector.RoleUser,
			wantEntry: "0c0a0000-0000-4000-8000-000000000050",
		},
		{
			name:      "tool execution start",
			line:      `{"type":"tool.execution_start","data":{"toolCallId":"call-after-chunk","toolName":"bash","arguments":{"command":"ls"}},"id":"00000000-0000-4000-8000-000000000051","timestamp":"2026-12-14T10:00:02.100Z","parentId":null}`,
			wantRole:  collector.RoleToolCall,
			wantEntry: "call-after-chunk",
		},
		{
			name:      "tool execution complete",
			line:      `{"type":"tool.execution_complete","data":{"toolCallId":"call-after-chunk-result","success":true,"result":{"content":"ok"}},"id":"00000000-0000-4000-8000-000000000052","timestamp":"2026-12-14T10:00:02.100Z","parentId":null}`,
			wantRole:  collector.RoleToolResult,
			wantEntry: "00000000-0000-4000-8000-000000000052:call-after-chunk-result",
		},
		{
			name:      "new assistant message",
			line:      `{"type":"assistant.message","data":{"messageId":"0c0a0000-0000-4000-8000-000000000053","content":"A different answer."},"id":"00000000-0000-4000-8000-000000000053","timestamp":"2026-12-14T10:00:02.100Z","parentId":null}`,
			wantRole:  collector.RoleAssistant,
			wantEntry: "0c0a0000-0000-4000-8000-000000000053",
		},
		{
			name:      "compaction",
			line:      `{"type":"session.compaction_complete","data":{"success":true,"summaryContent":"Compacted after an interrupted chunk."},"id":"00000000-0000-4000-8000-000000000054","timestamp":"2026-12-14T10:00:02.100Z","parentId":null}`,
			wantRole:  collector.RoleCompaction,
			wantEntry: "00000000-0000-4000-8000-000000000054",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000033", "events.jsonl")
			writeSession(t, path, append(append([]string(nil), base...), testCase.line)...)
			ref := discoverOne(t, root)

			first := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
			if !first.More {
				t.Fatalf("first pass did not hold before the boundary: %+v", first.Turns)
			}
			if len(first.Turns) != 2 || first.Turns[0].Role != collector.RoleUser || first.Turns[1].NativeEntryID != chunkEntry {
				t.Fatalf("first pass turns = %+v", first.Turns)
			}
			for _, turn := range first.Turns {
				if turn.NativeEntryID == testCase.wantEntry {
					t.Fatalf("boundary %q emitted before the deferred chunk: %+v", testCase.name, first.Turns)
				}
			}
			if len(first.Deferred) != 0 {
				t.Fatalf("deferred queue not drained before boundary: %+v", first.Deferred)
			}

			// Resume from the flushed checkpoint exactly as a partial ACK
			// would, then verify the boundary is emitted exactly once after
			// the materialized chunk.
			cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)
			second := parseProvider(t, ref, cursor)
			if second.More || len(second.Turns) != 1 {
				t.Fatalf("resumed pass = more:%v turns:%+v", second.More, second.Turns)
			}
			if second.Turns[0].NativeEntryID != testCase.wantEntry || second.Turns[0].Role != testCase.wantRole {
				t.Fatalf("resumed boundary = %+v, want %q/%q", second.Turns[0], testCase.wantRole, testCase.wantEntry)
			}
			turns, _, err := collector.BuildTurns(ref, cursor, second, collector.ScrubberFunc{})
			if err != nil {
				t.Fatal(err)
			}
			if len(turns) != 1 || turns[0].TurnSeq != 3 {
				t.Fatalf("partial-ACK replay turns = %+v", turns)
			}
			for _, turn := range first.Turns {
				if turn.NativeEntryID == chunkEntry && turn.Content != "The patch adds" {
					t.Fatalf("materialized chunk changed: %+v", turn)
				}
			}
		})
	}
}

func TestDeferredChunkKeepsModelBeforeModelChange(t *testing.T) {
	const (
		modelA    = "claude-sonnet-5"
		modelB    = "gpt-6.2-sol"
		messageID = "0c0a0000-0000-4000-8000-000000000056"
	)
	start := `{"type":"session.start","data":{"sessionId":"0c0a0000-0000-4000-8000-000000000033","version":1,"producer":"copilot-agent","copilotVersion":"1.0.125","startTime":"2026-12-14T10:00:00.000Z","selectedModel":"` + modelA + `","context":{"cwd":"/work/model-change","branch":"main"}},"id":"00000000-0000-4000-8000-000000000071","timestamp":"2026-12-14T10:00:00.000Z","parentId":null}`
	user := `{"type":"user.message","data":{"content":"Explain the patch.","messageId":"0c0a0000-0000-4000-8000-000000000072"},"id":"00000000-0000-4000-8000-000000000072","timestamp":"2026-12-14T10:00:01.000Z","parentId":null}`
	chunk0 := `{"type":"assistant.message","data":{"messageId":"` + messageID + `","originatingMessageId":"0c0a0000-0000-4000-8000-000000000072","content":"partial under A","chunkIndex":0,"chunkCount":2},"id":"00000000-0000-4000-8000-000000000073","timestamp":"2026-12-14T10:00:02.000Z","parentId":null}`
	change := `{"type":"session.model_change","data":{"previousModel":"` + modelA + `","newModel":"` + modelB + `","cause":"model_picker","source":"user"},"id":"00000000-0000-4000-8000-000000000074","timestamp":"2026-12-14T10:00:03.000Z","parentId":null}`
	final := `{"type":"assistant.message","data":{"messageId":"` + messageID + `","originatingMessageId":"0c0a0000-0000-4000-8000-000000000072","content":"tail under B","chunkIndex":1,"chunkCount":2},"id":"00000000-0000-4000-8000-000000000075","timestamp":"2026-12-14T10:00:04.000Z","parentId":null}`
	assertTurn := func(t *testing.T, turn collector.TurnDraft, content, model string) {
		t.Helper()
		if turn.Content != content || turn.Model != model {
			t.Fatalf("turn = %+v, want content %q model %q", turn, content, model)
		}
	}
	assertOpaqueContinuation := func(t *testing.T, continuation []byte) {
		t.Helper()
		for _, leaked := range []string{"partial under A", modelA, modelB} {
			if strings.Contains(string(continuation), leaked) {
				t.Fatalf("plaintext %q leaked into continuation: %s", leaked, continuation)
			}
		}
	}

	t.Run("within one poll", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000033", "events.jsonl")
		writeSession(t, path, start, user, chunk0, change, final)
		ref := discoverOne(t, root)

		first := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
		if !first.More || len(first.Turns) != 2 || len(first.Deferred) != 0 {
			t.Fatalf("first pass = more:%v turns:%+v deferred:%+v", first.More, first.Turns, first.Deferred)
		}
		assertTurn(t, first.Turns[1], "partial under A", modelA)
		archived, _, err := collector.BuildTurns(ref, collector.SourceCursor{SourceID: ref.SourceID}, first, collector.ScrubberFunc{})
		if err != nil {
			t.Fatal(err)
		}
		if len(archived) != 2 || archived[1].Model != modelA {
			t.Fatalf("archived deferred chunk = %+v, want model %q", archived, modelA)
		}
		assertOpaqueContinuation(t, first.Continuation)

		cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)
		second := parseProvider(t, ref, cursor)
		if second.More || len(second.Turns) != 1 {
			t.Fatalf("second pass = more:%v turns:%+v", second.More, second.Turns)
		}
		assertTurn(t, second.Turns[0], "tail under B", modelB)
	})

	t.Run("across poll boundary", func(t *testing.T) {
		noise := `{"type":"hook.start","data":{"hookInvocationId":"h","hookType":"preToolUse"},"id":"00000000-0000-4000-8000-0000000000c1","timestamp":"2026-12-14T10:00:02.500Z","parentId":null}`
		paged := []string{start, user, chunk0}
		for range 2045 {
			paged = append(paged, noise)
		}
		paged = append(paged, change, final)
		root := t.TempDir()
		path := filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000033", "events.jsonl")
		writeSession(t, path, paged...)
		ref := discoverOne(t, root)

		first := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
		if !first.More || len(first.Turns) != 1 || len(first.Deferred) != 1 {
			t.Fatalf("first page = more:%v turns:%+v deferred:%+v", first.More, first.Turns, first.Deferred)
		}
		assertOpaqueContinuation(t, first.Continuation)

		cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)
		second := parseProvider(t, ref, cursor)
		if !second.More || len(second.Turns) != 1 {
			t.Fatalf("second page = more:%v turns:%+v", second.More, second.Turns)
		}
		assertTurn(t, second.Turns[0], "partial under A", modelA)
		archived, _, err := collector.BuildTurns(ref, cursor, second, collector.ScrubberFunc{})
		if err != nil {
			t.Fatal(err)
		}
		if len(archived) != 1 || archived[0].Model != modelA {
			t.Fatalf("archived deferred chunk = %+v, want model %q", archived, modelA)
		}

		cursor = advanceCursor(ref, cursor, second)
		third := parseProvider(t, ref, cursor)
		if third.More || len(third.Turns) != 1 {
			t.Fatalf("third page = more:%v turns:%+v", third.More, third.Turns)
		}
		assertTurn(t, third.Turns[0], "tail under B", modelB)
	})
}

func TestSameMessagePartialChunkJoinsDeferredResponse(t *testing.T) {
	base := fixtureLines(t, "events-chunked.jsonl")[:2]
	const messageID = "0c0a0000-0000-4000-8000-000000000055"
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "0c0a0000-0000-4000-8000-000000000033", "events.jsonl")
	writeSession(t, path, append(append([]string(nil), base...),
		`{"type":"assistant.message","data":{"messageId":"`+messageID+`","originatingMessageId":"0c0a0000-0000-4000-8000-000000000040","content":"part zero ","chunkIndex":0,"chunkCount":3},"id":"00000000-0000-4000-8000-000000000060","timestamp":"2026-12-14T10:00:02.000Z","parentId":null}`,
		`{"type":"assistant.message","data":{"messageId":"`+messageID+`","originatingMessageId":"0c0a0000-0000-4000-8000-000000000040","content":"part one ","chunkIndex":1,"chunkCount":3},"id":"00000000-0000-4000-8000-000000000061","timestamp":"2026-12-14T10:00:02.100Z","parentId":null}`,
		`{"type":"assistant.message","data":{"messageId":"`+messageID+`","originatingMessageId":"0c0a0000-0000-4000-8000-000000000040","content":"part two","chunkIndex":2,"chunkCount":3},"id":"00000000-0000-4000-8000-000000000062","timestamp":"2026-12-14T10:00:02.200Z","parentId":null}`,
	)...)
	ref := discoverOne(t, root)

	first := parseProvider(t, ref, collector.SourceCursor{SourceID: ref.SourceID})
	if !first.More || len(first.Turns) != 3 {
		t.Fatalf("first pass = more:%v turns:%+v", first.More, first.Turns)
	}
	for index, entryID := range []string{messageID + "#0", messageID + "#1"} {
		if first.Turns[index+1].NativeEntryID != entryID {
			t.Fatalf("first pass turn %d = %+v, want %q", index+1, first.Turns[index+1], entryID)
		}
	}
	if len(first.Deferred) != 0 {
		t.Fatalf("final chunk left prior chunks queued: %+v", first.Deferred)
	}

	cursor := advanceCursor(ref, collector.SourceCursor{SourceID: ref.SourceID}, first)
	second := parseProvider(t, ref, cursor)
	if second.More || len(second.Turns) != 1 || second.Turns[0].NativeEntryID != messageID+"#2" {
		t.Fatalf("second pass = more:%v turns:%+v", second.More, second.Turns)
	}
}

func TestNegativeChunkIndexIsRejected(t *testing.T) {
	ref := testRef(filepath.Join(t.TempDir(), "events.jsonl"), "0c0a0000-0000-4000-8000-000000000033")
	decoded := newSession(ref, collector.SourceCursor{}, false)
	const messageID = "0c0a0000-0000-4000-8000-000000000054"
	line := `{"type":"assistant.message","data":{"messageId":"` + messageID + `","content":"malformed","chunkIndex":-1,"chunkCount":2},"id":"00000000-0000-4000-8000-000000000054","timestamp":"2026-12-14T10:00:02.000Z","parentId":null}`
	step, err := decoded.Decode(collector.Record{Line: []byte(line)}, collector.DecodeRecordContext{})
	if err != nil {
		t.Fatal(err)
	}
	if len(step.Drafts) != 0 || len(step.Defer) != 0 {
		t.Fatalf("negative chunk index accepted: drafts=%+v defer=%+v", step.Drafts, step.Defer)
	}
	segment := collector.DeferredSegment{
		Key:     "negative-chunk",
		Group:   chunkGroup,
		Payload: []byte(`{"i":-1,"c":2,"h":"` + native.OpaqueKey("copilot-message", messageID) + `"}`),
	}
	if _, err := decoded.Materialize(segment, []byte(line)); !errors.Is(err, collector.ErrDeferredTerminal) {
		t.Fatalf("negative chunk materialize error = %v, want ErrDeferredTerminal", err)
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

type testDeferredView struct{ count int }

func (v *testDeferredView) Total() int       { return v.count }
func (v *testDeferredView) Count(string) int { return v.count }
func (v *testDeferredView) Has(string) bool  { return false }
