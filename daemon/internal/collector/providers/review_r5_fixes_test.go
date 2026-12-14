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

// P1: When a >64 MiB fallback-only Codex event_msg ALREADY has a canonical
// successor present in the file at scan time (ScanJSONL returns
// OversizedSingleLine=true AND More=true), the fallback from that isolated
// oversized line MUST flush immediately during that scan rather than being
// deferred into the next poll (where it would mix with the successor and
// wedge on terminal upload rejection). Terminal rejection retires ONLY the
// oversized fallback and the next poll emits the canonical successor cleanly.
func TestR5OversizedCodexFallbackWithExistingSuccessor(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r5-p1.jsonl")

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
	writeLine(`{"timestamp":"2026-09-08T10:00:00Z","type":"session_meta","payload":{"id":"codex-r5-p1","cwd":"` + filepath.ToSlash(root) + `"}}`)
	writeLine(`{"timestamp":"2026-09-08T10:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`)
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

	// 65 MiB fallback-only event_msg.
	if _, err := f.WriteString(`{"timestamp":"2026-09-08T10:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"oversized-fallback","pad":"`); err != nil {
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
	oversizedEndInfo, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	oversizedEndOffset := oversizedEndInfo.Size()

	// Canonical successor ALREADY present from the start (so ScanJSONL reports More=true).
	writeLine(`{"timestamp":"2026-09-08T10:00:03Z","type":"response_item","payload":{"type":"message","id":"msg-succ","role":"assistant","content":[{"type":"output_text","text":"canonical-successor"}]}}`)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	store := collector.NewMemoryCursorStore()
	var reported []error
	var attempted [][]string
	var uploadedTexts []string
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		texts := make([]string, len(dec.Turns))
		for i, turn := range dec.Turns {
			texts[i] = turn.ContentText
		}
		attempted = append(attempted, texts)
		for _, txt := range texts {
			if txt == "oversized-fallback" {
				return &collector.PermanentRejectError{Reason: "HTTP 422 rejected oversized fallback batch"}
			}
		}
		uploadedTexts = append(uploadedTexts, texts...)
		return nil
	})

	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{codex.Collector()},
		Roots:     []string{root},
		Authority: collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:         collector.OriginSymmetryRun,
				RepositorySlug: "team/repo",
				RunID:          "run-r5-p1",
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

	// Poll 1: scans the two small header lines and stops before the >64 MiB line.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 1 failed: %v", err)
	}
	refs, err := codex.Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover = (%+v, %v)", refs, err)
	}
	sourceID := refs[0].SourceID
	cur1, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur1.CommittedOffset != headerOffset {
		t.Fatalf("after Poll 1 cursor = %+v, want offset %d", cur1, headerOffset)
	}

	// Poll 2: isolates the >64 MiB event_msg (with More=true because successor
	// already exists), flushes ONLY ["oversized-fallback"], hits terminal
	// rejection, retires ONLY the oversized line, and advances to oversizedEndOffset.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 2 failed: %v", err)
	}
	if len(reported) != 1 || !collector.IsTerminalReject(reported[0]) {
		t.Fatalf("expected 1 terminal reject report on Poll 2, got %#v", reported)
	}
	if len(attempted) != 1 || len(attempted[0]) != 1 || attempted[0][0] != "oversized-fallback" {
		t.Fatalf("Poll 2 attempted = %v, want [[oversized-fallback]]", attempted)
	}
	if _, pending, _ := store.LoadOutbox(ctx, sourceID); pending {
		t.Fatal("outbox stage left wedged after oversized fallback terminal reject")
	}
	cur2, ok, _ := store.Load(ctx, sourceID)
	if !ok || cur2.CommittedOffset != oversizedEndOffset || cur2.LastTurnSeq != 0 {
		t.Fatalf("after Poll 2 cursor = %+v, want offset=%d LastTurnSeq=0", cur2, oversizedEndOffset)
	}

	// Poll 3: emits the canonical successor cleanly at turn_seq=1.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 3 failed: %v", err)
	}
	if len(uploadedTexts) != 1 || uploadedTexts[0] != "canonical-successor" {
		t.Fatalf("uploaded texts = %v, want [canonical-successor]", uploadedTexts)
	}
}

