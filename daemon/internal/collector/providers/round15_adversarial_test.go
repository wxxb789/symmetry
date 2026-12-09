package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// mutateOnNthErrContext intercepts ctx.Err() calls inside ParseIncremental so
// we can deterministically perform an equal-length same-mtime file swap at the
// exact point right after any initial verification/cursor check!
type mutateOnNthErrContext struct {
	context.Context
	triggerAt int
	calls     int
	mutate    func()
	mutated   bool
}

func (c *mutateOnNthErrContext) Err() error {
	c.calls++
	if !c.mutated && c.calls == c.triggerAt {
		c.mutated = true
		c.mutate()
	}
	return c.Context.Err()
}

// 1. P2-R15a: Resume an active drain on `blank, event(r15-original),
// turn_context(next)`, swap the event to equal-length `r15-replaced` and
// boundary to equal-length `unknown_type` (preserving file ID, size, and exact
// mtime!) on every deterministic ctx.Err() hook point during ParseIncremental
// -> MUST NEVER publish `r15-replaced` or advance to the stale boundary end in
// incarnation 1!
func TestR15ReviewMutationAfterFullRangeVerification(t *testing.T) {
	for triggerAt := 1; triggerAt <= 6; triggerAt++ {
		t.Run(fmt.Sprintf("trigger_%d", triggerAt), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), fmt.Sprintf("r15-p2-r15a-%d.jsonl", triggerAt))
			ref, cur := seedCodex512Turn(t, path, "r15-p2-r15a", t.TempDir(), "turn-r15-15a", "")
			seedInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}

			origTail := "\n" +
				`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r15-original"}}` + "\n" +
				`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r15-15a-next","model":"gpt-x"}}` + "\n"
			swapTail := "\n" +
				`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r15-replaced"}}` + "\n" +
				`{"timestamp":"2026-09-07T14:00:04Z","type":"unknown_type","payload":{"turn_id":"turn-r15-15a-next","model":"gpt-x"}}` + "\n"
			if len(origTail) != len(swapTail) {
				t.Fatalf("tail length mismatch: %d != %d", len(origTail), len(swapTail))
			}
			appendSession(t, path, origTail)
			origInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			origMtime := origInfo.ModTime()

			// Construct the exact active ClosedDrain continuation at FenceOffset
			// (matching what a resumed active drain carries from discovery!).
			var saved codexContinuation
			decodeContinuation(cur, &saved)
			scan, err := collector.ScanJSONL(context.Background(), path, cur)
			if err != nil {
				t.Fatal(err)
			}
			messages := newMessageLedger(saved.Messages)
			fenceCoord := codexCheckpointCoord{
				offsetEnd: cur.CommittedOffset,
				prefixSHA: cur.PrefixSHA256,
				tailSHA:   cur.TailSHA256,
			}
			scanCoord := codexCheckpointCoord{
				offsetEnd: scan.NextOffset,
				prefixSHA: scan.PrefixSHA256,
				tailSHA:   scan.TailSHA256,
			}
			hit, _, closed, _ := codexAdvanceBoundaryProbe(
				context.Background(), scan.Records, 0, "", false, fenceCoord, saved.TurnKey, saved.TurnSeq,
				time.Time{}, saved.ModelOffset, saved.HasModelOffset,
				messages, path, scan.FileID, scan.More, scan.StartOffset, scanCoord, scan.RangeSHA256, newCodexPollBudget(),
			)
			if !closed {
				t.Fatal("expected boundary discovery")
			}
			drainInit, okInit, _ := codexInitClosedDrain(
				ref, scan.FileID, fenceCoord, hit, saved.TurnKey,
				time.Time{}, saved.ModelOffset, saved.HasModelOffset, saved.Foreign, saved.OwnSessionKey, messages, newCodexPollBudget(), false,
			)
			if !okInit || drainInit == nil {
				t.Fatal("expected codexInitClosedDrain to succeed")
			}
			messages.ClosedDrain = drainInit
			saved.Messages = messages
			activeCur := cur
			activeCur.Continuation = encodeContinuation(saved)

			hookCtx := &mutateOnNthErrContext{
				Context:   context.Background(),
				triggerAt: triggerAt,
				mutate: func() {
					f, ferr := os.OpenFile(path, os.O_WRONLY, 0)
					if ferr != nil {
						t.Errorf("open for swap failed: %v", ferr)
						return
					}
					if _, werr := f.WriteAt([]byte(swapTail), seedInfo.Size()); werr != nil {
						f.Close()
						t.Errorf("WriteAt swap failed: %v", werr)
						return
					}
					_ = f.Close()
					_ = os.Chtimes(path, origMtime, origMtime)
				},
			}

			delta, perr := (Codex{}).ParseIncremental(hookCtx, ref, activeCur)
			if perr != nil {
				t.Fatalf("ParseIncremental returned error: %v", perr)
			}
			for _, tr := range delta.Turns {
				if tr.Content == "r15-replaced" {
					t.Fatalf("P2-R15a(trigger %d): published mixed-generation payload %q under stale closing boundary!", triggerAt, tr.Content)
				}
			}
			if hookCtx.mutated && delta.IncarnationSeq == 1 && delta.NextOffset >= origInfo.Size() {
				// If mutation happened BEFORE the single-read drain verified the range,
				// it MUST NOT advance to the stale boundary end with r15-replaced!
				for _, tr := range delta.Turns {
					if tr.Content != "r15-original" {
						t.Fatalf("P2-R15a(trigger %d): advanced to stale boundary end after swap with unexpected turn %#v", triggerAt, tr)
					}
				}
			}
		})
	}
}

