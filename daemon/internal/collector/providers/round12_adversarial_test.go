package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// deterministicHighEntropy generates a deterministic, incompressible ASCII
// payload of exact length n so gzip wire splitting is 100% reproducible.
func deterministicHighEntropy(seed string, n int) string {
	var sb strings.Builder
	sb.Grow(n)
	idx := 0
	for sb.Len() < n {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", seed, idx)))
		sb.WriteString(hex.EncodeToString(h[:]))
		idx++
	}
	return sb.String()[:n]
}

// 1. P1-R9b: 512 proofs + `event(X), 48 x 28 KiB high-entropy canonicals,
// canonical(X), boundary`; gzip-split batch 1 (12 canonicals) ACKs, batch 2
// fails, truncate before `canonical(X)`, append replacement boundary, revoke
// -> 0 replayed canonicals, exact 1 X (all in incarnation 1).
func TestR12ReviewB1ByteSplitAckThenTruncation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r12-p1-r9b.jsonl")

	lines := make([]string, 0, maxMessageLedger+4)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r12-p1-r9b","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r12-r9b","model":"gpt-x"}}`,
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
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fenceOffset := seedInfo.Size()

	const nCanon = 48
	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	for i := 1; i <= nCanon; i++ {
		body := fmt.Sprintf("c%02d:", i) + deterministicHighEntropy(fmt.Sprintf("b1-%02d", i), 28*1024)
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-%02d","content":[{"type":"output_text","text":%q}]}}`+"\n",
			i, body,
		))
	}
	beforeCanonXSize := fenceOffset + int64(sb.Len())
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-X","content":[{"type":"output_text","text":"X"}]}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r12-r9b-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// Gzip cap splits the 48-canonical B1 delta into multiple wire batches;
	// ACK batch 1, fail batch 2.
	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second wire batch upload to fail")
	}

	// Truncate immediately before canonical(X), append replacement boundary,
	// and revoke via AuthFingerprint change.
	if err := os.Truncate(path, beforeCanonXSize); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r12-r9b-repl","model":"gpt-x"}}`+"\n",
	)
	slug = "Team/New"
	fp = strings.Repeat("b", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation + truncate failed: %v", err)
	}

	canonCounts := make(map[string]int, nCanon)
	xCount := 0
	for _, enc := range uploader.acked {
		if enc.IncarnationSeq != 1 {
			t.Fatalf("P1-R9b: expected incarnation 1, got %d", enc.IncarnationSeq)
		}
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			if turn.ContentText == "X" {
				xCount++
			}
			if strings.HasPrefix(turn.NativeEntryID, "canon-") && turn.NativeEntryID != "canon-X" {
				canonCounts[turn.NativeEntryID]++
			}
		}
	}
	for i := 1; i <= nCanon; i++ {
		id := fmt.Sprintf("canon-%02d", i)
		if canonCounts[id] != 1 {
			t.Fatalf("P1-R9b: canonical %q emitted %d times, want exact 1", id, canonCounts[id])
		}
	}
	if xCount != 1 {
		t.Fatalf("P1-R9b: X emitted %d times, want exact 1", xCount)
	}
}

// 2. P1-R12a: seed `seed-0` + post-fence `event(seed-0), canonical(seed-0),
// 100 unrelated canonicals, closing suffix`; ACK 100 canonicals, rewrite suffix
// preserving `canonical(seed-0)` -> emits exact 1 post-fence `seed-0` turn.
func TestR12ReviewB1PreservesPreFenceOwnership(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r12-p1-r12a.jsonl")

	lines := make([]string, 0, maxMessageLedger+4)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r12-p1-r12a","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r12-12a","model":"gpt-x"}}`,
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
	seedInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fenceOffset := seedInfo.Size()

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"seed-0"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-seed-0","content":[{"type":"output_text","text":"seed-0"}]}}` + "\n")
	for i := 1; i <= 100; i++ {
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"u-%03d","content":[{"type":"output_text","text":"u-%03d"}]}}`+"\n",
			i, i,
		))
	}
	after100Size := fenceOffset + int64(sb.Len())
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"tail-canon","content":[{"type":"output_text","text":"tail-canon"}]}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:07Z","type":"turn_context","payload":{"turn_id":"turn-r12-12a-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// ACK the first 100 unrelated canonicals (batch 1), fail batch 2 (tail-canon).
	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second batch to fail")
	}

	// Replace suffix after the 100 unrelated canonicals (preserving canonical(seed-0)).
	if err := os.Truncate(path, after100Size); err != nil {
		t.Fatal(err)
	}
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:08Z","type":"turn_context","payload":{"turn_id":"turn-r12-12a-repl","model":"gpt-x"}}`+"\n",
	)
	slug = "Team/New"
	fp = strings.Repeat("d", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after suffix rewrite failed: %v", err)
	}

	seed0Count := 0
	for _, enc := range uploader.acked {
		if enc.IncarnationSeq != 1 {
			t.Fatalf("P1-R12a: expected incarnation 1, got %d", enc.IncarnationSeq)
		}
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			if turn.ContentText == "seed-0" {
				seed0Count++
			}
		}
	}
	// 1 pre-fence seed-0 + 1 post-fence event(seed-0) = 2 total!
	if seed0Count != 2 {
		t.Fatalf("P1-R12a: total seed-0 turns = %d, want 2 (1 pre-fence + 1 post-fence)", seed0Count)
	}
}

