package providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P1-2: A final >64 MiB Codex event_msg whose only output is a fallback draft
// flushed at EOF from THAT SAME oversized line MUST be eligible for Rule 3
// retirement when the uploader returns a terminal rejection, advancing the
// cursor past the oversized line so subsequent records proceed cleanly.
func TestR4OversizedCodexFallbackCanRetire(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r4-p1-2.jsonl")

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
	writeLine(`{"timestamp":"2026-09-07T18:00:00Z","type":"session_meta","payload":{"id":"codex-r4-p1-2","cwd":"` + filepath.ToSlash(root) + `"}}`)
	writeLine(`{"timestamp":"2026-09-07T18:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`)
	if err := f.Sync(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	headerInfo, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	headerOffset := headerInfo.Size()

	// Final >64 MiB event_msg line whose only output is "oversized-fallback".
	if _, err := f.WriteString(`{"timestamp":"2026-09-07T18:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"oversized-fallback","pad":"`); err != nil {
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
	fullInfo, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	fullOffset := fullInfo.Size()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	store := collector.NewMemoryCursorStore()
	var reported []error
	var uploadedTexts []string
	rejectOversized := true
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		if rejectOversized && len(dec.Turns) == 1 && dec.Turns[0].ContentText == "oversized-fallback" {
			rejectOversized = false
			return &collector.PermanentRejectError{Reason: "HTTP 422 rejected oversized fallback batch"}
		}
		for _, turn := range dec.Turns {
			uploadedTexts = append(uploadedTexts, turn.ContentText)
		}
		return nil
	})

	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{codex.Collector()},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r4-p1-2",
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

	// Sync 1 scans the two small header lines (budget stops before the >64 MiB line).
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 1 (header lines) failed: %v", err)
	}
	refs, err := codex.Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur1, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur1.CommittedOffset != headerOffset {
		t.Fatalf("after Sync 1 cursor = %+v, want offset %d", cur1, headerOffset)
	}

	// Sync 2 isolates the >64 MiB event_msg, flushes "oversized-fallback" at
	// EOF with exact same-line origin provenance, receives a terminal reject,
	// and MUST retire cleanly advancing CommittedOffset to fullOffset!
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 2 failed to retire oversized Codex fallback: %v", err)
	}
	if len(reported) != 1 || !collector.IsTerminalReject(reported[0]) {
		t.Fatalf("expected 1 terminal reject report, got %#v", reported)
	}
	if _, pending, _ := store.LoadOutbox(ctx, sourceID); pending {
		t.Fatal("outbox stage left wedged after oversized Codex fallback terminal reject")
	}
	cur2, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur2.CommittedOffset != fullOffset || cur2.LastTurnSeq != 0 {
		t.Fatalf("after Sync 2 cursor = %+v, want offset=%d LastTurnSeq=0", cur2, fullOffset)
	}

	// Append a successor record and verify Sync 3 delivers it cleanly at turn_seq=1.
	af, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := af.WriteString(`{"timestamp":"2026-09-07T18:00:03Z","type":"response_item","payload":{"type":"message","id":"msg-after","role":"assistant","content":[{"type":"output_text","text":"after-oversized-fallback"}]}}` + "\n"); err != nil {
		af.Close()
		t.Fatal(err)
	}
	if err := af.Close(); err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 3 (successor) failed: %v", err)
	}
	if len(uploadedTexts) != 1 || uploadedTexts[0] != "after-oversized-fallback" {
		t.Fatalf("uploaded texts = %v, want [after-oversized-fallback]", uploadedTexts)
	}
}