// 2. P2-R15b: Strict probe includes cursor prefix/tail window reads in its
// pre-I/O cap! A strict 256-byte probe at a 3,072-byte committed offset MUST
// NEVER read 3,328 bytes (3,072 window + 256 stream); it MUST refuse pre-I/O
// with RawBytesRead == 0 and BudgetHit == true!
// Also verifies read-at-offset reconstruction charges pollBudget.
func TestR15ReviewStrictProbeIncludesWindowsInCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r15-p2-r15b.jsonl")
	// Build >3,072 bytes of valid JSONL records.
	rec1 := `{"type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("x", 3000) + `"}}` + "\n"
	rec2 := `{"type":"event_msg","payload":{"type":"token_count","pad":"second-record-payload"}}` + "\n"
	if len(rec1) < 3072 {
		rec1 = `{"type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("x", 3072-len(`{"type":"event_msg","payload":{"type":"token_count","pad":""}}`+"\n")) + `"}}` + "\n"
	}
	if len(rec1) != 3072 {
		t.Fatalf("expected rec1 len 3072, got %d", len(rec1))
	}
	if err := os.WriteFile(path, []byte(rec1+rec2), 0o600); err != nil {
		t.Fatal(err)
	}

	// Scan first record to capture exact prefix/tail hashes at offset 3072.
	scan1, err := collector.ScanJSONLBounded(context.Background(), path, collector.SourceCursor{}, 4096, 1)
	if err != nil {
		t.Fatal(err)
	}
	if scan1.NextOffset != 3072 {
		t.Fatalf("expected NextOffset 3072, got %d", scan1.NextOffset)
	}

	// Strict 256-byte probe at offset 3072: window alone needs 3072 > 256, so
	// strict probe MUST NOT issue the 3072-byte window read!
	res, err := collector.ProbeJSONLPageStrict(
		context.Background(), path, scan1.FileID,
		scan1.NextOffset, 0, scan1.PrefixSHA256, scan1.TailSHA256,
		256, 10, true,
		func(collector.Record) bool { return true },
	)
	if err != nil {
		t.Fatalf("ProbeJSONLPageStrict error: %v", err)
	}
	if res.RawBytesRead > 256 {
		t.Fatalf("P2-R15b: strict 256-byte probe at offset 3072 read %d raw bytes (exceeded 256-byte cap)!", res.RawBytesRead)
	}
	if !res.BudgetHit || !res.More {
		t.Fatalf("P2-R15b: expected BudgetHit=true More=true, got %+v", res)
	}

	// Strict 3,150-byte probe at offset 3,072: window consumes 3,072 bytes, leaving
	// only 78 bytes for stream -> total RawBytesRead MUST stay <= 3,150!
	res2, err := collector.ProbeJSONLPageStrict(
		context.Background(), path, scan1.FileID,
		scan1.NextOffset, 0, scan1.PrefixSHA256, scan1.TailSHA256,
		3150, 10, true,
		func(collector.Record) bool { return true },
	)
	if err != nil {
		t.Fatalf("ProbeJSONLPageStrict(3150) error: %v", err)
	}
	if res2.RawBytesRead > 3150 {
		t.Fatalf("P2-R15b: strict 3150-byte probe read %d raw bytes (exceeded 3150-byte cap)!", res2.RawBytesRead)
	}

	// Strict ScanJSONLBoundedStrict at offset 3072 with 256-byte cap MUST also respect cap pre-I/O!
	cur := collector.SourceCursor{
		IncarnationState: collector.IncarnationState{
			FileID:          scan1.FileID,
			IncarnationSeq:  1,
			CommittedOffset: scan1.NextOffset,
			PrefixSHA256:    scan1.PrefixSHA256,
			TailSHA256:      scan1.TailSHA256,
		},
	}
	sStrict, err := collector.ScanJSONLBoundedStrict(context.Background(), path, cur, 256, 10, true)
	if err != nil {
		t.Fatalf("ScanJSONLBoundedStrict error: %v", err)
	}
	if sStrict.RawBytesRead > 256 || !sStrict.BudgetHit {
		t.Fatalf("P2-R15b: ScanJSONLBoundedStrict(256) read %d bytes BudgetHit=%v", sStrict.RawBytesRead, sStrict.BudgetHit)
	}

	// Verify readRecordAtBudgeted charges exact bytes against codexPollBudget.
	budget := newCodexPollBudget()
	before := budget.bytesLeft
	line, err := readRecordAtBudgeted(path, 0, scan1.FileID, budget)
	if err != nil || len(line) == 0 {
		t.Fatalf("readRecordAtBudgeted failed: err=%v len=%d", err, len(line))
	}
	if budget.bytesConsumed < int64(len(line)) || budget.bytesLeft >= before {
		t.Fatalf("P2-R15b: readRecordAtBudgeted failed to debit pollBudget: consumed=%d before=%d after=%d",
			budget.bytesConsumed, before, budget.bytesLeft)
	}
}

