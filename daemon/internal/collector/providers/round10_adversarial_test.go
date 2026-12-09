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

func seedCodex512Turn(t *testing.T, path, sessionID, cwd, turnID, branch string) (collector.SourceRef, collector.SourceCursor) {
	t.Helper()
	lines := make([]string, 0, maxMessageLedger+4)
	if branch != "" {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":%q,"git":{"branch":%q}}}`,
			sessionID, cwd, branch,
		))
	} else {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":%q}}`,
			sessionID, cwd,
		))
	}
	if turnID != "" {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":%q,"model":"gpt-x"}}`,
			turnID,
		))
	}
	for i := range maxMessageLedger {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-%d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, sessionID)
	ref.CWD = cwd
	if branch != "" {
		ref.GitBranch = branch
	}
	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("seed poll turns = %d, want %d", len(poll1.Turns), maxMessageLedger)
	}
	return ref, advanceCursor(ref, collector.SourceCursor{}, poll1)
}

// 1. P1-R9a: 512 published + `event(X), canonical(seed-0), event(X), canonical(X), boundary`
// MUST emit exact 2 X turns (one canonical + one fallback), never letting
// ordinary pending pairing steal a mirror claimed by an earlier overflow event.
func TestCodexR10P1R9aSingleCanonicalOwnerExactTwoXTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p1-r9a.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r10-p1-r9a", t.TempDir(), "turn-r10-a", "")

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-seed-0","content":[{"type":"output_text","text":"seed-0"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-X","content":[{"type":"output_text","text":"X"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r10-a-next","model":"gpt-x"}}`+"\n",
	)

	var emitted []collector.TurnDraft
	for range 8 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	xCount := 0
	canonCount := 0
	for _, turn := range emitted {
		if turn.Content == "X" {
			xCount++
			if turn.NativeEntryID == "c-X" {
				canonCount++
			}
		}
		if turn.Content == "seed-0" {
			t.Fatalf("P1-R9a: seed-0 canonical should be suppressed by pre-fence published credit")
		}
	}
	if xCount != 2 || canonCount != 1 {
		t.Fatalf("P1-R9a: emitted xCount=%d canonCount=%d, want 2 and 1: %#v", xCount, canonCount, emitted)
	}
}

// 2. P1-R9b: 512 published + `event(X), 100 unrelated canonicals, canonical(X), boundary`;
// ACK batch 1, fail batch 2, truncate at watermark, append boundary + later
// message, revoke -> exact 1 X turn (never lost!).
// Also verify the non-rewrite variant with a second `event(X)` after
// `canonical(X)` emits exact 2 X turns across partial-ACK revocation.
func TestCodexR10P1R9bPartialAckRevocationTruncateNeverLosesOverflowEvent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r10-p1-r9b.jsonl")

	// Phase 1: seed 512 published events via Engine so durable cursor is at EOF of seed.
	lines := make([]string, 0, maxMessageLedger+4)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r10-p1-r9b","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9b-eng","model":"gpt-x"}}`,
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
	fp := strings.Repeat("a", 64)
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
	seedBatches := len(uploader.acked)
	seedSizeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fenceOffset := seedSizeInfo.Size()

	// Append `event(X), 100 unrelated canonicals, canonical(X), boundary`.
	evXLine := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n"
	var sb strings.Builder
	sb.WriteString(evXLine)
	for i := 1; i <= 100; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"unrel-%03d","content":[{"type":"output_text","text":"unrel-%03d"}]}}`+"\n",
			i, i,
		))
	}
	beforeCanonXSize := fenceOffset + int64(sb.Len())
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-X","content":[{"type":"output_text","text":"X"}]}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r9b-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// Fail the second upload attempt after seed (i.e. B1 emits 100 unrelated
	// canonicals -> batch 1 ACKs; next pass emits canon-X -> fails!).
	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second batch after seed to fail")
	}
	if len(uploader.acked) != seedBatches+1 {
		t.Fatalf("expected 1 new ACKed batch, got %d", len(uploader.acked)-seedBatches)
	}

	// Truncate the unread suffix right before canonical(X) (preserving event(X)
	// and the 100 unrelated canonicals, removing canonical(X) and original
	// boundary), then append a new distinct boundary + later message.
	if err := os.Truncate(path, beforeCanonXSize); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r9b-after-trunc","model":"gpt-x"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:08Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"after-msg","content":[{"type":"output_text","text":"later-after-trunc"}]}}`+"\n",
	)

	// Revoke authorization fingerprint and resume.
	slug = "Team/New"
	fp = strings.Repeat("b", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation + truncate failed: %v", err)
	}

	xCount := 0
	laterCount := 0
	for _, enc := range uploader.acked {
		if enc.IncarnationSeq != 1 {
			t.Fatalf("expected incarnation 1 throughout (only unread suffix changed), got %d", enc.IncarnationSeq)
		}
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			if turn.ContentText == "X" {
				xCount++
			}
			if turn.ContentText == "later-after-trunc" {
				laterCount++
			}
		}
	}
	if xCount != 1 || laterCount != 1 {
		t.Fatalf("P1-R9b: observed xCount=%d laterCount=%d, want 1 and 1", xCount, laterCount)
	}
}

