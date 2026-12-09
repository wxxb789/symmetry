package providers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// 1. P1-R14a: B1 ACK prefix proof across whitespace gaps.
// After the 512-proof seed, append `event(X), whitespace-only line,
// canonical(Y), boundary`:
//   - Subcase (a): edit ACKed Y equal-length -> rotates to incarnation 2
//     (NEVER emits changed Y in incarnation 1).
//   - Subcase (b): replace only unACKed boundary -> preserves intact Y and
//     NEVER re-emits Y in incarnation 1!
func TestR14ReviewB1BlankAckProof(t *testing.T) {
	t.Run("edited_acked_canonical_rotates_incarnation", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "r14-p1-r14a-edit.jsonl")
		ref, cur := seedCodex512Turn(t, path, "r14-p1-r14a-edit", t.TempDir(), "turn-r14-14a-edit", "")
		seedInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n"
		wsLine := "   \n"
		canonY := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-Y","content":[{"type":"output_text","text":"body-Y-aaaa"}]}}` + "\n"
		canonZ := `{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-Z","content":[{"type":"output_text","text":"body-Z-bbbb"}]}}` + "\n"
		boundary := `{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r14-14a-edit-next","model":"gpt-x"}}` + "\n"

		canonYOff := seedInfo.Size() + int64(len(evX)+len(wsLine))
		appendSession(t, path, evX+wsLine+canonY+canonZ+boundary)

		delta1 := parseProvider(t, Codex{}, ref, cur)
		var ackY collector.TurnDraft
		foundY := false
		for _, tr := range delta1.Turns {
			if tr.NativeEntryID == "canon-Y" {
				ackY = tr
				foundY = true
				break
			}
		}
		if !foundY || len(ackY.RecordContinuation) == 0 {
			t.Fatalf("P1-R14a(a): missing canon-Y ACK continuation in %#v", delta1.Turns)
		}
		var contY codexContinuation
		decodeContinuation(collector.SourceCursor{Continuation: ackY.RecordContinuation}, &contY)
		if contY.Messages == nil || contY.Messages.ClosedDrain == nil || len(contY.Messages.ClosedDrain.CanonChunkEnds) == 0 {
			t.Fatalf("P1-R14a(a): canon-Y ACK continuation has empty CanonChunkEnds after whitespace gap!")
		}

		// Resume at canon-Y's exact ACK continuation, then equal-length edit Y!
		resumedCur := cur
		resumedCur.CommittedOffset = ackY.SourceOffsetEnd
		resumedCur.PrefixSHA256 = ackY.SourcePrefixSHA256
		resumedCur.TailSHA256 = ackY.SourceTailSHA256
		resumedCur.Continuation = ackY.RecordContinuation

		editedY := strings.Replace(canonY, "body-Y-aaaa", "body-Y-zzzz", 1)
		if len(editedY) != len(canonY) {
			t.Fatalf("length mismatch: %d != %d", len(editedY), len(canonY))
		}
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte(editedY), canonYOff); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		delta2 := parseProvider(t, Codex{}, ref, resumedCur)
		if !delta2.Rewritten || delta2.IncarnationSeq != 2 {
			t.Fatalf("P1-R14a(a): expected rewrite to incarnation 2 when ACKed canon-Y changed after whitespace gap, got rewritten=%v inc=%d turns=%d",
				delta2.Rewritten, delta2.IncarnationSeq, len(delta2.Turns))
		}
	})

	t.Run("replaced_unacked_boundary_preserves_intact_Y", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "r14-p1-r14a-boundary.jsonl")
		ref, cur := seedCodex512Turn(t, path, "r14-p1-r14a-boundary", t.TempDir(), "turn-r14-14a-bnd", "")
		seedInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n"
		wsLine := "   \n"
		canonY := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-Y","content":[{"type":"output_text","text":"body-Y-intact"}]}}` + "\n"
		boundary1 := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r14-14a-bnd-next-1","model":"gpt-x"}}` + "\n"
		boundary2 := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r14-14a-bnd-next-2","model":"gpt-x"}}` + "\n"
		if len(boundary1) != len(boundary2) {
			t.Fatalf("boundary length mismatch: %d != %d", len(boundary1), len(boundary2))
		}
		boundaryOff := seedInfo.Size() + int64(len(evX)+len(wsLine)+len(canonY))
		appendSession(t, path, evX+wsLine+canonY+boundary1)

		delta1 := parseProvider(t, Codex{}, ref, cur)
		var ackY collector.TurnDraft
		foundY := false
		for _, tr := range delta1.Turns {
			if tr.NativeEntryID == "canon-Y" {
				ackY = tr
				foundY = true
				break
			}
		}
		if !foundY || len(ackY.RecordContinuation) == 0 {
			t.Fatalf("P1-R14a(b): missing canon-Y ACK continuation")
		}

		// Resume at canon-Y's exact ACK continuation, and replace ONLY the unACKed boundary!
		resumedCur := cur
		resumedCur.CommittedOffset = ackY.SourceOffsetEnd
		resumedCur.PrefixSHA256 = ackY.SourcePrefixSHA256
		resumedCur.TailSHA256 = ackY.SourceTailSHA256
		resumedCur.Continuation = ackY.RecordContinuation

		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte(boundary2), boundaryOff); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		// Drain to completion in incarnation 1; canon-Y MUST NOT be re-emitted!
		emittedIDs := make(map[string]int)
		emittedX := 0
		curLoop := resumedCur
		for poll := 0; poll < 8; poll++ {
			d := parseProvider(t, Codex{}, ref, curLoop)
			if d.Rewritten || d.IncarnationSeq != 1 {
				t.Fatalf("P1-R14a(b): poll %d unexpectedly rotated incarnation: rewritten=%v inc=%d",
					poll, d.Rewritten, d.IncarnationSeq)
			}
			for _, tr := range d.Turns {
				if tr.NativeEntryID != "" {
					emittedIDs[tr.NativeEntryID]++
				}
				if tr.Content == "X" {
					emittedX++
				}
			}
			curLoop = advanceCursor(ref, curLoop, d)
			if !d.More {
				break
			}
		}
		if emittedIDs["canon-Y"] != 0 {
			t.Fatalf("P1-R14a(b): intact ACKed canon-Y was re-emitted %d times in incarnation 1!", emittedIDs["canon-Y"])
		}
		if emittedX != 1 {
			t.Fatalf("P1-R14a(b): expected overflow event X emitted once in B2, got %d", emittedX)
		}
	})
}

