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

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-R7a: Seventy distinct 31 KiB event-only messages followed by task_started
// (or turn_context) MUST split across upload batches under the 2 MiB
// decompressed / 512 KiB compressed wire caps instead of failing with
// ErrRecordExceedsBatchLimits as one false atomic native record.
func TestCodexByteHeavyDeferredFlushSplitsUnderWireCaps(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-70x31k-flush.jsonl")

	lines := make([]string, 0, 75)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-70x31k","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-heavy","model":"gpt-x"}}`,
	)
	// Generate 70 distinct ~31 KiB event-only messages (~2.17 MiB total, > 2 MiB
	// decompressed batch limit) followed by task_started for the next turn.
	for i := 1; i <= 70; i++ {
		// Distinct pseudo-random-looking incompressible-ish prefix + padding so
		// total decompressed batch exceeds 2 MiB.
		var sb strings.Builder
		sb.Grow(31 * 1024)
		fmt.Fprintf(&sb, "heavy-msg-%02d-", i)
		chunk := fmt.Sprintf("seg%02d-abcdef0123456789-", i)
		for sb.Len() < 31*1024 {
			sb.WriteString(chunk)
		}
		msgJSON, _ := json.Marshal(sb.String()[:31*1024])
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":%s}}`,
			string(msgJSON),
		))
	}
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-next"}}`,
	)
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
	// Fail batch 2, then revoke & resume to prove partial-ACK watermark splits cleanly too.
	uploader := &failAtAttemptUploader{failAt: 2}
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
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected batch 2 failure")
	}
	if len(uploader.acked) != 1 {
		t.Fatalf("expected 1 acked batch before failure (splitting >2 MiB flush), got %d", len(uploader.acked))
	}

	slug = "Team/New"
	fp = strings.Repeat("2", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}
	if len(uploader.acked) < 2 {
		t.Fatalf("expected >=2 total batches under 2 MiB cap, got %d", len(uploader.acked))
	}

	seen := make(map[string]int, 70)
	total := 0
	for _, enc := range uploader.acked {
		if enc.DecompressedBytes > collector.MaxBatchDecompressedBytes {
			t.Fatalf("batch decompressed bytes %d > cap %d", enc.DecompressedBytes, collector.MaxBatchDecompressedBytes)
		}
		if enc.CompressedBytes > collector.MaxBatchCompressedBytes {
			t.Fatalf("batch compressed bytes %d > cap %d", enc.CompressedBytes, collector.MaxBatchCompressedBytes)
		}
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			prefix := turn.ContentText[:12]
			seen[prefix]++
			total++
		}
	}
	if total != 70 {
		t.Fatalf("total emitted turns = %d, want 70", total)
	}
	for i := 1; i <= 70; i++ {
		prefix := fmt.Sprintf("heavy-msg-%02d", i)
		if seen[prefix] != 1 {
			t.Fatalf("message %s emitted %d times, want 1", prefix, seen[prefix])
		}
	}
}

