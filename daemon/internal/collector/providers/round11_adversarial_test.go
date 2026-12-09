package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// 1. P1-R9b: 512 published + `event(X), 100 canonicals, canonical(X), boundary`;
// ACK 100 canonicals, fail next, truncate before `canonical(X)`, append new
// boundary + later message, revoke -> ZERO replay of the 100 canonicals, exact
// 1 X, exact 1 later message (all in incarnation 1).
func TestCodexR11P1R9bPreserveAckedB1CanonicalsAcrossSuffixTruncation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r11-p1-r9b.jsonl")

	lines := make([]string, 0, maxMessageLedger+4)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r11-p1-r9b","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r11-r9b","model":"gpt-x"}}`,
	)
	for i := range maxMessageLedger {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)

	store := collector.NewMemoryCursorStore()
	slug := "Team/Old"
	fp := strings.Repeat("1", 64)
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		return collector.Authorization{
			Origin:          collector.OriginSymmetryRun,
			RepositorySlug:  slug,
			RunID:           "run-" + slug,
			WorktreeRoot:    root,
			AuthFingerprint: fp,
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
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fenceOffset := seedInfo.Size()

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	for i := 1; i <= 100; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"unrel-%03d","content":[{"type":"output_text","text":"unrel-%03d"}]}}`+"\n",
			i, i,
		))
	}
	beforeCanonXSize := fenceOffset + int64(sb.Len())
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-X","content":[{"type":"output_text","text":"X"}]}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r11-r9b-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second batch upload to fail")
	}

	if err := os.Truncate(path, beforeCanonXSize); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r11-r9b-after","model":"gpt-x"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:08Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"later-msg","content":[{"type":"output_text","text":"later-after-trunc"}]}}`+"\n",
	)

	slug = "Team/New"
	fp = strings.Repeat("2", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation + truncate failed: %v", err)
	}

	counts := make(map[string]int, 104)
	for _, enc := range uploader.acked {
		if enc.IncarnationSeq != 1 {
			t.Fatalf("P1-R9b: expected incarnation 1, got %d", enc.IncarnationSeq)
		}
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			counts[turn.ContentText]++
		}
	}
	for i := 1; i <= 100; i++ {
		key := fmt.Sprintf("unrel-%03d", i)
		if counts[key] != 1 {
			t.Fatalf("P1-R9b: accepted canonical %q emitted %d times (replayed!), want exact 1", key, counts[key])
		}
	}
	if counts["X"] != 1 || counts["later-after-trunc"] != 1 {
		t.Fatalf("P1-R9b: counts[X]=%d counts[later]=%d, want 1 and 1", counts["X"], counts["later-after-trunc"])
	}
}