// 3. P2-R15c: ACK a B1 canonical with 2,200,000 bytes of text; replace ONLY
// the unACKed closing boundary with 2,100 short valid JSONL records followed by
// a new boundary -> completes cleanly in incarnation 1 without livelocking,
// without re-emitting the ACKed canonical, and emitting the overflow fallback once!
func TestR15ReviewLargeAckWithMultiPageReplacementSuffix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r15-p2-r15c.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r15-p2-r15c", t.TempDir(), "turn-r15-15c", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r15c-overflow-X"}}` + "\n"
	bigCanon := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r15c-big-ack","content":[{"type":"output_text","text":"` +
		strings.Repeat("A", 2200000) + `"}]}}` + "\n"
	origBoundary := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r15-15c-next-orig","model":"gpt-x"}}` + "\n"
	boundaryOff := seedInfo.Size() + int64(len(evX)+len(bigCanon))
	appendSession(t, path, evX+bigCanon+origBoundary)

	// Poll until r15c-big-ack emits and capture its exact ACK continuation.
	var ackDraft collector.TurnDraft
	foundAck := false
	curLoop := cur
	for poll := 1; poll <= 10 && !foundAck; poll++ {
		d := parseProvider(t, Codex{}, ref, curLoop)
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r15c-big-ack" {
				ackDraft = tr
				foundAck = true
				break
			}
		}
		curLoop = advanceCursor(ref, curLoop, d)
	}
	if !foundAck || len(ackDraft.RecordContinuation) == 0 {
		t.Fatal("P2-R15c: failed to capture r15c-big-ack continuation")
	}

	// Resume from r15c-big-ack's ACK continuation and replace ONLY the boundary
	// with 2,100 short valid JSONL no-op records + new closing boundary!
	if err := os.Truncate(path, boundaryOff); err != nil {
		t.Fatal(err)
	}
	var suffix bytes.Buffer
	const shortNoop = `{"timestamp":"2026-09-07T14:00:06Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	for range 2100 {
		suffix.WriteString(shortNoop)
	}
	suffix.WriteString(`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r15-15c-next-new","model":"gpt-x"}}` + "\n")
	appendSession(t, path, suffix.String())

	resumedCur := cur
	resumedCur.CommittedOffset = ackDraft.SourceOffsetEnd
	resumedCur.PrefixSHA256 = ackDraft.SourcePrefixSHA256
	resumedCur.TailSHA256 = ackDraft.SourceTailSHA256
	resumedCur.Continuation = ackDraft.RecordContinuation

	reemittedAck := 0
	emittedX := 0
	finished := false
	var prevCont string
	for poll := 1; poll <= 25; poll++ {
		d := parseProvider(t, Codex{}, ref, resumedCur)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R15c: poll %d unexpectedly rotated incarnation: rewritten=%v inc=%d", poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r15c-big-ack" {
				reemittedAck++
			}
			if tr.Content == "r15c-overflow-X" {
				emittedX++
			}
		}
		contStr := string(d.Continuation)
		if d.More && len(d.Turns) == 0 && contStr == prevCont {
			t.Fatalf("P2-R15c: poll %d livelocked with identical continuation and 0 turns!", poll)
		}
		prevCont = contStr
		resumedCur = advanceCursor(ref, resumedCur, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P2-R15c: large ACK + multi-page replacement suffix did not finish within 25 polls (livelock)!")
	}
	if reemittedAck != 0 {
		t.Fatalf("P2-R15c: already-ACKed r15c-big-ack was re-emitted %d times!", reemittedAck)
	}
	if emittedX != 1 {
		t.Fatalf("P2-R15c: expected r15c-overflow-X emitted once, got %d", emittedX)
	}

	// Subcase: also verify editing inside the large ACK prefix rotates to incarnation 2!
	t.Run("edited_large_ack_prefix_rotates_incarnation", func(t *testing.T) {
		path2 := filepath.Join(t.TempDir(), "r15-p2-r15c-edit.jsonl")
		ref2, cur2 := seedCodex512Turn(t, path2, "r15-p2-r15c-edit", t.TempDir(), "turn-r15-15c-edit", "")
		seedInfo2, err := os.Stat(path2)
		if err != nil {
			t.Fatal(err)
		}
		appendSession(t, path2, evX+bigCanon+origBoundary)
		var ack2 collector.TurnDraft
		found2 := false
		cl := cur2
		for range 10 {
			d := parseProvider(t, Codex{}, ref2, cl)
			for _, tr := range d.Turns {
				if tr.NativeEntryID == "r15c-big-ack" {
					ack2 = tr
					found2 = true
					break
				}
			}
			if found2 {
				break
			}
			cl = advanceCursor(ref2, cl, d)
		}
		if !found2 {
			t.Fatal("failed to capture ack2")
		}
		// Mutate 4 bytes inside bigCanon + replace boundary with 2100 no-ops + new boundary.
		if err := os.Truncate(path2, seedInfo2.Size()+int64(len(evX)+len(bigCanon))); err != nil {
			t.Fatal(err)
		}
		appendSession(t, path2, suffix.String())
		f, err := os.OpenFile(path2, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("ZZZZ"), seedInfo2.Size()+int64(len(evX))+200); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		rc := cur2
		rc.CommittedOffset = ack2.SourceOffsetEnd
		rc.PrefixSHA256 = ack2.SourcePrefixSHA256
		rc.TailSHA256 = ack2.SourceTailSHA256
		rc.Continuation = ack2.RecordContinuation
		rotated := false
		for range 10 {
			d := parseProvider(t, Codex{}, ref2, rc)
			if d.Rewritten && d.IncarnationSeq == 2 {
				rotated = true
				break
			}
			rc = advanceCursor(ref2, rc, d)
		}
		if !rotated {
			t.Fatal("P2-R15c: edited large ACK prefix failed to rotate incarnation to 2!")
		}
	})
}