// 2. P2-R14b: Production decode path must NEVER publish mixed-generation
// payloads under a stale closing boundary when a leading blank line sits before
// `event(R14-event), turn_context(next)` and the file mutates equal-length with
// preserved mtime between ScanJSONL and decodeCodexWithScan!
func TestR14ReviewProductionDrainUsesChangedGeneration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r14-p2-r14b.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r14-p2-r14b", t.TempDir(), "turn-r14-14b", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	oldTail := "\n" +
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"R14-event"}}` + "\n" +
		`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r14-14b-next","model":"gpt-x"}}` + "\n"
	newTail := "\n" +
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"R14-fresh"}}` + "\n" +
		`{"timestamp":"2026-09-07T14:00:04Z","type":"unknown_type","payload":{"turn_id":"turn-r14-14b-next","model":"gpt-x"}}` + "\n"
	if len(oldTail) != len(newTail) {
		t.Fatalf("length mismatch: %d != %d", len(oldTail), len(newTail))
	}
	appendSession(t, path, oldTail)
	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()

	// Capture one scan page BEFORE the equal-length same-mtime file mutation.
	scan, err := collector.ScanJSONLBounded(ctx, path, cur, codexDrainPollMaxBytes, codexDrainPollMaxRecords)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate file on disk preserving size & mtime BEFORE production decode consumes scan.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(newTail), seedInfo.Size()); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	scanCoord := codexCheckpointCoord{
		offsetEnd: scan.NextOffset,
		prefixSHA: scan.PrefixSHA256,
		tailSHA:   scan.TailSHA256,
	}
	out, _, _ := decodeCodexWithScan(
		ctx, scan.Records, ref, cur, scan.More, scan.FileID,
		scan.StartOffset, scanCoord, scan.RangeSHA256, newCodexPollBudget(),
	)
	for _, tr := range out.Turns {
		if tr.Content == "R14-fresh" {
			t.Fatalf("P2-R14b: production decode emitted new-generation payload %q under stale closing boundary!", tr.Content)
		}
	}
}

// 3a. P2-R14d: Overflow event + valid 1,433,758-byte canonical + closing
// boundary MUST emit cleanly within <= 3 polls (never looping forever repeating
// full-range verification with identical continuation!).
func TestR14ReviewBudgetMakesNoProgressOnOrdinaryValidRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r14-p2-r14d-large.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r14-p2-r14d-large", t.TempDir(), "turn-r14-14d-large", "")

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"overflow-X"}}` + "\n"
	// Build a canonical record whose total JSONL line length is exactly 1,433,758 bytes.
	prefix := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"big-canon","content":[{"type":"output_text","text":"`
	suffix := `"}]}}` + "\n"
	padLen := 1433758 - len(prefix) - len(suffix)
	bigCanon := prefix + strings.Repeat("Q", padLen) + suffix
	if len(bigCanon) != 1433758 {
		t.Fatalf("unexpected bigCanon length %d", len(bigCanon))
	}
	boundary := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r14-14d-large-next","model":"gpt-x"}}` + "\n"
	appendSession(t, path, evX+bigCanon+boundary)

	sawBigCanon := false
	sawOverflowX := false
	curLoop := cur
	var prevCont string
	for poll := 1; poll <= 8; poll++ {
		d := parseProvider(t, Codex{}, ref, curLoop)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R14d(a): poll %d unexpectedly rewrote: rewritten=%v inc=%d", poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "big-canon" {
				sawBigCanon = true
				if poll > 3 {
					t.Fatalf("P2-R14d(a): big-canon took %d polls (want <= 3)", poll)
				}
			}
			if tr.Content == "overflow-X" {
				sawOverflowX = true
			}
		}
		curCont := string(d.Continuation)
		if d.More && len(d.Turns) == 0 && curCont == prevCont {
			t.Fatalf("P2-R14d(a): poll %d yielded with identical continuation and 0 turns (livelock)!", poll)
		}
		prevCont = curCont
		curLoop = advanceCursor(ref, curLoop, d)
		if !d.More {
			break
		}
	}
	if !sawBigCanon {
		t.Fatal("P2-R14d(a): valid 1,433,758-byte canonical failed to emit within 3 polls (budget livelock)!")
	}
	if !sawOverflowX {
		t.Fatal("P2-R14d(a): overflow event failed to emit after big canonical!")
	}
}

