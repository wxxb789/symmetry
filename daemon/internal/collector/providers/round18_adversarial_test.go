package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// 1a. P1-R18a: A progressing probe with a saved prefix over 1 MiB MUST NOT
// skip prefix verification and reuse stale PairEligible to emit a canonical
// across an equal-length, same-mtime boundary mutation in the middle!
func TestR18LongSavedPrefixAllowsPairAcrossChangedBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r18-p1-r18a-long.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r18-p1-r18a-long", t.TempDir(), "turn-old", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r18a-long-target"}}` + "\n"
	const shortNoop = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","turn_id":"turn-old"}}` + "\n"
	const swapTask = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-new"}}` + "\n"
	// Make equal length by padding shortNoop slightly if needed.
	const shortNoopEq = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count ","turn_id":"turn-old"}}` + "\n"
	if len(shortNoopEq) != len(swapTask) {
		t.Fatalf("len mismatch: %d vs %d", len(shortNoopEq), len(swapTask))
	}
	_ = shortNoop

	var tail bytes.Buffer
	tail.WriteString(evX)
	var midOff int64
	for i := range 2047 {
		if i == 1000 {
			midOff = seedInfo.Size() + int64(tail.Len())
		}
		tail.WriteString(shortNoopEq)
	}
	paddedNoop := `{"timestamp":"2026-09-07T14:00:05Z","type":"event_msg","payload":{"type":"token_count","pad":"` +
		strings.Repeat("P", 700) + `"}}` + "\n"
	for range 2048 {
		tail.WriteString(paddedNoop)
	}
	bigCanon := `{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r18a-long-canon","pad":"` +
		strings.Repeat("C", 2200000) + `","content":[{"type":"output_text","text":"r18a-long-target"}]}}` + "\n"
	tail.WriteString(bigCanon)
	appendSession(t, path, tail.String())

	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()

	// Advance until Resolution has >1 MiB saved prefix.
	cl := cur
	reachedLong := false
	for poll := 1; poll <= 10; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R18a(long): unexpected rotation before edit on poll %d", poll)
		}
		cl = advanceCursor(ref, cl, d)
		var cont codexContinuation
		decodeContinuation(cl, &cont)
		if cont.Messages != nil && cont.Messages.Resolution != nil {
			rp := cont.Messages.Resolution
			if len(rp.ChunkEnds) > 0 && rp.ChunkEnds[len(rp.ChunkEnds)-1]-rp.FenceOffset > codexDrainPollMaxBytes/2 {
				reachedLong = true
				break
			}
		}
	}
	if !reachedLong {
		t.Fatal("P1-R18a(long): failed to reach >1 MiB saved probe prefix")
	}

	// Mutate ONLY the middle token_count -> equal-length task_started,
	// preserving file ID, size, and mtime!
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(swapTask), midOff); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	// Drain to completion: MUST NOT pair/emit r18a-long-canon across the new
	// task_started boundary! The old-turn fallback MUST emit before bigCanon.
	gotFallback := 0
	gotCanon := 0
	finished := false
	for poll := 1; poll <= 30; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R18a(long): poll %d rotated incarnation unexpectedly", poll)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r18a-long-canon" {
				if gotFallback == 0 {
					t.Fatalf("P1-R18a(long): poll %d paired/emitted r18a-long-canon across mutated >1 MiB boundary!", poll)
				}
				gotCanon++
			} else if tr.Content == "r18a-long-target" {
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
		t.Fatal("P1-R18a(long): did not finish cleanly within 30 polls")
	}
	if gotFallback != 1 || gotCanon != 1 {
		t.Fatalf("P1-R18a(long): expected 1 fallback + 1 canonical across boundary, got fallback=%d canon=%d",
			gotFallback, gotCanon)
	}
}