// 2b. P1-R9b (non-rewrite variant): 512 published + `event(X), 100 unrelated
// canonicals, canonical(X), event(X), boundary`; ACK batch 1, fail batch 2,
// revoke without rewriting -> exact 2 X turns (1 canonical + 1 fallback).
func TestCodexR10P1R9bPartialAckRevocationNoRewriteSecondEventXEmitsTwoX(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r10-p1-r9b-norewrite.jsonl")

	lines := make([]string, 0, maxMessageLedger+4)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r10-p1-r9b-nr","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r9b-nr","model":"gpt-x"}}`,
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
	fp := strings.Repeat("c", 64)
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

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	for i := 1; i <= 100; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"unrel-%03d","content":[{"type":"output_text","text":"unrel-%03d"}]}}`+"\n",
			i, i,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-X","content":[{"type":"output_text","text":"X"}]}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r9b-nr-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected batch 2 failure")
	}

	slug = "Team/New"
	fp = strings.Repeat("d", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}

	xCount := 0
	for _, enc := range uploader.acked {
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			if turn.ContentText == "X" {
				xCount++
			}
		}
	}
	if xCount != 2 {
		t.Fatalf("P1-R9b non-rewrite variant: observed xCount=%d, want 2", xCount)
	}
}

// 3. P2-R10a: 512 published + `event(X), 2047 no-ops, canonical(X), boundary, later message`
// MUST drain cleanly to EOF without stalling at fenceOffset.
func TestCodexR10P2R10aDistantMirrorBeyondScanPageDrainsToEOF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p2-r10a.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r10-p2-r10a", t.TempDir(), "turn-r10a", "")

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	for range 2047 {
		sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n")
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-distant-X","content":[{"type":"output_text","text":"X"}]}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r10a-next","model":"gpt-x"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:07Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"later-r10a","content":[{"type":"output_text","text":"later-msg"}]}}` + "\n")
	appendSession(t, path, sb.String())

	var emitted []collector.TurnDraft
	for range 32 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R10a: stalled at offset %d, want EOF %d", cur.CommittedOffset, info.Size())
	}
	if len(emitted) != 2 {
		t.Fatalf("P2-R10a: emitted %d turns, want 2: %#v", len(emitted), emitted)
	}
	if emitted[0].Content != "X" || emitted[0].NativeEntryID != "canon-distant-X" || emitted[1].Content != "later-msg" {
		t.Fatalf("P2-R10a: unexpected turns: %#v", emitted)
	}
}