// 3. P1-R12b: 48 x 28 KiB overflow events + boundary (no canonicals);
// gzip-split batch 1 (12 events) ACKs, batch 2 fails, change AuthFingerprint
// on unchanged file -> 0 replayed fallbacks.
func TestR12ReviewB2ByteSplitAckWithStableBoundary(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r12-p1-r12b.jsonl")

	lines := make([]string, 0, maxMessageLedger+4)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r12-p1-r12b","cwd":%q}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r12-12b","model":"gpt-x"}}`,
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
	fp := strings.Repeat("e", 64)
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

	const nEvents = 48
	var sb strings.Builder
	bodies := make([]string, nEvents)
	for i := range nEvents {
		bodies[i] = fmt.Sprintf("ev%02d:", i) + deterministicHighEntropy(fmt.Sprintf("b2-%02d", i), 28*1024)
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":%q}}`+"\n",
			bodies[i],
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r12-12b-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// Gzip cap splits the 48 fallbacks into wire batches; ACK batch 1, fail batch 2.
	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second wire batch to fail")
	}

	// Revoke via AuthFingerprint change on the UNCHANGED file.
	slug = "Team/New"
	fp = strings.Repeat("f", 64)
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation on unchanged file failed: %v", err)
	}

	counts := make(map[string]int, nEvents)
	for _, enc := range uploader.acked {
		if enc.IncarnationSeq != 1 {
			t.Fatalf("P1-R12b: expected incarnation 1, got %d", enc.IncarnationSeq)
		}
		dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range dec.Turns {
			if strings.HasPrefix(turn.ContentText, "ev") {
				counts[turn.ContentText]++
			}
		}
	}
	for i, body := range bodies {
		if counts[body] != 1 {
			t.Fatalf("P1-R12b: fallback %d emitted %d times, want exact 1", i, counts[body])
		}
	}
}

// 4. P2-R9e: Phase-level test swapping discovered boundary with equal-length
// no-op + restored mtime before drain init -> rejected, never pairs stale turn
// key with no-op digest.
func TestR12ReviewDrainProofMatchesDiscoveredBoundary(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r12-p2-r9e.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r12-p2-r9e", t.TempDir(), "turn-r12-9e", "")

	evLine := `{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n"
	boundaryLine := `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r12-9e-next","model":"gpt-x"}}` + "\n"
	noopLine := `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"xxxxxxxxxxxxxxxxx"}}` + "\n"
	if diff := len(boundaryLine) - len(noopLine); diff > 0 {
		noopLine = `{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("x", 17+diff) + `"}}` + "\n"
	} else if diff < 0 {
		boundaryLine = `{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r12-9e-` + strings.Repeat("a", -diff) + `next","model":"gpt-x"}}` + "\n"
	}
	if len(boundaryLine) != len(noopLine) {
		t.Fatalf("length mismatch: boundary=%d noop=%d", len(boundaryLine), len(noopLine))
	}
	appendSession(t, path, evLine+boundaryLine)
	origInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := origInfo.ModTime()

	scan, err := collector.ScanJSONL(ctx, path, cur)
	if err != nil {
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

	// Phase 1: discover distinct boundary.
	hit, _, closed, _ := codexAdvanceBoundaryProbe(
		ctx, scan.Records, 0, "", false, fenceCoord, saved.TurnKey, saved.TurnSeq,
		time.Time{}, saved.ModelOffset, saved.HasModelOffset,
		messages, path, scan.FileID, scan.More, scan.StartOffset, scanCoord, scan.RangeSHA256, newCodexPollBudget(),
	)
	if !closed {
		t.Fatal("P2-R9e: expected boundary discovery to succeed")
	}

	// Swap the discovered boundary with equal-length no-op AND restore mtime!
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(noopLine), hit.startOffset); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	// Phase 2: drain init MUST reject the stale boundary hit because its
	// discovery-bound content proof no longer matches disk bytes!
	drainInit, okInit, _ := codexInitClosedDrain(
		ref, scan.FileID, fenceCoord, hit, saved.TurnKey,
		time.Time{}, saved.ModelOffset, saved.HasModelOffset, saved.Foreign, saved.OwnSessionKey, messages, newCodexPollBudget(), false,
	)
	if okInit || drainInit != nil {
		t.Fatalf("P2-R9e: codexInitClosedDrain accepted stale boundary after equal-length same-mtime no-op swap!")
	}
}

