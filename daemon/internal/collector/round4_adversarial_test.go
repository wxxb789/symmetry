package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// P0-R1: Pending OutboxStage JSON must contain zero raw CWD canary bytes even
// when an authorized checkout path contains secret-bearing path components or
// traversal spellings like `secret_dir/..`.
func TestPendingOutboxStageContainsZeroRawCWDCanaryBytes(t *testing.T) {
	const cwdCanary = "CANARY_SECRET_CWD_8842"
	base := t.TempDir()
	secretParent := filepath.Join(base, cwdCanary)
	repoDir := filepath.Join(secretParent, "repo")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scrubber := ScrubberFunc{
		Text: func(s string) string {
			return strings.ReplaceAll(s, cwdCanary, "[REDACTED]")
		},
	}
	// Supply a CWD spelling containing the canary component AND a `..` segment.
	rawHeaderCWD := filepath.Join(secretParent, "nested-canary-"+cwdCanary, "..", "repo")
	if err := os.MkdirAll(filepath.Join(secretParent, "nested-canary-"+cwdCanary), 0o755); err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{
		Kind:            "codex",
		SourceID:        "codex:stage-cwd-test",
		NativeSessionID: "sess-1",
		CWD:             rawHeaderCWD,
		ModifiedAt:      time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	store := NewMemoryCursorStore()
	provider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     10,
			Turns:          []TurnDraft{{Role: RoleUser, Content: "hello"}},
		}, nil
	}}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Scrubber:  scrubber,
		Authority: auth,
		Uploader:  &flakyUploader{failures: 1},
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err == nil {
		t.Fatal("expected first upload to fail and keep stage pending")
	}
	stage, ok, err := store.LoadOutbox(context.Background(), ref.SourceID)
	if err != nil || !ok {
		t.Fatalf("pending stage missing: ok=%v err=%v", ok, err)
	}
	if !isHexSHA256(stage.Auth.AuthFingerprint) {
		t.Fatalf("pending stage missing opaque SHA-256 auth fingerprint: %#v", stage.Auth)
	}
	stageBytes, err := json.Marshal(stage)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stageBytes, []byte(cwdCanary)) {
		t.Fatalf("pending OutboxStage JSON leaked raw CWD canary %q: %s", cwdCanary, stageBytes)
	}
}

// P1-1: NewEnrolledAuthority MUST fail closed when a persisted ManagedWorktree
// has a zero-value PhysicalIdentity, even on an otherwise valid managed checkout.
// Only the explicit launch boundary helper (NewLaunchedManagedWorktree) captures
// the physical identity.
func TestNewEnrolledAuthorityRejectsZeroValueLaunchIdentity(t *testing.T) {
	ctx := context.Background()
	repoDir := filepath.Join(t.TempDir(), "managed-checkout")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	// Zero-value Identity MUST fail closed on an otherwise valid managed checkout.
	_, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, []ManagedWorktree{{
		RunID:           "run-zero",
		RepositorySlug:  "Team/Repo",
		Path:            repoDir,
		HarnessKind:     "claude_code",
		NativeSessionID: "sess-zero",
		// Identity intentionally omitted (zero value).
	}})
	if !errors.Is(err, ErrAuthorityConfig) {
		t.Fatalf("NewEnrolledAuthority accepted zero-value launch Identity: err=%v", err)
	}

	// Explicit launch constructor captures identity and succeeds.
	launched, err := NewLaunchedManagedWorktree(ctx, ManagedWorktree{
		RunID:           "run-ok",
		RepositorySlug:  "Team/Repo",
		Path:            repoDir,
		HarnessKind:     "claude_code",
		NativeSessionID: "sess-ok",
	})
	if err != nil || !launched.Identity.Complete() {
		t.Fatalf("NewLaunchedManagedWorktree failed: %#v err=%v", launched, err)
	}
	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, []ManagedWorktree{launched})
	if err != nil {
		t.Fatalf("valid launched managed worktree rejected: %v", err)
	}
	got, ok, err := auth.Authorize(ctx, SourceRef{
		SourceID: "m1", Kind: "claude_code", NativeSessionID: "sess-ok", CWD: repoDir,
	})
	if err != nil || !ok || got.Origin != OriginSymmetryRun || !isHexSHA256(got.AuthFingerprint) {
		t.Fatalf("launched managed worktree denied: %#v ok=%v err=%v", got, ok, err)
	}
}