// 3b. P2-R14d: Replace only the boundary after ACKing a ~1,295,970-byte B1
// prefix -> full-range verification fails and yields; next poll MUST skip the
// already-failed full-range check via persisted RangeInvalidated=true and
// immediately verify the ACK prefix and complete recovery cleanly without starving!
func TestR14ReviewAckPrefixVerificationStarvesAfterFailedRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r14-p2-r14d-starve.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r14-p2-r14d-starve", t.TempDir(), "turn-r14-14d-starve", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"starve-X"}}` + "\n"
	// Build a single canonical record so [FenceOffset, canonEnd) is ~1,295,970 bytes.
	cPrefix := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"big-b1-ack","content":[{"type":"output_text","text":"`
	cSuffix := `"}]}}` + "\n"
	padLen := 1295970 - len(evX) - len(cPrefix) - len(cSuffix)
	bigCanon := cPrefix + strings.Repeat("M", padLen) + cSuffix
	if len(evX)+len(bigCanon) != 1295970 {
		t.Fatalf("unexpected prefix length %d", len(evX)+len(bigCanon))
	}
	boundary1 := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r14-14d-starve-next-1","model":"gpt-x"}}` + "\n"
	boundary2 := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r14-14d-starve-next-2","model":"gpt-x"}}` + "\n"
	if len(boundary1) != len(boundary2) {
		t.Fatalf("boundary length mismatch: %d != %d", len(boundary1), len(boundary2))
	}
	boundaryOff := seedInfo.Size() + int64(len(evX)+len(bigCanon))
	appendSession(t, path, evX+bigCanon+boundary1)

	// Poll until big-b1-ack emits and capture its exact ACK continuation.
	var ackDraft collector.TurnDraft
	foundAck := false
	curLoop := cur
	for poll := 0; poll < 5 && !foundAck; poll++ {
		d := parseProvider(t, Codex{}, ref, curLoop)
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "big-b1-ack" {
				ackDraft = tr
				foundAck = true
				break
			}
		}
		curLoop = advanceCursor(ref, curLoop, d)
	}
	if !foundAck || len(ackDraft.RecordContinuation) == 0 {
		t.Fatal("P2-R14d(b): failed to capture big-b1-ack continuation")
	}

	// Resume from big-b1-ack's ACK continuation and replace ONLY the boundary!
	resumedCur := cur
	resumedCur.CommittedOffset = ackDraft.SourceOffsetEnd
	resumedCur.PrefixSHA256 = ackDraft.SourcePrefixSHA256
	resumedCur.TailSHA256 = ackDraft.SourceTailSHA256
	resumedCur.Continuation = ackDraft.RecordContinuation

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(boundary2), boundaryOff); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Recover within bounded polls; MUST NOT starve repeating full-range check,
	// MUST NOT re-emit big-b1-ack, and MUST emit starve-X once!
	curRecover := resumedCur
	reemittedAck := 0
	emittedX := 0
	finished := false
	for poll := 1; poll <= 8; poll++ {
		d := parseProvider(t, Codex{}, ref, curRecover)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R14d(b): poll %d unexpectedly rewrote: rewritten=%v inc=%d", poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "big-b1-ack" {
				reemittedAck++
			}
			if tr.Content == "starve-X" {
				emittedX++
			}
		}
		curRecover = advanceCursor(ref, curRecover, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P2-R14d(b): B1 ACK recovery starved and did not finish within 8 polls!")
	}
	if reemittedAck != 0 {
		t.Fatalf("P2-R14d(b): already-ACKed big-b1-ack was re-emitted %d times!", reemittedAck)
	}
	if emittedX != 1 {
		t.Fatalf("P2-R14d(b): expected starve-X emitted once, got %d", emittedX)
	}
}