// P2: Partial ACK after carried-over fallback flush MUST propagate ONLY the
// newly emitted carried published-event delta into per-record snapshots, never
// double-counting credits that already existed before the page.
func TestR5PublishedCountsAtPartialAck(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "codex-r5-p2.jsonl")

	// Poll 1: fallback "repeat" flushed and ACKed at EOF so PublishedEvents["repeat"] == 1.
	initialLines := []string{
		`{"timestamp":"2026-09-08T11:00:00Z","type":"session_meta","payload":{"id":"codex-r5-p2","cwd":"` + filepath.ToSlash(root) + `"}}`,
		`{"timestamp":"2026-09-08T11:00:01Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-x"}}`,
		`{"timestamp":"2026-09-08T11:00:02Z","type":"event_msg","payload":{"type":"agent_message","message":"repeat"}}`,
	}
	writeSession(t, path, initialLines...)

	store := collector.NewMemoryCursorStore()
	authorized := true
	currentAuth := collector.Authorization{
		Origin:          collector.OriginSymmetryRun,
		RepositorySlug:  "team/repo",
		RunID:           "run-r5-p2a",
		WorktreeRoot:    root,
		AuthFingerprint: strings.Repeat("a", 64),
	}
	auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
		if !authorized {
			return collector.Authorization{}, false, nil
		}
		return currentAuth, true, nil
	})

	var ackedPoll1 []string
	var ackedBeforeRevoke []string
	var ackedAfterReadmit []string
	phase := 1
	failBatch2 := true
	uploader := uploaderFunc(func(_ context.Context, b collector.EncodedBatch) error {
		if phase == 2 && failBatch2 && b.FirstTurnSeq == 102 {
			failBatch2 = false
			return errors.New("transient failure on batch 2")
		}
		dec, derr := collector.DecodeBoundedIngestBatch(bytes.NewReader(b.Payload))
		if derr != nil {
			return derr
		}
		for _, turn := range dec.Turns {
			switch phase {
			case 1:
				ackedPoll1 = append(ackedPoll1, turn.ContentText)
			case 2:
				ackedBeforeRevoke = append(ackedBeforeRevoke, turn.ContentText)
			case 3:
				ackedAfterReadmit = append(ackedAfterReadmit, turn.ContentText)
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

	// Poll 1: ACKs fallback "repeat" (turn_seq=1) -> PublishedEvents["repeat"] = 1.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Poll 1 failed: %v", err)
	}
	if len(ackedPoll1) != 1 || ackedPoll1[0] != "repeat" {
		t.Fatalf("Poll 1 ACKed = %v, want [repeat]", ackedPoll1)
	}

	// Append page 1 (2047 noise lines + 1 carried fallback "carried" at line #2048)
	// followed by page 2 (99 canonical drafts + 2 same-text canonical records "repeat"
	// with distinct native IDs: "mirror" consumes the 1 pre-existing credit, and
	// "distinct" MUST survive!).
	af, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	for range 2047 {
		if _, err := af.WriteString(`{"timestamp":"2026-09-08T11:00:03Z","type":"ignored_noise"}` + "\n"); err != nil {
			af.Close()
			t.Fatal(err)
		}
	}
	if _, err := af.WriteString(`{"timestamp":"2026-09-08T11:00:04Z","type":"event_msg","payload":{"type":"agent_message","message":"carried"}}` + "\n"); err != nil {
		af.Close()
		t.Fatal(err)
	}
	for i := range 99 {
		line := fmt.Sprintf(
			`{"timestamp":"2026-09-08T11:00:05Z","type":"response_item","payload":{"type":"message","id":"msg-%03d","role":"assistant","content":[{"type":"output_text","text":"canonical-%03d"}]}}`+"\n",
			i, i,
		)
		if _, err := af.WriteString(line); err != nil {
			af.Close()
			t.Fatal(err)
		}
	}
	// First canonical "repeat" ("mirror") matches the already-published fallback from Poll 1;
	// second canonical "repeat" ("distinct") is an unacknowledged distinct message.
	if _, err := af.WriteString(`{"timestamp":"2026-09-08T11:00:06Z","type":"response_item","payload":{"type":"message","id":"mirror","role":"assistant","content":[{"type":"output_text","text":"repeat"}]}}` + "\n"); err != nil {
		af.Close()
		t.Fatal(err)
	}
	if _, err := af.WriteString(`{"timestamp":"2026-09-08T11:00:07Z","type":"response_item","payload":{"type":"message","id":"distinct","role":"assistant","content":[{"type":"output_text","text":"repeat"}]}}` + "\n"); err != nil {
		af.Close()
		t.Fatal(err)
	}
	if err := af.Close(); err != nil {
		t.Fatal(err)
	}

	// Poll 2: batch 1 (carried + 99 canonical drafts = turns 2..101) ACKs;
	// batch 2 (turn 102 = "repeat" from "distinct") fails transiently.
	phase = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected Poll 2 to fail transiently on batch 2")
	}
	if len(ackedBeforeRevoke) != 100 || ackedBeforeRevoke[0] != "carried" || ackedBeforeRevoke[99] != "canonical-098" {
		t.Fatalf("unexpected Poll 2 batch 1 ACKed: len=%d first=%q last=%q", len(ackedBeforeRevoke), ackedBeforeRevoke[0], ackedBeforeRevoke[len(ackedBeforeRevoke)-1])
	}

	// Revoke staged binding -> reconciles partial ACK after canonical-098.
	authorized = false
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Revoke sync failed: %v", err)
	}

	// Readmit under a new binding -> MUST emit ["repeat"] for "distinct"
	// (NOT [] due to double-counted PublishedEvents["repeat"]).
	authorized = true
	phase = 3
	currentAuth.RunID = "run-r5-p2b"
	currentAuth.AuthFingerprint = strings.Repeat("b", 64)
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Readmit sync failed: %v", err)
	}
	if len(ackedAfterReadmit) != 1 || ackedAfterReadmit[0] != "repeat" {
		t.Fatalf("post-readmission turns = %v, want [repeat]", ackedAfterReadmit)
	}

	// Also verify the distinct-text twin case: when both canonical messages
	// after canonical-098 have NOT been published yet (say "twin" after an
	// earlier unrelated fallback "repeat"), BOTH emit cleanly after partial ACK.
	af2, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := af2.WriteString(`{"timestamp":"2026-09-08T11:00:08Z","type":"response_item","payload":{"type":"message","id":"twin-1","role":"assistant","content":[{"type":"output_text","text":"repeat"}]}}` + "\n"); err != nil {
		af2.Close()
		t.Fatal(err)
	}
	if _, err := af2.WriteString(`{"timestamp":"2026-09-08T11:00:09Z","type":"response_item","payload":{"type":"message","id":"twin-2","role":"assistant","content":[{"type":"output_text","text":"repeat"}]}}` + "\n"); err != nil {
		af2.Close()
		t.Fatal(err)
	}
	if err := af2.Close(); err != nil {
		t.Fatal(err)
	}
	ackedAfterReadmit = nil
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Follow-up sync failed: %v", err)
	}
	if len(ackedAfterReadmit) != 2 || ackedAfterReadmit[0] != "repeat" || ackedAfterReadmit[1] != "repeat" {
		t.Fatalf("follow-up turns = %v, want [repeat repeat]", ackedAfterReadmit)
	}
}
