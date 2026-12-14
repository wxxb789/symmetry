package collector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// P1-R6b: A transient Git probe failure (e.g. Git timeout) or temporarily
// missing recorded subdirectory during rediscovery after a cold restart MUST
// retain the pending unpinned outbox stage, skip new source work, and replay
// the exact original staged batch once the probe recovers.
func TestColdRestartUnpinnedTransientRediscoveryRetainsStageAndDrainsOnRecovery(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "unpinned-transient")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
	subDir := filepath.Join(repoDir, "nested", "work")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	auth1, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryCursorStore()
	ref := SourceRef{
		Kind: "claude_code", SourceID: "claude:cold-transient", NativeSessionID: "s-ct",
		CWD: subDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	parseCalls := 0
	engine1, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			parseCalls++
			return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "original-staged-turn"}}}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: auth1, Uploader: &flakyUploader{failures: 1}, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine1.Sync(ctx); err == nil {
		t.Fatal("expected initial upload failure to stage outbox")
	}
	stagedBefore, pending, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !pending || len(stagedBefore.Batches) != 1 {
		t.Fatalf("expected 1 staged batch, got pending=%v err=%v", pending, err)
	}
	origBatchID := stagedBefore.Batches[0].BatchID
	origStageID := stagedBefore.StageID

	// Cold restart: fresh authority without in-memory ad-hoc bindings.
	auth2, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Simulate a transient Git timeout during rediscovery.
	origGitFn := runGitReadOnlyFn
	t.Cleanup(func() { runGitReadOnlyFn = origGitFn })
	runGitReadOnlyFn = func(context.Context, string, ...string) (string, error) {
		return "", context.DeadlineExceeded
	}

	replayUploader := &flakyUploader{}
	parseCallsAfterRestart := 0
	engine2, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			parseCallsAfterRestart++
			return ParseDelta{IncarnationSeq: 1, NextOffset: 10}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: auth2, Uploader: replayUploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine2.Sync(ctx); err == nil {
		t.Fatal("expected transient git probe error to be surfaced on sync")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded in sync error, got %v", err)
	}
	if len(replayUploader.attempts) != 0 {
		t.Fatalf("transient probe failure must not upload: %#v", replayUploader.attempts)
	}
	if parseCallsAfterRestart != 0 {
		t.Fatalf("transient probe failure must skip new source work, got %d parse calls", parseCallsAfterRestart)
	}
	stillPending, ok, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !ok || stillPending.StageID != origStageID {
		t.Fatalf("transient git timeout discarded pending stage: ok=%v stageID=%q want=%q", ok, stillPending.StageID, origStageID)
	}

	// 2. Restore Git probe, but temporarily remove the recorded subdirectory.
	runGitReadOnlyFn = origGitFn
	if err := os.RemoveAll(subDir); err != nil {
		t.Fatal(err)
	}
	if err := engine2.Sync(ctx); err != nil {
		t.Fatalf("missing subdirectory rediscovery returned unexpected error: %v", err)
	}
	if len(replayUploader.attempts) != 0 {
		t.Fatalf("missing subdirectory must not upload: %#v", replayUploader.attempts)
	}
	if parseCallsAfterRestart != 0 {
		t.Fatalf("missing subdirectory must skip new source work, got %d parse calls", parseCallsAfterRestart)
	}
	stillPending, ok, err = store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !ok || stillPending.StageID != origStageID {
		t.Fatalf("temporarily missing subdirectory discarded pending stage: ok=%v stageID=%q", ok, stillPending.StageID)
	}

	// 3. Recreate the subdirectory inside the SAME intact Git worktree and sync again.
	// Rediscovery must prove the exact original checkout and drain the exact original batch ID.
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := engine2.Sync(ctx); err != nil {
		t.Fatalf("recovery sync failed: %v", err)
	}
	if len(replayUploader.attempts) != 1 || replayUploader.attempts[0] != origBatchID {
		t.Fatalf("recovery replay attempts = %#v, want [%s]", replayUploader.attempts, origBatchID)
	}
	if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
		t.Fatal("outbox stage still pending after successful recovery drain")
	}
}

// P3-R7b: readRecords (used by ScanSnapshot) disables the rolling digest tracker
// so snapshot winner scans do not compute and discard per-row 64 KiB digests.
func TestReadRecordsSkipsRollingDigestsForSnapshotScans(t *testing.T) {
	ctx := context.Background()
	data := []byte("{\"id\":\"r1\",\"v\":1}\n{\"id\":\"r2\",\"v\":2}\n")
	reader := &mutatingAfterFirstRead{
		data:         data,
		mutated:      data,
		readsPerByte: make([]int, len(data)),
	}
	recs, consumed, more, malformed, err := readRecords(ctx, reader, 0, int64(len(data)), maxSnapshotPageBytes, maxSnapshotPageRows)
	if err != nil || malformed != nil || more {
		t.Fatalf("readRecords failed: err=%v malformed=%v more=%v", err, malformed, more)
	}
	if len(recs) != 2 || consumed != int64(len(data)) {
		t.Fatalf("unexpected records/consumed: len=%d consumed=%d", len(recs), consumed)
	}
	for i, r := range recs {
		if r.PrefixSHA256 != "" || r.TailSHA256 != "" {
			t.Fatalf("record[%d] unexpectedly computed rolling digests: prefix=%q tail=%q", i, r.PrefixSHA256, r.TailSHA256)
		}
	}
}
