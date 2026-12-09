package providers

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

func writeR6CodexOversizedFixture(
	t *testing.T,
	path, root, sessionID string,
	olderFallbackText string,
	oversizedFallbackText string,
	successorText string,
) (headerEndOffset int64, oversizedEndOffset int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeLine := func(s string) {
		if _, werr := f.WriteString(s + "\n"); werr != nil {
			f.Close()
			t.Fatal(werr)
		}
	}
	writeLine(`{"timestamp":"2026-09-09T10:00:00Z","type":"session_meta","payload":{"id":"` + sessionID + `","cwd":"` + filepath.ToSlash(root) + `"}}`)
	writeLine(`{"timestamp":"2026-09-09T10:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`)
	if olderFallbackText != "" {
		writeLine(`{"timestamp":"2026-09-09T10:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"` + olderFallbackText + `"}}`)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	headerEndOffset = info.Size()

	if _, err := f.WriteString(`{"timestamp":"2026-09-09T10:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"` + oversizedFallbackText + `","pad":"`); err != nil {
		f.Close()
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("z"), 1<<20)
	for range 65 {
		if _, err := f.Write(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString("\"}}\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	overInfo, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	oversizedEndOffset = overInfo.Size()

	writeLine(`{"timestamp":"2026-09-09T10:00:04Z","type":"response_item","payload":{"type":"message","id":"msg-succ","role":"assistant","content":[{"type":"output_text","text":"` + successorText + `"}]}}`)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return headerEndOffset, oversizedEndOffset
}

// P1 (a): Headers + ordinary same-turn fallback + 65 MiB fallback in same turn
// + canonical successor present from the start; when all uploads succeed, turns
// MUST ACK in strict FIFO order [older, oversized, successor] with monotonic
// turn_seq 1, 2, 3.
func TestR6OversizedCodexFallbackPreservesFIFOOrder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r6-p1-fifo.jsonl")
	writeR6CodexOversizedFixture(t, path, root, "codex-r6-p1-fifo", "older", "oversized", "successor")

	store := collector.NewMemoryCursorStore()
	type ackedTurn struct {
		seq  int
		text string
	}
	var acked []ackedTurn
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			acked = append(acked, ackedTurn{seq: turn.TurnSeq, text: turn.ContentText})
		}
		return nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Codex{}},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r6-p1-fifo",
				WorktreeRoot:   root,
			}, true, nil
		}),
		Scrubber: collector.ScrubberFunc{},
		Uploader: uploader,
		Cursors:  store,
	})
	if err != nil {
		t.Fatal(err)
	}

	for poll := 1; poll <= 4; poll++ {
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("Poll %d failed: %v", poll, err)
		}
	}

	want := []ackedTurn{
		{seq: 1, text: "older"},
		{seq: 2, text: "oversized"},
		{seq: 3, text: "successor"},
	}
	if !reflect.DeepEqual(acked, want) {
		t.Fatalf("ACKed turns = %+v, want %+v", acked, want)
	}
}

// P1 (b): When reconstructing the older same-turn pending fallback hits a
// transient I/O error before the 65 MiB same-turn fallback, progress MUST fence
// cleanly and MUST NOT ACK "oversized" ahead of "older". Once the transient
// error clears, turns ACK strictly in FIFO order [older, oversized, successor].
func TestR6OversizedCodexFallbackFencesOnOlderTransientIO(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r6-p1-transient.jsonl")
	headerEndOffset, _ := writeR6CodexOversizedFixture(t, path, root, "codex-r6-p1-transient", "older", "oversized", "successor")

	store := collector.NewMemoryCursorStore()
	var acked []string
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			acked = append(acked, turn.ContentText)
		}
		return nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Codex{}},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r6-p1-transient",
				WorktreeRoot:   root,
			}, true, nil
		}),
		Scrubber: collector.ScrubberFunc{},
		Uploader: uploader,
		Cursors:  store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: consumes headers + ordinary fallback "older" (pending) and stops
	// before the 65 MiB line.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 1 failed: %v", err)
	}
	refs, err := Codex{}.Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur1, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur1.CommittedOffset != headerEndOffset {
		t.Fatalf("after Poll 1 cursor = %+v, want offset %d", cur1, headerEndOffset)
	}

	// Inject transient I/O error on reading the older pending fallback record.
	origRead := readCodexRecordAtFn
	t.Cleanup(func() { readCodexRecordAtFn = origRead })
	injectTransient := true
	readCodexRecordAtFn = func(p string, offset int64, expectedFileID string) ([]byte, error) {
		if injectTransient && p == path && offset > 0 && offset < headerEndOffset {
			return nil, errors.New("injected transient EIO on older fallback")
		}
		return origRead(p, offset, expectedFileID)
	}

	// Poll 2: MUST fence without emitting or ACKing "oversized" ahead of "older".
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 2 failed: %v", err)
	}
	if len(acked) != 0 {
		t.Fatalf("Poll 2 ACKed %v during transient older fallback I/O error, want []", acked)
	}
	cur2, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur2.CommittedOffset != headerEndOffset {
		t.Fatalf("after fenced Poll 2 cursor = %+v, want offset %d", cur2, headerEndOffset)
	}

	// Clear transient I/O error -> subsequent polls MUST ACK strictly [older, oversized, successor].
	injectTransient = false
	for poll := 3; poll <= 6; poll++ {
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("Poll %d failed: %v", poll, err)
		}
	}
	want := []string{"older", "oversized", "successor"}
	if !reflect.DeepEqual(acked, want) {
		t.Fatalf("recovered ACKed turns = %v, want %v", acked, want)
	}
}