// 1b. P1-R18a: An unchanged saturated turn + unmatched event + 2,047 short
// no-ops + 2.2 MiB matching canonical at EOF MUST emit the canonical without
// livelocking!
func TestR18StableOpenOversizedImmediatePair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r18-p1-r18a-stable.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r18-p1-r18a-stable", t.TempDir(), "turn-stable", "")

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r18a-stable-target"}}` + "\n"
	const shortNoop = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	var tail bytes.Buffer
	tail.WriteString(evX)
	for range 2047 {
		tail.WriteString(shortNoop)
	}
	bigCanon := `{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r18a-stable-canon","pad":"` +
		strings.Repeat("S", 2200000) + `","content":[{"type":"output_text","text":"r18a-stable-target"}]}}` + "\n"
	tail.WriteString(bigCanon)
	appendSession(t, path, tail.String())

	cl := cur
	gotCanon := 0
	finished := false
	for poll := 1; poll <= 20; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P1-R18a(stable): poll %d rotated incarnation unexpectedly", poll)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r18a-stable-canon" {
				gotCanon++
			}
		}
		cl = advanceCursor(ref, cl, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P1-R18a(stable): livelocked on unchanged open-turn oversized immediate pair")
	}
	if gotCanon != 1 {
		t.Fatalf("P1-R18a(stable): expected r18a-stable-canon once, got %d", gotCanon)
	}
}

// 2. P1-R18b: A deferred oversized event_msg (2.2 MiB) with a committed prior
// turn_context model MUST reconstruct both event and model at EOF without
// livelocking or dropping the event or model!
func TestR18DeferredOversizedEventWithModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r18-p1-r18b.jsonl")
	cwd := t.TempDir()
	page1 := `{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r18-p1-r18b","cwd":"` + strings.ReplaceAll(cwd, `\`, `\\`) + `"}}` + "\n" +
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-r18b-model"}}` + "\n"
	if err := os.WriteFile(path, []byte(page1), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := refFor(path, "r18-p1-r18b")
	cur := collector.SourceCursor{}
	d1 := parseProvider(t, Codex{}, ref, cur)
	cur = advanceCursor(ref, cur, d1)

	bigEv := `{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"` +
		strings.Repeat("E", 2200000) + `"}}` + "\n"
	shortNoop := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n"
	appendSession(t, path, bigEv+shortNoop)

	gotFallback := 0
	finished := false
	for poll := 1; poll <= 12; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		for _, tr := range d.Turns {
			if len(tr.Content) == 2200000 {
				if tr.Model != "gpt-r18b-model" {
					t.Fatalf("P1-R18b: poll %d emitted oversized deferred fallback with model=%q, want %q",
						poll, tr.Model, "gpt-r18b-model")
				}
				gotFallback++
			}
		}
		cur = advanceCursor(ref, cur, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("P1-R18b: livelocked reconstructing deferred oversized event with saved model")
	}
	if gotFallback != 1 {
		t.Fatalf("P1-R18b: expected 1 oversized deferred fallback, got %d", gotFallback)
	}
}

// 3. P1-R18c: An overflow drain with 101 unmatched events + unrelated canonical
// + 2.2 MiB closing boundary mutated from turn_context -> equal-length
// unknown_type (preserving file ID, size, mtime) MUST NOT emit 100 stale
// fallback drafts!
func TestR18BoundaryChangedAfterDedicatedVerification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r18-p1-r18c.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r18-p1-r18c", t.TempDir(), "turn-r18-18c", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	for i := range 101 {
		body.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r18c-fb-` + itoa(i) + `"}}` + "\n")
	}
	canon := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r18c-canon","content":[{"type":"output_text","text":"r18c-unrelated-canon"}]}}` + "\n"
	body.WriteString(canon)
	bndOff := seedInfo.Size() + int64(body.Len())
	origBnd := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r18-18c-next","model":"gpt-x","pad":"` +
		strings.Repeat("B", 2200000) + `"}}` + "\n"
	swapBnd := `{"timestamp":"2026-09-07T14:00:05Z","type":"unknown_type","payload":{"turn_id":"turn-r18-18c-next","model":"gpt-x","pad":"` +
		strings.Repeat("B", 2200000) + `"}}` + "\n"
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

	// Advance until B1 finishes and B2 is ready (has ClosedDrain in phase b2
	// with Chunk or VerifiedRangeChunks == len(RangeChunkEnds)) BEFORE any
	// fallback has been emitted.
	cl := cur
	readyBeforeSwap := false
	for poll := 1; poll <= 15; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		for _, tr := range d.Turns {
			if strings.HasPrefix(tr.Content, "r18c-fb-") {
				// If B2 already emitted on the same poll where it verified the
				// intact boundary, that is valid ONLY BEFORE mutation — let's
				// rewind to the previous cursor right before B2 published!
				readyBeforeSwap = true
				break
			}
		}
		if readyBeforeSwap {
			break
		}
		cl = advanceCursor(ref, cl, d)
		var cont codexContinuation
		decodeContinuation(cl, &cont)
		if cont.Messages != nil && cont.Messages.ClosedDrain != nil &&
			cont.Messages.ClosedDrain.Phase == codexDrainPhaseFallbacks &&
			cont.Messages.ClosedDrain.VerifiedRangeChunks == len(cont.Messages.ClosedDrain.RangeChunkEnds) {
			readyBeforeSwap = true
			break
		}
	}
	if !readyBeforeSwap {
		t.Fatal("P1-R18c: failed to reach B2 pre-publication state")
	}

	// Mutate ONLY the closing 2.2 MiB turn_context -> equal-length unknown_type,
	// preserving file ID, size, and exact mtime!
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(swapBnd[:64]), bndOff); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	// Poll from cl: MUST NOT emit ANY stale r18c-fb-* fallback drafts!
	for poll := 1; poll <= 15; poll++ {
		d := parseProvider(t, Codex{}, ref, cl)
		for _, tr := range d.Turns {
			if strings.HasPrefix(tr.Content, "r18c-fb-") {
				t.Fatalf("P1-R18c: poll %d published stale fallback %q after closing boundary mutated (turns=%d, rewritten=%v, inc=%d)!",
					poll, tr.Content, len(d.Turns), d.Rewritten, d.IncarnationSeq)
			}
		}
		if d.NextOffset >= origInfo.Size() {
			t.Fatalf("P1-R18c: poll %d committed stale mutated boundary offset %d >= %d!", poll, d.NextOffset, origInfo.Size())
		}
		cl = advanceCursor(ref, cl, d)
		if !d.More {
			break
		}
	}
}