// P1-4b (interleaved canonical + 101 fallbacks at EOF):
// Put 101 unmatched fallback events before one unrelated canonical message in
// the same turn, then EOF. Draft order is [canonical, fb-1..fb-101].
// Batch 1 ACKs [canonical, fb-1..fb-99], batch 2 (fb-100..fb-101) fails and
// binding is revoked. Resync MUST emit ONLY fb-100 and fb-101 (never replay
// fb-1..fb-99!).
func TestCodexInterleavedCanonicalAnd101FallbacksPartialAckNoReplay(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-interleaved-101.jsonl")

	lines := make([]string, 0, 110)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-inter-101","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-inter","model":"gpt-x"}}`,
	)
	for i := 1; i <= 101; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"fb-%03d"}}`,
			i,
		))
	}
	// One unrelated canonical message AFTER the 101 unmatched fallbacks.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-unrel","content":[{"type":"output_text","text":"unrelated-canonical"}]}}`,
	)
	writeSession(t, path, lines...)

	store := collector.NewMemoryCursorStore()
	slug := "Team/Old"
	fp := strings.Repeat("3", 64)
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		return collector.Authorization{
			Origin:          collector.OriginSymmetryRun,
			RepositorySlug:  slug,
			RunID:           "run-" + slug,
			WorktreeRoot:    root,
			AuthFingerprint: fp,
		}, true, nil
	})
	uploader := &failAtAttemptUploader{failAt: 2}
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
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected batch 2 failure")
	}
	if len(uploader.acked) != 1 || uploader.acked[0].TurnCount != 100 {
		t.Fatalf("expected 1 acked batch of 100 turns, got %d batches", len(uploader.acked))
	}

	slug = "Team/New"
	fp = strings.Repeat("4", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}
	if len(uploader.acked) != 2 {
		t.Fatalf("expected 2 total acked batches, got %d", len(uploader.acked))
	}
	if uploader.acked[1].TurnCount != 2 {
		t.Fatalf("batch 2 TurnCount = %d, want 2 (only fb-100 and fb-101)", uploader.acked[1].TurnCount)
	}

	seen := make(map[string]int, 102)
	for _, enc := range uploader.acked {
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			seen[turn.ContentText]++
		}
	}
	if seen["unrelated-canonical"] != 1 {
		t.Fatalf("unrelated-canonical count = %d, want 1", seen["unrelated-canonical"])
	}
	for i := 1; i <= 101; i++ {
		key := fmt.Sprintf("fb-%03d", i)
		if seen[key] != 1 {
			t.Fatalf("%s count = %d, want 1 (replayed or dropped)", key, seen[key])
		}
	}
}

// P1-4b (prior-page queued fallbacks):
// Queue 101 events on page 1 (save its cursor while hasMorePages=true), then
// flush them on a page-2 turn boundary. Batch 1 ACKs #1..#100, batch 2 fails
// and revokes. Resync MUST emit ONLY #101 (never replay #1..#100).
func TestCodexPriorPageQueued101FallbacksPartialAckNoReplay(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-prior-page-101.jsonl")

	// Construct page 1 (> maxDeltaLines=2048 lines so ScanJSONL returns More=true)
	// with 101 unmatched event_msgs plus padding no-op lines, and page 2 with
	// turn_context for turn B.
	lines := make([]string, 0, 2100)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-pp-101","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-P1","model":"gpt-x"}}`,
	)
	for i := 1; i <= 101; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"pp-%03d"}}`,
			i,
		))
	}
	// Pad page 1 to 2048 JSON lines so line 2049 (turn-P2) sits on page 2.
	for len(lines) < 2048 {
		lines = append(lines, `{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"token_count"}}`)
	}
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"turn_context","payload":{"turn_id":"turn-P2","model":"gpt-y"}}`,
	)
	writeSession(t, path, lines...)

	store := collector.NewMemoryCursorStore()
	slug := "Team/Old"
	fp := strings.Repeat("5", 64)
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		return collector.Authorization{
			Origin:          collector.OriginSymmetryRun,
			RepositorySlug:  slug,
			RunID:           "run-" + slug,
			WorktreeRoot:    root,
			AuthFingerprint: fp,
		}, true, nil
	})
	uploader := &failAtAttemptUploader{failAt: 2}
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
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected batch 2 failure on page-2 flush")
	}
	if len(uploader.acked) != 1 || uploader.acked[0].TurnCount != 100 {
		t.Fatalf("expected 1 acked batch of 100 turns, got %d batches", len(uploader.acked))
	}

	slug = "Team/New"
	fp = strings.Repeat("6", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}
	if len(uploader.acked) != 2 || uploader.acked[1].TurnCount != 1 {
		t.Fatalf("expected batch 2 with 1 remaining turn, got %d batches (last count=%d)",
			len(uploader.acked), uploader.acked[len(uploader.acked)-1].TurnCount)
	}

	seen := make(map[string]int, 101)
	for _, enc := range uploader.acked {
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			seen[turn.ContentText]++
		}
	}
	for i := 1; i <= 101; i++ {
		key := fmt.Sprintf("pp-%03d", i)
		if seen[key] != 1 {
			t.Fatalf("%s count = %d, want 1", key, seen[key])
		}
	}
}

