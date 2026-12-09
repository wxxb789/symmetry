package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// 1. P1-R17a: A stale saved probe MUST NEVER pair across a newly introduced
// turn boundary in the saved prefix, even after a zero-progress probe marked
// VerifiedChunks == len(ChunkEnds) to advance past a >2 MiB candidate record!
func TestR17ProbeCannotPairAcrossChangedSavedBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r17-p1-r17a.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r17-p1-r17a", t.TempDir(), "turn-old", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evMsg := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"` +
		strings.Repeat("M", 2200000) + `"}}` + "\n"
	// Keep event small? Wait: in R17 report, unmatched event + 2,047 short
	// token-count records with a same-turn turn_context in the middle + 2.2 MiB
	// matching canonical. Matching canonical has the exact same text as the
	// unmatched event, or a short text padded with whitespace/output_text?
	// In Codex, canonical message content is trimmed text; put a small text in
	// event and pad the canonical JSON with extra field so both have identical
	// mirror key while canonical record is 2,200,000 bytes!
	_ = evMsg
	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r17a-pair-target"}}` + "\n"
	const shortNoop = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	sameTC := `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-old","model":"gpt-x"}}` + "\n"
	swapTC := `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-new","model":"gpt-x"}}` + "\n"
	if len(sameTC) != len(swapTC) {
		t.Fatalf("sameTC/swapTC length mismatch: %d != %d", len(sameTC), len(swapTC))
	}

	var tail bytes.Buffer
	tail.WriteString(evX)
	for range 1023 {
		tail.WriteString(shortNoop)
	}
	tcOff := seedInfo.Size() + int64(tail.Len())
	tail.WriteString(sameTC)
	for range 1023 {
		tail.WriteString(shortNoop)
	}
	bigCanon := `{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r17a-big-canon","pad":"` +
		strings.Repeat("P", 2200000) + `","content":[{"type":"output_text","text":"r17a-pair-target"}]}}` + "\n"
	tail.WriteString(bigCanon)
	appendSession(t, path, tail.String())

	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()

	// Advance until the saved prefix is marked VerifiedChunks == len(ChunkEnds)
	// by a zero-progress probe ahead of the 2.2 MiB canonical.
	cl := cur
	reachedVerified := false
	for poll := 1; poll <= 10; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R17a: unexpected rotation before edit on poll %d", poll)
		}
		cl = advanceCursor(ref, cl, d)
		var cont codexContinuation
		decodeContinuation(cl, &cont)
		if cont.Messages != nil && cont.Messages.Resolution != nil &&
			len(cont.Messages.Resolution.ChunkEnds) > 0 &&
			cont.Messages.Resolution.VerifiedChunks == len(cont.Messages.Resolution.ChunkEnds) {
			reachedVerified = true
			break
		}
	}
	if !reachedVerified {
		t.Fatal("P1-R17a: failed to reach saved prefix with VerifiedChunks == len(ChunkEnds)")
	}

	// Mutate ONLY the middle turn_context from turn-old -> equal-length
	// turn-new, preserving file ID, size, and mtime!
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(swapTC), tcOff); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	// Drain to completion: MUST NOT pair bigCanon across the new turn boundary!
	// Both the original fallback event (in turn-old) AND r17a-big-canon (in
	// turn-new) MUST be emitted as distinct turns!
	gotFallback := 0
	gotCanon := 0
	finished := false
	for poll := 1; poll <= 25; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R17a: poll %d rotated incarnation unexpectedly", poll)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r17a-big-canon" {
				if gotFallback == 0 {
					t.Fatalf("P1-R17a: poll %d paired/emitted r17a-big-canon BEFORE turn-old fallback (NextOffset=%d, tcOff=%d)!",
						poll, d.NextOffset, tcOff)
				}
				gotCanon++
			} else if tr.Content == "r17a-pair-target" {
				gotFallback++
			}
		}
		cl = advanceCursor(ref, cl, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P1-R17a: did not finish cleanly after boundary edit")
	}
	if gotFallback != 1 || gotCanon != 1 {
		t.Fatalf("P1-R17a: expected 1 fallback and 1 canonical across new boundary, got fallback=%d canon=%d",
			gotFallback, gotCanon)
	}
}

