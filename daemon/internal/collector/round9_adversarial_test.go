package collector

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// P1-R6b (Round 9): A valid subdirectory literally named "not a git repository"
// temporarily renamed away between stat and native `git -C` makes native Git
// exit 128 with:
//
//	fatal: cannot change to '.../not a git repository': No such file or directory
//
// The negative-diagnostic matcher MUST anchor strictly at the diagnostic prefix
// (never matching quoted pathnames inside operational errors), so rediscovery
// returns OutboxAuthProofMissing + error and retains the exact staged batch.
func TestColdRestartUnpinnedSubdirNamedNotAGitRepositoryTransientRenameRetainsStage(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "unpinned-r9-subdir")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
	subDir := filepath.Join(repoDir, "not a git repository")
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
		Kind: "claude_code", SourceID: "claude:r9-not-git-dir", NativeSessionID: "s-r9-notgit",
		CWD: subDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	engine1, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "r9-notgit-turn"}}}, nil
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

	// Cold restart with empty adHocBindings.
	auth2, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	origGitFn := runGitReadOnlyFn
	t.Cleanup(func() { runGitReadOnlyFn = origGitFn })
	renamedDir := subDir + ".moved"
	racedOnce := false
	runGitReadOnlyFn = func(callCtx context.Context, dir string, args ...string) (string, error) {
		if !racedOnce {
			racedOnce = true
			if err := os.Rename(subDir, renamedDir); err != nil {
				return "", err
			}
			out, gitErr := origGitFn(callCtx, dir, args...)
			_ = os.Rename(renamedDir, subDir)
			return out, gitErr
		}
		return origGitFn(callCtx, dir, args...)
	}

	// Direct authority verification MUST return OutboxAuthProofMissing + error.
	verdict, err := auth2.VerifyUnpinnedRediscovery(ctx, ref, stagedBefore.Auth)
	if err == nil {
		t.Fatalf("expected operational git error for transient rename of 'not a git repository', got nil (verdict=%v)", verdict)
	}
	if verdict != OutboxAuthProofMissing {
		t.Fatalf("verdict = %v, want OutboxAuthProofMissing (must not match quoted path 'not a git repository' as revocation)", verdict)
	}

	// Engine.Sync MUST retain the exact original staged batch and replay it
	// once the transient race clears.
	racedOnce = false
	uploader := &flakyUploader{}
	engine2, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 10}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: auth2, Uploader: uploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine2.Sync(ctx); err == nil {
		t.Fatal("expected sync to surface operational git error")
	}
	stillPending, ok, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !ok || stillPending.StageID != origStageID {
		t.Fatalf("transient rename of 'not a git repository' discarded stage: ok=%v stageID=%q", ok, stillPending.StageID)
	}

	runGitReadOnlyFn = origGitFn
	if err := engine2.Sync(ctx); err != nil {
		t.Fatalf("recovery sync failed: %v", err)
	}
	if len(uploader.attempts) != 1 || uploader.attempts[0] != origBatchID {
		t.Fatalf("recovery replay attempts = %#v, want [%s]", uploader.attempts, origBatchID)
	}
}
