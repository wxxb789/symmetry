package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// P1-2: Unavailable exclusion proof (os.ReadDir error, non-ErrNotExist .git
// stat error, or $HOME resolution error) MUST fail closed in both live
// admission AND cold rediscovery — never admitting or uploading an ad-hoc source.
func TestR2_P1_2_UnavailableExclusionProofFailsClosed(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	repoDir := filepath.Join(base, "enrolled-repo")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")
	if err := os.MkdirAll(filepath.Join(repoDir, "child-a"), 0o755); err != nil {
		t.Fatal(err)
	}

	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Capture a valid ad-hoc admission first so we can also test cold rediscovery.
	ref := SourceRef{Kind: "claude", SourceID: "claude:p1-2-r2", NativeSessionID: "s-p1-2-r2", CWD: repoDir}
	admitted, ok, err := auth.Authorize(ctx, ref)
	if err != nil || !ok {
		t.Fatalf("baseline admission failed: ok=%v err=%v", ok, err)
	}
	stageRef := OutboxAuthRef{
		Kind:             "claude",
		NativeSessionID:  "s-p1-2-r2",
		AuthFingerprint:  admitted.AuthFingerprint,
		EnrollmentDigest: admitted.EnrollmentDigest,
		Binding:          admitted.binding(),
	}
	newCold := func(t *testing.T) *EnrolledAuthority {
		t.Helper()
		c, cerr := NewEnrolledAuthority([]Repository{{
			Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
		}}, nil)
		if cerr != nil {
			t.Fatal(cerr)
		}
		return c
	}

	t.Run("readdir_error_fails_closed", func(t *testing.T) {
		origReadDir := readDirFn
		t.Cleanup(func() { readDirFn = origReadDir })
		readDirFn = func(string) ([]os.DirEntry, error) {
			return nil, os.ErrPermission
		}
		if _, ok, err := auth.Authorize(ctx, ref); ok || err == nil {
			t.Fatalf("Authorize admitted despite ReadDir error: ok=%v err=%v", ok, err)
		}
		verdict, verr := newCold(t).VerifyUnpinnedRediscovery(ctx, ref, stageRef)
		if verdict != OutboxAuthProofMissing || verr == nil {
			t.Fatalf("cold rediscovery with ReadDir error = (%v, %v), want (OutboxAuthProofMissing, non-nil err)", verdict, verr)
		}
	})

	t.Run("child_git_stat_non_enoent_error_fails_closed", func(t *testing.T) {
		origStat := statPathFn
		t.Cleanup(func() { statPathFn = origStat })
		statPathFn = func(name string) (os.FileInfo, error) {
			if filepath.Base(name) == ".git" {
				return nil, os.ErrPermission
			}
			return origStat(name)
		}
		if _, ok, err := auth.Authorize(ctx, ref); ok || err == nil {
			t.Fatalf("Authorize admitted despite non-ErrNotExist .git stat error: ok=%v err=%v", ok, err)
		}
		verdict, verr := newCold(t).VerifyUnpinnedRediscovery(ctx, ref, stageRef)
		if verdict != OutboxAuthProofMissing || verr == nil {
			t.Fatalf("cold rediscovery with .git stat error = (%v, %v), want (OutboxAuthProofMissing, non-nil err)", verdict, verr)
		}
	})

	t.Run("home_dir_error_fails_closed", func(t *testing.T) {
		origHome := userHomeDirFn
		t.Cleanup(func() { userHomeDirFn = origHome })
		userHomeDirFn = func() (string, error) {
			return "", errors.New("$HOME is not defined")
		}
		if _, ok, err := auth.Authorize(ctx, ref); ok || err == nil {
			t.Fatalf("Authorize admitted despite UserHomeDir error: ok=%v err=%v", ok, err)
		}
		verdict, verr := newCold(t).VerifyUnpinnedRediscovery(ctx, ref, stageRef)
		if verdict != OutboxAuthProofMissing || verr == nil {
			t.Fatalf("cold rediscovery with UserHomeDir error = (%v, %v), want (OutboxAuthProofMissing, non-nil err)", verdict, verr)
		}
	})
}