// 4. P2-R9e: 512 published + `event(X), 6000 no-ops`, probe advances past 4096,
// then equal-length middle rewrite replaces no-op 2300 with a distinct turn
// boundary -> probe detects mtime change, restarts, finds boundary, and drains cleanly.
func TestCodexR10P2R9eEqualLengthMiddleRewriteInvalidatesProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p2-r9e.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r10-p2-r9e", t.TempDir(), "turn-r9e-mid", "")

	// Use an equal-length padding line so we can replace no-op #2300 in place
	// with a distinct turn_context of the EXACT same byte length!
	boundaryLine := `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-mid-rewritten","model":"gpt-x"}}` + "\n"
	noopLine := `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"xxxxxxxxxxxxxxxxxxxxx"}}` + "\n"
	if len(noopLine) != len(boundaryLine) {
		// Adjust pad length so both lines are byte-for-byte identical length.
		diff := len(boundaryLine) - len(noopLine)
		if diff > 0 {
			noopLine = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("x", 21+diff) + `"}}` + "\n"
		} else {
			boundaryLine = `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-mid-` + strings.Repeat("a", -diff) + `rewritten","model":"gpt-x"}}` + "\n"
		}
	}
	if len(noopLine) != len(boundaryLine) {
		t.Fatalf("fixture length mismatch: noop=%d boundary=%d", len(noopLine), len(boundaryLine))
	}

	evLine := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"mid-rewrite-X"}}` + "\n"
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

	// Poll once: scan reads first 2048 records and probe advances one page
	// through ~record 4096 (past index 2300!).
	poll1 := parseProvider(t, Codex{}, ref, cur)
	if !poll1.More {
		t.Fatalf("P2-R9e: expected probe More=true after first probe page")
	}
	cur = advanceCursor(ref, cur, poll1)

	// Perform an equal-length in-place rewrite at no-op index 2300 (strictly
	// outside both head 64 KiB and tail 64 KiB windows of the saved probe!).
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
	// Guarantee distinct mtime even on coarse filesystem clocks.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}

	// Resume polling: probe MUST invalidate on mtime change, restart from fence,
	// discover the boundary at index 2300, emit mid-rewrite-X, and drain to EOF.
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
		if turn.Content == "mid-rewrite-X" {
			foundX = true
		}
	}
	if !foundX {
		t.Fatalf("P2-R9e: middle equal-length boundary rewrite was skipped by stale probe: emitted=%#v", emitted)
	}
	finalInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != finalInfo.Size() {
		t.Fatalf("P2-R9e: final offset = %d, want EOF %d", cur.CommittedOffset, finalInfo.Size())
	}
}

// 5. P2-R10b: Verify bounded map size (<= 256 keys) during closed-turn drain
// even with >512 distinct canonicals and >512 distinct overflow events.
func TestCodexR10P2R10bClosedTurnDrainMapStrictlyBoundedTo256Keys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p2-r10b.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r10-p2-r10b", t.TempDir(), "turn-r10b", "")

	const nDistinct = 600
	var sb strings.Builder
	for i := 1; i <= nDistinct; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"distinct-%04d"}}`+"\n",
			i,
		))
	}
	for i := 1; i <= nDistinct; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-%04d","content":[{"type":"output_text","text":"distinct-%04d"}]}}`+"\n",
			i, i,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r10b-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	codexClosedDrainMaxKeysObserved = 0
	var emitted []collector.TurnDraft
	for range 32 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	if len(emitted) != nDistinct {
		t.Fatalf("P2-R10b: emitted %d turns, want %d", len(emitted), nDistinct)
	}
	if codexClosedDrainMaxKeysObserved == 0 || codexClosedDrainMaxKeysObserved > codexClosedDrainChunkCap {
		t.Fatalf("P2-R10b: peak closed-turn drain map size = %d, want in (0, %d]", codexClosedDrainMaxKeysObserved, codexClosedDrainChunkCap)
	}
}

// 6. P2-R10c: 512 published + `event(X), 2047 no-ops, boundary`; truncate &
// replace boundary with `canonical(X), boundary` -> zero duplicate X.
// Because fallback X and the closing boundary commit atomically at
// BoundaryEndOff, replacing the committed boundary opens incarnation 2
// (never emitting a second X in incarnation 1).
func TestCodexR10P2R10cTruncateAndReplaceBoundaryWithCanonicalZeroDuplicateX(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p2-r10c.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r10-p2-r10c", t.TempDir(), "turn-r10c", "")

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	for range 2047 {
		sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n")
	}
	beforeBoundaryOffset := cur.CommittedOffset + int64(sb.Len())
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-r10c-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// Poll 1: fallback X and the closing boundary commit atomically at
	// BoundaryEndOff (past beforeBoundaryOffset) in incarnation 1.
	poll1 := parseProvider(t, Codex{}, ref, cur)
	if len(poll1.Turns) != 1 || poll1.Turns[0].Content != "X" {
		t.Fatalf("P2-R10c poll 1: got %#v, want 1 fallback X", poll1.Turns)
	}
	if poll1.NextOffset <= beforeBoundaryOffset {
		t.Fatalf("P2-R10c poll 1: committed offset %d did not atomically include closing boundary (> %d)", poll1.NextOffset, beforeBoundaryOffset)
	}
	if poll1.IncarnationSeq != 1 {
		t.Fatalf("P2-R10c poll 1: incarnation = %d, want 1", poll1.IncarnationSeq)
	}
	cur = advanceCursor(ref, cur, poll1)

	// Truncate right before the boundary and replace it with `canonical(X), boundary`.
	// Because the boundary was already committed atomically with fallback X,
	// modifying the committed boundary MUST open incarnation 2 (never emitting
	// a duplicate X in incarnation 1!).
	if err := os.Truncate(path, beforeBoundaryOffset); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"id-X","content":[{"type":"output_text","text":"X"}]}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r10c-next","model":"gpt-x"}}`+"\n",
	)

	inc1X := 1
	inc2X := 0
	sawRewrite := false
	for range 16 {
		delta := parseProvider(t, Codex{}, ref, cur)
		if delta.Rewritten {
			sawRewrite = true
		}
		for _, turn := range delta.Turns {
			if turn.Content == "X" {
				if delta.IncarnationSeq == 1 {
					inc1X++
				} else {
					inc2X++
				}
			}
		}
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	if inc1X != 1 {
		t.Fatalf("P2-R10c: incarnation 1 emitted %d X turns (duplicate fallback+canonical!), want 1", inc1X)
	}
	if !sawRewrite || cur.IncarnationSeq != 2 || inc2X != 1 {
		t.Fatalf("P2-R10c: expected rewrite into incarnation 2 with exact 1 canonical X, got sawRewrite=%v inc=%d inc2X=%d", sawRewrite, cur.IncarnationSeq, inc2X)
	}
}