// 5. P2-R10b: ProbeJSONLPageBounded with 2,097,152-byte limit never consumes
// >2,097,152 bytes on multi-record input; shared budget bounds combined work.
func TestR12ReviewBoundedProbeOvershootsByteBudget(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r12-p2-r10b.jsonl")

	const limit = int64(2 << 20) // 2,097,152 bytes
	// Write 65 records of ~33 KiB each (total > 2 MiB) so the 64th record would
	// overshoot 2,097,152 bytes if the scanner checked after consuming!
	lineBody := strings.Repeat("z", 33*1024)
	recLine := fmt.Sprintf(`{"type":"event_msg","payload":{"type":"token_count","pad":%q}}`, lineBody) + "\n"
	var sb strings.Builder
	for range 70 {
		sb.WriteString(recLine)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := collector.ProbeJSONLPageBounded(ctx, path, "", 0, 0, "", "", limit, 2048, func(collector.Record) bool {
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ConsumedBytes > limit {
		t.Fatalf("P2-R10b: ProbeJSONLPageBounded consumed %d bytes, exceeding limit %d", res.ConsumedBytes, limit)
	}
	if res.RecordsRead == 0 || !res.More {
		t.Fatalf("P2-R10b: expected bounded partial page with More=true, got records=%d more=%v", res.RecordsRead, res.More)
	}

	// Also verify shared codexPollBudget charges verification + record reads together.
	budget := newCodexPollBudget()
	budget.spendBytes(codexDrainPollMaxBytes - 1024)
	if !budget.canSpendRecord(512) {
		t.Fatal("P2-R10b: expected 512-byte first record to fit in remaining 1024 bytes")
	}
	if !budget.spendRecord(512) {
		t.Fatal("P2-R10b: expected first spendRecord to succeed")
	}
	if budget.canSpendRecord(1024) {
		t.Fatal("P2-R10b: second record exceeding remaining 512 bytes MUST be rejected before consumption")
	}
}

// 6. P2-R10e: `before` + `event(X), 23 x 28 KiB B1 canonicals,
// session_meta(branch=future), boundary`; gzip-split batch 1 ACKs while batch 2
// fails -> batch 1's GitBranch is "before", NOT "future".
func TestR12ReviewB1MetadataWaitsForFinalWireAck(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "r12-p2-r10e.jsonl")

	lines := make([]string, 0, maxMessageLedger+4)
	lines = append(lines,
		fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:00Z","type":"session_meta","payload":{"id":"r12-p2-r10e","cwd":%q,"git":{"branch":"before"}}}`, root),
		`{"timestamp":"2026-09-07T14:00:01Z","type":"turn_context","payload":{"turn_id":"turn-r12-10e","model":"gpt-x"}}`,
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
			RepositorySlug:  "Team/Meta",
			RunID:           "run-meta",
			WorktreeRoot:    root,
			AuthFingerprint: strings.Repeat("9", 64),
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

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}` + "\n")
	for i := 1; i <= 23; i++ {
		body := fmt.Sprintf("m%02d:", i) + deterministicHighEntropy(fmt.Sprintf("meta-%02d", i), 28*1024)
		sb.WriteString(fmt.Sprintf(
			`{"timestamp":"2026-09-07T14:00:04Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"mc-%02d","content":[{"type":"output_text","text":%q}]}}`+"\n",
			i, body,
		))
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"session_meta","payload":{"id":"r12-p2-r10e","git":{"branch":"future"}}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:06Z","type":"turn_context","payload":{"turn_id":"turn-r12-10e-next","model":"gpt-x"}}` + "\n")
	appendSession(t, path, sb.String())

	// Gzip cap splits the final delta into wire batches; ACK batch 1, fail batch 2.
	uploader.count = 0
	uploader.failAt = 2
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected second wire batch to fail")
	}
	if len(uploader.acked) <= seedBatches {
		t.Fatal("P2-R10e: expected first wire batch of final delta to be ACKed")
	}
	batch1, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[seedBatches].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if batch1.Source.GitBranch != "before" {
		t.Fatalf("P2-R10e: first wire batch leaked GitBranch=%q, want %q", batch1.Source.GitBranch, "before")
	}
}

