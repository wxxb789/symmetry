package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// P1-4a: Ad-hoc outbox replay MUST re-verify the admitted checkout's live
// physical Git identity and live origin remote:
//  1. Unpinned checkout replaced at the same pathname (new dir/git identity)
//     -> replay is revoked and discarded, even with unchanged enrollment.
//  2. Pinned checkout whose Git origin remote is mutated in place (same dir ID)
//     -> replay is revoked and discarded, even with unchanged enrollment.
//  3. Unpinned checkout on a fresh EnrolledAuthority instance (unable to prove
//     live physical Git binding without persisting raw CWD) -> fails closed.
//  4. Pinned checkout that remains intact on disk across a fresh authority
//     instance -> live Git probe verifies identity + origin and replay succeeds.
func TestAdHocOutboxReplayReverifiesLiveGitIdentityAndOrigin(t *testing.T) {
	ctx := context.Background()

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// Case 1: Unpinned checkout replaced at same pathname -> revoked.
	t.Run("unpinned_replaced_checkout_revoked", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "unpinned")
		initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
		auth, err := NewEnrolledAuthority([]Repository{{
			Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		store := NewMemoryCursorStore()
		ref := SourceRef{
			Kind: "claude_code", SourceID: "claude:opaque-unpinned", NativeSessionID: "s-unpinned",
			CWD: repoDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}
		uploader := &flakyUploader{failures: 1}
		engine, err := NewEngine(EngineOptions{
			Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
				return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "secret"}}}, nil
			}}},
			Scrubber: ScrubberFunc{}, Authority: auth, Uploader: uploader, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Sync(ctx); err == nil {
			t.Fatal("expected first upload to fail")
		}
		// Replace the checkout at the exact same pathname (same origin URL, new physical Git dir).
		if err := os.RemoveAll(repoDir); err != nil {
			t.Fatal(err)
		}
		initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
		// Replay on the SAME authority with empty discovery: MUST fail closed and discard.
		replayUploader := &flakyUploader{}
		replayEngine, err := NewEngine(EngineOptions{
			Providers: []Provider{&multiRefProvider{}}, Scrubber: ScrubberFunc{},
			Authority: auth, Uploader: replayUploader, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := replayEngine.Sync(ctx); err != nil {
			t.Fatalf("replay sync err: %v", err)
		}
		if len(replayUploader.attempts) != 0 {
			t.Fatalf("replaced unpinned checkout replayed staged batch: %#v", replayUploader.attempts)
		}
		if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
			t.Fatal("replaced unpinned checkout stage was not discarded")
		}
	})

	// Case 2: Pinned checkout whose Git origin remote changes in place -> revoked.
	t.Run("pinned_inplace_origin_change_revoked", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "pinned")
		initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
		auth, err := NewEnrolledAuthority([]Repository{{
			Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo", WorktreeRoot: repoDir,
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		store := NewMemoryCursorStore()
		ref := SourceRef{
			Kind: "claude_code", SourceID: "claude:opaque-pinned", NativeSessionID: "s-pinned",
			CWD: repoDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}
		engine, err := NewEngine(EngineOptions{
			Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
				return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "pinned"}}}, nil
			}}},
			Scrubber: ScrubberFunc{}, Authority: auth, Uploader: &flakyUploader{failures: 1}, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Sync(ctx); err == nil {
			t.Fatal("expected initial upload failure")
		}
		// Change origin remote IN PLACE while keeping the exact same directory ID.
		runGit(repoDir, "remote", "set-url", "origin", "https://example.com/Personal/Private.git")
		replayUploader := &flakyUploader{}
		replayEngine, err := NewEngine(EngineOptions{
			Providers: []Provider{&multiRefProvider{}}, Scrubber: ScrubberFunc{},
			Authority: auth, Uploader: replayUploader, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := replayEngine.Sync(ctx); err != nil {
			t.Fatalf("replay sync err: %v", err)
		}
		if len(replayUploader.attempts) != 0 {
			t.Fatalf("pinned checkout with changed origin replayed staged batch: %#v", replayUploader.attempts)
		}
		if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
			t.Fatal("origin-mutated pinned stage was not discarded")
		}
	})

	// Case 3: Unpinned ad-hoc stage on a fresh EnrolledAuthority (cold restart
	// before discovery): MUST withhold upload while proof is missing, RETAIN
	// the pending outbox stage (never delete it!), and allow trusted
	// rediscovery to re-establish the exact binding and drain the stage.
	t.Run("unpinned_fresh_authority_retains_stage_until_rediscovery", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "unpinned-restart")
		initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
		auth1, err := NewEnrolledAuthority([]Repository{{
			Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		store := NewMemoryCursorStore()
		ref := SourceRef{
			Kind: "claude_code", SourceID: "claude:opaque-restart", NativeSessionID: "s-restart",
			CWD: repoDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}
		engine1, err := NewEngine(EngineOptions{
			Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
				return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "restart"}}}, nil
			}}},
			Scrubber: ScrubberFunc{}, Authority: auth1, Uploader: &flakyUploader{failures: 1}, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine1.Sync(ctx); err == nil {
			t.Fatal("expected initial upload failure")
		}
		// Fresh authority instance has no live checkout binding yet for unpinned repo.
		auth2, err := NewEnrolledAuthority([]Repository{{
			Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		replayUploader := &flakyUploader{}
		engine2, err := NewEngine(EngineOptions{
			Providers: []Provider{&multiRefProvider{}}, Scrubber: ScrubberFunc{},
			Authority: auth2, Uploader: replayUploader, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine2.Sync(ctx); err != nil {
			t.Fatalf("replay sync err: %v", err)
		}
		if len(replayUploader.attempts) != 0 {
			t.Fatalf("unverifiable unpinned stage replayed after restart: %#v", replayUploader.attempts)
		}
		// Stage MUST be retained (not destroyed!) while proof is missing.
		staged, pending, err := store.LoadOutbox(ctx, ref.SourceID)
		if err != nil || !pending || len(staged.Batches) != 1 {
			t.Fatalf("cold restart destroyed replayable unpinned stage: pending=%v err=%v", pending, err)
		}
		origBatchID := staged.Batches[0].BatchID
		// Now trusted rediscovery sees the unchanged source checkout -> re-binds
		// the exact physical checkout and drains the preserved stage!
		rediscoverEngine, err := NewEngine(EngineOptions{
			Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
				return ParseDelta{IncarnationSeq: 1, NextOffset: 10}, nil
			}}},
			Scrubber: ScrubberFunc{}, Authority: auth2, Uploader: replayUploader, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := rediscoverEngine.Sync(ctx); err != nil {
			t.Fatalf("rediscovery drain failed: %v", err)
		}
		if len(replayUploader.batches) != 1 || replayUploader.batches[0].BatchID != origBatchID {
			t.Fatalf("rediscovery did not drain preserved stage: got %#v want batch %s", replayUploader.batches, origBatchID)
		}
		if _, stillPending, _ := store.LoadOutbox(ctx, ref.SourceID); stillPending {
			t.Fatal("stage still pending after rediscovery drain")
		}
	})

	// Case 4: Pinned intact checkout across fresh EnrolledAuthority -> succeeds.
	t.Run("pinned_intact_across_restart_succeeds", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "pinned-ok")
		initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
		auth1, err := NewEnrolledAuthority([]Repository{{
			Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo", WorktreeRoot: repoDir,
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		store := NewMemoryCursorStore()
		ref := SourceRef{
			Kind: "claude_code", SourceID: "claude:opaque-pinned-ok", NativeSessionID: "s-ok",
			CWD: repoDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		}
		engine1, err := NewEngine(EngineOptions{
			Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
				return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "pinned ok"}}}, nil
			}}},
			Scrubber: ScrubberFunc{}, Authority: auth1, Uploader: &flakyUploader{failures: 1}, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine1.Sync(ctx); err == nil {
			t.Fatal("expected initial failure")
		}
		auth2, err := NewEnrolledAuthority([]Repository{{
			Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo", WorktreeRoot: repoDir,
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		replayUploader := &flakyUploader{}
		engine2, err := NewEngine(EngineOptions{
			Providers: []Provider{&multiRefProvider{}}, Scrubber: ScrubberFunc{},
			Authority: auth2, Uploader: replayUploader, Cursors: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine2.Sync(ctx); err != nil {
			t.Fatalf("pinned intact replay failed: %v", err)
		}
		if len(replayUploader.batches) != 1 {
			t.Fatalf("pinned intact replay batches = %d, want 1", len(replayUploader.batches))
		}
	})
}

// P1-4b & P1-4c:
//  1. A multi-draft native record at turn boundary #100 (e.g. 99 single-turn
//     records + 1 record producing 3 drafts) MUST stay atomic in batch 2 rather
//     than splitting across batch 1 and batch 2; partial-ACK revocation after
//     batch 1 resumes strictly at record #100 with zero duplicate drafts.
//  2. Partial watermark digests MUST be parser-bound from the verified ScanJSONL
//     read generation, never reopened post-parse; if the file is rewritten in
//     place after parse or digests are missing, partial watermarks never certify
//     the rewritten bytes or fall back to empty hashes.
func TestAtomicMultiDraftBatchBoundaryAndParserBoundPartialDigests(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	// Build a 101-line JSONL file: lines 1..99 produce 1 turn each; line 100
	// produces 3 drafts (multi-block assistant record); line 101 produces 1 turn.
	// Total = 103 turns. Atomic batching must put lines 1..99 (99 turns) in
	// batch 1 and lines 100..101 (4 turns) in batch 2 so line 100 is NEVER split.
	jsonlPath := filepath.Join(base, "multidraft.jsonl")
	var content strings.Builder
	for i := 1; i <= 99; i++ {
		fmt.Fprintf(&content, `{"n":%d,"count":1}`+"\n", i)
	}
	fmt.Fprintf(&content, `{"n":100,"count":3}`+"\n")
	fmt.Fprintf(&content, `{"n":101,"count":1}`+"\n")
	if err := os.WriteFile(jsonlPath, []byte(content.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	ref := SourceRef{
		Kind: "test", SourceID: "test:multidraft", Path: jsonlPath,
		NativeSessionID: "sess-md", ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	provider := &stubProvider{
		ref: ref,
		parse: func(ctx context.Context, ref SourceRef, cursor SourceCursor, _ *PollBudget) (ParseDelta, error) {
			scan, err := ScanJSONL(ctx, ref.Path, cursor)
			if err != nil {
				return ParseDelta{}, err
			}
			drafts := make([]TurnDraft, 0, len(scan.Records)+2)
			for _, rec := range scan.Records {
				var obj struct {
					N     int `json:"n"`
					Count int `json:"count"`
				}
				if err := json.Unmarshal(rec.Line, &obj); err != nil {
					continue
				}
				cont, _ := json.Marshal(map[string]int{"last_n": obj.N})
				for k := range obj.Count {
					drafts = append(drafts, TurnDraft{
						NativeEntryID:      fmt.Sprintf("n%d-b%d", obj.N, k),
						Role:               RoleAssistant,
						Content:            fmt.Sprintf("rec-%d-part-%d", obj.N, k),
						SourceOffsetEnd:    rec.EndOffset,
						SourcePrefixSHA256: rec.PrefixSHA256,
						SourceTailSHA256:   rec.TailSHA256,
						RecordContinuation: cont,
					})
				}
			}
			delta := DeltaFromScan(scan, drafts)
			if len(drafts) > 0 {
				delta.Continuation = drafts[len(drafts)-1].RecordContinuation
			}
			return delta, nil
		},
	}

	store := NewMemoryCursorStore()
	binding := Binding{Origin: OriginLocalAdhoc, RepositorySlug: "Team/Old"}
	fp := hashHex([]byte("b-old"))
	auth := AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
		return Authorization{
			Origin: binding.Origin, RepositorySlug: binding.RepositorySlug,
			RunID: binding.RunID, AuthFingerprint: fp,
		}, true, nil
	})
	uploader := &recordingFailAtUploader{failAt: 2}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: auth, Uploader: uploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected batch 2 failure")
	}
	stage, ok, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !ok || len(stage.Batches) != 2 || stage.Acked != 1 {
		t.Fatalf("unexpected stage: %#v ok=%v err=%v", stage, ok, err)
	}
	if stage.Batches[0].TurnCount != 99 || stage.Batches[1].TurnCount != 4 {
		t.Fatalf("multi-draft record was split across batches: b0=%d b1=%d",
			stage.Batches[0].TurnCount, stage.Batches[1].TurnCount)
	}
	wm0 := stage.BatchWatermarks[0]
	if !wm0.HasOffset || !isHexSHA256(wm0.PrefixSHA) || !isHexSHA256(wm0.TailSHA) {
		t.Fatalf("batch 0 watermark missing parser-bound digests: %#v", wm0)
	}
	if !wm0.HasCont || string(wm0.Continuation) != `{"last_n":99}` {
		t.Fatalf("batch 0 watermark missing exact continuation: %#v", wm0)
	}

	// Revoke binding and rediscover: MUST resume strictly at line 100 and emit
	// all 3 drafts of line 100 + line 101 (4 turns total, zero duplicates).
	binding = Binding{Origin: OriginSymmetryRun, RepositorySlug: "Team/New", RunID: "run-9"}
	fp = hashHex([]byte("b-new"))
	uploader.failAt = 0
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("resync after revocation failed: %v", err)
	}
	if len(uploader.acked) != 2 {
		t.Fatalf("expected 2 acked batches, got %d", len(uploader.acked))
	}
	b2, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(b2.Turns) != 4 || b2.Turns[0].ContentText != "rec-100-part-0" || b2.Turns[2].ContentText != "rec-100-part-2" || b2.Turns[3].ContentText != "rec-101-part-0" {
		t.Fatalf("resumed turns wrong: %#v", b2.Turns)
	}

	// P1-4c check: A turn mark lacking parser-bound digests MUST NOT advance the
	// partial watermark offset (never falls back to empty hashes or file reopen).
	missingDigestMarks := []turnSourceMark{
		{offsetEnd: 100}, // missing prefixSHA and tailSHA
		{offsetEnd: 200},
	}
	dummyTurns := []CollectedTurn{
		{TurnSeq: 1},
		{TurnSeq: 2},
	}
	dummyBatches := []EncodedBatch{
		{FirstTurnSeq: 1, LastTurnSeq: 1},
		{FirstTurnSeq: 2, LastTurnSeq: 2},
	}
	wms, err := computeBatchWatermarks(SourceCursor{}, SourceCursor{IncarnationState: IncarnationState{IncarnationSeq: 1, CommittedOffset: 200}}, dummyTurns, missingDigestMarks, dummyBatches, nil, SourceRef{}, nil)
	if err != nil {
		t.Fatalf("computeBatchWatermarks failed: %v", err)
	}
	if wms[0].HasOffset || wms[0].Offset != 0 {
		t.Fatalf("watermark advanced without parser-bound digests: %#v", wms[0])
	}
}

// P2-2b: Replacing 1 row in a full 65,536-row complete snapshot MUST succeed
// with exactly 65,536 committed rows (pruning the vanished row BEFORE checking
// the 65,536 cap), while intermediate pages that cannot prune yet still fail
// closed at > 65,536.
func TestScanSnapshotReplacesRowAtExact65536BudgetAfterFinalPrune(t *testing.T) {
	ctx := context.Background()
	existing := make(map[string]RowDigest, maxSnapshotRowBudget)
	for i := range maxSnapshotRowBudget {
		existing[snapshotRowKey("row-"+strconv.Itoa(i))] = RowDigest{Digest: "d-old"}
	}
	// Build a complete snapshot containing rows 1..65535 (unchanged) + 1 brand-new
	// row "row-replacement" (row-0 vanished). Because all 65,535 unchanged rows
	// match their committed digests, only 1 row changes -> single final page ->
	// vanished "row-0" is pruned -> committed ledger stays exactly 65,536!
	path := filepath.Join(t.TempDir(), "replace-at-cap.jsonl")
	var buf strings.Builder
	buf.Grow(maxSnapshotRowBudget * 40)
	for i := 1; i < maxSnapshotRowBudget; i++ {
		line := fmt.Sprintf(`{"id":"row-%d","updated_at":"1"}`, i)
		existing[snapshotRowKey("row-"+strconv.Itoa(i))] = RowDigest{Digest: hashHex([]byte(line))}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	buf.WriteString(`{"id":"row-replacement","updated_at":"2"}` + "\n")
	if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := ScanSnapshot(ctx, path, SourceCursor{SourceID: "cap", RowDigests: existing}, testIdentity)
	if err != nil {
		t.Fatalf("replacing 1 row at 65,536 budget failed: %v", err)
	}
	if res.Incomplete || res.More {
		t.Fatalf("expected single complete page: incomplete=%v more=%v", res.Incomplete, res.More)
	}
	if len(res.Records) != 1 || !strings.Contains(string(res.Records[0].Line), "row-replacement") {
		t.Fatalf("expected only the replacement row, got %d records", len(res.Records))
	}
	if len(res.RowDigests) != maxSnapshotRowBudget {
		t.Fatalf("committed ledger size = %d, want %d", len(res.RowDigests), maxSnapshotRowBudget)
	}
	if _, stillOld := res.RowDigests[snapshotRowKey("row-0")]; stillOld {
		t.Fatal("vanished row-0 was not pruned")
	}
	if _, hasNew := res.RowDigests[snapshotRowKey("row-replacement")]; !hasNew {
		t.Fatal("replacement row missing from committed ledger")
	}
}