// P2: Terminal rejection (0 ACKs) of an isolated 65 MiB fallback MUST NOT
// persist PublishedEvents credit for the unACKed fallback, so a subsequent
// canonical response_item with identical role, turn, and text is NOT suppressed
// and uploads/ACKs cleanly.
func TestR6OversizedFallbackTerminalRejectDoesNotSuppressSameTextCanonical(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r6-p2-same-text.jsonl")
	headerEndOffset, oversizedEndOffset := writeR6CodexOversizedFixture(
		t,
		path,
		root,
		"codex-r6-p2-same-text",
		"",
		"same-text-answer",
		"same-text-answer",
	)

	store := collector.NewMemoryCursorStore()
	var reported []error
	var attemptedIDs []string
	var acked []struct {
		seq     int
		entryID string
		text    string
	}
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			attemptedIDs = append(attemptedIDs, turn.NativeEntryID)
			if turn.NativeEntryID == "" {
				return &collector.PermanentRejectError{Reason: "HTTP 422 rejected fallback without native entry ID"}
			}
		}
		for _, turn := range dec.Turns {
			acked = append(acked, struct {
				seq     int
				entryID string
				text    string
			}{seq: turn.TurnSeq, entryID: turn.NativeEntryID, text: turn.ContentText})
		}
		return nil
	})

	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Codex{}},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r6-p2",
				WorktreeRoot:   root,
			}, true, nil
		}),
		Scrubber: collector.ScrubberFunc{},
		Uploader: uploader,
		Cursors:  store,
		OnError:  func(err error) { reported = append(reported, err) },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: headers only.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 1 failed: %v", err)
	}
	refs, err := Codex{}.Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur1, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur1.CommittedOffset != headerEndOffset {
		t.Fatalf("after Poll 1 cursor = %+v, want offset %d", cur1, headerEndOffset)
	}

	// Poll 2: isolated 65 MiB fallback attempted alone -> terminally rejected ->
	// retires cleanly to oversizedEndOffset with LastTurnSeq=0 and NO credit.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 2 failed: %v", err)
	}
	if len(reported) != 1 || !collector.IsTerminalReject(reported[0]) {
		t.Fatalf("expected 1 terminal reject report on Poll 2, got %#v", reported)
	}
	if !reflect.DeepEqual(attemptedIDs, []string{""}) {
		t.Fatalf("Poll 2 attempted native entry IDs = %q, want [\"\"]", attemptedIDs)
	}
	cur2, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur2.CommittedOffset != oversizedEndOffset || cur2.LastTurnSeq != 0 {
		t.Fatalf("after Poll 2 cursor = %+v, want offset=%d LastTurnSeq=0", cur2, oversizedEndOffset)
	}

	// Poll 3: same-text canonical response_item MUST NOT be suppressed; it MUST
	// upload and ACK at turn_seq=1 with native_entry_id="msg-succ".
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 3 failed: %v", err)
	}
	if len(acked) != 1 || acked[0].seq != 1 || acked[0].entryID != "msg-succ" || acked[0].text != "same-text-answer" {
		t.Fatalf("Poll 3 ACKed = %+v, want [{seq:1 entryID:msg-succ text:same-text-answer}]", acked)
	}
}
