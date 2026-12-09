package providers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// 1. P1-R13a: Rewriting bytes inside an ACKed B1 prefix rotates incarnation
// (IncarnationSeq == 2) rather than dropping the drain and replaying canon-0 in
// incarnation 1.
func TestR13ReviewChangedB1AckPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r13-p1-r13a.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r13-p1-r13a", t.TempDir(), "turn-r13-13a", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	var canon6Offset int64
	var canon6Line string
	for i := 0; i < 12; i++ {
		line := fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-%d","content":[{"type":"output_text","text":"body-%02d-aaaa"}]}}`+"\n",
			i, i,
		)
		if i == 5 {
			canon6Offset = seedInfo.Size() + int64(sb.Len())
			canon6Line = line
		}
		sb.WriteString(line)
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r13-13a-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// Parse once to capture the exact ACK continuation stamped on the 6th canonical (canon-5).
	delta1 := parseProvider(t, Codex{}, ref, cur)
	if len(delta1.Turns) < 6 {
		t.Fatalf("P1-R13a: expected >= 6 turns, got %d", len(delta1.Turns))
	}
	var ack6 collector.TurnDraft
	found := false
	for _, tr := range delta1.Turns {
		if tr.NativeEntryID == "canon-5" {
			ack6 = tr
			found = true
			break
		}
	}
	if !found || len(ack6.RecordContinuation) == 0 {
		t.Fatalf("P1-R13a: missing canon-5 ACK continuation in %#v", delta1.Turns)
	}

	// Resume cursor at canon-5's exact ACK continuation.
	resumedCur := cur
	resumedCur.CommittedOffset = ack6.SourceOffsetEnd
	resumedCur.PrefixSHA256 = ack6.SourcePrefixSHA256
	resumedCur.TailSHA256 = ack6.SourceTailSHA256
	resumedCur.Continuation = ack6.RecordContinuation

	// Rewrite only canon-5's body with equal-length bytes inside the ACKed B1 prefix.
	editedLine := strings.Replace(canon6Line, "body-05-aaaa", "body-05-zzzz", 1)
	if len(editedLine) != len(canon6Line) {
		t.Fatalf("length mismatch: %d != %d", len(editedLine), len(canon6Line))
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(editedLine), canon6Offset); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	delta2 := parseProvider(t, Codex{}, ref, resumedCur)
	if !delta2.Rewritten || delta2.IncarnationSeq != 2 {
		t.Fatalf("P1-R13a: expected rewrite to incarnation 2 on edited ACKed B1 prefix, got rewritten=%v inc=%d turns=%d",
			delta2.Rewritten, delta2.IncarnationSeq, len(delta2.Turns))
	}
}