// P1-3: Terminal upload rejection on batch 1 of a normal 101-record multi-batch
// delta MUST NOT retire/advance the cursor across all 101 records or drop
// unsent batch 2!
func TestR2_P1_3_TerminalRejectNeverSkipsNormalMultiRecordDelta(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCursorStore()
	ref := SourceRef{Kind: "claude", SourceID: "claude:p1-3-multi", NativeSessionID: "s-multi-101"}
	drafts := make([]TurnDraft, 101)
	for i := range drafts {
		off := int64((i + 1) * 3)
		drafts[i] = TurnDraft{
			NativeEntryID:      fmt.Sprintf("rec-%03d", i),
			Role:               RoleUser,
			Content:            fmt.Sprintf("msg-%03d", i),
			SourceOffsetEnd:    off,
			SourcePrefixSHA256: strings.Repeat("a", 64),
			SourceTailSHA256:   strings.Repeat("b", 64),
		}
	}
	provider := &stubProvider{
		ref: ref,
		parse: func(_ context.Context, _ SourceRef, cur SourceCursor) (ParseDelta, error) {
			if cur.CommittedOffset == 0 {
				return ParseDelta{
					IncarnationSeq:      1,
					Turns:               drafts,
					NextOffset:          303,
					PrefixSHA256:        strings.Repeat("a", 64),
					TailSHA256:          strings.Repeat("b", 64),
					OversizedSingleLine: false,
				}, nil
			}
			return ParseDelta{IncarnationSeq: 1, NextOffset: cur.CommittedOffset, PrefixSHA256: cur.PrefixSHA256, TailSHA256: cur.TailSHA256}, nil
		},
	}
	attempts := 0
	uploader := uploaderFunc(func(_ context.Context, _ EncodedBatch) error {
		attempts++
		return &PermanentRejectError{Reason: "HTTP 422 rejected batch 1"}
	})
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: testAuthority(ref),
		Scrubber:  ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected Sync to return error on terminal rejection of normal multi-record batch")
	}
	if attempts != 1 {
		t.Fatalf("expected 1 upload attempt, got %d", attempts)
	}
	// Outbox stage MUST remain pending with both batches intact; cursor MUST NOT advance to 303!
	stage, pending, err := store.LoadOutbox(ctx, ref.SourceID)
	if err != nil || !pending {
		t.Fatalf("normal multi-record delta outbox stage was dropped: pending=%v err=%v", pending, err)
	}
	if len(stage.Batches) != 2 {
		t.Fatalf("expected 2 staged batches (100 + 1), got %d", len(stage.Batches))
	}
	if cur, exists, _ := store.Load(ctx, ref.SourceID); exists && cur.CommittedOffset != 0 {
		t.Fatalf("cursor advanced across normal multi-record delta: %+v", cur)
	}
}