// 4. P2-R18d: A same-session session_meta with git.branch before a 2.2 MiB
// closing boundary MUST finalize, apply git.branch, and advance the main
// cursor without livelocking!
func TestR18LargeClosingBoundaryWithDeferredSessionMeta(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r18-p2-r18d.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r18-p2-r18d", t.TempDir(), "turn-r18-18d", "")

	evX := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"r18d-fallback"}}` + "\n"
	meta := `{"timestamp":"2026-09-07T14:00:04Z","type":"session_meta","payload":{"id":"r18-p2-r18d","git":{"branch":"feat/r18d-branch"}}}` + "\n"
	canon := `{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"r18d-canon","content":[{"type":"output_text","text":"r18d-canon-text"}]}}` + "\n"
	bigBnd := `{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r18-18d-next","model":"gpt-x","pad":"` +
		strings.Repeat("B", 2200000) + `"}}` + "\n"
	appendSession(t, path, evX+meta+canon+bigBnd)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	gotCanon := 0
	gotFallback := 0
	finished := false
	finalBranch := ""
	for poll := 1; poll <= 25; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		if d.Rewritten || d.IncarnationSeq != 1 {
			t.Fatalf("P2-R18d: poll %d rotated incarnation unexpectedly", poll)
		}
		for _, tr := range d.Turns {
			if tr.NativeEntryID == "r18d-canon" {
				gotCanon++
			}
			if tr.Content == "r18d-fallback" {
				gotFallback++
			}
		}
		if d.Session != nil {
			finalBranch = d.Session.GitBranch
		}
		cur = advanceCursor(ref, cur, d)
		if !d.More {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatalf("P2-R18d: livelocked finalizing deferred session_meta behind 2.2 MiB closing boundary (offset=%d size=%d)",
			cur.CommittedOffset, info.Size())
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R18d: main cursor offset=%d, want %d", cur.CommittedOffset, info.Size())
	}
	if gotCanon != 1 || gotFallback != 1 {
		t.Fatalf("P2-R18d: expected 1 canon + 1 fallback, got canon=%d fallback=%d", gotCanon, gotFallback)
	}
	if finalBranch != "feat/r18d-branch" {
		t.Fatalf("P2-R18d: expected deferred session_meta git.branch=%q, got %q", "feat/r18d-branch", finalBranch)
	}
}