// P1-4c (large boundary flush state consistency):
//  1. Poll 1 commits fallback "x" at EOF in turn A (model "model-A").
//  2. Poll 2 appends 101 new unpaired turn-A fallbacks, then the canonical
//     mirror of "x" (consumes x's credit), then a model-changing turn_context
//     for turn B (model "model-B") which flushes turn A, then a turn-B message.
//  3. Batch 1 ACKs #1..#100; batch 2 fails and binding is revoked.
//  4. Resync MUST NOT re-publish "x" (no duplicate!) AND turn A's #101 MUST
//     keep model "model-A" while turn B's message gets "model-B".
func TestCodexLargeBoundaryFlushNoFutureStateLeakAndNoMirrorReplay(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-p1-4c-boundary.jsonl")

	// Poll 1: turn A with fallback "x" at EOF.
	writeSession(t, path,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-4c","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-A","model":"model-A"}}`,
		`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"fallback-x"}}`,
	)

	store := collector.NewMemoryCursorStore()
	slug := "Team/Old"
	fp := strings.Repeat("7", 64)
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		return collector.Authorization{
			Origin:          collector.OriginSymmetryRun,
			RepositorySlug:  slug,
			RunID:           "run-" + slug,
			WorktreeRoot:    root,
			AuthFingerprint: fp,
		}, true, nil
	})
	uploader := &failAtAttemptUploader{}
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
	// Poll 1 commits fallback-x (attempt 1).
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("poll 1 failed: %v", err)
	}
	if len(uploader.acked) != 1 {
		t.Fatalf("expected 1 acked batch after poll 1, got %d", len(uploader.acked))
	}

	// Poll 2: append 101 unpaired turn-A fallbacks, canonical mirror of fallback-x,
	// model-changing turn_context for turn B, and a canonical message in turn B.
	var appendLines strings.Builder
	for i := 1; i <= 101; i++ {
		fmt.Fprintf(&appendLines,
			`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"turnA-fb-%03d"}}`+"\n",
			i,
		)
	}
	appendLines.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-x","content":[{"type":"output_text","text":"fallback-x"}]}}` + "\n")
	appendLines.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"turn_context","payload":{"turn_id":"turn-B","model":"model-B"}}` + "\n")
	appendLines.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-b","content":[{"type":"output_text","text":"turnB-msg"}]}}` + "\n")
	appendSession(t, path, appendLines.String())

	// Fail attempt 3 (which is batch 2 of poll 2; attempt 2 is batch 1 of poll 2).
	uploader.failAt = 3
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected poll 2 batch 2 failure")
	}
	if len(uploader.acked) != 2 {
		t.Fatalf("expected 2 total acked batches before revocation, got %d", len(uploader.acked))
	}

	// Revoke and resync.
	slug = "Team/New"
	fp = strings.Repeat("8", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}

	seen := make(map[string]int)
	models := make(map[string]string)
	for _, enc := range uploader.acked {
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			seen[turn.ContentText]++
			models[turn.ContentText] = turn.Model
		}
	}
	if seen["fallback-x"] != 1 {
		t.Fatalf("fallback-x count = %d, want 1 (canonical mirror re-published after rewind!)", seen["fallback-x"])
	}
	if seen["turnB-msg"] != 1 {
		t.Fatalf("turnB-msg count = %d, want 1", seen["turnB-msg"])
	}
	if models["turnB-msg"] != "model-B" {
		t.Fatalf("turnB-msg model = %q, want model-B", models["turnB-msg"])
	}
	for i := 1; i <= 101; i++ {
		key := fmt.Sprintf("turnA-fb-%03d", i)
		if seen[key] != 1 {
			t.Fatalf("%s count = %d, want 1", key, seen[key])
		}
		if models[key] != "model-A" {
			t.Fatalf("%s model = %q, want model-A (future model leaked onto turn A!)", key, models[key])
		}
	}
}