// P1-7: Enforce JS safe integer max 9007199254740991 on encoder & decoder AND
// carry optional seed provenance (seeded_from_session_id,
// seeded_from_incarnation_seq, seeded_up_to_turn_seq, is_imported_seed) on the
// wire conforming to contracts/v2/archive-ingest-request.schema.json.
func TestR2_P1_7_SafeIntegerCeilingAndWireSeedProvenance(t *testing.T) {
	validHash := strings.Repeat("a", 64)
	src := BatchSource{
		InstanceID:      "11111111-2222-3333-4444-555555555555",
		HarnessKind:     "claude",
		NativeSessionID: "sess-safe-int",
		Origin:          OriginSymmetryRun,
		StartedAt:       time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
	}

	// 1. Encoder MUST reject turn_seq = 9007199254740992 and incarnation_seq = 9007199254740992.
	if _, err := EncodeIngestBatch(src, 1, []CollectedTurn{{
		SessionID:      "sess-safe-int",
		IncarnationSeq: 1,
		TurnSeq:        MaxSafeWireInteger + 1,
		Role:           RoleUser,
		ContentText:    "overflow",
		ContentSHA256:  validHash,
	}}); err == nil {
		t.Fatal("EncodeIngestBatch accepted turn_seq = 9007199254740992")
	}
	if _, err := EncodeIngestBatch(src, MaxSafeWireInteger+1, []CollectedTurn{{
		SessionID:      "sess-safe-int",
		IncarnationSeq: MaxSafeWireInteger + 1,
		TurnSeq:        1,
		Role:           RoleUser,
		ContentText:    "overflow",
		ContentSHA256:  validHash,
	}}); err == nil {
		t.Fatal("EncodeIngestBatch accepted incarnation_seq = 9007199254740992")
	}

	// Exact max 9007199254740991 MUST succeed.
	if _, err := EncodeIngestBatch(src, 1, []CollectedTurn{{
		SessionID:      "sess-safe-int",
		IncarnationSeq: 1,
		TurnSeq:        MaxSafeWireInteger,
		Role:           RoleUser,
		ContentText:    "at-max",
		ContentSHA256:  validHash,
	}}); err != nil {
		t.Fatalf("EncodeIngestBatch rejected exact max safe integer: %v", err)
	}

	// 2. Decoder MUST reject 9007199254740992 in ArchiveIngestRequest.
	badReq := ArchiveIngestRequest{
		SchemaVersion: ArchiveIngestSchemaVersion,
		InstanceID:    src.InstanceID,
		Sessions: []ArchiveIngestSession{{
			NativeSessionID: "sess-safe-int",
			HarnessKind:     "claude",
			Origin:          OriginSymmetryRun,
			StartedAt:       "2026-06-15T00:00:00Z",
			LastActivityAt:  "2026-06-15T00:00:00Z",
			Turns: []ArchiveIngestTurn{{
				IncarnationSeq: 1,
				TurnSeq:        MaxSafeWireInteger + 1,
				Role:           RoleUser,
				ContentText:    "bad",
				ContentSHA256:  validHash,
			}},
		}},
	}
	rawBad, err := encodeJSON(badReq)
	if err != nil {
		t.Fatal(err)
	}
	compBad, err := compressPayload(rawBad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(compBad)); err == nil {
		t.Fatal("DecodeBoundedArchiveIngestRequest accepted turn_seq = 9007199254740992")
	}

	// 3. Seeded session encodes optional seed provenance + is_imported_seed on
	// the wire and validates against contracts/v2/archive-ingest-request.schema.json.
	schemaPath := filepath.Join("..", "..", "..", "contracts", "v2", "archive-ingest-request.schema.json")
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("failed to read schema %s: %v", schemaPath, err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("archive-ingest-request.schema.json", bytes.NewReader(schemaBytes)); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("archive-ingest-request.schema.json")
	if err != nil {
		t.Fatal(err)
	}

	marker := &SwitchMarker{
		SwitchID:              "sw-wire-1",
		SeededTargetSessionID: "tgt-sess-100",
		SHA256:                strings.Repeat("b", 64),
	}
	receiptStore := MemorySwitchReceiptStore{
		Receipts: map[string]SwitchReceipt{
			"sw-wire-1": {
				SwitchID:              "sw-wire-1",
				SeededTargetSessionID: "tgt-sess-100",
				MarkerSHA256:          strings.Repeat("b", 64),
				SourceSessionID:       "src-sess-99",
				SourceIncarnationSeq:  2,
				TargetIncarnationSeq:  1,
				TargetUpToTurnSeq:     1,
			},
		},
	}
	ref := SourceRef{
		Kind:            "claude",
		SourceID:        "claude:wire-seed",
		NativeSessionID: "tgt-sess-100",
		SwitchMarker:    marker,
		ModifiedAt:      time.Date(2026, 6, 15, 1, 0, 0, 0, time.UTC),
	}
	uploader := &flakyUploader{}
	provider := &stubProvider{
		ref: ref,
		parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     64,
				Turns: []TurnDraft{
					{NativeEntryID: "seed-1", Role: RoleUser, Content: "imported seed turn"},
					{NativeEntryID: "live-2", Role: RoleAssistant, Content: "fresh live turn"},
				},
			}, nil
		},
	}
	engine, err := NewEngine(EngineOptions{
		InstanceID:     src.InstanceID,
		Providers:      []Provider{provider},
		Authority:      testAuthority(ref),
		SwitchReceipts: receiptStore,
		Scrubber:       ScrubberFunc{},
		Uploader:       uploader,
		Cursors:        NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(uploader.batches))
	}
	gz, err := gzip.NewReader(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	rawJSON, err := io.ReadAll(gz)
	gz.Close()
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(doc); err != nil {
		t.Fatalf("seeded batch failed schema validation: %v\npayload: %s", err, rawJSON)
	}
	decoded, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	sess := decoded.Sessions[0]
	if sess.SeededFromSessionID != "src-sess-99" ||
		sess.SeededFromIncarnationSeq == nil || *sess.SeededFromIncarnationSeq != 2 ||
		sess.SeededUpToTurnSeq == nil || *sess.SeededUpToTurnSeq != 1 {
		t.Fatalf("wire seed ancestry missing/wrong: %+v", sess)
	}
	if !sess.Turns[0].IsImportedSeed || sess.Turns[1].IsImportedSeed {
		t.Fatalf("wire is_imported_seed flags wrong: (%v, %v)", sess.Turns[0].IsImportedSeed, sess.Turns[1].IsImportedSeed)
	}
}

