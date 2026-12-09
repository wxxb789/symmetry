package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// 1. P1-R16a: Oversized B2 MUST re-verify the closing boundary chunk before
// publishing any fallback or committing the stale boundary checkpoint!
// Seed a saturated turn, append one unmatched event, 2,047 token-count no-ops
// padded with 620 bytes each, a 2,200,000-byte canonical, then a turn_context.
// ACK the canonical and confirm the closing boundary is its own previously
// verified proof chunk. Mutate ONLY turn_context -> equal-length unknown_type
// (preserving file ID, size, and exact mtime) -> MUST detect mismatch and
// NEVER publish the unmatched fallback or commit the stale boundary offset!
func TestR16OversizedBoundaryOnlyChunk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r16-p1-r16a.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r16-p1-r16a", t.TempDir(), "turn-r16-16a", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r16a-unmatched-fallback"}}` + "\n"
	paddedNoop := `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("p", 620) + `"}}` + "\n"
	var body bytes.Buffer
	body.WriteString(evX)
	for range 2047 {
		body.WriteString(paddedNoop)
	}
	bigCanon := `{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r16a-big-canon","content":[{"type":"output_text","text":"` +
		strings.Repeat("C", 2200000) + `"}]}}` + "\n"
	body.WriteString(bigCanon)
	bndOff := seedInfo.Size() + int64(body.Len())
	origBnd := `{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r16-16a-next","model":"gpt-x"}}` + "\n"
	swapBnd := `{"timestamp":"2026-09-07T14:00:06Z","type":"unknown_type","payload":{"turn_id":"turn-r16-16a-next","model":"gpt-x"}}` + "\n"
	if len(origBnd) != len(swapBnd) {
		t.Fatalf("boundary length mismatch: %d != %d", len(origBnd), len(swapBnd))
	}
	body.WriteString(origBnd)
	appendSession(t, path, body.String())

	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()

	// Poll until r16a-big-canon is emitted AND we observe the ClosedDrain in
	// B2 (or ready to enter B2) with VerifiedRangeChunks == len(RangeChunkEnds)
	// and the boundary as its own chunk.
	cl := cur
	var ackCanon collector.TurnDraft
	gotAck := false
	for poll := 1; poll <= 15 && !gotAck; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r16a-big-canon" {
				ackCanon = tr
				gotAck = true
				break
			}
		}
		cl = advanceCursor(ref, cl, d)
	}
	if !gotAck || len(ackCanon.RecordContinuation) == 0 {
		t.Fatal("P1-R16a: failed to ACK r16a-big-canon")
	}

	// Resume from the canonical ACK and advance until VerifiedRangeChunks == len(RangeChunkEnds)
	// and the drain is in phase B2 (before publishing any fallback).
	rc := cur
	rc.CommittedOffset = ackCanon.SourceOffsetEnd
	rc.PrefixSHA256 = ackCanon.SourcePrefixSHA256
	rc.TailSHA256 = ackCanon.SourceTailSHA256
	rc.Continuation = ackCanon.RecordContinuation

	var cont codexContinuation
	decodeContinuation(rc, &cont)
	if cont.Messages == nil || cont.Messages.ClosedDrain == nil {
		t.Fatal("P1-R16a: expected active ClosedDrain in ACK continuation")
	}
	cd := cont.Messages.ClosedDrain
	if len(cd.RangeChunkEnds) < 2 || cd.RangeChunkEnds[len(cd.RangeChunkEnds)-2] != cd.BoundaryOffset {
		t.Fatalf("P1-R16a: expected closing boundary to be its own proof chunk, got ends=%v boundaryOff=%d",
			cd.RangeChunkEnds, cd.BoundaryOffset)
	}

	// Ensure VerifiedRangeChunks reaches len(RangeChunkEnds) BEFORE mutating boundary!
	for poll := 1; poll <= 10; poll++ {
		decodeContinuation(rc, &cont)
		if cont.Messages != nil && cont.Messages.ClosedDrain != nil &&
			cont.Messages.ClosedDrain.VerifiedRangeChunks == len(cont.Messages.ClosedDrain.RangeChunkEnds) {
			break
		}
		d := parseProvider(t, Codex{}, ref, rc)
		for _, tr := range d.Turns {
			if tr.Content == "r16a-unmatched-fallback" {
				t.Fatalf("P1-R16a: fallback published before mutation on poll %d", poll)
			}
		}
		rc = advanceCursor(ref, rc, d)
	}
	decodeContinuation(rc, &cont)
	if cont.Messages == nil || cont.Messages.ClosedDrain == nil ||
		cont.Messages.ClosedDrain.VerifiedRangeChunks != len(cont.Messages.ClosedDrain.RangeChunkEnds) {
		t.Fatalf("P1-R16a: expected VerifiedRangeChunks == len(RangeChunkEnds) before swap, got %+v", cont.Messages)
	}

	// Mutate ONLY the closing turn_context -> equal-length unknown_type,
	// preserving file ID, size, and exact mtime!
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(swapBnd), bndOff); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	// Subsequent polls MUST NEVER publish r16a-unmatched-fallback or commit
	// stale boundary offset origInfo.Size() in incarnation 1!
	for poll := 1; poll <= 10; poll++ {
		d := parseProvider(t, Codex{}, ref, rc)
		if d.IncarnationSeq != 1 || d.Rewritten {
			// Rotation is not expected because B1 ACK prefix is intact, but
			// if anything aborted cleanly it stays in incarnation 1 at fence.
			t.Fatalf("P1-R16a: poll %d unexpectedly rotated incarnation: rewritten=%v inc=%d", poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.Content == "r16a-unmatched-fallback" {
				t.Fatalf("P1-R16a: poll %d published fallback %q under mutated closing boundary!", poll, tr.Content)
			}
		}
		if d.NextOffset >= origInfo.Size() {
			t.Fatalf("P1-R16a: poll %d committed stale boundary offset %d >= %d!", poll, d.NextOffset, origInfo.Size())
		}
		rc = advanceCursor(ref, rc, d)
		if !d.More {
			break
		}
	}
}

