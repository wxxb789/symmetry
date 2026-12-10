package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// P1-2: Relative or uncanonicalizable $HOME (e.g. "." when process CWD is the
// enrolled checkout) MUST resolve accurately or fail closed — NEVER fall
// through as "not home" and admit!
func TestR3RelativeHomeProof(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	repoDir := filepath.Join(base, "enrolled-repo")
	initTestGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Baseline admission succeeds when $HOME is a normal unrelated directory.
	ref := SourceRef{Kind: "claude", SourceID: "claude:r3-rel-home", NativeSessionID: "s-r3-home", CWD: repoDir}
	admitted, ok, err := auth.Authorize(ctx, ref)
	if err != nil || !ok {
		t.Fatalf("baseline admission failed: ok=%v err=%v", ok, err)
	}
	stageRef := OutboxAuthRef{
		Kind:             "claude",
		NativeSessionID:  "s-r3-home",
		AuthFingerprint:  admitted.AuthFingerprint,
		EnrollmentDigest: admitted.EnrollmentDigest,
		Binding:          admitted.binding(),
	}

	// Chdir into the enrolled checkout and return "." from UserHomeDir.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	origHome := userHomeDirFn
	t.Cleanup(func() { userHomeDirFn = origHome })
	userHomeDirFn = func() (string, error) { return ".", nil }

	if _, ok, err := auth.Authorize(ctx, ref); ok || err != nil {
		t.Fatalf("Authorize with home='.' at CWD=enrolled repo = (ok=%v, err=%v), want (false, nil) excluded as $HOME", ok, err)
	}
	cold, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	verdict, verr := cold.VerifyUnpinnedRediscovery(ctx, ref, stageRef)
	if verr != nil || verdict != OutboxAuthRevoked {
		t.Fatalf("cold rediscovery with home='.' = (%v, %v), want (OutboxAuthRevoked, nil)", verdict, verr)
	}

	// An ambiguous home path (e.g. NUL byte) MUST fail closed as unavailable proof
	// in both live admission and cold rediscovery.
	userHomeDirFn = func() (string, error) { return "/tmp/bad\x00home", nil }
	if _, ok, err := auth.Authorize(ctx, ref); ok || err == nil {
		t.Fatalf("Authorize with ambiguous home = (ok=%v, err=%v), want (false, non-nil err)", ok, err)
	}
	verdict, verr = cold.VerifyUnpinnedRediscovery(ctx, ref, stageRef)
	if verdict != OutboxAuthProofMissing || verr == nil {
		t.Fatalf("cold rediscovery with ambiguous home = (%v, %v), want (OutboxAuthProofMissing, non-nil err)", verdict, verr)
	}
}