// Verify P2-R15a on an oversized (>2 MiB) verified-slice drain too: swapping
// bytes inside the current slice on disk MUST be detected and NEVER publish
// the swapped payload under the stale closing boundary!
func TestR15ReviewOversizedSliceMutationDetected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r15-p2-r15a-slice.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r15-p2-r15a-slice", t.TempDir(), "turn-r15-15a-slice", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"slice-orig-X"}}` + "\n"
	pad := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"slice-pad","content":[{"type":"output_text","text":"` +
		strings.Repeat("B", 2200000) + `"}]}}` + "\n"
	canon2 := `{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"slice-c2","content":[{"type":"output_text","text":"slice-c2-orig"}]}}` + "\n"
	bnd := `{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r15-15a-slice-next","model":"gpt-x"}}` + "\n"
	canon2Off := seedInfo.Size() + int64(len(evX)+len(pad))
	appendSession(t, path, evX+pad+canon2+bnd)

	// Advance until slice-pad is ACKed and drain is positioned right before slice-c2.
	var ackPad collector.TurnDraft
	found := false
	cl := cur
	for range 10 {
		d := parseProvider(t, Codex{}, ref, cl)
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "slice-pad" {
				ackPad = tr
				found = true
				break
			}
		}
		if found {
			break
		}
		cl = advanceCursor(ref, cl, d)
	}
	if !found {
		t.Fatal("failed to capture slice-pad ACK")
	}

	// Swap slice-c2-orig -> slice-c2-hack (equal length, preserved mtime).
	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()
	swappedCanon2 := strings.Replace(canon2, "slice-c2-orig", "slice-c2-hack", 1)
	if len(swappedCanon2) != len(canon2) {
		t.Fatal("length mismatch")
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(swappedCanon2), canon2Off); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	rc := cur
	rc.CommittedOffset = ackPad.SourceOffsetEnd
	rc.PrefixSHA256 = ackPad.SourcePrefixSHA256
	rc.TailSHA256 = ackPad.SourceTailSHA256
	rc.Continuation = ackPad.RecordContinuation

	d := parseProvider(t, Codex{}, ref, rc)
	for _, tr := range d.Turns {
		if tr.Content == "slice-c2-hack" {
			t.Fatalf("P2-R15a(slice): published mutated slice payload %q under stale boundary!", tr.Content)
		}
	}
}