// 2. P1-R16b: An unACKed replacement-suffix mismatch MUST NOT rotate an intact
// B1 ACK! ACK a canonical with 1,024 bytes of text, replace only its old
// boundary with 2,100 token-count no-ops and a new boundary, wait for a saved
// B1Ack + Resolution with an extra suffix chunk and VerifiedChunks == 0, then
// edit ONLY suffix record 401 (`token_count` -> `token_counX`, preserving file
// ID, size, and mtime) -> MUST stay in incarnation 1 and complete cleanly!
func TestR16ReplacementSuffixDoesNotRotateIntactAck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r16-p1-r16b.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r16-p1-r16b", t.TempDir(), "turn-r16-16b", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r16b-overflow-X"}}` + "\n"
	canon := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r16b-ack-1k","content":[{"type":"output_text","text":"` +
		strings.Repeat("K", 1024) + `"}]}}` + "\n"
	origBnd := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r16-16b-orig","model":"gpt-x"}}` + "\n"
	bndOff := seedInfo.Size() + int64(len(evX)+len(canon))
	appendSession(t, path, evX+canon+origBnd)

	// Capture r16b-ack-1k continuation.
	var ackDraft collector.TurnDraft
	foundAck := false
	cl := cur
	for poll := 1; poll <= 10 && !foundAck; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r16b-ack-1k" {
				ackDraft = tr
				foundAck = true
				break
			}
		}
		cl = advanceCursor(ref, cl, d)
	}
	if !foundAck || len(ackDraft.RecordContinuation) == 0 {
		t.Fatal("P1-R16b: failed to capture r16b-ack-1k ACK")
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
	suffix.WriteString(`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r16-16b-new","model":"gpt-x"}}` + "\n")
	appendSession(t, path, suffix.String())

	infoBeforeEdit, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	mtimeBeforeEdit := infoBeforeEdit.ModTime()

	rc := cur
	rc.CommittedOffset = ackDraft.SourceOffsetEnd
	rc.PrefixSHA256 = ackDraft.SourcePrefixSHA256
	rc.TailSHA256 = ackDraft.SourceTailSHA256
	rc.Continuation = ackDraft.RecordContinuation

	// Poll until we see saved B1Ack + Resolution with an extra suffix chunk and VerifiedChunks == 0.
	gotSaved := false
	for poll := 1; poll <= 10; poll++ {
		d := parseProvider(t, Codex{}, ref, rc)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R16b: unexpected rotation before suffix edit on poll %d", poll)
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
		t.Fatal("P1-R16b: failed to reach saved B1Ack + Resolution with extra suffix chunk and VerifiedChunks == 0")
	}

	// Mutate ONLY suffix record 401 (`token_count` -> `token_counX`), preserving file ID, size, mtime!
	rec401Off := bndOff + int64(400*len(shortNoop))
	idxInRec := strings.Index(shortNoop, "token_count")
	if idxInRec < 0 {
		t.Fatal("missing token_count in shortNoop")
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("token_counX"), rec401Off+int64(idxInRec)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtimeBeforeEdit, mtimeBeforeEdit); err != nil {
		t.Fatal(err)
	}

	// Drain to completion: MUST stay in incarnation 1, NEVER rotate, NEVER
	// re-emit r16b-ack-1k, and emit r16b-overflow-X once!
	reemittedAck := 0
	emittedX := 0
	finished := false
	for poll := 1; poll <= 25; poll++ {
		d := parseProvider(t, Codex{}, ref, rc)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R16b: poll %d rotated intact ACK on suffix-only edit! rewritten=%v inc=%d",
				poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r16b-ack-1k" {
				reemittedAck++
			}
			if tr.Content == "r16b-overflow-X" {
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
		t.Fatal("P1-R16b: did not finish cleanly after suffix edit")
	}
	if reemittedAck != 0 {
		t.Fatalf("P1-R16b: already-ACKed r16b-ack-1k re-emitted %d times", reemittedAck)
	}
	if emittedX != 1 {
		t.Fatalf("P1-R16b: expected r16b-overflow-X once, got %d", emittedX)
	}
}