// P1-3 (part 2): A truly isolated oversized single-line record that fans out
// across multiple upload chunks (>100 turns) MUST retire cleanly even when
// chunk 0 (before the last chunk) receives a terminal upload rejection,
// advancing past its exact end offset so the successor emits cleanly.
func TestR3IsolatedSplitOversizedTerminalRejectChunk0Retires(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCursorStore()
	var reported []error
	ref := SourceRef{Kind: "claude", SourceID: "claude:r3-split-over", NativeSessionID: "s-r3-split-over"}

	makeOversizedDrafts := func() []TurnDraft {
		drafts := make([]TurnDraft, 105)
		for i := range drafts {
			drafts[i] = TurnDraft{
				NativeEntryID:      fmt.Sprintf("over-%03d", i),
				Role:               RoleAssistant,
				Content:            fmt.Sprintf("oversized-subturn-%03d", i),
				SourceOffsetEnd:    70_000_000,
				SourcePrefixSHA256: strings.Repeat("a", 64),
				SourceTailSHA256:   strings.Repeat("b", 64),
			}
		}
		return drafts
	}

	provider := &stubProvider{
		ref: ref,
		parse: func(_ context.Context, _ SourceRef, cur SourceCursor) (ParseDelta, error) {
			switch cur.CommittedOffset {
			case 0:
				return ParseDelta{
					IncarnationSeq:           1,
					Turns:                    makeOversizedDrafts(),
					NextOffset:               70_000_000,
					PrefixSHA256:             strings.Repeat("a", 64),
					TailSHA256:               strings.Repeat("b", 64),
					More:                     true,
					OversizedSingleLine:      true,
					OversizedRecordOffsetEnd: 70_000_000,
					LocalBudgetStopped:       true,
				}, nil
			case 70_000_000:
				return ParseDelta{
					IncarnationSeq: 1,
					Turns: []TurnDraft{{
						NativeEntryID:      "succ-1",
						Role:               RoleUser,
						Content:            "successor-after-split-oversized",
						SourceOffsetEnd:    70_000_120,
						SourcePrefixSHA256: strings.Repeat("c", 64),
						SourceTailSHA256:   strings.Repeat("d", 64),
					}},
					NextOffset:   70_000_120,
					PrefixSHA256: strings.Repeat("c", 64),
					TailSHA256:   strings.Repeat("d", 64),
				}, nil
			default:
				return ParseDelta{IncarnationSeq: 1, NextOffset: cur.CommittedOffset, PrefixSHA256: cur.PrefixSHA256, TailSHA256: cur.TailSHA256}, nil
			}
		},
	}

	var uploaded []EncodedBatch
	attempts := 0
	uploader := uploaderFunc(func(_ context.Context, b EncodedBatch) error {
		attempts++
		if attempts == 1 {
			// Terminal rejection on chunk 0 (of 2 chunks: 100 + 5 turns).
			return &PermanentRejectError{Reason: "HTTP 422 rejected chunk 0 of isolated oversized record"}
		}
		uploaded = append(uploaded, b)
		return nil
	})

	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: testAuthority(ref),
		Scrubber:  ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
		OnError:   func(err error) { reported = append(reported, err) },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: chunk 0 terminally rejected -> entire isolated oversized record
	// MUST retire cleanly and advance to offset 70_000_000 with LastTurnSeq=0.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("poll 1 failed on chunk 0 terminal reject of isolated oversized record: %v", err)
	}
	if len(reported) != 1 || !IsTerminalReject(reported[0]) {
		t.Fatalf("expected 1 terminal reject report, got %#v", reported)
	}
	if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
		t.Fatal("outbox stage left wedged after chunk 0 terminal reject of isolated oversized record")
	}
	cur1, ok, _ := store.Load(ctx, ref.SourceID)
	if !ok || cur1.CommittedOffset != 70_000_000 || cur1.LastTurnSeq != 0 {
		t.Fatalf("cursor after chunk 0 retire = %+v, want offset=70000000 LastTurnSeq=0", cur1)
	}

	// Poll 2: successor emits cleanly at turn_seq=1.
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("poll 2 failed: %v", err)
	}
	if len(uploaded) != 1 {
		t.Fatalf("expected 1 uploaded successor batch, got %d", len(uploaded))
	}
	dec, err := DecodeBoundedIngestBatch(bytes.NewReader(uploaded[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(dec.Turns) != 1 || dec.Turns[0].ContentText != "successor-after-split-oversized" || dec.Turns[0].TurnSeq != 1 {
		t.Fatalf("successor batch = %+v", dec.Turns)
	}
}

// P1-3 (encode error with non-oversized deferred turn): an encode error on a
// delta containing an older deferred fallback draft MUST NOT retire or advance
// past the oversized line!
func TestR3EncodeErrorDoesNotRetireDeferredDraftOnOversizedScan(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCursorStore()
	ref := SourceRef{Kind: "codex", SourceID: "codex:r3-enc-defer", NativeSessionID: "s-r3-enc-defer"}
	provider := &stubProvider{
		ref: ref,
		parse: func(_ context.Context, _ SourceRef, cur SourceCursor) (ParseDelta, error) {
			return ParseDelta{
				IncarnationSeq: 1,
				Turns: []TurnDraft{{
					Role:               RoleAssistant,
					Content:            "older-deferred",
					SourceOffsetEnd:    51_442,
					SourcePrefixSHA256: strings.Repeat("a", 64),
					SourceTailSHA256:   strings.Repeat("b", 64),
					DeferredCheckpoint: true,
				}},
				NextOffset:               67_160_371,
				PrefixSHA256:             strings.Repeat("c", 64),
				TailSHA256:               strings.Repeat("d", 64),
				OversizedSingleLine:      true,
				OversizedRecordOffsetEnd: 67_160_371,
				LocalBudgetStopped:       true,
			}, nil
		},
	}
	// Trigger an encode error by using an invalid InstanceID.
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: testAuthority(ref),
		Scrubber:  ScrubberFunc{},
		Uploader:  uploaderFunc(func(context.Context, EncodedBatch) error { return nil }),
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Force validateBatchSource inside encode to fail (e.g. non-UUID instanceID
	// mutated after construction, or safe-integer overflow on LastTurnSeq).
	if err := store.Save(ctx, SourceCursor{
		SourceID: ref.SourceID,
		IncarnationState: IncarnationState{
			IncarnationSeq:  1,
			CommittedOffset: 0,
			LastTurnSeq:     MaxPGInt32,
		},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected Sync to fail on encode error for deferred draft instead of retiring")
	}
	if cur, ok, _ := store.Load(ctx, ref.SourceID); ok && cur.CommittedOffset != 0 {
		t.Fatalf("cursor advanced to %d on deferred encode error, want 0", cur.CommittedOffset)
	}
}

// P3: Optional seed coordinates explicitly set to 0 MUST be rejected by
// DecodeBoundedArchiveIngestRequest and ValidateArchiveIngestRequest, matching
// contracts/v2/archive-ingest-request.schema.json (minimum: 1).
func TestR3ExplicitSeedZero(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "contracts", "v2", "archive-ingest-request.schema.json")
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("archive-ingest-request.schema.json", bytes.NewReader(schemaBytes)); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("archive-ingest-request.schema.json")
	if err != nil {
		t.Fatal(err)
	}

	validHash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name  string
		field string
	}{
		{name: "seeded_from_incarnation_seq_zero", field: `"seeded_from_incarnation_seq":0`},
		{name: "seeded_up_to_turn_seq_zero", field: `"seeded_up_to_turn_seq":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{
				"schema_version": %q,
				"batch_id": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
				"instance_id": "11111111-2222-3333-4444-555555555555",
				"sessions": [{
					"native_session_id": "sess-seed-zero",
					"harness_kind": "claude",
					"origin": "symmetry_run",
					"started_at": "2026-06-15T00:00:00Z",
					"last_activity_at": "2026-06-15T00:00:00Z",
					"seeded_from_session_id": "src-0",
					%s,
					"turns": [{
						"incarnation_seq": 1,
						"turn_seq": 1,
						"role": "user",
						"content_text": "hello",
						"content_sha256": %q
					}]
				}]
			}`, ArchiveIngestSchemaVersion, tc.field, validHash)

			comp, err := compressPayload([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(comp)); err == nil || !errors.Is(err, ErrInvalidBatch) {
				t.Fatalf("DecodeBoundedArchiveIngestRequest accepted explicit zero (%s): err=%v", tc.field, err)
			}
			// Confirm Draft 7 schema rejects the same payload.
			var doc any
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(doc); err == nil {
				t.Fatalf("expected Draft 7 schema to reject %s", tc.field)
			}
		})
	}

	// Omitted optional seed coordinates MUST still decode and validate cleanly.
	src := BatchSource{
		InstanceID:      "11111111-2222-3333-4444-555555555555",
		HarnessKind:     "claude",
		NativeSessionID: "sess-no-seed",
		Origin:          OriginSymmetryRun,
		StartedAt:       time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
	}
	batches, err := EncodeIngestBatch(src, 1, []CollectedTurn{{
		SessionID:      "sess-no-seed",
		IncarnationSeq: 1,
		TurnSeq:        1,
		Role:           RoleUser,
		ContentText:    "ok",
		ContentSHA256:  validHash,
	}})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(batches[0].Payload))
	if err != nil {
		t.Fatalf("omitted optional seed coords rejected: %v", err)
	}
	if dec.Sessions[0].SeededFromIncarnationSeq != nil || dec.Sessions[0].SeededUpToTurnSeq != nil {
		t.Fatalf("expected nil optional seed pointers, got %+v", dec.Sessions[0])
	}
}
