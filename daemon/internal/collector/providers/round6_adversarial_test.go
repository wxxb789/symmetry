package providers

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-4c (Codex task_started checkpoint consistency):
// In one delta:
//  1. 99 canonicals in turn A (the 99th says "same", adding a turn-A canonical credit).
//  2. Switch to turn B and queue two unmatched event_msgs ("first", "same").
//  3. Emit task_started for turn C (which flushes turn B's two events) followed
//     by a canonical in turn C.
//
// Atomic batching must keep the task_started flush consistent with its exact
// continuation (never leaving turn A's stale continuation on a turn B emission).
// After batch 1 ACKs and batch 2 fails + binding revokes, resuming MUST emit
// turn B's "first" and "same" AND turn C's canonical with zero dropped turns
// and zero duplicates.
func TestCodexTaskStartedCheckpointConsistencyNoStaleContinuationDrop(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-task-started-r6.jsonl")

	lines := make([]string, 0, 110)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-ts-r6","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-A","model":"gpt-x"}}`,
	)
	for i := 1; i <= 98; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"a-%02d","content":[{"type":"output_text","text":"turnA-msg-%02d"}]}}`,
			i, i,
		))
	}
	// 99th canonical in turn A has text "same".
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"a-99","content":[{"type":"output_text","text":"same"}]}}`,
	)
	// Switch to turn B and queue two unmatched event_msgs: "first" and "same".
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-B","model":"gpt-x"}}`,
		`{"timestamp":"2026-09-07T14:00:05Z","type":"event_msg","payload":{"type":"agent_message","message":"first"}}`,
		`{"timestamp":"2026-09-07T14:00:06Z","type":"event_msg","payload":{"type":"agent_message","message":"same"}}`,
	)
	// task_started for turn C flushes turn B's two events, then a turn C canonical.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:07Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-C"}}`,
		`{"timestamp":"2026-09-07T14:00:08Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"c-01","content":[{"type":"output_text","text":"turnC-after"}]}}`,
	)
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
		t.Fatalf("expected 1 acked batch before failure, got %d", len(uploader.acked))
	}

	// Revoke and rediscover under new binding.
	slug = "Team/New"
	fp = strings.Repeat("b", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}
	if len(uploader.acked) != 2 {
		t.Fatalf("expected 2 total acked batches, got %d", len(uploader.acked))
	}

	var allTexts []string
	for _, enc := range uploader.acked {
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			allTexts = append(allTexts, turn.ContentText)
		}
	}
	// Expect exactly 102 turns: 98 turnA + 1 turnA("same") + turnB("first") + turnB("same") + turnC("turnC-after").
	if len(allTexts) != 102 {
		t.Fatalf("total turns = %d, want 102 (last 6: %v)", len(allTexts), allTexts[max(0, len(allTexts)-6):])
	}
	tail := allTexts[98:]
	wantTail := []string{"same", "first", "same", "turnC-after"}
	for i := range wantTail {
		if tail[i] != wantTail[i] {
			t.Fatalf("tail[%d] = %q, want %q (full tail=%v)", i, tail[i], wantTail[i], tail)
		}
	}
}

// P1-4b (Codex 101-message EOF burst): A burst of 101 small event-only
// messages flushed at EOF MUST split cleanly across 2 upload batches (100 + 1)
// with per-event checkpoints so partial-ACK revocation resumes cleanly on
// message #101 with zero duplicates and zero dropped messages.
func TestCodexEOFBurst101EventsPartialAckRevocationZeroDuplicates(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-eof-burst-101.jsonl")

	lines := make([]string, 0, 105)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-burst-101","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-burst","model":"gpt-x"}}`,
	)
	for i := 1; i <= 101; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"burst-%03d"}}`,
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
		t.Fatalf("expected 1 acked batch before failure, got %d", len(uploader.acked))
	}

	slug = "Team/New"
	fp = strings.Repeat("d", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after partial-ACK revocation failed: %v", err)
	}
	if len(uploader.acked) != 2 {
		t.Fatalf("expected 2 total acked batches, got %d", len(uploader.acked))
	}

	seen := make(map[string]int, 101)
	total := 0
	for _, enc := range uploader.acked {
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			seen[turn.ContentText]++
			total++
		}
	}
	if total != 101 {
		t.Fatalf("total turns = %d, want 101", total)
	}
	for i := 1; i <= 101; i++ {
		key := fmt.Sprintf("burst-%03d", i)
		if seen[key] != 1 {
			t.Fatalf("message %s count = %d, want 1", key, seen[key])
		}
	}
}

// P2-6: Polling a single turn with 513 distinct event-only messages MUST NOT
// silently evict the published fallback credit for message #1; when a canonical
// mirror of message #1 arrives on the next poll in the same turn, it MUST be
// suppressed (0 duplicate turns emitted) and overflow must be surfaced via
// Unsupported rather than silent credit eviction.
func TestCodex513EventMessagesNeverEvictsProofForMessage1Mirror(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex-513-overflow.jsonl")
	lines := make([]string, 0, 520)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"codex-513"}}`,
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-513","model":"gpt-x"}}`,
	)
	for i := 1; i <= 513; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"ev-msg-%03d"}}`,
			i,
		))
	}
	writeSession(t, path, lines...)
	ref := refFor(path, "codex-513")

	poll1 := parseProvider(t, Codex{}, ref, collector.SourceCursor{})
	if poll1.More {
		t.Fatalf("expected EOF on poll 1")
	}
	if len(poll1.Turns) != maxMessageLedger {
		t.Fatalf("poll 1 emitted %d turns, want %d (capped without silent proof eviction)", len(poll1.Turns), maxMessageLedger)
	}
	if poll1.Turns[0].Content != "ev-msg-001" {
		t.Fatalf("first published turn = %q, want ev-msg-001", poll1.Turns[0].Content)
	}
	if poll1.Unsupported != 1 {
		t.Fatalf("poll 1 Unsupported = %d, want 1 for fenced 513th overflow event", poll1.Unsupported)
	}

	// Next poll: a canonical mirror of message #1 arrives in the same turn.
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:09Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-msg-001","content":[{"type":"output_text","text":"ev-msg-001"}]}}`+"\n",
	)
	cur1 := advanceCursor(ref, collector.SourceCursor{}, poll1)
	poll2 := parseProvider(t, Codex{}, ref, cur1)
	if len(poll2.Turns) != 0 {
		t.Fatalf("canonical mirror of message #1 emitted duplicate turn after 513-message poll: %#v", poll2.Turns)
	}
}