// P2-1: When Codex page 2 carries an older fallback from page 1 followed by
// 100 canonical drafts and a newer current-page fallback flushed at EOF,
// partial ACK of batch 1 (older fallback + 99 canonical drafts) followed by
// batch 2 failure, revocation, and readmission MUST resume at exact per-record
// state and emit ONLY ["canonical-099", "newer-fallback"] with ZERO duplicates!
func TestR4CodexEOFPartialACKResumesWithExactState(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r4-p2-1.jsonl")

	lines := make([]string, 0, 2160)
	lines = append(lines,
		`{"timestamp":"2026-09-07T19:00:00Z","type":"session_meta","payload":{"id":"codex-r4-p2-1","cwd":"`+filepath.ToSlash(root)+`"}}`,
		`{"timestamp":"2026-09-07T19:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T19:00:01Z","type":"ignored_noise"}`)
	}
	// Line #2048 (end of page 1): older carried-over fallback in turn t1.
	lines = append(lines,
		`{"timestamp":"2026-09-07T19:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"older-carried-fallback"}}`,
	)
	// Page 2 (same turn t1, ends at EOF): 100 canonical drafts + 1 newer fallback.
	for i := range 100 {
		lines = append(lines, fmt.Sprintf(
			`{"timestamp":"2026-09-07T19:00:03Z","type":"response_item","payload":{"type":"message","id":"msg-%03d","role":"assistant","content":[{"type":"output_text","text":"canonical-%03d"}]}}`,
			i, i,
		))
	}
	lines = append(lines,
		`{"timestamp":"2026-09-07T19:00:04Z","type":"event_msg","payload":{"type":"agent_message","message":"newer-fallback"}}`,
	)
	writeSession(t, path, lines...)

	store := collector.NewMemoryCursorStore()
	authorized := true
	currentAuth := collector.Authorization{
		Origin:          collector.OriginSymmetryRun,
		RepositorySlug:  "team/repo",
		RunID:           "run-r4-p2-1a",
		WorktreeRoot:    root,
		AuthFingerprint: strings.Repeat("a", 64),
	}
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		if !authorized {
			return collector.Authorization{}, false, nil
		}
		return currentAuth, true, nil
	})

	var ackedBeforeRevoke []string
	var ackedAfterReadmit []string
	inReadmit := false
	failBatch2 := true
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		if failBatch2 && b.FirstTurnSeq == 101 {
			failBatch2 = false
			return errors.New("transient failure on batch 2")
		}
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			if inReadmit {
				ackedAfterReadmit = append(ackedAfterReadmit, turn.ContentText)
			} else {
				ackedBeforeRevoke = append(ackedBeforeRevoke, turn.ContentText)
			}
		}
		return nil
	})

	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{codex.Collector()},
		Roots:     []string{root},
		Authority: auth,
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sync 1 processes page 1 (buffers older-carried-fallback) and page 2
	// (batch 1 = older-carried-fallback + canonical-000..098 ACKs; batch 2 =
	// canonical-099 + newer-fallback fails transiently).
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected Sync 1 to fail transiently on batch 2")
	}
	if len(ackedBeforeRevoke) != 100 || ackedBeforeRevoke[0] != "older-carried-fallback" || ackedBeforeRevoke[99] != "canonical-098" {
		t.Fatalf("unexpected batch 1 ACKed turns: len=%d first=%q last=%q", len(ackedBeforeRevoke), ackedBeforeRevoke[0], ackedBeforeRevoke[len(ackedBeforeRevoke)-1])
	}

	// Revoke staged binding -> Sync 2 reconciles partial ACK at canonical-098's
	// exact offset & continuation (which MUST NOT contain newer-fallback!).
	authorized = false
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 2 (revoke) failed: %v", err)
	}

	// Readmit under a new binding -> Sync 3 MUST emit ONLY
	// ["canonical-099", "newer-fallback"] with ZERO duplicates!
	authorized = true
	inReadmit = true
	currentAuth.RunID = "run-r4-p2-1b"
	currentAuth.AuthFingerprint = strings.Repeat("b", 64)
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 3 (readmit) failed: %v", err)
	}
	want := []string{"canonical-099", "newer-fallback"}
	if len(ackedAfterReadmit) != len(want) || ackedAfterReadmit[0] != want[0] || ackedAfterReadmit[1] != want[1] {
		t.Fatalf("post-readmission turns = %v, want %v", ackedAfterReadmit, want)
	}
}