// 2. P1-R17b: Exhausted poll budget during deferred fallback reconstruction
// MUST NOT silently drop queued transcript events!
func TestR17ExhaustedPollDoesNotDropDeferredFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r17-p1-r17b.jsonl")
	cwd := t.TempDir()
	var buf bytes.Buffer
	buf.WriteString(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r17-p1-r17b","cwd":"` + strings.ReplaceAll(cwd, `\`, `\\`) + `"}}` + "\n")
	buf.WriteString(`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}` + "\n")
	buf.WriteString(`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"r17b-deferred-fallback"}}` + "\n")
	const shortNoop = `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	// Fill the first 2,048-record page so the unmatched event enters PendingQueue
	// across pages.
	for range 2046 {
		buf.WriteString(shortNoop)
	}
	// Final page has a single 2,200,000-byte token_count record, exhausting
	// the 2 MiB poll budget right before EOF flush!
	buf.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"` +
		strings.Repeat("Z", 2200000) + `"}}` + "\n")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	ref := refFor(path, "r17-p1-r17b")
	cur := collector.SourceCursor{}
	emitted := 0
	finished := false
	for poll := 1; poll <= 15; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		for _, tr := range d.Turns {
			if tr.Content == "r17b-deferred-fallback" {
				emitted++
			}
		}
		cur = advanceCursor(ref, cur, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P1-R17b: did not finish cleanly within 15 polls")
	}
	if emitted != 1 {
		t.Fatalf("P1-R17b: expected deferred fallback to be emitted once (never dropped on budget exhaustion), got %d", emitted)
	}
}

// 3. P1-R17c: Truncating an unACKed replacement suffix to a shorter valid
// boundary MUST verify extant ACK chunks first and preserve the intact B1 ACK
// (IncarnationSeq stays 1, no rewrite rotation)!
func TestR17SuffixTruncationPreservesIntactB1Ack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r17-p1-r17c.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r17-p1-r17c", t.TempDir(), "turn-r17-17c", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r17c-overflow-X"}}` + "\n"
	canon := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r17c-ack-1k","content":[{"type":"output_text","text":"` +
		strings.Repeat("K", 1024) + `"}]}}` + "\n"
	origBnd := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r17-17c-orig","model":"gpt-x"}}` + "\n"
	bndOff := seedInfo.Size() + int64(len(evX)+len(canon))
	appendSession(t, path, evX+canon+origBnd)

	// Capture r17c-ack-1k continuation.
	var ackDraft collector.TurnDraft
	foundAck := false
	cl := cur
	for poll := 1; poll <= 10 && !foundAck; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r17c-ack-1k" {
				ackDraft = tr
				foundAck = true
				break
			}
		}
		cl = advanceCursor(ref, cl, d)
	}
	if !foundAck || len(ackDraft.RecordContinuation) == 0 {
		t.Fatal("P1-R17c: failed to capture r17c-ack-1k ACK")
	}

	// Replace ONLY the old boundary with 2,100 token_count no-ops + new boundary.
	if err := os.Truncate(path, bndOff); err != nil {
		t.Fatal(err)
	}
	const shortNoop = `{"timestamp":"2026-09-07T14:00:06Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	var suffix bytes.Buffer
	for range 2100 {
		suffix.WriteString(shortNoop)
	}
	suffix.WriteString(`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r17-17c-mid","model":"gpt-x"}}` + "\n")
	appendSession(t, path, suffix.String())

	rc := cur
	rc.CommittedOffset = ackDraft.SourceOffsetEnd
	rc.PrefixSHA256 = ackDraft.SourcePrefixSHA256
	rc.TailSHA256 = ackDraft.SourceTailSHA256
	rc.Continuation = ackDraft.RecordContinuation

	// Wait for B1Ack + Resolution with an extra suffix chunk and VerifiedChunks == 0.
	gotSaved := false
	for poll := 1; poll <= 10; poll++ {
		d := parseProvider(t, Codex{}, ref, rc)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R17c: unexpected rotation before suffix truncation on poll %d", poll)
		}
		rc = advanceCursor(ref, rc, d)
		var cont codexContinuation
		decodeContinuation(rc, &cont)
		if cont.Messages != nil && cont.Messages.B1Ack != nil && cont.Messages.Resolution != nil &&
			len(cont.Messages.Resolution.ChunkEnds) > len(cont.Messages.B1Ack.ChunkEnds) &&
			cont.Messages.Resolution.VerifiedChunks == 0 {
			gotSaved = true
			break
		}
	}
	if !gotSaved {
		t.Fatal("P1-R17c: failed to reach B1Ack + Resolution with extra suffix chunk and VerifiedChunks == 0")
	}

	// Replace ONLY the unACKed suffix with a SHORTER valid boundary (fileSize < last ChunkEnd)!
	if err := os.Truncate(path, bndOff); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path, `{"timestamp":"2026-09-07T14:00:08Z","type":"turn_context","payload":{"turn_id":"turn-r17-17c-short","model":"gpt-x"}}`+"\n")

	// Drain to completion: MUST preserve intact B1 ACK (IncarnationSeq == 1,
	// Rewritten == false), NEVER re-emit r17c-ack-1k, and emit r17c-overflow-X once!
	reemittedAck := 0
	emittedX := 0
	finished := false
	for poll := 1; poll <= 20; poll++ {
		d := parseProvider(t, Codex{}, ref, rc)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R17c: poll %d rotated intact B1 ACK on shorter suffix! rewritten=%v inc=%d",
				poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r17c-ack-1k" {
				reemittedAck++
			}
			if tr.Content == "r17c-overflow-X" {
				emittedX++
			}
		}
		rc = advanceCursor(ref, rc, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P1-R17c: did not finish cleanly after suffix truncation")
	}
	if reemittedAck != 0 {
		t.Fatalf("P1-R17c: already-ACKed r17c-ack-1k re-emitted %d times", reemittedAck)
	}
	if emittedX != 1 {
		t.Fatalf("P1-R17c: expected r17c-overflow-X once, got %d", emittedX)
	}
}

