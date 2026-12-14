package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// P0-R1: structured projections, independent Content, omitted-body metadata
// taken from scrubbed payload, and scrubbed/capped source-envelope presentation
// fields (Pi titles, git branches).
func TestScrubBoundaryBlocksStructuredAndEnvelopeLeaks(t *testing.T) {
	scrubber := ScrubberFunc{
		Text: func(s string) string {
			s = strings.ReplaceAll(s, "SECRET_TITLE", "[REDACTED]")
			s = strings.ReplaceAll(s, "SECRET_BRANCH", "[REDACTED]")
			s = strings.ReplaceAll(s, "SECRET_PROSE", "[REDACTED]")
			return s
		},
		Payload: func(raw json.RawMessage) json.RawMessage {
			var obj map[string]any
			if json.Unmarshal(raw, &obj) != nil {
				return raw
			}
			delete(obj, "api_key")
			if v, ok := obj["command"].(string); ok {
				obj["command"] = strings.ReplaceAll(v, "SECRET_CMD", "[REDACTED]")
			}
			if v, ok := obj["exit_code"].(float64); ok && v == 99 {
				obj["exit_code"] = 1
			}
			encoded, _ := json.Marshal(obj)
			return encoded
		},
	}

	root := t.TempDir()
	ref := adHocRef("src", "session", root)
	// Ad-hoc omitted tool result must derive retained metadata from SCRUBBED payload.
	omittedTurns, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role:              RoleToolResult,
			ToolName:          "bash",
			ToolClass:         ToolClassShell,
			Content:           "raw output",
			StructuredPayload: json.RawMessage(`{"exit_code":99,"api_key":"TOPSECRET","stdout":"leak"}`),
		}},
	}, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	var retained map[string]any
	if err := json.Unmarshal(omittedTurns[0].StructuredPayload, &retained); err != nil {
		t.Fatal(err)
	}
	if retained["exit_code"].(float64) != 1 || retained["api_key"] != nil {
		t.Fatalf("omitted metadata bypassed Payload scrubber: %#v", retained)
	}

	// Engine must scrub and cap source-envelope presentation fields (Title, GitBranch)
	// in both batch JSON and persisted cursor.
	store := NewMemoryCursorStore()
	uploader := &flakyUploader{}
	provider := &stubProvider{
		ref: SourceRef{Kind: "pi", SourceID: "src-pi", NativeSessionID: "s-pi", ModifiedAt: time.Unix(100, 0).UTC()},
		parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
			return ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     10,
				Session: &CollectedSession{
					HarnessKind:     "pi",
					NativeSessionID: "s-pi",
					GitBranch:       "feature/SECRET_BRANCH",
					Title:           "title with SECRET_TITLE " + strings.Repeat("x", 4096),
					StartedAt:       time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
				},
				Turns: []TurnDraft{{
					Role:              RoleToolCall,
					ToolName:          "bash",
					ToolClass:         ToolClassShell,
					StructuredPayload: json.RawMessage(`{"command":"echo SECRET_CMD","api_key":"DROP_ME"}`),
				}},
			}, nil
		},
	}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Scrubber:  scrubber,
		Authority: testAuthority(provider.ref),
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(decoded.Source.Title, "SECRET_TITLE") || len(decoded.Source.Title) > MaxTitleBytes {
		t.Fatalf("batch title unsanitized or uncapped: len=%d title=%q", len(decoded.Source.Title), decoded.Source.Title)
	}
	if strings.Contains(decoded.Source.GitBranch, "SECRET_BRANCH") {
		t.Fatalf("batch git_branch unsanitized: %q", decoded.Source.GitBranch)
	}
	if strings.Contains(decoded.Turns[0].ContentText, "SECRET_CMD") || strings.Contains(decoded.Turns[0].ContentText, "DROP_ME") {
		t.Fatalf("structured tool text leaked raw secret: %q", decoded.Turns[0].ContentText)
	}
	cur, ok, err := store.Load(context.Background(), "src-pi")
	if err != nil || !ok || cur.Session == nil {
		t.Fatalf("cursor missing: %#v %v", cur, err)
	}
	if strings.Contains(cur.Session.Title, "SECRET_TITLE") || strings.Contains(cur.Session.GitBranch, "SECRET_BRANCH") {
		t.Fatalf("persisted cursor session leaked raw presentation strings: %#v", cur.Session)
	}
}