// 5. P2-R18e: A valid read_file tool call padded to 32 KiB (above the old 16 KiB
// prefetch cap) followed by a 2.2 MiB result MUST emit the result with full
// tool attribution and zero livelock!
func TestR18LargeResultAfterMediumCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r18-p2-r18e.jsonl")
	cwd := t.TempDir()
	page1 := `{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r18-p2-r18e","cwd":"` + strings.ReplaceAll(cwd, `\`, `\\`) + `"}}` + "\n" +
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5.4-codex"}}` + "\n" +
		`{"timestamp":"2026-09-07T14:00:02Z","type":"response_item","payload":{"type":"function_call","call_id":"call-r18e","name":"read_file","pad":"` +
		strings.Repeat("Q", 32768) + `","arguments":"{\"path\":\"src/r18e.go\"}"}}` + "\n"
	if err := os.WriteFile(path, []byte(page1), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := refFor(path, "r18-p2-r18e")
	cur := collector.SourceCursor{}
	d1 := parseProvider(t, Codex{}, ref, cur)
	cur = advanceCursor(ref, cur, d1)

	bigOut := `{"timestamp":"2026-09-07T14:00:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-r18e","output":"` +
		strings.Repeat("O", 2200000) + `"}}` + "\n"
	appendSession(t, path, bigOut)

	gotRes := false
	finished := false
	for poll := 1; poll <= 10; poll++ {
		d := parseProvider(t, Codex{}, ref, cur)
		if d.Unsupported != 0 {
			t.Fatalf("P2-R18e: poll %d reported Unsupported=%d (dropped tool attribution!)", poll, d.Unsupported)
		}
		for _, tr := range d.Turns {
			if tr.Role == collector.RoleToolResult && tr.ParentEntryID == "call-r18e" {
				if tr.ToolClass != collector.ToolClassFile || tr.ToolName != "read_file" || tr.TargetOverflow || len(tr.ToolTargets) != 1 || tr.ToolTargets[0].Path != "src/r18e.go" {
					t.Fatalf("P2-R18e: poll %d lost tool attribution: class=%q name=%q overflow=%v targets=%v",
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
		t.Fatalf("P2-R18e: expected complete tool_result emission, finished=%v gotRes=%v", finished, gotRes)
	}
}

// 6. P2-R18f: After charging a 64 KiB record in this poll, reading a 2.2 MiB
// model context MUST yield on budget instead of exceeding the 2 MiB cap!
func TestR18OversizedModelAfterSmallRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r18-p2-r18f.jsonl")
	bigModelTC := `{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-big-r18f","pad":"` +
		strings.Repeat("M", 2200000) + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(bigModelTC), 0o600); err != nil {
		t.Fatal(err)
	}

	budget := newCodexPollBudget()
	if !budget.spendRecord(65536) {
		t.Fatal("failed to charge 64 KiB record")
	}
	m, hitBud := reconstructCodexModelMode(path, 0, "", budget, true)
	if !hitBud {
		t.Fatalf("P2-R18f: expected oversized model read after 64 KiB record to yield on budget, got model=%q bytesConsumed=%d",
			m, budget.bytesConsumed)
	}
	if budget.bytesConsumed > codexDrainPollMaxBytes {
		t.Fatalf("P2-R18f: oversized model read after 64 KiB record exceeded 2 MiB budget: bytesConsumed=%d > %d",
			budget.bytesConsumed, codexDrainPollMaxBytes)
	}
}