// 7. P2-R10d: `session_meta` + 512 events (no turn marker) + event 513 ->
// fences cleanly at event 513 instead of advancing past 513 on empty turnKey.
func TestCodexR10P2R10dImplicitInitialTurnKeyFencesAtEvent513(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p2-r10d.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r10-p2-r10d", t.TempDir(), "", "")

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"event-513-initial-turn"}}`+"\n",
	)
	poll2 := parseProvider(t, Codex{}, ref, cur)
	if len(poll2.Turns) != 0 {
		t.Fatalf("P2-R10d: event 513 in implicit initial turn must fence (0 turns), got %d: %#v", len(poll2.Turns), poll2.Turns)
	}
	if poll2.Unsupported != 1 {
		t.Fatalf("P2-R10d: Unsupported = %d, want 1", poll2.Unsupported)
	}
	if poll2.NextOffset != cur.CommittedOffset {
		t.Fatalf("P2-R10d: advanced offset from %d to %d past event 513 in implicit initial turn", cur.CommittedOffset, poll2.NextOffset)
	}
}

// 8. P2-R10e: 512 published (branch "before") + `event(X), session_meta(git.branch=future),
// event(unmatched), canonical(X)` (no boundary) -> `delta.Session.GitBranch`
// stays "before", never "future".
func TestCodexR10P2R10eFencedSuffixMetadataNeverLeaksIntoDeltaSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p2-r10e.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r10-p2-r10e", t.TempDir(), "turn-r10e", "before")

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:04Z","type":"session_meta","payload":{"id":"r10-p2-r10e","git":{"branch":"future"}}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"event_msg","payload":{"type":"agent_message","message":"unmatched"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-X","content":[{"type":"output_text","text":"X"}]}}`+"\n",
	)
	poll2 := parseProvider(t, Codex{}, ref, cur)
	if len(poll2.Turns) != 0 {
		t.Fatalf("P2-R10e: expected 0 turns while open turn is fenced, got %d", len(poll2.Turns))
	}
	if poll2.NextOffset != cur.CommittedOffset {
		t.Fatalf("P2-R10e: expected unchanged offset %d, got %d", cur.CommittedOffset, poll2.NextOffset)
	}
	if poll2.Session != nil && poll2.Session.GitBranch == "future" {
		t.Fatalf("P2-R10e: unconsumed post-fence session_meta leaked GitBranch=%q into delta.Session", poll2.Session.GitBranch)
	}
	if poll2.Session == nil || poll2.Session.GitBranch != "before" {
		t.Fatalf("P2-R10e: expected delta.Session.GitBranch=%q, got %#v", "before", poll2.Session)
	}
}

// 9. P2-R10f: turn marker `14:00:01Z`, unknown top-level record `14:00:02Z`,
// untimestamped canonical -> canonical gets `14:00:02Z`.
func TestCodexR10P2R10fConsumedUnknownTopLevelRecordAdvancesLastTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r10-p2-r10f.jsonl")
	writeSession(t, path,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r10-p2-r10f"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r10f","model":"gpt-x"}}`,
		`{"timestamp":"2026-09-07T14:00:02Z","type":"unknown_future_record","payload":{"note":"ignored-but-consumed"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"c-notime","content":[{"type":"output_text","text":"hello-no-ts"}]}}`,
	)
	ref := refFor(path, "r10-p2-r10f")
	delta := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(delta.Turns) != 1 {
		t.Fatalf("P2-R10f: turns = %d, want 1", len(delta.Turns))
	}
	want := time.Date(2026, 9, 7, 14, 0, 2, 0, time.UTC)
	if !delta.Turns[0].OccurredAt.Equal(want) {
		t.Fatalf("P2-R10f: untimestamped canonical OccurredAt = %v, want %v (from consumed unknown record)", delta.Turns[0].OccurredAt, want)
	}
}