// 2. P2-R9e: 6,000 no-ops, probe past 4,096, replace no-op 2,300 with
// equal-length distinct boundary AND restore exact original mtime -> boundary
// is detected by content verification and X emits.
func TestCodexR11P2R9eSameMtimeEqualLengthMiddleRewriteDetected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r11-p2-r9e.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r11-p2-r9e", t.TempDir(), "turn-r11-r9e", "")

	boundaryLine := `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-same-mtime-rewritten","model":"gpt-x"}}` + "\n"
	noopLine := `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"xxxxxxxxxxxxxxxxxxxxxxxxxxxx"}}` + "\n"
	if diff := len(boundaryLine) - len(noopLine); diff > 0 {
		noopLine = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("x", 28+diff) + `"}}` + "\n"
	} else if diff < 0 {
		boundaryLine = `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-same-mtime-` + strings.Repeat("a", -diff) + `rewritten","model":"gpt-x"}}` + "\n"
	}
	if len(noopLine) != len(boundaryLine) {
		t.Fatalf("length mismatch: noop=%d boundary=%d", len(noopLine), len(boundaryLine))
	}

	evLine := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"same-mtime-X"}}` + "\n"
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	noopStartOffset := seedInfo.Size() + int64(len(evLine))

	var sb strings.Builder
	sb.Grow(len(evLine) + 6000*len(noopLine))
	sb.WriteString(evLine)
	for range 6000 {
		sb.WriteString(noopLine)
	}
	appendSession(t, path, sb.String())

	// Capture exact original mtime BEFORE rewrite.
	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()

	// Poll 1: probes past record 4,096.
	poll1 := parseProvider(t, Codex{}, ref, cur)
	if !poll1.More {
		t.Fatal("P2-R9e: expected poll 1 More=true")
	}
	cur = advanceCursor(ref, cur, poll1)

	// Overwrite no-op #2300 in place with equal-length distinct boundary AND
	// restore exact original mtime!
	rewriteOffset := noopStartOffset + int64(2300)*int64(len(noopLine))
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(boundaryLine), rewriteOffset); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	var emitted []collector.TurnDraft
	for range 32 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	foundX := false
	for _, turn := range emitted {
		if turn.Content == "same-mtime-X" {
			foundX = true
		}
	}
	if !foundX {
		t.Fatalf("P2-R9e: equal-length same-mtime middle boundary rewrite was missed! emitted=%#v", emitted)
	}
}

// 3. P2-R10b: Verify strict per-poll work budget (`More=true` after hitting
// per-poll record budget on a mirrored/no-op-heavy closed turn, even when a
// B2 chunk emits 0 turns because every event was mirrored).
func TestCodexR11P2R10bStrictPerPollWorkBudgetOnMirroredClosedTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r11-p2-r10b.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r11-p2-r10b", t.TempDir(), "turn-r11-r10b", "")

	// Build a closed turn with 300 mirrored events + 3,000 no-ops + 300
	// matching canonicals + boundary so B2 scans > codexDrainPollMaxRecords
	// while emitting 0 turns!
	var sb strings.Builder
	const nMirrored = 300
	for i := 1; i <= nMirrored; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"mir-%04d"}}`+"\n",
			i,
		))
	}
	for range 3000 {
		sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n")
	}
	for i := 1; i <= nMirrored; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"mir-c-%04d","content":[{"type":"output_text","text":"mir-%04d"}]}}`+"\n",
			i, i,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r11-r10b-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	zeroTurnB2Yields := 0
	var emitted []collector.TurnDraft
	for range 128 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		var cont codexContinuation
		if len(delta.Continuation) > 0 {
			_ = json.Unmarshal(delta.Continuation, &cont)
		}
		if len(delta.Turns) == 0 && delta.More && cont.Messages != nil && cont.Messages.ClosedDrain != nil && cont.Messages.ClosedDrain.Phase == codexDrainPhaseFallbacks {
			zeroTurnB2Yields++
		}
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	if zeroTurnB2Yields == 0 {
		t.Fatalf("P2-R10b: expected at least one bounded B2 zero-turn yield (More=true) on mirrored/no-op-heavy closed turn")
	}
	if len(emitted) != nMirrored {
		t.Fatalf("P2-R10b: emitted %d turns, want %d canonicals", len(emitted), nMirrored)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R10b: final offset %d != EOF %d", cur.CommittedOffset, info.Size())
	}
}

// 4. P2-R10c: 512 published + 101 overflow events + boundary; ACK first 100
// fallbacks; truncate closing boundary & append `canonical(overflow-000),
// replacement boundary` -> zero duplicate logical events in incarnation 1
// (triggers rewrite / incarnation increment).
func TestCodexR11P2R10cBoundaryRewriteAfterPartialB2TriggersIncarnationIncrement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r11-p2-r10c.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r11-p2-r10c", t.TempDir(), "turn-r11-r10c", "")

	var sb strings.Builder
	for i := range 101 {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"overflow-%03d"}}`+"\n",
			i,
		))
	}
	beforeBoundaryOffset := cur.CommittedOffset + int64(sb.Len())
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r11-r10c-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// Poll 1: B1 finishes (0 canonicals), B2 publishes first 100 fallbacks
	// with More=true and records ReliedRange for [FenceOffset, BoundaryEndOff).
	poll1 := parseProvider(t, Codex{}, ref, cur)
	if len(poll1.Turns) != 100 || !poll1.More {
		t.Fatalf("P2-R10c poll 1: got %d turns More=%v, want 100 More=true", len(poll1.Turns), poll1.More)
	}
	if poll1.IncarnationSeq != 1 {
		t.Fatalf("P2-R10c poll 1: incarnation=%d, want 1", poll1.IncarnationSeq)
	}
	cur = advanceCursor(ref, cur, poll1)

	// Truncate ONLY the closing boundary and append `canonical(overflow-000)` +
	// replacement boundary while keeping all 101 events intact.
	if err := os.Truncate(path, beforeBoundaryOffset); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-ov-000","content":[{"type":"output_text","text":"overflow-000"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r11-r10c-repl","model":"gpt-x"}}`+"\n",
	)

	inc1Counts := make(map[string]int, 101)
	for _, turn := range poll1.Turns {
		inc1Counts[turn.Content]++
	}
	sawRewrite := false
	inc2Counts := make(map[string]int, 101)
	for range 32 {
		delta := parseProvider(t, Codex{}, ref, cur)
		if delta.Rewritten {
			sawRewrite = true
		}
		for _, turn := range delta.Turns {
			if delta.IncarnationSeq == 1 {
				inc1Counts[turn.Content]++
			} else {
				inc2Counts[turn.Content]++
			}
		}
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	for msg, cnt := range inc1Counts {
		if cnt > 1 {
			t.Fatalf("P2-R10c: duplicate logical event %q emitted %d times in incarnation 1", msg, cnt)
		}
	}
	if !sawRewrite || cur.IncarnationSeq != 2 {
		t.Fatalf("P2-R10c: expected rewrite into incarnation 2, got sawRewrite=%v inc=%d", sawRewrite, cur.IncarnationSeq)
	}
	for i := range 101 {
		msg := fmt.Sprintf("overflow-%03d", i)
		if inc2Counts[msg] != 1 {
			t.Fatalf("P2-R10c: incarnation 2 count for %q = %d, want 1", msg, inc2Counts[msg])
		}
	}
}

