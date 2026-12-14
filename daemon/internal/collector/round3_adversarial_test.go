package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// P0-R1: Pending OutboxStage JSON, wire envelopes, cursor sessions, and
// snapshot RowDigests must NEVER contain raw unscrubbed canary bytes from
// discovered metadata (branch, harness version, title), untrusted native/owner
// session IDs, or snapshot row IDs.
func TestPendingOutboxStageAndNativeIDsContainZeroCanaryBytes(t *testing.T) {
	const (
		branchCanary  = "CANARY_BRANCH_9911"
		versionCanary = "CANARY_VER_9922"
		idCanary      = "CANARY_SESS_9933"
		ownerCanary   = "CANARY_OWNER_9944"
		rowCanary     = "CANARY_ROW_9955"
	)
	scrubber := ScrubberFunc{
		Text: func(s string) string {
			for _, c := range []string{branchCanary, versionCanary, idCanary, ownerCanary, rowCanary} {
				s = strings.ReplaceAll(s, c, "[REDACTED]")
			}
			return s
		},
	}

	ref := SourceRef{
		Kind:            "codex",
		SourceID:        "codex:/tmp/rollout.jsonl",
		NativeSessionID: "sess-" + idCanary,
		OwnerSessionID:  "owner-" + ownerCanary,
		GitBranch:       "feat/" + branchCanary,
		HarnessVersion:  "v1-" + versionCanary,
		ModifiedAt:      time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
	}
	store := NewMemoryCursorStore()
	uploader := &flakyUploader{failures: 1}
	provider := &stubProvider{
		ref: ref,
		parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			return ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     20,
				Session: &CollectedSession{
					HarnessKind:     "codex",
					HarnessVersion:  ref.HarnessVersion,
					NativeSessionID: ref.NativeSessionID,
					OwnerSessionID:  ref.OwnerSessionID,
					GitBranch:       ref.GitBranch,
					StartedAt:       time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
				},
				Turns: []TurnDraft{{Role: RoleUser, Content: "hello"}},
			}, nil
		},
	}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Scrubber:  scrubber,
		Authority: testAuthority(ref),
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	// First sync fails upload -> stage remains pending in outbox.
	if err := engine.Sync(context.Background()); err == nil {
		t.Fatal("expected failed first send to leave stage pending")
	}
	stage, ok, err := store.LoadOutbox(context.Background(), ref.SourceID)
	if err != nil || !ok {
		t.Fatalf("pending stage missing: ok=%v err=%v", ok, err)
	}
	stageBytes, err := json.Marshal(stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{branchCanary, versionCanary, idCanary, ownerCanary} {
		if bytes.Contains(stageBytes, []byte(canary)) {
			t.Fatalf("pending OutboxStage JSON leaked raw canary %q: %s", canary, stageBytes)
		}
	}

	// Second sync succeeds; inspect decoded wire batch and settled cursor.
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	wireBytes, _ := json.Marshal(decoded)
	for _, canary := range []string{branchCanary, versionCanary, idCanary, ownerCanary} {
		if bytes.Contains(wireBytes, []byte(canary)) {
			t.Fatalf("wire batch leaked raw canary %q: %s", canary, wireBytes)
		}
	}
	cur, ok, err := store.Load(context.Background(), ref.SourceID)
	if err != nil || !ok {
		t.Fatalf("settled cursor missing: ok=%v err=%v", ok, err)
	}
	curBytes, _ := json.Marshal(cur)
	for _, canary := range []string{branchCanary, versionCanary, idCanary, ownerCanary} {
		if bytes.Contains(curBytes, []byte(canary)) {
			t.Fatalf("settled cursor leaked raw canary %q: %s", canary, curBytes)
		}
	}

	// Snapshot row checkpoint keys must hash raw native IDs so rowCanary never
	// enters persisted RowDigests.
	snapPath := filepath.Join(t.TempDir(), "snap.jsonl")
	if err := os.WriteFile(snapPath, []byte(`{"id":"`+rowCanary+`","updated_at":"2026-01-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err := ScanSnapshot(context.Background(), snapPath, SourceCursor{SourceID: "snap"}, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	rdBytes, _ := json.Marshal(scan.RowDigests)
	if bytes.Contains(rdBytes, []byte(rowCanary)) {
		t.Fatalf("snapshot RowDigests leaked raw native row ID %q: %s", rowCanary, rdBytes)
	}
}

// P1-1: Repository WorktreeRoot pin applies to managed worktrees too; empty
// PhysicalIdentity fails closed; persisted launch-time identity blocks a
// replaced directory at the same pathname across authority reconstruction.
func TestEnrolledAuthorityRootPinAndLaunchTimePhysicalIdentity(t *testing.T) {
	base := t.TempDir()
	checkoutA := filepath.Join(base, "checkout-a")
	checkoutB := filepath.Join(base, "checkout-b")
	initTestGitRepo(t, checkoutA, "https://example.com/Team/Repo.git")
	initTestGitRepo(t, checkoutB, "https://example.com/Team/Repo.git")

	// 1. Repository pinned to checkoutA must reject managed worktree at checkoutB,
	// even when checkoutB has a valid captured launch identity.
	ctx := context.Background()
	launchB, err := CaptureWorktreeIdentity(ctx, checkoutB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo", WorktreeRoot: checkoutA,
	}}, []ManagedWorktree{{
		RunID: "run-b", RepositorySlug: "Team/Repo", Path: checkoutB,
		HarnessKind: "claude_code", NativeSessionID: "s1", Identity: launchB,
	}})
	if !errors.Is(err, ErrAuthorityConfig) {
		t.Fatalf("managed worktree bypassed repository worktree root pin: err=%v", err)
	}

	// 2. Capture launch-time identity for checkoutA, rebuild authority with it,
	// then replace checkoutA at the same path and reconstruct authority (restart).
	launchID, err := CaptureWorktreeIdentity(ctx, checkoutA)
	if err != nil || !launchID.Complete() {
		t.Fatalf("CaptureWorktreeIdentity = %#v err=%v", launchID, err)
	}
	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo", WorktreeRoot: checkoutA,
	}}, []ManagedWorktree{{
		RunID: "run-a", RepositorySlug: "Team/Repo", Path: checkoutA,
		HarnessKind: "claude_code", NativeSessionID: "s1", Identity: launchID,
	}})
	if err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{SourceID: "m", Kind: "claude_code", NativeSessionID: "s1", CWD: checkoutA}
	if got, ok, err := auth.Authorize(ctx, ref); err != nil || !ok || got.Origin != OriginSymmetryRun {
		t.Fatalf("valid pinned managed worktree denied: %#v ok=%v err=%v", got, ok, err)
	}

	// Empty physical identity on either side must fail closed.
	incomplete := ManagedWorktree{
		Path: checkoutA, gitDir: filepath.Join(checkoutA, ".git"), gitCommonDir: filepath.Join(checkoutA, ".git"),
		Identity: PhysicalIdentity{ToplevelID: launchID.ToplevelID}, // missing GitDirID & CommonDirID
	}
	probe, ok, err := probeGitWorktree(ctx, checkoutA)
	if err != nil || !ok {
		t.Fatalf("probe failed: ok=%v err=%v", ok, err)
	}
	if incomplete.matchesWorktree(probe) {
		t.Fatal("incomplete stored PhysicalIdentity failed open")
	}
	emptyProbe := probe
	emptyProbe.gitDirID = ""
	if auth.managed[0].matchesWorktree(emptyProbe) {
		t.Fatal("empty live physical identity failed open")
	}

	// Replace checkoutA at the same pathname before restart; reconstructing
	// authority with persisted launchID MUST reject the replaced directory.
	if err := os.RemoveAll(checkoutA); err != nil {
		t.Fatal(err)
	}
	initTestGitRepo(t, checkoutA, "https://example.com/Team/Repo.git")
	if _, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo", WorktreeRoot: checkoutA,
	}}, []ManagedWorktree{{
		RunID: "run-a", RepositorySlug: "Team/Repo", Path: checkoutA,
		HarnessKind: "claude_code", NativeSessionID: "s1", Identity: launchID,
	}}); !errors.Is(err, ErrAuthorityConfig) {
		t.Fatalf("reconstructed authority silently re-snapshotted replaced directory: err=%v", err)
	}
}

// P1-4: Missing CWD checks durable enrollment revocation (fails closed when
// unenrolled) instead of skipping revocation; partial-ACK revocation carries
// forward acknowledged cursor coordinates before discarding unacknowledged tail.
func TestOutboxRevocationWithMissingCWDAndPartialAckReconciliation(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	// 1. Stage a batch from repoDir, delete repoDir AND unenroll Team/Repo;
	// draining outbox with new EnrolledAuthority must discard, NOT upload.
	authBefore, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{
		Kind: "claude_code", SourceID: "src-rev", NativeSessionID: "s1",
		CWD: repoDir, ModifiedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
	}
	store := NewMemoryCursorStore()
	provider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{
			IncarnationSeq: 1, NextOffset: 10,
			Turns: []TurnDraft{{Role: RoleUser, Content: "sensitive prompt"}},
		}, nil
	}}
	engine1, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: authBefore, Uploader: &flakyUploader{failures: 1}, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine1.Sync(ctx); err == nil {
		t.Fatal("expected initial upload failure")
	}
	// Delete the CWD and remove Team/Repo enrollment.
	if err := os.RemoveAll(repoDir); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(base, "other")
	initTestGitRepo(t, otherDir, "https://example.com/Other/Repo.git")
	authRevoked, err := NewEnrolledAuthority([]Repository{{
		Slug: "Other/Repo", OriginURL: "https://example.com/Other/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	uploaderRevoked := &flakyUploader{}
	engineRevoked, err := NewEngine(EngineOptions{
		Providers: []Provider{&multiRefProvider{}}, Scrubber: ScrubberFunc{},
		Authority: authRevoked, Uploader: uploaderRevoked, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engineRevoked.Sync(ctx); err != nil {
		t.Fatalf("revoked outbox sync error: %v", err)
	}
	if len(uploaderRevoked.attempts) != 0 {
		t.Fatalf("revoked stage uploaded after CWD deletion: %#v", uploaderRevoked.attempts)
	}
	if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
		t.Fatal("revoked stage was not discarded")
	}

	// 2. Partial batch ACK followed by binding change on reauthorization:
	// batch 1 (turns 1..100) succeeds, batch 2 (turns 101..150) fails, then
	// authority changes binding. DiscardOutbox MUST carry forward LastTurnSeq=100.
	partialStore := NewMemoryCursorStore()
	partialRef := SourceRef{
		Kind: "claude_code", SourceID: "src-partial", NativeSessionID: "sp1",
		CWD: otherDir, ModifiedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
	}
	drafts := make([]TurnDraft, 150)
	for i := range drafts {
		drafts[i] = TurnDraft{Role: RoleUser, Content: "msg " + strconv.Itoa(i+1)}
	}
	partialProvider := &stubProvider{ref: partialRef, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{IncarnationSeq: 1, NextOffset: 500, Turns: drafts}, nil
	}}
	// Fail only the 2nd batch upload.
	failSecond := &failOnAttemptUploader{failAt: 2}
	currentBinding := Binding{Origin: OriginLocalAdhoc, RepositorySlug: "Other/Repo"}
	dynamicAuth := AuthorityFunc(func(_ context.Context, _ SourceRef) (Authorization, bool, error) {
		return Authorization{
			Origin: currentBinding.Origin, RepositorySlug: currentBinding.RepositorySlug,
			RunID: currentBinding.RunID, WorktreeRoot: otherDir,
		}, true, nil
	})
	engineP, err := NewEngine(EngineOptions{
		Providers: []Provider{partialProvider}, Scrubber: ScrubberFunc{},
		Authority: dynamicAuth, Uploader: failSecond, Cursors: partialStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engineP.Sync(ctx); err == nil {
		t.Fatal("expected 2nd batch to fail")
	}
	stage, ok, err := partialStore.LoadOutbox(ctx, partialRef.SourceID)
	if err != nil || !ok || stage.Acked != 1 || len(stage.Batches) != 2 {
		t.Fatalf("partial stage = %#v ok=%v err=%v", stage, ok, err)
	}
	// Change binding before retry so reauthorization rejects the staged binding.
	currentBinding = Binding{Origin: OriginSymmetryRun, RepositorySlug: "Other/Repo", RunID: "run-new"}
	engineP2, err := NewEngine(EngineOptions{
		Providers: []Provider{&multiRefProvider{}}, Scrubber: ScrubberFunc{},
		Authority: dynamicAuth, Uploader: &flakyUploader{}, Cursors: partialStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engineP2.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, pending, _ := partialStore.LoadOutbox(ctx, partialRef.SourceID); pending {
		t.Fatal("revoked partial stage still pending")
	}
	reconciled, ok, err := partialStore.Load(ctx, partialRef.SourceID)
	if err != nil || !ok {
		t.Fatalf("reconciled cursor missing: ok=%v err=%v", ok, err)
	}
	if reconciled.IncarnationSeq != 1 || reconciled.LastTurnSeq != 100 || reconciled.Revision != 1 {
		t.Fatalf("acknowledged prefix coordinates lost: %#v", reconciled)
	}
}

type failOnAttemptUploader struct {
	count  int
	failAt int
}

func (u *failOnAttemptUploader) Upload(_ context.Context, _ EncodedBatch) error {
	u.count++
	if u.count == u.failAt {
		return errors.New("simulated failure on batch 2")
	}
	return nil
}

// P1-7: SeedReceiptSHA256 must be exact 64 lowercase hex chars when non-empty
// at both EncodeIngestBatch and BuildTurns boundaries; oversized values fail
// with ErrInvalidBatch (never ErrTurnExceedsBatchLimits), and unverified
// provider-supplied SourceRef.Seed is ignored by Engine.
func TestSeedReceiptSHA256ValidationAndEngineRejectsUnverifiedSeed(t *testing.T) {
	badSources := []BatchSource{
		{HarnessKind: "test", NativeSessionID: "s1", Origin: OriginSymmetryRun, SeedReceiptSHA256: strings.Repeat("a", 3<<20)},
		{HarnessKind: "test", NativeSessionID: "s1", Origin: OriginSymmetryRun, SeedReceiptSHA256: "not-hex"},
		{HarnessKind: "test", NativeSessionID: "s1", Origin: OriginSymmetryRun, SeedReceiptSHA256: strings.Repeat("A", 64)},
	}
	for _, src := range badSources {
		if _, err := EncodeIngestBatch(src, 1, batchTestTurns(1, 8)); !errors.Is(err, ErrInvalidBatch) {
			t.Fatalf("invalid SeedReceiptSHA256 (%d bytes) not rejected with ErrInvalidBatch: %v", len(src.SeedReceiptSHA256), err)
		}
	}
	// BuildTurns rejects invalid SeedReceiptSHA256 too.
	ref := managedRef("src", "s1")
	ref.Seed = &SeedLineage{
		SwitchID: "sw1", ReceiptSHA256: strings.Repeat("z", 64),
		SourceSessionID: "old", SourceIncarnationSeq: 1, TargetSessionID: "s1", UpToTurnSeq: 1,
	}
	if _, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1, Turns: []TurnDraft{{Role: RoleUser, Content: "hi"}},
	}, ScrubberFunc{}); !errors.Is(err, ErrInvalidReceipt) {
		t.Fatalf("BuildTurns accepted invalid ReceiptSHA256: %v", err)
	}

	// Engine strips any provider-supplied unverified ref.Seed when no verified SwitchMarker exists.
	forgedRef := SourceRef{
		Kind: "test", SourceID: "src-forged", NativeSessionID: "s1",
		ModifiedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Seed: &SeedLineage{
			SwitchID: "forged", ReceiptSHA256: strings.Repeat("a", 3<<20),
			SourceSessionID: "old", SourceIncarnationSeq: 1, TargetSessionID: "s1", UpToTurnSeq: 1,
		},
	}
	uploader := &flakyUploader{}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: forgedRef, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			return ParseDelta{
				IncarnationSeq: 1, NextOffset: 5,
				Turns: []TurnDraft{{Role: RoleUser, Content: "live", NativeSeedHint: true}},
			}, nil
		}}},
		Scrubber:  ScrubberFunc{},
		Authority: testAuthority(forgedRef),
		Uploader:  uploader,
		Cursors:   NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatalf("engine failed instead of stripping unverified seed: %v", err)
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Source.SeedSwitchID != "" || decoded.Source.SeedReceiptSHA256 != "" || decoded.Turns[0].IsImportedSeed {
		t.Fatalf("unverified seed/hint granted authoritative import state: source=%#v turn=%#v", decoded.Source, decoded.Turns[0])
	}
}

// P2-2: Snapshot ledger fails closed when > maxSnapshotRowBudget (65,536) rows
// without advancing or evicting, and never prunes checkpoints when the snapshot
// ends in a malformed or incomplete tail.
func TestScanSnapshotOverBudgetFailsClosedAndPartialTailPreservesCheckpoints(t *testing.T) {
	ctx := context.Background()

	// 1. Over-budget (>65,536 distinct active rows) fails closed with ErrSnapshotBudgetExceeded.
	overPath := filepath.Join(t.TempDir(), "over.jsonl")
	var over strings.Builder
	over.Grow((maxSnapshotRowBudget + 2) * 32)
	for i := range maxSnapshotRowBudget + 1 {
		over.WriteString(`{"id":"r`)
		over.WriteString(strconv.Itoa(i))
		over.WriteString(`","updated_at":"1"}`)
		over.WriteByte('\n')
	}
	if err := os.WriteFile(overPath, []byte(over.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanSnapshot(ctx, overPath, SourceCursor{SourceID: "over"}, testIdentity); !errors.Is(err, ErrSnapshotBudgetExceeded) {
		t.Fatalf("over-budget snapshot did not fail closed: %v", err)
	}

	// 2. Partial/malformed tail MUST NOT prune existing checkpoints of rows past the error.
	tailPath := filepath.Join(t.TempDir(), "tail.jsonl")
	row1 := `{"id":"row1","updated_at":"1","v":1}` + "\n"
	row2 := `{"id":"row2","updated_at":"1","v":1}` + "\n"
	if err := os.WriteFile(tailPath, []byte(row1+row2), 0o600); err != nil {
		t.Fatal(err)
	}
	initial, err := ScanSnapshot(ctx, tailPath, SourceCursor{SourceID: "tail"}, testIdentity)
	if err != nil || len(initial.Records) != 2 {
		t.Fatalf("initial = %#v err=%v", initial, err)
	}
	cur := SourceCursor{
		SourceID: "tail",
		IncarnationState: IncarnationState{
			FileID: initial.FileID, IncarnationSeq: initial.IncarnationSeq, CommittedOffset: initial.NextOffset,
		},
		RowDigests: initial.RowDigests,
	}
	// Replace tail with malformed JSON before row2; row2's checkpoint MUST remain intact.
	if err := os.WriteFile(tailPath, []byte(row1+`{"id":"row2",`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, err := ScanSnapshot(ctx, tailPath, cur, testIdentity)
	if err != nil || broken.Malformed == nil {
		t.Fatalf("expected malformed tail: %#v err=%v", broken, err)
	}
	cur.RowDigests = broken.RowDigests
	// Restore original file; zero rows should replay because row2's checkpoint survived.
	if err := os.WriteFile(tailPath, []byte(row1+row2), 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := ScanSnapshot(ctx, tailPath, cur, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.Records) != 0 {
		t.Fatalf("malformed tail erased valid checkpoint and caused replay: %#v", restored.Records)
	}
}

// P2-4 & P2-5: Authoritative IsImportedSeed rejects content-only matches and
// unverified native hints, transmits digest-based boundaries and target
// incarnation in the batch envelope, and binds strictly to target incarnation 1.
func TestSeedAuthRejectsContentOnlyMatchesAndCarriesDigestBoundary(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("d", 64)
	entryDigest := SeedEntryDigest(RoleUser, "e1", hashHex([]byte("ok")))
	contentOnlyDigest := hashHex([]byte("ok"))

	store := MemorySwitchReceiptStore{Receipts: map[string]SwitchReceipt{
		"sw-digest": {
			SwitchID:              "sw-digest",
			SeededTargetSessionID: "target-d",
			MarkerSHA256:          sha,
			SourceSessionID:       "src-0",
			SourceIncarnationSeq:  1,
			TargetIncarnationSeq:  1,
			// Include both a content-only digest (must NOT match) and an exact entry digest (must match only e1).
			EntryDigests: []string{contentOnlyDigest, entryDigest},
		},
	}}
	marker := &SwitchMarker{SwitchID: "sw-digest", SeededTargetSessionID: "target-d", SHA256: sha}
	ref := SourceRef{
		Kind: "claude_code", SourceID: "src-d", NativeSessionID: "target-d",
		SwitchMarker: marker, ModifiedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
	}
	pass := 0
	provider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		pass++
		if pass == 1 {
			return ParseDelta{
				IncarnationSeq: 1, NextOffset: 10,
				Turns: []TurnDraft{
					{NativeEntryID: "e1", Role: RoleUser, Content: "ok"},
					// Identical content "ok" with a different native entry ID must NOT be flagged imported!
					{NativeEntryID: "e2", Role: RoleUser, Content: "ok", NativeSeedHint: true},
				},
			}, nil
		}
		return ParseDelta{
			IncarnationSeq: 2, Rewritten: true, NextOffset: 5,
			Turns: []TurnDraft{
				{NativeEntryID: "e1", Role: RoleUser, Content: "ok"},
			},
		}, nil
	}}
	uploader := &flakyUploader{}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), SwitchReceipts: store,
		Uploader: uploader, Cursors: NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	b1, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(b1.Turns) != 2 || b1.IncarnationSeq != 1 {
		t.Fatalf("batch 1 unexpected: inc=%d turns=%d", b1.IncarnationSeq, len(b1.Turns))
	}
	if len(b2.Turns) != 1 || b2.IncarnationSeq != 2 {
		t.Fatalf("batch 2 unexpected: inc=%d turns=%d", b2.IncarnationSeq, len(b2.Turns))
	}
	// Verify authoritative BuildTurns / batchSourceOf seed enforcement for both incarnations.
	lineage, verified, verr := VerifySwitchMarker(ctx, marker, "target-d", store)
	if verr != nil || !verified || lineage == nil {
		t.Fatalf("VerifySwitchMarker failed: %v %v", verified, verr)
	}
	refWithSeed := ref
	refWithSeed.Seed = lineage
	turnsInc1, _, err := BuildTurns(refWithSeed, SourceCursor{SourceID: ref.SourceID}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{
			{NativeEntryID: "e1", Role: RoleUser, Content: "ok"},
			{NativeEntryID: "e2", Role: RoleUser, Content: "ok", NativeSeedHint: true},
		},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if !turnsInc1[0].IsImportedSeed || turnsInc1[1].IsImportedSeed {
		t.Fatalf("content-only digest or NativeSeedHint forged IsImportedSeed: %v, %v", turnsInc1[0].IsImportedSeed, turnsInc1[1].IsImportedSeed)
	}
	src1, err := batchSourceOf(refWithSeed, nil, 1, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if src1.SeedTargetIncarnation != 1 || len(src1.SeedEntryDigests) != 2 {
		t.Fatalf("digest boundary missing from incarnation 1 source: %#v", src1)
	}
	turnsInc2, _, err := BuildTurns(refWithSeed, SourceCursor{SourceID: ref.SourceID, IncarnationState: IncarnationState{IncarnationSeq: 1, LastTurnSeq: 2}}, ParseDelta{
		IncarnationSeq: 2, Rewritten: true,
		Turns: []TurnDraft{{NativeEntryID: "e1", Role: RoleUser, Content: "ok"}},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	src2, err := batchSourceOf(refWithSeed, nil, 2, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if src2.SeedTargetIncarnation != 1 || len(src2.SeedEntryDigests) != 0 || turnsInc2[0].IsImportedSeed {
		t.Fatalf("incarnation 2 seed boundary leaked: source=%#v turn=%#v", src2, turnsInc2[0])
	}

	// Receipt lookup must respect context cancellation (P2-11).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := VerifySwitchMarker(canceledCtx, marker, "target-d", store); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifySwitchMarker did not propagate canceled context: %v", err)
	}
}