// P1-4:
//  1. Missing-CWD outbox replay MUST fail closed when the same repository slug is
//     re-enrolled pointing to a different repository origin URL (re-slugged repo).
//  2. Partial batch ACK (150 turns: batch 1 ACKed [1..100], batch 2 fails [101..150])
//     followed by binding revocation and actual rediscovery under the replacement
//     binding MUST advance the cursor to batch 1's committed byte offset and emit
//     ONLY the remaining 50 turns (never re-emitting the already-ACKed 100-turn prefix).
func TestOutboxReSluggedRepoRejectedAndPartialAckWatermarkNoDuplicatePrefix(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	// Part 1: Re-slugged repository with missing CWD must NOT drain repo A's stage.
	repoA := filepath.Join(base, "repo-a")
	initTestGitRepo(t, repoA, "https://example.com/OrgA/RepoA.git")
	authA, err := NewEnrolledAuthority([]Repository{{
		Slug: "Shared/Slug", OriginURL: "https://example.com/OrgA/RepoA",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	refA := SourceRef{
		Kind: "claude_code", SourceID: "src-a", NativeSessionID: "sa1",
		CWD: repoA, ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	storeA := NewMemoryCursorStore()
	engineA, err := NewEngine(EngineOptions{
		Providers: []Provider{&stubProvider{ref: refA, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			return ParseDelta{
				IncarnationSeq: 1, NextOffset: 10,
				Turns: []TurnDraft{{Role: RoleUser, Content: "repo A secret"}},
			}, nil
		}}},
		Scrubber: ScrubberFunc{}, Authority: authA,
		Uploader: &flakyUploader{failures: 1}, Cursors: storeA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engineA.Sync(ctx); err == nil {
		t.Fatal("expected initial upload failure for repo A")
	}
	// Delete repo A CWD and re-enroll the SAME slug "Shared/Slug" for repo B!
	if err := os.RemoveAll(repoA); err != nil {
		t.Fatal(err)
	}
	authB, err := NewEnrolledAuthority([]Repository{{
		Slug: "Shared/Slug", OriginURL: "https://example.com/OrgB/RepoB",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	uploaderB := &flakyUploader{}
	engineB, err := NewEngine(EngineOptions{
		Providers: []Provider{&multiRefProvider{}}, Scrubber: ScrubberFunc{},
		Authority: authB, Uploader: uploaderB, Cursors: storeA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engineB.Sync(ctx); err != nil {
		t.Fatalf("sync under re-slugged authority returned error: %v", err)
	}
	if len(uploaderB.attempts) != 0 {
		t.Fatalf("repo A stage drained under re-slugged repo B: %#v", uploaderB.attempts)
	}
	if _, pending, _ := storeA.LoadOutbox(ctx, refA.SourceID); pending {
		t.Fatal("stale repo A stage was not discarded after re-slugging")
	}

	// Part 2: 150-turn JSONL file -> batch 1 (1..100) ACKed, batch 2 (101..150) fails;
	// binding changes -> revoke stage -> actual rediscovery resumes at batch 1's
	// committed byte offset and emits ONLY turns 101..150 (no duplicate prefix!).
	jsonlPath := filepath.Join(base, "partial-150.jsonl")
	var content strings.Builder
	for i := 1; i <= 150; i++ {
		fmt.Fprintf(&content, "{\"n\":%d,\"text\":\"turn-%03d\"}\n", i, i)
	}
	if err := os.WriteFile(jsonlPath, []byte(content.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	partialRef := SourceRef{
		Kind: "test", SourceID: "test:" + jsonlPath, Path: jsonlPath,
		NativeSessionID: "sess-150", ModifiedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	jsonlProvider := &stubProvider{
		ref: partialRef,
		parse: func(ctx context.Context, ref SourceRef, cursor SourceCursor, _ *PollBudget) (ParseDelta, error) {
			scan, err := ScanJSONL(ctx, ref.Path, cursor)
			if err != nil {
				return ParseDelta{}, err
			}
			drafts := make([]TurnDraft, 0, len(scan.Records))
			for _, rec := range scan.Records {
				var obj struct {
					N    int    `json:"n"`
					Text string `json:"text"`
				}
				if err := json.Unmarshal(rec.Line, &obj); err != nil {
					continue
				}
				drafts = append(drafts, TurnDraft{
					NativeEntryID:      "e-" + strconv.Itoa(obj.N),
					Role:               RoleUser,
					Content:            obj.Text,
					SourceOffsetEnd:    rec.EndOffset,
					SourcePrefixSHA256: rec.PrefixSHA256,
					SourceTailSHA256:   rec.TailSHA256,
				})
			}
			return DeltaFromScan(scan, drafts), nil
		},
	}

	partialStore := NewMemoryCursorStore()
	currentBinding := Binding{Origin: OriginLocalAdhoc, RepositorySlug: "Team/Old"}
	currentFP := hashHex([]byte("old-binding"))
	dynamicAuth := AuthorityFunc(func(_ context.Context, _ SourceRef) (Authorization, bool, error) {
		return Authorization{
			Origin:          currentBinding.Origin,
			RepositorySlug:  currentBinding.RepositorySlug,
			RunID:           currentBinding.RunID,
			AuthFingerprint: currentFP,
		}, true, nil
	})
	recUploader := &recordingFailAtUploader{failAt: 2}
	engine1, err := NewEngine(EngineOptions{
		Providers: []Provider{jsonlProvider}, Scrubber: ScrubberFunc{},
		Authority: dynamicAuth, Uploader: recUploader, Cursors: partialStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine1.Sync(ctx); err == nil {
		t.Fatal("expected batch 2 to fail")
	}
	if len(recUploader.acked) != 1 {
		t.Fatalf("expected exactly 1 ACKed batch before failure, got %d", len(recUploader.acked))
	}
	// Change binding and actually rediscover the SAME source file.
	currentBinding = Binding{Origin: OriginSymmetryRun, RepositorySlug: "Team/New", RunID: "run-2"}
	currentFP = hashHex([]byte("new-binding"))
	recUploader.failAt = 0
	if err := engine1.Sync(ctx); err != nil {
		t.Fatalf("resync after partial-ACK revocation failed: %v", err)
	}
	if len(recUploader.acked) != 2 {
		t.Fatalf("expected 2 total ACKed batches (100 old + 50 new), got %d", len(recUploader.acked))
	}
	b1, err := DecodeBoundedIngestBatch(bytes.NewReader(recUploader.acked[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := DecodeBoundedIngestBatch(bytes.NewReader(recUploader.acked[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(b1.Turns) != 100 || b1.Turns[0].ContentText != "turn-001" || b1.Turns[99].ContentText != "turn-100" {
		t.Fatalf("batch 1 turns wrong: len=%d first=%q last=%q", len(b1.Turns), b1.Turns[0].ContentText, b1.Turns[len(b1.Turns)-1].ContentText)
	}
	if len(b2.Turns) != 50 || b2.Turns[0].ContentText != "turn-101" || b2.Turns[49].ContentText != "turn-150" {
		t.Fatalf("partial-ACK rediscovery re-emitted prefix instead of remaining 50 turns: len=%d first=%q last=%q",
			len(b2.Turns), b2.Turns[0].ContentText, b2.Turns[len(b2.Turns)-1].ContentText)
	}
	if b2.Turns[0].IncarnationSeq != 1 || b2.Turns[0].TurnSeq != 101 || b2.Turns[49].TurnSeq != 150 {
		t.Fatalf("resumed coordinates wrong: first=(%d,%d) last=(%d,%d)",
			b2.Turns[0].IncarnationSeq, b2.Turns[0].TurnSeq,
			b2.Turns[49].IncarnationSeq, b2.Turns[49].TurnSeq)
	}
	if b2.Source.Origin != OriginSymmetryRun {
		t.Fatalf("replacement origin not applied to resumed batch: %#v", b2.Source)
	}
}

type recordingFailAtUploader struct {
	count  int
	failAt int
	acked  []EncodedBatch
}

func (u *recordingFailAtUploader) Upload(_ context.Context, batch EncodedBatch) error {
	u.count++
	if u.failAt > 0 && u.count == u.failAt {
		return errors.New("simulated failure")
	}
	u.acked = append(u.acked, batch)
	return nil
}

// P2-2:
//  1. Duplicate row IDs straddling a malformed/partial tail boundary MUST NOT
//     publish the older pre-boundary copy or overwrite the already-committed
//     newer winner's checkpoint.
//  2. The 65,536 budget MUST bound the total persisted committed union across
//     disjoint snapshots, not just the active winners of one file.
func TestScanSnapshotPartialStraddlingDuplicateAndCommittedUnionCap(t *testing.T) {
	ctx := context.Background()

	// Part 1: row "r1" has older v1 before the broken tail and already-ACKed
	// newer v2 after the broken tail. Partial pass must emit 0 records and keep
	// v2's checkpoint intact so restoring the tail emits 0 records.
	path := filepath.Join(t.TempDir(), "straddle.jsonl")
	older := `{"id":"r1","updated_at":"2026-01-01T00:00:01Z","v":"old"}` + "\n"
	newer := `{"id":"r1","updated_at":"2026-01-01T00:00:02Z","v":"new"}` + "\n"
	if err := os.WriteFile(path, []byte(older+newer), 0o600); err != nil {
		t.Fatal(err)
	}
	initScan, err := ScanSnapshot(ctx, path, SourceCursor{SourceID: "s"}, testIdentity)
	if err != nil || len(initScan.Records) != 1 || !strings.Contains(string(initScan.Records[0].Line), `"v":"new"`) {
		t.Fatalf("initial winner wrong: %#v err=%v", initScan, err)
	}
	cur := SourceCursor{
		SourceID: "s",
		IncarnationState: IncarnationState{
			FileID:          initScan.FileID,
			IncarnationSeq:  initScan.IncarnationSeq,
			CommittedOffset: initScan.NextOffset,
			PrefixSHA256:    initScan.PrefixSHA256,
			TailSHA256:      initScan.TailSHA256,
		},
		RowDigests: initScan.RowDigests,
	}

	// Corrupt the tail after older (before newer).
	if err := os.WriteFile(path, []byte(older+`{"id":"r1","updated_at":`), 0o600); err != nil {
		t.Fatal(err)
	}
	partial, err := ScanSnapshot(ctx, path, cur, testIdentity)
	if err != nil {
		t.Fatalf("partial scan error: %v", err)
	}
	if len(partial.Records) != 0 {
		t.Fatalf("partial snapshot published older copy before broken tail: %#v", partial.Records)
	}
	key := snapshotRowKey("r1")
	if partial.RowDigests[key] != cur.RowDigests[key] {
		t.Fatalf("partial snapshot mutated committed winner checkpoint: %#v vs %#v", partial.RowDigests[key], cur.RowDigests[key])
	}
	// Restore the complete file; zero records must replay.
	if err := os.WriteFile(path, []byte(older+newer), 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := ScanSnapshot(ctx, path, cur, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.Records) != 0 {
		t.Fatalf("restoring complete snapshot replayed already-ACKed winner: %#v", restored.Records)
	}

	// Part 2: Intermediate persisted page exceeding 65,536 rows fails closed
	// (when more pages remain, vanished rows cannot be pruned yet so the
	// intermediate committed ledger would exceed 65,536).
	existing := make(map[string]RowDigest, maxSnapshotRowBudget)
	for i := range maxSnapshotRowBudget {
		existing[snapshotRowKey("old-"+strconv.Itoa(i))] = RowDigest{Digest: "d"}
	}
	// Write > maxSnapshotPageRows new rows so More=true and vanished rows are
	// not pruned on page 1 -> intermediate committed ledger exceeds 65,536.
	newRowPath := filepath.Join(t.TempDir(), "union-overflow.jsonl")
	var newRows strings.Builder
	for i := range maxSnapshotPageRows + 5 {
		fmt.Fprintf(&newRows, `{"id":"brand-new-%d","updated_at":"1"}`+"\n", i)
	}
	if err := os.WriteFile(newRowPath, []byte(newRows.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanSnapshot(ctx, newRowPath, SourceCursor{SourceID: "u", RowDigests: existing}, testIdentity); !errors.Is(err, ErrSnapshotBudgetExceeded) {
		t.Fatalf("intermediate persisted page > %d rows did not fail closed: err=%v", maxSnapshotRowBudget, err)
	}
}

// P2-4 & P2-5:
//  1. Scope-omitted ad-hoc tool bodies ([OMITTED:UNVERIFIED_AD_HOC_TOOL_SCOPE])
//     MUST NOT match SeedLineage.EntryDigests (sentinel is not full-body evidence);
//     only an authenticated UpToTurnSeq boundary may mark them imported.
//  2. A digest-only SwitchReceipt with >512 entries MUST be rejected atomically
//     with ErrInvalidReceipt instead of silently slicing to 512.
func TestSeedExcludesOmittedSentinelFromDigestMatchAndRejectsOverCapReceipt(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// P2-4: Digest matching the omission sentinel MUST NOT mark a scope-omitted
	// ad-hoc tool result as IsImportedSeed.
	sentinelSHA := hashHex([]byte(OmittedAdHocScope))
	sentinelEntryDigest := SeedEntryDigest(RoleToolResult, "tr-1", sentinelSHA)
	refDigestOnly := SourceRef{
		Kind:             "opencode",
		SourceID:         "oc:1",
		NativeSessionID:  "target-1",
		CWD:              root,
		WorktreeToplevel: root,
		Binding:          Binding{Origin: OriginLocalAdhoc, RepositorySlug: "team/repo"},
		Seed: &SeedLineage{
			SwitchID:             "sw-1",
			ReceiptSHA256:        strings.Repeat("a", 64),
			SourceSessionID:      "src-0",
			SourceIncarnationSeq: 1,
			TargetSessionID:      "target-1",
			TargetIncarnationSeq: 1,
			EntryDigests:         []string{sentinelEntryDigest},
		},
	}
	omittedDraft := TurnDraft{
		NativeEntryID: "tr-1",
		Role:          RoleToolResult,
		ToolName:      "bash",
		ToolClass:     ToolClassShell,
		Content:       "mutated live shell output",
	}
	turns, _, err := BuildTurns(refDigestOnly, SourceCursor{SourceID: "oc:1"}, ParseDelta{
		IncarnationSeq: 1,
		Turns:          []TurnDraft{omittedDraft},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("expected scope-omitted turn: %#v", turns)
	}
	if turns[0].IsImportedSeed {
		t.Fatal("scope-omitted sentinel matched EntryDigests and forged IsImportedSeed")
	}
	// With an authenticated UpToTurnSeq count boundary, the same omitted turn IS marked imported.
	refCountBound := refDigestOnly
	refCountBound.Seed = &SeedLineage{
		SwitchID:             "sw-1",
		ReceiptSHA256:        strings.Repeat("a", 64),
		SourceSessionID:      "src-0",
		SourceIncarnationSeq: 1,
		TargetSessionID:      "target-1",
		TargetIncarnationSeq: 1,
		UpToTurnSeq:          1,
	}
	turnsCount, _, err := BuildTurns(refCountBound, SourceCursor{SourceID: "oc:1"}, ParseDelta{
		IncarnationSeq: 1,
		Turns:          []TurnDraft{omittedDraft},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if !turnsCount[0].IsImportedSeed {
		t.Fatal("authenticated UpToTurnSeq boundary did not mark scope-omitted turn imported")
	}

	// P2-5: Over-cap (>512) digest-only receipt MUST be rejected atomically.
	overDigests := make([]string, MaxSeedEntryDigests+1)
	for i := range overDigests {
		overDigests[i] = hashHex([]byte("entry-" + strconv.Itoa(i)))
	}
	markerSHA := strings.Repeat("b", 64)
	receiptStore := MemorySwitchReceiptStore{Receipts: map[string]SwitchReceipt{
		"sw-over": {
			SwitchID:              "sw-over",
			SeededTargetSessionID: "target-over",
			MarkerSHA256:          markerSHA,
			SourceSessionID:       "src-0",
			SourceIncarnationSeq:  1,
			TargetIncarnationSeq:  1,
			EntryDigests:          overDigests,
		},
	}}
	marker := &SwitchMarker{
		SwitchID:              "sw-over",
		SeededTargetSessionID: "target-over",
		SHA256:                markerSHA,
	}
	lin, ok, err := VerifySwitchMarker(ctx, marker, "target-over", receiptStore)
	if !errors.Is(err, ErrInvalidReceipt) || ok || lin != nil {
		t.Fatalf("over-cap receipt (>%d digests) was not rejected atomically: lin=%#v ok=%v err=%v",
			MaxSeedEntryDigests, lin, ok, err)
	}
}