// 5. P2-R10e: branch `before` + `event(X), session_meta(branch=future), 101
// canonicals, boundary` -> first delta (`More=true` at fence) keeps
// `delta.Session.GitBranch == "before"`, NEVER `"future"`. Once the boundary
// finally commits, `"future"` applies cleanly.
func TestCodexR11P2R10eDeferredB1MetadataIsolatedUntilCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r11-p2-r10e.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r11-p2-r10e", t.TempDir(), "turn-r11-r10e", "before")

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"session_meta","payload":{"id":"r11-p2-r10e","git":{"branch":"future"}}}` + "\n")
	for i := 1; i <= 101; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-%03d","content":[{"type":"output_text","text":"canon-%03d"}]}}`+"\n",
			i, i,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r11-r10e-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// First B1 delta pauses at fence with More=true -> MUST NOT leak "future"!
	poll1 := parseProvider(t, Codex{}, ref, cur)
	if len(poll1.Turns) != 100 || !poll1.More {
		t.Fatalf("P2-R10e poll 1: got %d turns More=%v, want 100 More=true", len(poll1.Turns), poll1.More)
	}
	if poll1.NextOffset != cur.CommittedOffset {
		t.Fatalf("P2-R10e poll 1: expected cursor at fence %d, got %d", cur.CommittedOffset, poll1.NextOffset)
	}
	if poll1.Session == nil || poll1.Session.GitBranch != "before" {
		t.Fatalf("P2-R10e poll 1: deferred B1 leaked GitBranch=%q, want %q", poll1.Session.GitBranch, "before")
	}

	// Finish draining through boundary commit -> "future" now applies!
	cur = advanceCursor(ref, cur, poll1)
	var finalBranch string
	for range 16 {
		delta := parseProvider(t, Codex{}, ref, cur)
		if delta.Session != nil {
			finalBranch = delta.Session.GitBranch
		}
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	if finalBranch != "future" {
		t.Fatalf("P2-R10e final committed branch = %q, want %q", finalBranch, "future")
	}
}