// P1-1: Fake .git/config fails closed, case-sensitive remote path segments are
// preserved, and replaced checkouts at the same path fail managed authorization.
func TestEnrolledAuthorityRealGitAndWorktreeIdentity(t *testing.T) {
	base := t.TempDir()

	// 1. Fake .git/config without real git repository must fail closed.
	fakeDir := filepath.Join(base, "fake")
	if err := os.MkdirAll(filepath.Join(fakeDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeCfg := "[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = https://example.com/Team/Repo.git\n"
	if err := os.WriteFile(filepath.Join(fakeDir, ".git", "config"), []byte(fakeCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://EXAMPLE.COM/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := auth.Authorize(context.Background(), SourceRef{SourceID: "f", CWD: fakeDir}); err != nil || ok {
		t.Fatalf("fake .git/config was authorized: ok=%v err=%v", ok, err)
	}

	// 2. Real git repo with mismatched case in path segment must NOT match.
	wrongCase := filepath.Join(base, "wrongcase")
	initTestGitRepo(t, wrongCase, "https://example.com/team/repo.git")
	if _, ok, err := auth.Authorize(context.Background(), SourceRef{SourceID: "wc", CWD: wrongCase}); err != nil || ok {
		t.Fatalf("case-folded remote path wrongly matched: ok=%v err=%v", ok, err)
	}

	// 3. Real git repo with matching case (different host case) MUST match.
	realDir := filepath.Join(base, "real")
	initTestGitRepo(t, realDir, "https://example.com/Team/Repo.git")
	got, ok, err := auth.Authorize(context.Background(), SourceRef{SourceID: "r", CWD: realDir})
	if err != nil || !ok || got.Origin != OriginLocalAdhoc || got.RepositorySlug != "Team/Repo" {
		t.Fatalf("real enrolled repo denied: %#v ok=%v err=%v", got, ok, err)
	}

	// 4. Managed worktree identity fails closed if the checkout is replaced at the same path.
	launched, err := NewLaunchedManagedWorktree(context.Background(), ManagedWorktree{
		RunID: "run-9", RepositorySlug: "Team/Repo", Path: realDir,
		HarnessKind: "claude_code", NativeSessionID: "sess-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	managedAuth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, []ManagedWorktree{launched})
	if err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{SourceID: "m", Kind: "claude_code", NativeSessionID: "sess-1", CWD: realDir}
	if got, ok, err := managedAuth.Authorize(context.Background(), ref); err != nil || !ok || got.Origin != OriginSymmetryRun {
		t.Fatalf("initial managed worktree denied: %#v ok=%v err=%v", got, ok, err)
	}
	// Replace checkout at the same path with a fresh git init.
	if err := os.RemoveAll(realDir); err != nil {
		t.Fatal(err)
	}
	initTestGitRepo(t, realDir, "https://example.com/Team/Repo.git")
	if got, ok, err := managedAuth.Authorize(context.Background(), ref); err != nil || ok {
		t.Fatalf("replaced checkout at same path still authorized managed session: %#v ok=%v err=%v", got, ok, err)
	}
}

func initTestGitRepo(t *testing.T, dir, originURL string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", originURL}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// P1-3: Missing leaf outside root MUST fail closed; missing leaf on read tool
// fails closed; missing leaf on write tool inside proven root passes; CWD
// symlink + '..' resolves symlink before cleaning '..'; sensitive dir roots
// like '.aws' and '.ssh' without trailing slash are blocked.
func TestPathProofMissingLeafCWDSymlinkAndSensitiveRoots(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	ref := adHocRef("src", "session", root)

	// Missing leaf outside root: previously turned failed parent proof into ""!
	outsideMissing := filepath.Join(outside, "deleted-secret.txt")
	for _, allowMissing := range []bool{false, true} {
		turns := buildTestTurns(t, ref, TurnDraft{
			Role:        RoleToolResult,
			ToolName:    "write",
			ToolClass:   ToolClassFile,
			Content:     "leaked",
			ToolTargets: []ToolTarget{{Path: outsideMissing, AllowMissing: allowMissing}},
		})
		if turns[0].ContentText != OmittedAdHocScope {
			t.Fatalf("missing outside file accepted (allowMissing=%v): %#v", allowMissing, turns[0])
		}
	}

	// Missing leaf inside root: allowed for write/edit, rejected for read.
	insideMissing := filepath.Join(root, "newfile.go")
	readTurns := buildTestTurns(t, ref, TurnDraft{
		Role:        RoleToolResult,
		ToolName:    "read",
		ToolClass:   ToolClassFile,
		Content:     "deleted read",
		ToolTargets: []ToolTarget{{Path: insideMissing, AllowMissing: false}},
	})
	if readTurns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("missing read target inside root accepted: %#v", readTurns[0])
	}
	writeTurns := buildTestTurns(t, ref, TurnDraft{
		Role:        RoleToolResult,
		ToolName:    "write",
		ToolClass:   ToolClassFile,
		Content:     "written",
		ToolTargets: []ToolTarget{{Path: insideMissing, AllowMissing: true}},
	})
	if writeTurns[0].ContentText != "written" || len(writeTurns[0].FilesTouched) != 1 || writeTurns[0].FilesTouched[0] != "newfile.go" {
		t.Fatalf("valid write creation inside root rejected: %#v", writeTurns[0])
	}

	// Sensitive directory roots without trailing slash must be blocked.
	for _, dirName := range []string{".aws", ".ssh", ".claude", ".codex"} {
		dir := filepath.Join(root, dirName)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		turns := buildTestTurns(t, ref, TurnDraft{
			Role:        RoleToolResult,
			ToolName:    "list",
			ToolClass:   ToolClassFile,
			Content:     "listing",
			ToolTargets: []ToolTarget{{Path: dir}},
		})
		if turns[0].ContentText != OmittedAdHocScope {
			t.Fatalf("sensitive directory root %s was not blocked: %#v", dirName, turns[0])
		}
	}

	// Recorded base CWD containing symlink + '..' must resolve symlink BEFORE '..'.
	subOutside := filepath.Join(outside, "sub")
	if err := os.MkdirAll(subOutside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "escape.txt"), []byte("escaped"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "link")
	if err := os.Symlink(subOutside, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	cwdRef := adHocRef("src", "session", root)
	cwdRef.CWD = filepath.Join(linkPath, "..")
	turns := buildTestTurns(t, cwdRef, TurnDraft{
		Role:        RoleToolResult,
		ToolName:    "read",
		ToolClass:   ToolClassFile,
		Content:     "escaped",
		ToolTargets: []ToolTarget{{Path: "escape.txt"}},
	})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("symlink+.. in base CWD escaped root: %#v", turns[0])
	}
}

// P1-2: TargetOverflow fails closed on ad-hoc tool results.
func TestAdHocScopeFailsClosedOnTargetOverflow(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "a.go")
	if err := os.WriteFile(inside, []byte("package a"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := adHocRef("src", "session", root)
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:           RoleToolResult,
		ToolName:       "read",
		ToolClass:      ToolClassFile,
		Content:        "secret from target 33",
		ToolTargets:    []ToolTarget{{Path: inside}},
		TargetOverflow: true,
	})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("overflowed target list was not omitted: %#v", turns[0])
	}
}

// P1-4 & P1-5: Crash-atomic settlement across separate store/engine instances,
// independent outbox replay when source disappears, revoked binding discard,
// and stage admission CAS fencing concurrent stages and no-turn saves.
type crashInjectingStore struct {
	*MemoryCursorStore
	failNextSettle bool
}

func (s *crashInjectingStore) SettleOutbox(ctx context.Context, stage OutboxStage) error {
	if s.failNextSettle {
		s.failNextSettle = false
		return errors.New("simulated crash during transactional settle")
	}
	return s.MemoryCursorStore.SettleOutbox(ctx, stage)
}

func TestOutboxCrashAtomicSettlementAndIndependentReplay(t *testing.T) {
	backing := NewMemoryCursorStore()
	storeA := &crashInjectingStore{MemoryCursorStore: backing, failNextSettle: true}
	ref := SourceRef{Kind: "test", SourceID: "src-1", NativeSessionID: "s1", ModifiedAt: time.Unix(10, 0).UTC()}
	providerA := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{
			IncarnationSeq: 1, NextOffset: 50,
			Turns: []TurnDraft{{Role: RoleUser, Content: "first turn"}},
		}, nil
	}}
	uploaderA := &flakyUploader{}
	engineA, err := NewEngine(EngineOptions{
		Providers: []Provider{providerA}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: uploaderA, Cursors: storeA,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := engineA.Sync(ctx); err == nil {
		t.Fatal("expected simulated crash on settle")
	}
	// Because settle failed atomically, cursor must still be uncommitted AND stage still exists.
	if _, ok, _ := backing.Load(ctx, "src-1"); ok {
		t.Fatal("cursor advanced despite failed transactional settle")
	}
	if _, ok, _ := backing.LoadOutbox(ctx, "src-1"); !ok {
		t.Fatal("outbox vanished despite failed settle")
	}

	// Simulate restart with a NEW engine instance and an EMPTY discovery provider
	// (the source transcript was deleted before restart). Outbox must still drain
	// and settle atomically without requiring source rediscovery.
	emptyProvider := &multiRefProvider{refs: nil}
	uploaderB := &flakyUploader{}
	engineB, err := NewEngine(EngineOptions{
		Providers: []Provider{emptyProvider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: uploaderB, Cursors: backing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engineB.Sync(ctx); err != nil {
		t.Fatalf("independent outbox recovery failed: %v", err)
	}
	if len(uploaderB.batches) != 1 || uploaderB.batches[0].BatchID != uploaderA.batches[0].BatchID {
		t.Fatalf("recovery did not replay identical batch: %#v vs %#v", uploaderB.batches, uploaderA.batches)
	}
	cur, ok, err := backing.Load(ctx, "src-1")
	if err != nil || !ok || cur.Revision != 1 || cur.LastTurnSeq != 1 {
		t.Fatalf("settled cursor = %#v ok=%v err=%v", cur, ok, err)
	}
	if _, ok, _ := backing.LoadOutbox(ctx, "src-1"); ok {
		t.Fatal("outbox still present after atomic settlement")
	}
}

func TestOutboxAdmissionCASFencesConcurrentWriters(t *testing.T) {
	store := NewMemoryCursorStore()
	ctx := context.Background()
	batches, err := EncodeIngestBatch(testBatchSource(), 1, batchTestTurns(1, 8))
	if err != nil {
		t.Fatal(err)
	}
	stage1 := OutboxStage{
		SourceID: "src", StageID: "stage-1", Revision: 0,
		Cursor:  SourceCursor{SourceID: "src", IncarnationState: IncarnationState{IncarnationSeq: 1, LastTurnSeq: 1}},
		Batches: batches,
	}
	if err := store.StageOutbox(ctx, stage1, 0, nil); err != nil {
		t.Fatal(err)
	}
	// Concurrent second stage must be fenced.
	stage2 := stage1
	stage2.StageID = "stage-2"
	if err := store.StageOutbox(ctx, stage2, 0, nil); !errors.Is(err, ErrOutboxStagePending) {
		t.Fatalf("concurrent stage not fenced: %v", err)
	}
	// Concurrent no-turn cursor save while a stage is pending must be fenced.
	if err := store.Save(ctx, SourceCursor{SourceID: "src"}, 0, nil); !errors.Is(err, ErrOutboxStagePending) {
		t.Fatalf("no-turn save committed over pending stage: %v", err)
	}
	// Wrong stage ID cannot advance or settle.
	if err := store.AdvanceOutbox(ctx, "src", "stage-2", 1); !errors.Is(err, ErrOutboxStageMismatch) {
		t.Fatalf("mismatched stage advanced: %v", err)
	}
	if err := store.SettleOutbox(ctx, stage2); !errors.Is(err, ErrOutboxStageMismatch) {
		t.Fatalf("mismatched stage settled: %v", err)
	}
	if err := store.SettleOutbox(ctx, stage1); err != nil {
		t.Fatal(err)
	}
	// Stale revision stage admission after settlement must fail CAS.
	if err := store.StageOutbox(ctx, stage2, 0, nil); !errors.Is(err, ErrCursorConflict) {
		t.Fatalf("stale revision admitted: %v", err)
	}
}

// P1-6: Growth with identical mtime and short ReadAt checksum windows are rejected.
func TestCaptureCheckRejectsFixedMtimeGrowthAndShortReadAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grow.jsonl")
	initial := `{"n":1}` + "\n"
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	file, info, err := openRegularNonBlocking(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	fileID := sourceFileID(file, info)
	// Grow the file while keeping mtime identical.
	if err := os.WriteFile(path, []byte(initial+`{"n":2}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	if err := ensureUnchanged(file, fileID, info.Size(), info.ModTime()); !errors.Is(err, ErrSourceChangedDuringRead) {
		t.Fatalf("fixed-mtime growth was not rejected: %v", err)
	}

	// Short ReadAt must return ErrSourceChangedDuringRead instead of hashing partial bytes.
	short := bytes.NewReader([]byte("abc"))
	buf := make([]byte, 10)
	if err := readFullAt(short, buf, 0); !errors.Is(err, ErrSourceChangedDuringRead) {
		t.Fatalf("short ReadAt was not rejected: %v", err)
	}
}

// P1-7: Worst-case full envelope + turn stays encodable, oversized identity
// fails closed (no silent truncation), and out-of-range native timestamps
// normalize to the deterministic fallback so JSON marshaling never fails.
func TestSingletonBoundWithFullEnvelopeAndOutOfRangeTimestamps(t *testing.T) {
	ref := managedRef("src", strings.Repeat("s", MaxNativeSessionIDBytes+1))
	if _, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns:          []TurnDraft{{Role: RoleUser, Content: "hi"}},
	}, ScrubberFunc{}); !errors.Is(err, ErrSourceIdentityTooLarge) {
		t.Fatalf("oversized native_session_id did not fail closed: %v", err)
	}

	maxRef := SourceRef{
		Kind:            strings.Repeat("k", MaxHarnessKindBytes),
		SourceID:        "src",
		NativeSessionID: strings.Repeat("n", MaxNativeSessionIDBytes),
		OwnerSessionID:  strings.Repeat("o", MaxNativeSessionIDBytes),
		ModifiedAt:      time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Binding: Binding{
			Origin:         OriginSymmetryRun,
			RepositorySlug: strings.Repeat("r", MaxRepositorySlugBytes),
			RunID:          strings.Repeat("u", MaxRunIDBytes),
		},
		Seed: &SeedLineage{
			SwitchID:             strings.Repeat("w", MaxSwitchIDBytes),
			ReceiptSHA256:        strings.Repeat("a", 64),
			SourceSessionID:      strings.Repeat("p", MaxNativeSessionIDBytes),
			SourceIncarnationSeq: 1,
			TargetSessionID:      strings.Repeat("n", MaxNativeSessionIDBytes),
			UpToTurnSeq:          1,
		},
	}
	files := make([]string, 0, 128)
	for i := range 128 {
		files = append(files, "dir/"+strings.Repeat("p", 100)+"/f"+strconv.Itoa(i)+".go")
	}
	turns, _, err := BuildTurns(maxRef, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role:              RoleToolCall,
			NativeEntryID:     strings.Repeat("e", 512),
			ParentEntryID:     strings.Repeat("p", 512),
			Model:             strings.Repeat("m", 512),
			ToolName:          strings.Repeat("t", 512),
			Content:           strings.Repeat("c", 64<<10),
			StructuredPayload: json.RawMessage(`{"k":"` + strings.Repeat("v", 15<<10) + `"}`),
			FilesTouched:      files,
			OccurredAt:        time.Date(15000, 1, 1, 0, 0, 0, 0, time.UTC), // invalid RFC 3339 year
		}},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if !turns[0].OccurredAt.Equal(maxRef.ModifiedAt) {
		t.Fatalf("out-of-range timestamp not normalized to fallback: %v", turns[0].OccurredAt)
	}
	session, mergeErr := mergeSession(nil, &CollectedSession{
		HarnessKind:     maxRef.Kind,
		HarnessVersion:  strings.Repeat("v", 200),
		NativeSessionID: maxRef.NativeSessionID,
		OwnerSessionID:  maxRef.OwnerSessionID,
		GitBranch:       strings.Repeat("b", 1000),
		Title:           strings.Repeat("T", 20000),
		StartedAt:       time.Date(-5, 1, 1, 0, 0, 0, 0, time.UTC),
	}, maxRef, ScrubberFunc{})
	if mergeErr != nil {
		t.Fatal(mergeErr)
	}
	batchSource, srcErr := batchSourceOf(maxRef, session, 1, ScrubberFunc{})
	if srcErr != nil {
		t.Fatal(srcErr)
	}
	batches, err := EncodeIngestBatch(batchSource, 1, turns)
	if err != nil {
		t.Fatalf("worst-case full envelope + turn failed to encode: %v", err)
	}
	if _, err := DecodeBoundedIngestBatch(bytes.NewReader(batches[0].Payload)); err != nil {
		t.Fatalf("worst-case batch failed decode validation: %v", err)
	}
}

// P2-2: Cross-page duplicate IDs pick one deterministic winner and past-8192
// distinct rows do not mass-evict or replay unchanged rows on replacement.
func TestScanSnapshotCrossPageWinnerAndLargeLedgerNoReplay(t *testing.T) {
	// 1. Cross-page duplicate ID: lower version on page 1, higher version on page 2.
	path := filepath.Join(t.TempDir(), "crosspage.jsonl")
	var b strings.Builder
	b.WriteString(`{"id":"dup","updated_at":"2026-01-01T00:00:01Z","data":{"text":"stale"}}` + "\n")
	// Fill > maxSnapshotPageBytes (4 MiB) of filler rows between the two versions.
	filler := strings.Repeat("f", 64<<10)
	for i := range 80 {
		b.WriteString(`{"id":"pad-` + strconv.Itoa(i) + `","updated_at":"2026-01-01T00:00:00Z","data":{"text":"` + filler + `"}}` + "\n")
	}
	b.WriteString(`{"id":"dup","updated_at":"2026-01-01T00:00:09Z","data":{"text":"winner"}}` + "\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cur := SourceCursor{SourceID: "snap"}
	dupEmits := make([]string, 0)
	for {
		res, err := ScanSnapshot(ctx, path, cur, testIdentity)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range res.Records {
			if strings.Contains(string(rec.Line), `"id":"dup"`) {
				dupEmits = append(dupEmits, string(rec.Line))
			}
		}
		cur = SourceCursor{
			SourceID: "snap",
			IncarnationState: IncarnationState{
				FileID: res.FileID, IncarnationSeq: res.IncarnationSeq,
				CommittedOffset: res.NextOffset, PrefixSHA256: res.PrefixSHA256, TailSHA256: res.TailSHA256,
			},
			RowDigests: res.RowDigests,
		}
		if !res.More {
			break
		}
	}
	if len(dupEmits) != 1 || !strings.Contains(dupEmits[0], "winner") {
		t.Fatalf("cross-page duplicate emitted wrong set: %#v", dupEmits)
	}

	// 2. >8,192 distinct rows: rescanning after a replacement must not replay unchanged rows.
	largePath := filepath.Join(t.TempDir(), "large.jsonl")
	var lb strings.Builder
	const totalRows = 8500
	for i := range totalRows {
		lb.WriteString(`{"id":"r` + strconv.Itoa(i) + `","updated_at":"2026-01-01T00:00:00Z","v":1}` + "\n")
	}
	if err := os.WriteFile(largePath, []byte(lb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cur = SourceCursor{SourceID: "large"}
	totalEmitted := 0
	for {
		res, err := ScanSnapshot(ctx, largePath, cur, testIdentity)
		if err != nil {
			t.Fatal(err)
		}
		totalEmitted += len(res.Records)
		cur = SourceCursor{
			SourceID:         "large",
			IncarnationState: IncarnationState{FileID: res.FileID, IncarnationSeq: res.IncarnationSeq, CommittedOffset: res.NextOffset},
			RowDigests:       res.RowDigests,
		}
		if !res.More {
			break
		}
	}
	if totalEmitted != totalRows {
		t.Fatalf("initial emitted = %d, want %d", totalEmitted, totalRows)
	}
	// Replace file (new inode/content) updating only 1 row out of 8,500.
	replaced := strings.Replace(lb.String(), `{"id":"r42","updated_at":"2026-01-01T00:00:00Z","v":1}`,
		`{"id":"r42","updated_at":"2026-01-01T00:00:05Z","v":2}`, 1)
	tmpPath := largePath + ".new"
	if err := os.WriteFile(tmpPath, []byte(replaced), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpPath, largePath); err != nil {
		t.Fatal(err)
	}
	res, err := ScanSnapshot(ctx, largePath, cur, testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 1 || !strings.Contains(string(res.Records[0].Line), `"id":"r42"`) {
		t.Fatalf("replacement past 8192 rows replayed unchanged rows: count=%d", len(res.Records))
	}
}

// P2-4 & P2-5: Verified switch marker transmits lineage boundary in batch JSON
// only on incarnation 1, rejects forged/unverified sidecars, and keeps StartedAt
// stable across uploads.
func TestSwitchReceiptVerificationAndBatchBoundary(t *testing.T) {
	sha := strings.Repeat("b", 64)
	marker := &SwitchMarker{SwitchID: "sw-42", SeededTargetSessionID: "target-1", SHA256: sha}
	// Forged / unknown switch_id must grant nothing.
	if lin, ok, err := VerifySwitchMarker(context.Background(), marker, "target-1", MemorySwitchReceiptStore{}); err != nil || ok || lin != nil {
		t.Fatalf("untrusted switch marker accepted: %#v %v %v", lin, ok, err)
	}
	// Digest mismatch must fail.
	store := MemorySwitchReceiptStore{Receipts: map[string]SwitchReceipt{
		"sw-42": {
			SwitchID:              "sw-42",
			SeededTargetSessionID: "target-1",
			MarkerSHA256:          strings.Repeat("c", 64),
			SourceSessionID:       "src-0",
			SourceIncarnationSeq:  2,
			TargetUpToTurnSeq:     1,
		},
	}}
	if lin, ok, err := VerifySwitchMarker(context.Background(), marker, "target-1", store); err != nil || ok || lin != nil {
		t.Fatalf("mismatched sha accepted: %#v %v %v", lin, ok, err)
	}
	// Exact receipt matches and transmits validated lineage boundary in batch JSON.
	store.Receipts["sw-42"] = SwitchReceipt{
		SwitchID:              "sw-42",
		SeededTargetSessionID: "target-1",
		MarkerSHA256:          sha,
		SourceSessionID:       "src-0",
		SourceIncarnationSeq:  2,
		TargetUpToTurnSeq:     1,
	}
	ref := SourceRef{
		Kind: "claude_code", SourceID: "src-sw", NativeSessionID: "target-1",
		SwitchMarker: marker, ModifiedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	pass := 0
	provider := &stubProvider{ref: ref, parse: func(_ context.Context, _ SourceRef, _ SourceCursor, _ *PollBudget) (ParseDelta, error) {
		pass++
		if pass == 1 {
			return ParseDelta{
				IncarnationSeq: 1, NextOffset: 10,
				Session: &CollectedSession{
					HarnessKind: "claude_code", NativeSessionID: "target-1",
					StartedAt: time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC),
				},
				Turns: []TurnDraft{
					{NativeEntryID: "e1", Role: RoleUser, Content: "seeded"},
					{NativeEntryID: "e2", Role: RoleAssistant, Content: "live"},
				},
			}, nil
		}
		return ParseDelta{
			IncarnationSeq: 1, NextOffset: 20,
			Session: &CollectedSession{
				HarnessKind: "claude_code", NativeSessionID: "target-1",
				StartedAt: time.Date(2026, 2, 1, 15, 0, 0, 0, time.UTC), // later delta timestamp must NOT drift StartedAt
			},
			Turns: []TurnDraft{{NativeEntryID: "e3", Role: RoleUser, Content: "follow up"}},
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
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("batches = %d", len(uploader.batches))
	}
	b1, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	// Verify local BuildTurns preserves authoritative seed lineage while the
	// v2 wire envelope keeps StartedAt stable and conforms to the v2 schema.
	refWithSeed := ref
	lineage, verified, err := VerifySwitchMarker(context.Background(), marker, "target-1", store)
	if err != nil || !verified || lineage == nil {
		t.Fatalf("VerifySwitchMarker failed: %v %v", verified, err)
	}
	refWithSeed.Seed = lineage
	built, _, err := BuildTurns(refWithSeed, SourceCursor{SourceID: ref.SourceID}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{
			{NativeEntryID: "e1", Role: RoleUser, Content: "seeded"},
			{NativeEntryID: "e2", Role: RoleAssistant, Content: "live"},
		},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if !built[0].IsImportedSeed || built[1].IsImportedSeed {
		t.Fatalf("seed turn flags wrong: %v, %v", built[0].IsImportedSeed, built[1].IsImportedSeed)
	}
	if lineage.SwitchID != "sw-42" || lineage.UpToTurnSeq != 1 || lineage.SourceSessionID != "src-0" {
		t.Fatalf("validated seed boundary wrong: %#v", lineage)
	}
	if !b1.Source.StartedAt.Equal(b2.Source.StartedAt) {
		t.Fatalf("StartedAt drifted across uploads: %v -> %v", b1.Source.StartedAt, b2.Source.StartedAt)
	}
}

// P2-11: Context-selectable pass lock unblocks a canceled Sync immediately
// while another pass holds the gate.
func TestEnginePassLockRespectsCancellation(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "s1"}
	started := make(chan struct{})
	release := make(chan struct{})
	provider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return ParseDelta{IncarnationSeq: 1}, nil
	}}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: &flakyUploader{}, Cursors: NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = engine.Sync(context.Background())
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = engine.Sync(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting Sync did not respect context cancellation: %v", err)
	}
	close(release)
	wg.Wait()
}
