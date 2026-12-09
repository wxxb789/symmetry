package collector

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// P1-R6b: A transient CWD subdirectory disappearance between the initial stat
// and native `git -C` invocation returns native git exit 128 ("cannot change
// to ...: No such file or directory"). Rediscovery MUST treat that operational
// failure as OutboxAuthProofMissing (retaining the pending outbox stage) rather
// than OutboxAuthRevoked, and drain the exact original staged batch once the
// subdirectory returns.
func TestColdRestartUnpinnedTransientGitExit128RetainsStage(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "unpinned-git128")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
	subDir := filepath.Join(repoDir, "nested", "ephemeral")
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
		Kind: "claude", SourceID: "claude:r8-git128", NativeSessionID: "s-r8-128",
		CWD: subDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	engine1, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 10, Turns: []TurnDraft{{Role: RoleUser, Content: "r8-git128-turn"}}}, nil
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

	// Cold restart: fresh authority with empty adHocBindings.
	auth2, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate the exact race: subDir exists during resolveExistingDirChecked,
	// then is briefly renamed away right before native `git -C` runs and
	// restored right after native `git -C` fails with exit 128.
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

	// Direct authority verification: must return OutboxAuthProofMissing + error, NEVER OutboxAuthRevoked.
	verdict, err := auth2.VerifyUnpinnedRediscovery(ctx, ref, stagedBefore.Auth)
	if err == nil {
		t.Fatalf("expected operational git exit 128 error, got nil (verdict=%v)", verdict)
	}
	if verdict != OutboxAuthProofMissing {
		t.Fatalf("transient native git exit 128 verdict = %v, want OutboxAuthProofMissing (not OutboxAuthRevoked)", verdict)
	}

	// Also verify through Engine.Sync: stage MUST be retained and NOT discarded.
	racedOnce = false
	uploader := &flakyUploader{}
	parseAfter := 0
	engine2, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			parseAfter++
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
	if len(uploader.attempts) != 0 || parseAfter != 0 {
		t.Fatalf("transient git error must neither upload (%v) nor parse (%d)", uploader.attempts, parseAfter)
	}
	stillPending, ok, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !ok || stillPending.StageID != origStageID {
		t.Fatalf("transient native git exit 128 discarded pending stage: ok=%v stageID=%q", ok, stillPending.StageID)
	}

	// Next sync (no race) MUST drain the exact original staged batch ID.
	runGitReadOnlyFn = origGitFn
	if err := engine2.Sync(ctx); err != nil {
		t.Fatalf("recovery sync failed: %v", err)
	}
	if len(uploader.attempts) != 1 || uploader.attempts[0] != origBatchID {
		t.Fatalf("recovery replay attempts = %#v, want [%s]", uploader.attempts, origBatchID)
	}
}

// P1-R8a: Staging an unpinned local_adhoc batch and restarting with an admitted
// managed session claim (`symmetry_run`) for the same harness/native session in
// the unchanged checkout MUST revoke the stale local_adhoc stage instead of
// replaying it under stale provenance.
func TestColdRestartManagedClaimPrecedenceRevokesStaleAdHocStage(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "managed-claim-precedence")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	auth1, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryCursorStore()
	ref := SourceRef{
		Kind: "codex", SourceID: "codex:r8-managed-claim", NativeSessionID: "sess-claim-1",
		CWD: repoDir, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	engine1, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 20, Turns: []TurnDraft{{Role: RoleUser, Content: "claim-msg"}}}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: auth1, Uploader: &flakyUploader{failures: 1}, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine1.Sync(ctx); err == nil {
		t.Fatal("expected initial upload failure to stage ad-hoc outbox")
	}
	stagedAdHoc, pending, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !pending || stagedAdHoc.Auth.Binding.Origin != OriginLocalAdhoc {
		t.Fatalf("expected pending local_adhoc stage, got pending=%v origin=%q err=%v", pending, stagedAdHoc.Auth.Binding.Origin, err)
	}

	// Restart with an admitted managed worktree claim for the exact same
	// harness + native session + unchanged checkout.
	managedWT, err := NewLaunchedManagedWorktree(ctx, ManagedWorktree{
		RunID:           "run-managed-8",
		RepositorySlug:  "Team/Repo",
		Path:            repoDir,
		HarnessKind:     "codex",
		NativeSessionID: "sess-claim-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	auth2, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, []ManagedWorktree{managedWT})
	if err != nil {
		t.Fatal(err)
	}

	// Direct authority check: Authorize returns symmetry_run, and both
	// VerifyOutbox and VerifyUnpinnedRediscovery MUST return OutboxAuthRevoked.
	liveAuth, admitted, err := auth2.Authorize(ctx, ref)
	if err != nil || !admitted || liveAuth.Origin != OriginSymmetryRun {
		t.Fatalf("Authorize = (%+v, %v, %v), want symmetry_run", liveAuth, admitted, err)
	}
	verdict, err := auth2.VerifyUnpinnedRediscovery(ctx, ref, stagedAdHoc.Auth)
	if err != nil {
		t.Fatalf("VerifyUnpinnedRediscovery returned error: %v", err)
	}
	if verdict != OutboxAuthRevoked {
		t.Fatalf("VerifyUnpinnedRediscovery verdict = %v, want OutboxAuthRevoked", verdict)
	}

	// End-to-end Engine.Sync MUST discard the stale local_adhoc stage and
	// upload cleanly under symmetry_run provenance (never local_adhoc).
	uploader := &recordingFailAtUploader{}
	engine2, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 20, Turns: []TurnDraft{{Role: RoleUser, Content: "claim-msg"}}}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: auth2, Uploader: uploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine2.Sync(ctx); err != nil {
		t.Fatalf("sync under managed claim failed: %v", err)
	}
	if len(uploader.acked) != 1 {
		t.Fatalf("uploaded batch count = %d, want 1", len(uploader.acked))
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Source.Origin != OriginSymmetryRun || decoded.Source.RunID != "run-managed-8" {
		t.Fatalf("uploaded origin/run = (%q, %q), want (symmetry_run, run-managed-8) — stale local_adhoc replayed!",
			decoded.Source.Origin, decoded.Source.RunID)
	}
}