// P2-1: 4,096 x ~17 KiB records (~71 MiB total) across multiple 2,048-line
// parser pages MUST commit strictly <= 64 MiB during the first Engine.Sync and
// commit the remainder during the second Engine.Sync.
func TestR2_P2_1_PollBudgetEnforcedAcrossMultiPageSync(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "multi-page-71mib.jsonl")
	pad := strings.Repeat("x", (17<<10)-40)
	line := fmt.Sprintf(`{"role":"user","text":"%s"}`+"\n", pad)
	const totalLines = 4096
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for range totalLines {
		if _, err := f.WriteString(line); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	totalBytes := info.Size()
	if totalBytes <= MaxLocalReadBytes {
		t.Fatalf("fixture too small: %d <= %d", totalBytes, MaxLocalReadBytes)
	}

	ref := SourceRef{Kind: "claude", SourceID: "claude:p2-1-4096", Path: path, NativeSessionID: "s-4096"}
	store := NewMemoryCursorStore()
	uploader := uploaderFunc(func(context.Context, EncodedBatch) error { return nil })
	provider := &stubProvider{
		ref: ref,
		parse: func(ctx context.Context, ref SourceRef, cur SourceCursor) (ParseDelta, error) {
			scan, err := ScanJSONL(ctx, ref.Path, cur)
			if err != nil {
				return ParseDelta{}, err
			}
			// Emit 1 lightweight draft per page so Sync exercises full upload+cursor flow fast.
			var drafts []TurnDraft
			if len(scan.Records) > 0 {
				last := scan.Records[len(scan.Records)-1]
				drafts = []TurnDraft{{
					Role:               RoleUser,
					Content:            fmt.Sprintf("page-%d", len(scan.Records)),
					SourceOffsetEnd:    last.EndOffset,
					SourcePrefixSHA256: last.PrefixSHA256,
					SourceTailSHA256:   last.TailSHA256,
				}}
			}
			return DeltaFromScan(scan, drafts), nil
		},
	}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: testAuthority(ref),
		Scrubber:  ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sync 1 MUST commit strictly <= 64 MiB.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 1 failed: %v", err)
	}
	cur1, ok, err := store.Load(ctx, ref.SourceID)
	if err != nil || !ok {
		t.Fatalf("cursor missing after Sync 1: ok=%v err=%v", ok, err)
	}
	if cur1.CommittedOffset <= 0 || cur1.CommittedOffset > MaxLocalReadBytes {
		t.Fatalf("Sync 1 committed %d bytes, want (0, %d]", cur1.CommittedOffset, MaxLocalReadBytes)
	}

	// Sync 2 MUST commit the exact remainder through EOF.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 2 failed: %v", err)
	}
	cur2, ok, err := store.Load(ctx, ref.SourceID)
	if err != nil || !ok {
		t.Fatalf("cursor missing after Sync 2: ok=%v err=%v", ok, err)
	}
	if cur2.CommittedOffset != totalBytes {
		t.Fatalf("Sync 2 committed %d bytes, want total %d", cur2.CommittedOffset, totalBytes)
	}
}