// 6. P2-R10f: First parse of all-untimestamped session entering drain ->
// `OccurredAt` is zero (NOT year 1754 from `time.Time{}.UnixNano()`!).
func TestCodexR11P2R10fUntimestampedDrainPreservesZeroTimeNot1754(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r11-p2-r10f.jsonl")
	lines := make([]string, 0, maxMessageLedger+6)
	lines = append(lines,
		`{"type":"session_meta","payload":{"id":"r11-p2-r10f"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-notime","model":"gpt-x"}}`,
	)
	for i := range maxMessageLedger {
		lines = append(lines, fmt.Sprintf(
			`{"type":"event_msg","payload":{"type":"agent_message","message":"seed-notime-%03d"}}`,
			i,
		))
	}
	lines = append(lines,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"overflow-notime"}}`,
		`{"type":"turn_context","payload":{"turn_id":"turn-notime-next","model":"gpt-x"}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "r11-p2-r10f")

	var cur collector.SourceCursor
	var emitted []collector.TurnDraft
	for range 16 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	foundOverflow := false
	for _, turn := range emitted {
		if !turn.OccurredAt.IsZero() {
			t.Fatalf("P2-R10f: untimestamped turn %q got non-zero OccurredAt=%v (year %d), want zero time.Time",
				turn.Content, turn.OccurredAt, turn.OccurredAt.Year())
		}
		if turn.Content == "overflow-notime" {
			foundOverflow = true
		}
	}
	if !foundOverflow {
		t.Fatal("P2-R10f: overflow-notime turn was not emitted")
	}
}

// 7. P2-R11a: 512 published + `event(X), same-turn turn_context, canonical(X)`
// with NO next turn -> immediately emits exact 1 native `canonical(X)` turn
// and advances cursor safely past `canonical(X)`.
func TestCodexR11P2R11aPairedLastTurnWithNoNextTurnEmitsImmediately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r11-p2-r11a.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r11-p2-r11a", t.TempDir(), "turn-r11-a", "")

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"final-pair"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r11-a","model":"gpt-y"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-final-pair","content":[{"type":"output_text","text":"final-pair"}]}}`+"\n",
	)

	poll2 := parseProvider(t, Codex{}, ref, cur)
	if len(poll2.Turns) != 1 {
		t.Fatalf("P2-R11a: turns=%d, want 1 immediately without waiting for a next turn: %#v", len(poll2.Turns), poll2.Turns)
	}
	if poll2.Turns[0].NativeEntryID != "canon-final-pair" || poll2.Turns[0].Content != "final-pair" || poll2.Turns[0].Model != "gpt-y" {
		t.Fatalf("P2-R11a: unexpected turn: %+v", poll2.Turns[0])
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if poll2.NextOffset != info.Size() {
		t.Fatalf("P2-R11a: cursor NextOffset=%d, want EOF %d", poll2.NextOffset, info.Size())
	}
}

// 8. P2-R11b: Two independent closed-turn drains running concurrently in
// goroutines under `go test -race` -> zero data races.
func TestR11ParallelClosedDrains(t *testing.T) {
	runDrain := func(workerIdx int) error {
		dir := t.TempDir()
		path := filepath.Join(dir, fmt.Sprintf("parallel-%d.jsonl", workerIdx))
		sid := fmt.Sprintf("r11-par-%d", workerIdx)
		lines := make([]string, 0, maxMessageLedger+4)
		lines = append(lines,
			fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":%q}}`, sid, dir),
			`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-par","model":"gpt-x"}}`,
		)
		for i := range maxMessageLedger {
			lines = append(lines, fmt.Sprintf(
				`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%d"}}`,
				i,
			))
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			return err
		}
		ref := refFor(path, sid)
		poll1, err := Codex{}.ParseIncremental(context.Background(), ref, collector.SourceCursor{})
		if err != nil {
			return err
		}
		cur := advanceCursor(ref, collector.SourceCursor{}, poll1)

		var sb strings.Builder
		for i := 1; i <= 150; i++ {
			sb.WriteString(fmt.Sprintf(
				`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"par-%d-%03d"}}`+"\n",
				workerIdx, i,
			))
		}
		for i := 1; i <= 150; i++ {
			sb.WriteString(fmt.Sprintf(
				`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"pc-%d-%03d","content":[{"type":"output_text","text":"par-%d-%03d"}]}}`+"\n",
				workerIdx, i, workerIdx, i,
			))
		}
		sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-par-next","model":"gpt-x"}}` + "\n")
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(sb.String()); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}

		total := 0
		for range 32 {
			delta, err := Codex{}.ParseIncremental(context.Background(), ref, cur)
			if err != nil {
				return err
			}
			total += len(delta.Turns)
			cur = advanceCursor(ref, cur, delta)
			if !delta.More {
				break
			}
		}
		if total != 150 {
			return fmt.Errorf("worker %d emitted %d turns, want 150", workerIdx, total)
		}
		return nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for w := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := runDrain(idx); err != nil {
				errs <- err
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