// 3a. P2-R16c: Exhausted poll budget from byte-only work (recordsConsumed == 0)
// MUST make readRecordAtBudgeted reject/defer without issuing further I/O!
func TestR16ExhaustedBudgetWithoutRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r16-p2-r16c-exhausted.jsonl")
	line1 := `{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}` + "\n"
	line2 := `{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("Z", 10000) + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(line1+line2), 0o600); err != nil {
		t.Fatal(err)
	}

	budget := newCodexPollBudget()
	budget.chargeRawBytes(codexDrainPollMaxBytes)
	if budget.recordsConsumed != 0 || budget.bytesLeft != 0 || !budget.exhausted {
		t.Fatalf("unexpected initial budget state: %+v", budget)
	}
	beforeConsumed := budget.bytesConsumed

	got, err := readRecordAtBudgeted(path, 0, "", budget)
	if err == nil || len(got) != 0 {
		t.Fatalf("P2-R16c: readRecordAtBudgeted succeeded on exhausted byte-only budget: len=%d err=%v", len(got), err)
	}
	if budget.bytesConsumed != beforeConsumed {
		t.Fatalf("P2-R16c: readRecordAtBudgeted charged extra bytes on exhausted budget: before=%d after=%d",
			beforeConsumed, budget.bytesConsumed)
	}

	// Also verify read-ahead accounting: a fresh budget reading line1 followed
	// by 10 KiB line2 charges ACTUAL underlying reader bytes (> len(line1),
	// matching bufio read-ahead rather than only ReadSlice output)!
	budget2 := newCodexPollBudget()
	got2, err := readRecordAtBudgeted(path, 0, "", budget2)
	if err != nil || len(got2) == 0 {
		t.Fatalf("readRecordAtBudgeted fresh failed: err=%v", err)
	}
	if budget2.bytesConsumed <= int64(len(line1)) {
		t.Fatalf("P2-R16c: expected reader bytesConsumed > %d (actual buffered read-ahead), got %d",
			len(line1), budget2.bytesConsumed)
	}
}

// 3b. P2-R16c: An oversized (2.2 MiB) valid same-turn turn_context with
// model:"gpt-x" MUST NOT starve the active drain on every fresh poll!
func TestR16LargeModelCannotStarveDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r16-p2-r16c-model.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r16-p2-r16c-model", t.TempDir(), "turn-r16-16c", "")

	// Append a 2,200,000-byte same-turn turn_context with model:"gpt-x", then
	// consume it cleanly so cur.Continuation.ModelOffset points at this 2.2 MiB
	// record right before the overflow drain!
	bigModelTC := `{"timestamp":"2026-09-07T14:00:02Z","type":"turn_context","payload":{"turn_id":"turn-r16-16c","model":"gpt-x","pad":"` +
		strings.Repeat("M", 2200000) + `"}}` + "\n"
	appendSession(t, path, bigModelTC)

	d0 := parseProvider(t, Codex{}, ref, cur)
	cur = advanceCursor(ref, cur, d0)

	// Append overflow event, small canonical, and closing boundary.
	ev := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r16c-overflow-ev"}}` + "\n"
	canon := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r16c-small-canon","content":[{"type":"output_text","text":"r16c-small-canon-text"}]}}` + "\n"
	bnd := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r16-16c-next","model":"gpt-y"}}` + "\n"
	appendSession(t, path, ev+canon+bnd)

	gotCanon := false
	gotFallback := false
	finished := false
	var prevCont string
	var prevOff int64 = -1
	for poll := 1; poll <= 20; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R16c: poll %d unexpectedly rotated incarnation", poll)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r16c-small-canon" {
				gotCanon = true
				if tr.Model != "gpt-x" {
					t.Fatalf("P2-R16c: expected canonical model gpt-x, got %q", tr.Model)
				}
			}
			if tr.Content == "r16c-overflow-ev" {
				gotFallback = true
				if tr.Model != "gpt-x" {
					t.Fatalf("P2-R16c: expected fallback model gpt-x, got %q", tr.Model)
				}
			}
		}
		if d.More && len(d.Turns) == 0 && d.NextOffset == prevOff && string(d.Continuation) == prevCont {
			t.Fatalf("P2-R16c: poll %d starved/livelocked repeating offset %d with identical continuation!", poll, d.NextOffset)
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
		t.Fatal("P2-R16c: drain with 2.2 MiB model record did not finish within 20 polls")
	}
	if !gotCanon || !gotFallback {
		t.Fatalf("P2-R16c: expected both canonical (%v) and fallback (%v) to emit", gotCanon, gotFallback)
	}
}