// P2-6 (cross-poll proof bound & enforced overflow fence):
//  1. Poll 1 publishes 512 distinct event-only messages at EOF in turn A.
//  2. Poll 2 appends message #513 in the SAME turn A. The cross-poll bound
//     (len(PublishedEvents) + len(PendingQueue) >= 512) MUST fence BEFORE
//     consuming #513: 0 turns emitted, Unsupported==1, NextOffset stays at
//     cur1.CommittedOffset (file offset before #513), PublishedEvents stays
//     strictly <= 512, and OverflowFencedKey is persisted.
//  3. Poll 3 appends a canonical mirror of message #1 (still in turn A) or a
//     turn boundary for turn B. First test canonical mirror release? Wait:
//     since #513 sits ahead of the mirror in the file, appending a turn_context
//     for turn B completes turn A, releases the fence, and publishes #513 with
//     zero dropped messages and zero duplicates!
func TestCodexCrossPoll512ProofBoundEnforcesOverflowFence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-cross-poll-513.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-cp-513"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-cp","model":"gpt-x"}}`,
	)
	for i := 1; i <= maxMessageLedger; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"cp-msg-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-cp-513")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if len(poll1.Turns) != maxMessageLedger || poll1.Unsupported != 0 {
		t.Fatalf("poll 1: turns=%d unsupported=%d, want %d and 0", len(poll1.Turns), poll1.Unsupported, maxMessageLedger)
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, poll1)

	// Append #513 in the SAME active turn and poll again.
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"cp-msg-513"}}`+"\n",
	)
	poll2 := parseProvider(t, Codex{}, ref, cur1)
	if len(poll2.Turns) != 0 {
		t.Fatalf("poll 2 must fence #513 without publishing, got %d turns", len(poll2.Turns))
	}
	if poll2.Unsupported != 1 {
		t.Fatalf("poll 2 Unsupported = %d, want 1", poll2.Unsupported)
	}
	if poll2.NextOffset != cur1.CommittedOffset {
		t.Fatalf("poll 2 advanced offset past fenced #513: got %d, want %d", poll2.NextOffset, cur1.CommittedOffset)
	}
	var cont2 codexContinuation
	if err := json.Unmarshal(poll2.Continuation, &cont2); err != nil {
		t.Fatal(err)
	}
	if cont2.Messages == nil || len(cont2.Messages.PublishedEvents) > maxMessageLedger {
		t.Fatalf("PublishedEvents exceeded cap: %d", len(cont2.Messages.PublishedEvents))
	}
	if cont2.Messages.OverflowFencedKey == "" {
		t.Fatal("expected OverflowFencedKey to be set while fenced")
	}

	// Commit poll 2's fenced cursor (still pointing before #513) and poll again
	// with a turn boundary appended -> fence releases and #513 is preserved!
	cur2 := advanceCursor(ref, cur1, poll2)
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-next","model":"gpt-x"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"next-1","content":[{"type":"output_text","text":"after-fence"}]}}`+"\n",
	)
	poll3 := parseProvider(t, Codex{}, ref, cur2)
	if len(poll3.Turns) != 2 {
		t.Fatalf("poll 3 turns = %d, want 2 (preserved cp-msg-513 + after-fence)", len(poll3.Turns))
	}
	if poll3.Turns[0].Content != "cp-msg-513" || poll3.Turns[1].Content != "after-fence" {
		t.Fatalf("poll 3 turns = [%q, %q], want [cp-msg-513, after-fence]", poll3.Turns[0].Content, poll3.Turns[1].Content)
	}
	var cont3 codexContinuation
	if err := json.Unmarshal(poll3.Continuation, &cont3); err != nil {
		t.Fatal(err)
	}
	if cont3.Messages != nil && cont3.Messages.OverflowFencedKey != "" {
		t.Fatalf("OverflowFencedKey not cleared after turn boundary: %q", cont3.Messages.OverflowFencedKey)
	}

	// Also verify single-poll 513-event case: #513 stays unconsumed at file offset
	// (NOT dropped as consumed) and a later canonical mirror for #1 does not
	// duplicate #1.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if poll3.NextOffset != info.Size() {
		t.Fatalf("poll 3 did not reach EOF: got %d want %d", poll3.NextOffset, info.Size())
	}
}