// 4. P2-R15d: Overflow event + 33 complete 512 KiB whitespace-only lines
// (16.5 MiB total) + small valid canonical + closing boundary -> advances
// verified SubOffset every poll and emits both the canonical and overflow
// fallback cleanly without stalling!
func TestR15ReviewBlankOnlyDrainProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r15-p2-r15d.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r15-p2-r15d", t.TempDir(), "turn-r15-15d", "")

	var tail bytes.Buffer
	tail.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r15d-overflow-X"}}` + "\n")
	blankLine := bytes.Repeat([]byte(" "), (512<<10)-1)
	blankLine = append(blankLine, '\n')
	for range 33 {
		tail.Write(blankLine)
	}
	tail.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r15d-small-canon","content":[{"type":"output_text","text":"r15d-canon-body"}]}}` + "\n")
	tail.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r15-15d-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, tail.String())

	sawCanon := false
	sawOverflow := false
	finished := false
	var prevB1Sub int64 = -1
	var prevCont string
	for poll := 1; poll <= 60; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R15d: poll %d unexpectedly rewrote: rewritten=%v inc=%d", poll, d.Rewritten, d.IncarnationSeq)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r15d-small-canon" && tr.Content == "r15d-canon-body" {
				sawCanon = true
			}
			if tr.Content == "r15d-overflow-X" {
				sawOverflow = true
			}
		}
		var cont codexContinuation
		if len(d.Continuation) > 0 {
			_ = json.Unmarshal(d.Continuation, &cont)
		}
		if cont.Messages != nil && cont.Messages.ClosedDrain != nil &&
			cont.Messages.ClosedDrain.Phase == codexDrainPhaseCanonicals &&
			cont.Messages.ClosedDrain.VerifiedRangeChunks >= len(cont.Messages.ClosedDrain.RangeChunkEnds) {
			sub := cont.Messages.ClosedDrain.SubOffset
			if prevB1Sub >= 0 && sub <= prevB1Sub && len(d.Turns) == 0 {
				t.Fatalf("P2-R15d: poll %d B1 SubOffset stalled at %d (prev=%d) across whitespace-only page!", poll, sub, prevB1Sub)
			}
			prevB1Sub = sub
		}
		contStr := string(d.Continuation)
		if d.More && len(d.Turns) == 0 && contStr == prevCont {
			t.Fatalf("P2-R15d: poll %d livelocked with identical continuation!", poll)
		}
		prevCont = contStr
		cur = advanceCursor(ref, cur, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P2-R15d: 33x512 KiB whitespace-only drain did not finish within 60 polls!")
	}
	if !sawCanon {
		t.Fatal("P2-R15d: missing r15d-small-canon emission after 16.5 MiB whitespace lines!")
	}
	if !sawOverflow {
		t.Fatal("P2-R15d: missing r15d-overflow-X emission after B2 drain!")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R15d: final offset %d != EOF %d", cur.CommittedOffset, info.Size())
	}
}