// 4. P2-R17d: A 2.2 MiB closing boundary MUST NOT starve B2 chunk
// reconstruction! Both canonical and unmatched fallback MUST emit cleanly.
func TestR17LargeClosingBoundaryDoesNotStarveB2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r17-p2-r17d.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r17-p2-r17d", t.TempDir(), "turn-r17-17d", "")

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r17d-fallback"}}` + "\n"
	canon := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r17d-canon","content":[{"type":"output_text","text":"r17d-canon-text"}]}}` + "\n"
	bigBnd := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r17-17d-next","model":"gpt-x","pad":"` +
		strings.Repeat("B", 2200000) + `"}}` + "\n"
	appendSession(t, path, evX+canon+bigBnd)

	gotCanon := 0
	gotFallback := 0
	finished := false
	var prevCont string
	var prevOff int64 = -1
	for poll := 1; poll <= 25; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R17d: poll %d rotated incarnation unexpectedly", poll)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r17d-canon" {
				gotCanon++
			}
			if tr.Content == "r17d-fallback" {
				gotFallback++
			}
		}
		if d.More && len(d.Turns) == 0 && d.NextOffset == prevOff && string(d.Continuation) == prevCont {
			t.Fatalf("P2-R17d: poll %d starved/livelocked at offset %d with identical continuation!", poll, d.NextOffset)
		}
		prevOff = d.NextOffset
		prevCont = string(d.Continuation)
		cur = advanceCursor(ref, cur, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P2-R17d: large closing boundary starved B2 drain")
	}
	if gotCanon != 1 || gotFallback != 1 {
		t.Fatalf("P2-R17d: expected 1 canonical and 1 fallback, got canon=%d fallback=%d", gotCanon, gotFallback)
	}
}