// P2-2: A single native line producing 101 turns split across batch 1 (turns
// 1..100) and batch 2 (turn 101): if batch 1 is ACKed, batch 2 fails, the
// stage is revoked, and the source is later readmitted, readmission MUST emit
// ONLY turn 101 (never duplicating entry-0 at turn_seq 1 and 101).
func TestR2_P2_2_SplitRecordRevocationReadmissionNoDuplicateTurns(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCursorStore()
	ref := SourceRef{Kind: "claude", SourceID: "claude:p2-2-split", NativeSessionID: "s-split-101"}

	// Build 101 drafts from ONE single native line at offset 500.
	makeDrafts := func() []TurnDraft {
		drafts := make([]TurnDraft, 101)
		for i := range drafts {
			drafts[i] = TurnDraft{
				NativeEntryID:      fmt.Sprintf("entry-%d", i),
				Role:               RoleAssistant,
				Content:            fmt.Sprintf("subturn-%d", i),
				SourceOffsetEnd:    500,
				SourcePrefixSHA256: strings.Repeat("a", 64),
				SourceTailSHA256:   strings.Repeat("b", 64),
			}
		}
		return drafts
	}
	provider := &stubProvider{
		ref: ref,
		parse: func(_ context.Context, _ SourceRef, cur SourceCursor) (ParseDelta, error) {
			if cur.CommittedOffset == 0 {
				return ParseDelta{
					IncarnationSeq: 1,
					Turns:          makeDrafts(),
					NextOffset:     500,
					PrefixSHA256:   strings.Repeat("a", 64),
					TailSHA256:     strings.Repeat("b", 64),
				}, nil
			}
			return ParseDelta{IncarnationSeq: 1, NextOffset: cur.CommittedOffset, PrefixSHA256: cur.PrefixSHA256, TailSHA256: cur.TailSHA256}, nil
		},
	}

	authorized := true
	currentAuth := Authorization{
		Origin:          OriginSymmetryRun,
		RepositorySlug:  "team/repo",
		RunID:           "run-1",
		AuthFingerprint: strings.Repeat("1", 64),
	}
	auth := AuthorityFunc(func(_ context.Context, _ SourceRef) (Authorization, bool, error) {
		if !authorized {
			return Authorization{}, false, nil
		}
		return currentAuth, true, nil
	})

	var ackedTurns []CollectedTurn
	failSecond := true
	uploader := uploaderFunc(func(_ context.Context, batch EncodedBatch) error {
		if failSecond && batch.FirstTurnSeq == 101 {
			failSecond = false
			return errors.New("transient network failure on batch 2")
		}
		dec, err := DecodeBoundedIngestBatch(bytes.NewReader(batch.Payload))
		if err != nil {
			return err
		}
		ackedTurns = append(ackedTurns, dec.Turns...)
		return nil
	})

	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: auth,
		Scrubber:  ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sync 1: batch 1 (1..100) ACKs, batch 2 (101) fails transiently.
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected Sync 1 to fail on batch 2")
	}
	if len(ackedTurns) != 100 {
		t.Fatalf("expected 100 acked turns after Sync 1, got %d", len(ackedTurns))
	}

	// Revoke authorization -> Sync 2 reconciles partial ACK and discards stage.
	authorized = false
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 2 (revocation) failed: %v", err)
	}
	curAfterRevoke, ok, err := store.Load(ctx, ref.SourceID)
	if err != nil || !ok {
		t.Fatalf("cursor missing after revocation: ok=%v err=%v", ok, err)
	}
	if curAfterRevoke.CommittedOffset != 0 || curAfterRevoke.LastTurnSeq != 100 {
		t.Fatalf("reconciled cursor = %+v, want offset=0 LastTurnSeq=100", curAfterRevoke)
	}
	if curAfterRevoke.SplitCheckpoint == nil || curAfterRevoke.SplitCheckpoint.RecordOffset != 500 || curAfterRevoke.SplitCheckpoint.AckedSubTurns != 100 {
		t.Fatalf("SplitCheckpoint = %+v, want {RecordOffset:500 AckedSubTurns:100}", curAfterRevoke.SplitCheckpoint)
	}

	// Readmit under a new binding -> Sync 3 MUST emit ONLY entry-100 at turn_seq 101!
	authorized = true
	currentAuth.RunID = "run-2"
	currentAuth.AuthFingerprint = strings.Repeat("2", 64)
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("Sync 3 (readmission) failed: %v", err)
	}
	if len(ackedTurns) != 101 {
		t.Fatalf("total acked turns = %d, want 101 (no duplicates!)", len(ackedTurns))
	}
	last := ackedTurns[100]
	if last.TurnSeq != 101 || last.NativeEntryID != "entry-100" || last.ContentText != "subturn-100" {
		t.Fatalf("readmitted turn = %+v, want turn_seq=101 entry-100", last)
	}
	// Confirm SplitCheckpoint cleared once the full line settled.
	curFinal, _, _ := store.Load(ctx, ref.SourceID)
	if curFinal.CommittedOffset != 500 || curFinal.LastTurnSeq != 101 || curFinal.SplitCheckpoint != nil {
		t.Fatalf("final cursor = %+v, want offset=500 LastTurnSeq=101 SplitCheckpoint=nil", curFinal)
	}
}