// 2. P2-R9e: Capture `event(old-body), blank, boundary, canonical(tail)`,
// rewrite `old-body` to equal-length `new-body` with same mtime before
// discovery consumes the captured page -> digest comes strictly from exact
// visited stream, never authenticates stale in-memory body against new file hash.
func TestR13ReviewGapCanAuthenticateStaleInMemoryRange(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r13-p2-r9e.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r13-p2-r9e", t.TempDir(), "turn-r13-9e", "")
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	oldEv := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"old-body"}}` + "\n"
	newEv := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"new-body"}}` + "\n"
	if len(oldEv) != len(newEv) {
		t.Fatalf("length mismatch: %d != %d", len(oldEv), len(newEv))
	}
	appendSession(t, path,
		oldEv+
			"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r13-9e-next","model":"gpt-x"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"tail","content":[{"type":"output_text","text":"tail"}]}}`+"\n",
	)
	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()

	// Capture scan page BEFORE the in-place rewrite.
	scan, err := collector.ScanJSONL(ctx, path, cur)
	if err != nil {
		t.Fatal(err)
	}

	// Rewrite old-body -> new-body with identical length & mtime BEFORE discovery consumes scan.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(newEv), seedInfo.Size()); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	var saved codexContinuation
	decodeContinuation(cur, &saved)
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
		ctx, scan.Records, 0, "", false, fenceCoord, saved.TurnKey, saved.TurnSeq,
		time.Time{}, saved.ModelOffset, saved.HasModelOffset,
		messages, path, scan.FileID, scan.More, scan.StartOffset, scanCoord, scan.RangeSHA256, newCodexPollBudget(),
	)
	if !closed {
		t.Fatal("P2-R9e: expected boundary discovery from captured scan page")
	}

	// Drain init MUST reject because the single-pass stream digest (from old-body)
	// no longer matches the rewritten file bytes (new-body)!
	drainInit, okInit, _ := codexInitClosedDrain(
		ref, scan.FileID, fenceCoord, hit, saved.TurnKey,
		time.Time{}, saved.ModelOffset, saved.HasModelOffset, saved.Foreign, saved.OwnSessionKey, messages, newCodexPollBudget(), false,
	)
	if okInit || drainInit != nil {
		t.Fatalf("P2-R9e: drain init authenticated stale in-memory old-body range against rewritten new-body file!")
	}
}

// 3. P2-R10b: With 4 KiB already consumed in pollBudget, a 2 MiB verification
// yields BEFORE reading (verified=false, hitBudget=true, bytesLeft >= 0).
func TestR13ReviewVerificationEnforcesRemainingBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r13-p2-r10b.jsonl")
	payload := bytes.Repeat([]byte("a"), 2<<20)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, okH, err := collector.HashFileRange(path, "", 0, int64(len(payload)))
	if err != nil || !okH {
		t.Fatalf("HashFileRange failed: ok=%v err=%v", okH, err)
	}

	budget := newCodexPollBudget()
	if !budget.spendBytes(4096) {
		t.Fatal("expected initial 4 KiB spend to succeed")
	}
	beforeLeft := budget.bytesLeft

	verified, hitBudget := codexVerifyRangeChunksBounded(
		path, "", 0, []int64{int64(len(payload))}, []string{digest}, budget,
	)
	if verified || !hitBudget {
		t.Fatalf("P2-R10b: expected (verified=false, hitBudget=true), got verified=%v hitBudget=%v bytesLeft=%d",
			verified, hitBudget, budget.bytesLeft)
	}
	if budget.bytesLeft < 0 || budget.bytesLeft != beforeLeft {
		t.Fatalf("P2-R10b: bytesLeft went negative or mutated on refused verify: got %d, want %d", budget.bytesLeft, beforeLeft)
	}
}

// 4a. P2-R10e (ordinary deferred batches): Below-overflow 23 high-entropy
// events + boundary + session_meta(branch=future) + canonical -> gzip-split
// batch 1 has GitBranch="before" (matching its ACK watermark).
func TestR13ReviewDeferredBatchesUseCheckpointBranch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r13-p2-r10e-deferred.jsonl")

	writeSession(t, path,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r13-10e-def","cwd":%q,"git":{"branch":"before"}}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r13-10e-1","model":"gpt-x"}}`,
	)

	store := collector.NewMemoryCursorStore()
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		return collector.Authorization{
			Origin:          collector.OriginSymmetryRun,
			RepositorySlug:  "Team/Meta13",
			RunID:           "run-meta13",
			WorktreeRoot:    root,
			AuthFingerprint: strings.Repeat("7", 64),
		}, true, nil
	})
	uploader := &failAtAttemptUploader{failAt: 0}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Codex{}},
		Roots:     []string{root},
		Authority: auth,
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}
	baseAcked := len(uploader.acked)

	var sb strings.Builder
	for i := 1; i <= 23; i++ {
		body := fmt.Sprintf("d%02d:", i) + deterministicHighEntropy(fmt.Sprintf("r13-def-%02d", i), 28*1024)
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":%q}}`+"\n",
			body,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"turn_context","payload":{"turn_id":"turn-r13-10e-2","model":"gpt-x"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"session_meta","payload":{"id":"r13-10e-def","git":{"branch":"future"}}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"after-branch","content":[{"type":"output_text","text":"after-branch"}]}}` + "\n")
	appendSession(t, path, sb.String())

	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second wire batch to fail")
	}
	if len(uploader.acked) <= baseAcked {
		t.Fatal("P2-R10e: expected first wire batch to be ACKed")
	}
	batch1, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[baseAcked].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if batch1.Source.GitBranch != "before" {
		t.Fatalf("P2-R10e: deferred wire batch 1 got GitBranch=%q, want %q", batch1.Source.GitBranch, "before")
	}
}

// 4b. P2-R10e (B1 fence snapshot): After committing branch "committed" (while
// file header still has "header"), the next B1 fence snapshot preserves
// "committed" rather than regressing to discovery header "header".
func TestR13ReviewB1FenceSessionUsesCommittedBranch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r13-p2-r10e-fence.jsonl")

	lines := make([]string, 0, maxMessageLedger+5)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r13-10e-fence","cwd":%q,"git":{"branch":"header"}}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"session_meta","payload":{"id":"r13-10e-fence","git":{"branch":"committed"}}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r13-fence-1","model":"gpt-x"}}`,
	)
	for i := range maxMessageLedger {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)

	store := collector.NewMemoryCursorStore()
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		return collector.Authorization{
			Origin:          collector.OriginSymmetryRun,
			RepositorySlug:  "Team/Fence13",
			RunID:           "run-fence13",
			WorktreeRoot:    root,
			AuthFingerprint: strings.Repeat("8", 64),
		}, true, nil
	})
	uploader := &failAtAttemptUploader{failAt: 0}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Codex{}},
		Roots:     []string{root},
		Authority: auth,
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("seed sync failed: %v", err)
	}
	baseAcked := len(uploader.acked)

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	for i := 1; i <= 23; i++ {
		body := fmt.Sprintf("f%02d:", i) + deterministicHighEntropy(fmt.Sprintf("r13-f-%02d", i), 28*1024)
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"fc-%02d","content":[{"type":"output_text","text":%q}]}}`+"\n",
			i, body,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"session_meta","payload":{"id":"r13-10e-fence","git":{"branch":"future"}}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r13-fence-2","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second wire batch to fail")
	}
	if len(uploader.acked) <= baseAcked {
		t.Fatal("P2-R10e: expected first B1 wire batch to be ACKed")
	}
	batch1, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[baseAcked].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if batch1.Source.GitBranch != "committed" {
		t.Fatalf("P2-R10e: B1 fence batch got GitBranch=%q, want %q (not header!)", batch1.Source.GitBranch, "committed")
	}
}

// 5. P2-R11a: 512 proofs + `blank, event(X), canonical(X)` with no next turn ->
// immediately pairs and emits exact 1 native canonical(X).
func TestR13ReviewPairWithLeadingBlankLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r13-p2-r11a.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r13-p2-r11a", t.TempDir(), "turn-r13-11a", "")

	appendSession(t, path,
		"\n"+
			`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"leading-blank-X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-blank-X","content":[{"type":"output_text","text":"leading-blank-X"}]}}`+"\n",
	)

	delta := parseProvider(t, Codex{}, ref, cur)
	if len(delta.Turns) != 1 || delta.Turns[0].NativeEntryID != "canon-blank-X" || delta.Turns[0].Content != "leading-blank-X" {
		t.Fatalf("P2-R11a: got turns=%#v more=%v, want exact 1 native canonical(leading-blank-X)", delta.Turns, delta.More)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if delta.NextOffset != info.Size() {
		t.Fatalf("P2-R11a: NextOffset=%d != EOF %d", delta.NextOffset, info.Size())
	}
}

// 6. P2-R12c: `event(X)` at 14:00:03, unknown record at 14:00:12, 2,045 no-ops,
// untimestamped boundary at page end, untimestamped canonical on page 2 ->
// page-2 canonical gets 14:00:12, not session start 14:00:00.
func TestR13ReviewConsumedTimestampSurvivesBoundaryAtPageEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r13-p2-r12c.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r13-p2-r12c", t.TempDir(), "turn-r13-12c", "")

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:12Z","type":"unknown_top_level","payload":{"note":"ts-advance"}}` + "\n")
	for range 2045 {
		sb.WriteString(`{"type":"event_msg","payload":{"type":"token_count"}}` + "\n")
	}
	sb.WriteString(`{"type":"turn_context","payload":{"turn_id":"turn-r13-12c-next","model":"gpt-x"}}` + "\n")
	sb.WriteString(`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"page2-untimed","content":[{"type":"output_text","text":"page2-untimed"}]}}` + "\n")
	appendSession(t, path, sb.String())

	var emitted []collector.TurnDraft
	for range 16 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	wantTS := time.Date(2026, 9, 7, 14, 0, 12, 0, time.UTC)
	found := false
	for _, tr := range emitted {
		if tr.NativeEntryID == "page2-untimed" {
			found = true
			if !tr.OccurredAt.Equal(wantTS) {
				t.Fatalf("P2-R12c: page-2 untimestamped canonical got OccurredAt=%v, want %v", tr.OccurredAt, wantTS)
			}
		}
	}
	if !found {
		t.Fatalf("P2-R12c: did not find page2-untimed in %#v", emitted)
	}
}