// 5. P2-R17e: Retryable budget exhaustion in getModel and resolveBudgeted MUST
// NOT publish drafts with empty model or convert pending tool calls to
// ToolClassOther / overflow!
func TestR17OrdinaryReadBudgetPreservesMetadata(t *testing.T) {
	t.Run("model", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "r17-p2-r17e-model.jsonl")
		cwd := t.TempDir()
		page1 := `{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r17-17e-model","cwd":"` + strings.ReplaceAll(cwd, `\`, `\\`) + `"}}` + "\n" +
			`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5.4-codex"}}` + "\n"
		if err := os.WriteFile(path, []byte(page1), 0o600); err != nil {
			t.Fatal(err)
		}
		ref := refFor(path, "r17-17e-model")
		cur := collector.SourceCursor{}
		d1 := parseProvider(t, Codex{}, ref, cur)
		cur = advanceCursor(ref, cur, d1)

		// Append a single 2,200,000-byte assistant message so scanning it
		// exhausts the 2 MiB poll budget before getModel() reads turn_context!
		bigMsg := `{"timestamp":"2026-09-07T14:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r17e-big-msg","content":[{"type":"output_text","text":"` +
			strings.Repeat("A", 2200000) + `"}]}}` + "\n"
		appendSession(t, path, bigMsg)

		gotMsg := false
		finished := false
		for poll := 1; poll <= 10; poll++ {
			d := parseProvider(t, Codex{}, ref, cur)
			for _, tr := range d.Turns {
				if tr.NativeEntryID == "r17e-big-msg" {
					if tr.Model != "gpt-5.4-codex" {
						t.Fatalf("P2-R17e(model): poll %d emitted message with model=%q, want %q", poll, tr.Model, "gpt-5.4-codex")
					}
					gotMsg = true
				}
			}
			cur = advanceCursor(ref, cur, d)
			if !d.More {
				finished = true
				break
			}
		}
		if !finished || !gotMsg {
			t.Fatalf("P2-R17e(model): expected complete emission with model, finished=%v gotMsg=%v", finished, gotMsg)
		}
	})

	t.Run("tool_result", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "r17-p2-r17e-tool.jsonl")
		cwd := t.TempDir()
		page1 := `{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r17-17e-tool","cwd":"` + strings.ReplaceAll(cwd, `\`, `\\`) + `"}}` + "\n" +
			`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5.4-codex"}}` + "\n" +
			`{"timestamp":"2026-09-07T14:00:02Z","type":"response_item","payload":{"type":"function_call","call_id":"call-r17e","name":"read_file","arguments":"{\"path\":\"src/main.go\"}"}}` + "\n"
		if err := os.WriteFile(path, []byte(page1), 0o600); err != nil {
			t.Fatal(err)
		}
		ref := refFor(path, "r17-17e-tool")
		cur := collector.SourceCursor{}
		d1 := parseProvider(t, Codex{}, ref, cur)
		cur = advanceCursor(ref, cur, d1)

		// Append a single 2,200,000-byte function_call_output so scanning it
		// exhausts the 2 MiB poll budget before resolveBudgeted reads call-r17e!
		bigOut := `{"timestamp":"2026-09-07T14:00:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-r17e","output":"` +
			strings.Repeat("O", 2200000) + `"}}` + "\n"
		appendSession(t, path, bigOut)

		gotRes := false
		finished := false
		for poll := 1; poll <= 10; poll++ {
			d := parseProvider(t, Codex{}, ref, cur)
			if d.Unsupported != 0 {
				t.Fatalf("P2-R17e(tool): poll %d reported Unsupported=%d (dropped tool attribution!)", poll, d.Unsupported)
			}
			for _, tr := range d.Turns {
				if tr.Role == collector.RoleToolResult && tr.ParentEntryID == "call-r17e" {
					if tr.ToolClass != collector.ToolClassFile || tr.ToolName != "read_file" || tr.TargetOverflow || len(tr.ToolTargets) == 0 {
						t.Fatalf("P2-R17e(tool): poll %d lost tool attribution: class=%q name=%q overflow=%v targets=%v",
							poll, tr.ToolClass, tr.ToolName, tr.TargetOverflow, tr.ToolTargets)
					}
					gotRes = true
				}
			}
			cur = advanceCursor(ref, cur, d)
			if !d.More {
				finished = true
				break
			}
		}
		if !finished || !gotRes {
			t.Fatalf("P2-R17e(tool): expected complete tool_result emission, finished=%v gotRes=%v", finished, gotRes)
		}
	})
}

// 6a. P2-R17f: Initial offset-0 scans MUST stay within the shared 2 MiB poll
// budget (no 4 MiB override on multi-record scans!).
func TestR17InitialScanStaysWithinPollBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r17-p2-r17f-init.jsonl")
	var buf bytes.Buffer
	rec := `{"timestamp":"2026-09-07T14:00:01Z","type":"event_msg","payload":{"type":"token_count","pad":"` +
		strings.Repeat("X", 800000) + `"}}` + "\n"
	for range 4 {
		buf.WriteString(rec)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := refFor(path, "r17-17f-init")
	d := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if d.NextOffset > codexDrainPollMaxBytes {
		t.Fatalf("P2-R17f: initial scan committed %d bytes > 2 MiB budget (%d)", d.NextOffset, codexDrainPollMaxBytes)
	}
	if !d.More {
		t.Fatal("P2-R17f: expected More=true after 2 MiB initial scan cap")
	}
}

// 6b. P2-R17f: An oversized model read (>2 MiB) AFTER prior work (e.g., 1 MiB
// already charged in this poll) MUST be rejected by the shared poll budget
// (single-oversized-record exception applies ONLY on a fresh poll!).
func TestR17OversizedModelReadAfterPriorWorkIsBudgeted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r17-p2-r17f-model.jsonl")
	bigModelTC := `{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-big","pad":"` +
		strings.Repeat("M", 2200000) + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(bigModelTC), 0o600); err != nil {
		t.Fatal(err)
	}

	budget := newCodexPollBudget()
	budget.chargeRawBytes(1 << 20) // 1 MiB already consumed in this poll
	m, hitBud := reconstructCodexModelMode(path, 0, "", budget, true)
	if !hitBud {
		t.Fatalf("P2-R17f: expected oversized model read after 1 MiB prior work to yield on budget, got model=%q bytesConsumed=%d",
			m, budget.bytesConsumed)
	}
	if budget.bytesConsumed > codexDrainPollMaxBytes {
		t.Fatalf("P2-R17f: oversized model read after prior work exceeded 2 MiB budget: bytesConsumed=%d > %d",
			budget.bytesConsumed, codexDrainPollMaxBytes)
	}
}