// 7a. P2-R11a (record-page variant): 512 proofs + `event(X), same-turn
// turn_context, 2,046 no-ops, canonical(X)` with NO next turn -> resolves and
// emits exact 1 native `canonical(X)`.
func TestR12ReviewLastTurnPairAcrossPageWithoutNextTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r12-p2-r11a-rec.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r12-p2-r11a-rec", t.TempDir(), "turn-r12-11a", "")

	var sb strings.Builder
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"cross-page-pair"}}` + "\n")
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r12-11a","model":"gpt-z"}}` + "\n")
	for range 2046 {
		sb.WriteString(`{"timestamp":"2026-09-07T14:00:04Z","type":"event_msg","payload":{"type":"token_count"}}` + "\n")
	}
	sb.WriteString(`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-cross-page","content":[{"type":"output_text","text":"cross-page-pair"}]}}` + "\n")
	appendSession(t, path, sb.String())

	var emitted []collector.TurnDraft
	for range 8 {
		delta := parseProvider(t, Codex{}, ref, cur)
		emitted = append(emitted, delta.Turns...)
		cur = advanceCursor(ref, cur, delta)
		if !delta.More {
			break
		}
	}
	if len(emitted) != 1 || emitted[0].NativeEntryID != "canon-cross-page" || emitted[0].Content != "cross-page-pair" || emitted[0].Model != "gpt-z" {
		t.Fatalf("P2-R11a (record page): got %#v, want 1 native canonical(cross-page-pair) with model gpt-z", emitted)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R11a (record page): final offset %d != EOF %d", cur.CommittedOffset, info.Size())
	}
}

// 7b. P2-R11a (byte-page variant): 512 proofs + `event(X), 8 MiB same-turn
// turn_context, canonical(X)` with NO next turn -> resolves and emits exact 1
// native `canonical(X)`.
func TestR12ReviewAdjacentLastTurnPairAcrossBytePageWithoutNextTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r12-p2-r11a-byte.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r12-p2-r11a-byte", t.TempDir(), "turn-r12-11b", "")

	bigPad := strings.Repeat("p", 8<<20)
	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"byte-page-pair"}}`+"\n"+
			fmt.Sprintf(`{"timestamp":"2026-09-07T14:00:04Z","type":"turn_context","payload":{"turn_id":"turn-r12-11b","model":"gpt-big","pad":%q}}`, bigPad)+"\n"+
			`{"timestamp":"2026-09-07T14:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-byte-page","content":[{"type":"output_text","text":"byte-page-pair"}]}}`+"\n",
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
	if len(emitted) != 1 || emitted[0].NativeEntryID != "canon-byte-page" || emitted[0].Content != "byte-page-pair" || emitted[0].Model != "gpt-big" {
		t.Fatalf("P2-R11a (byte page): got %#v, want 1 native canonical(byte-page-pair) with model gpt-big", emitted)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.CommittedOffset != info.Size() {
		t.Fatalf("P2-R11a (byte page): final offset %d != EOF %d", cur.CommittedOffset, info.Size())
	}
}

// 8. P2-R12c: `event(X)` at 14:00:03, unknown record at 14:00:12, untimestamped
// boundary, untimestamped canonical -> canonical gets 14:00:12, NOT 14:00:03.
func TestR12ReviewZeroCanonFastPathCarriesLastConsumedTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r12-p2-r12c.jsonl")
	ref, cur := seedCodex512Turn(t, path, "r12-p2-r12c", t.TempDir(), "turn-r12-12c", "")

	appendSession(t, path,
		`{"timestamp":"2026-09-07T14:00:03Z","type":"event_msg","payload":{"type":"agent_message","message":"X"}}`+"\n"+
			`{"timestamp":"2026-09-07T14:00:12Z","type":"unknown_top_level","payload":{"note":"ts-advance"}}`+"\n"+
			`{"type":"turn_context","payload":{"turn_id":"turn-r12-12c-next","model":"gpt-x"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"after-untimed","content":[{"type":"output_text","text":"after-untimed"}]}}`+"\n",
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
	wantTS := time.Date(2026, 9, 7, 14, 0, 12, 0, time.UTC)
	found := false
	for _, turn := range emitted {
		if turn.NativeEntryID == "after-untimed" {
			found = true
			if !turn.OccurredAt.Equal(wantTS) {
				t.Fatalf("P2-R12c: untimestamped canonical got OccurredAt=%v, want %v", turn.OccurredAt, wantTS)
			}
		}
	}
	if !found {
		t.Fatalf("P2-R12c: did not find after-untimed turn in %#v", emitted)
	}
}