// 4. P2-R16d: A short saved prefix (~184 KiB, >128 KiB and <=1 MiB) MUST NOT
// starve a following valid oversized (>2 MiB) record!
// Saturated turn, unmatched event, 2,047 short token-count no-ops, 2.2 MiB
// canonical, boundary -> completes cleanly in incarnation 1 without stalling!
func TestR16SavedShortPrefixCannotStarveLargeRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r16-p2-r16d.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r16-p2-r16d", t.TempDir(), "turn-r16-16d", "")

	var tail bytes.Buffer
	tail.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r16d-unmatched-ev"}}` + "\n")
	const shortNoop = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	for range 2047 {
		tail.WriteString(shortNoop)
	}
	tail.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r16d-big-canon","content":[{"type":"output_text","text":"` +
		strings.Repeat("D", 2200000) + `"}]}}` + "\n")
	tail.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r16-16d-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, tail.String())

	gotCanon := 0
	gotFallback := 0
	finished := false
	var prevCont string
	var prevOff int64 = -1
	for poll := 1; poll <= 25; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R16d: poll %d unexpectedly rotated incarnation: rewritten=%v inc=%d", poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r16d-big-canon" {
				gotCanon++
			}
			if tr.Content == "r16d-unmatched-ev" {
				gotFallback++
			}
		}
		if d.More && len(d.Turns) == 0 && d.NextOffset == prevOff && string(d.Continuation) == prevCont {
			t.Fatalf("P2-R16d: poll %d stalled with identical fence/continuation and 0 drafts!", poll)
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
		t.Fatal("P2-R16d: short saved prefix followed by 2.2 MiB canonical did not finish within 25 polls")
	}
	if gotCanon != 1 || gotFallback != 1 {
		t.Fatalf("P2-R16d: expected 1 canonical and 1 fallback, got canon=%d fallback=%d", gotCanon, gotFallback)
	}
}