// 7. P2-R13b: Post-fence fallback #1, same-turn model change + foreign
// session_meta, fallbacks #2 & #3, boundary; resume from fallback #2's exact
// ACK -> fallback #3 keeps Model="expected-model" and NativeSeedHint=true.
func TestR13ReviewB2AckKeepsModelAndNativeSeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r13-p2-r13b.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r13-p2-r13b", t.TempDir(), "turn-r13-13b", "")

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"fb-1"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r13-13b","model":"expected-model"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"session_meta","payload":{"id":"foreign-session-r13"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"event_msg","payload":{"type":"agent_message","message":"fb-2"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"event_msg","payload":{"type":"agent_message","message":"fb-3"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r13-13b-next","model":"gpt-after"}}`+"\n",
	)

	// Run once uninterrupted to confirm baseline and capture fb-2's exact ACK continuation.
	var allBase []collector.TurnDraft
	baseCur := cur
	for range 8 {
		d := parseProvider(t, Codex{}, ref, baseCur)
		allBase = append(allBase, d.Turns...)
		baseCur = advanceCursor(ref, baseCur, d)
		if !d.More {
			break
		}
	}
	var ack2 collector.TurnDraft
	found2 := false
	for _, tr := range allBase {
		if tr.Content == "fb-2" {
			ack2 = tr
			found2 = true
		}
		if tr.Content == "fb-3" {
			if tr.Model != "expected-model" || !tr.NativeSeedHint {
				t.Fatalf("baseline fb-3 got model=%q seed=%v, want expected-model / true", tr.Model, tr.NativeSeedHint)
			}
		}
	}
	if !found2 || len(ack2.RecordContinuation) == 0 {
		t.Fatalf("P2-R13b: missing fb-2 ACK continuation in %#v", allBase)
	}

	// Resume from fb-2's exact ACK continuation on unchanged file bytes.
	resCur := cur
	resCur.CommittedOffset = ack2.SourceOffsetEnd
	resCur.PrefixSHA256 = ack2.SourcePrefixSHA256
	resCur.TailSHA256 = ack2.SourceTailSHA256
	resCur.Continuation = ack2.RecordContinuation

	var resumed []collector.TurnDraft
	for range 8 {
		d := parseProvider(t, Codex{}, ref, resCur)
		resumed = append(resumed, d.Turns...)
		resCur = advanceCursor(ref, resCur, d)
		if !d.More {
			break
		}
	}
	fb3Count := 0
	for _, tr := range resumed {
		if tr.Content == "fb-1" || tr.Content == "fb-2" {
			t.Fatalf("P2-R13b: replayed already-ACKed fallback %q on resume", tr.Content)
		}
		if tr.Content == "fb-3" {
			fb3Count++
			if tr.Model != "expected-model" || !tr.NativeSeedHint {
				t.Fatalf("P2-R13b: resumed fb-3 got Model=%q NativeSeedHint=%v, want expected-model / true",
					tr.Model, tr.NativeSeedHint)
			}
		}
	}
	if fb3Count != 1 {
		t.Fatalf("P2-R13b: resumed fb-3 emitted %d times, want 1", fb3Count)
	}
}
