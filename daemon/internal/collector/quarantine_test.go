package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

func TestBuildTurnsQuarantinesDeterministicScrubFailureAndAdvancesWatermark(t *testing.T) {
	ref := SourceRef{Kind: "codex", SourceID: "src", NativeSessionID: "native-1"}
	cursor := SourceCursor{SourceID: "src", IncarnationState: IncarnationState{IncarnationSeq: 1}}
	delta := ParseDelta{
		IncarnationSeq: 1,
		NextOffset:     512,
		PrefixSHA256:   strings.Repeat("a", 64),
		TailSHA256:     strings.Repeat("b", 64),
		Turns: []TurnDraft{
			{NativeEntryID: "poison-entry", Role: RoleUser, Content: "poison-secret-body"},
			{NativeEntryID: "ok-entry", Role: RoleUser, Content: "clean-body"},
		},
	}
	scrubber := ScrubberFunc{TextE: func(text string) (string, error) {
		if text == "poison-secret-body" {
			return "", errors.New("deterministic scrub rejection")
		}
		return text, nil
	}}
	turns, marks, state, receipts, err := buildTurnsWithWatermarks(ref, cursor, delta, scrubber)
	if err != nil {
		t.Fatalf("deterministic scrub failure halted the pass: %v", err)
	}
	if len(turns) != 1 || turns[0].ContentText != "clean-body" || turns[0].TurnSeq != 1 {
		t.Fatalf("neighbor turn not emitted cleanly: %+v", turns)
	}
	if len(marks) != 1 {
		t.Fatalf("marks = %d, want 1", len(marks))
	}
	if state.CommittedOffset != 512 || state.PrefixSHA256 != delta.PrefixSHA256 || state.TailSHA256 != delta.TailSHA256 {
		t.Fatalf("watermark did not advance past quarantine: %+v", state)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts = %d, want 1", len(receipts))
	}
	assertPlaintextFreeQuarantine(t, receipts[0])
}

func TestBuildTurnsHaltsOnTransientScrubFailureWithoutState(t *testing.T) {
	ref := SourceRef{Kind: "codex", SourceID: "src", NativeSessionID: "native-1"}
	delta := ParseDelta{
		IncarnationSeq: 1,
		NextOffset:     512,
		Turns:          []TurnDraft{{Role: RoleUser, Content: "body"}},
	}
	scrubber := ScrubberFunc{TextE: func(string) (string, error) {
		return "", fmt.Errorf("%w: registry unavailable", ErrScrubTransient)
	}}
	turns, marks, state, receipts, err := buildTurnsWithWatermarks(ref, SourceCursor{SourceID: "src"}, delta, scrubber)
	if !errors.Is(err, ErrScrubTransient) {
		t.Fatalf("transient scrub failure = %v, want ErrScrubTransient", err)
	}
	if turns != nil || marks != nil || state.CommittedOffset != 0 || receipts != nil {
		t.Fatalf("transient failure produced output: turns=%v marks=%v state=%+v receipts=%v", turns, marks, state, receipts)
	}
}

func TestBuildTurnsQuarantinesDeterministicPayloadFailure(t *testing.T) {
	ref := SourceRef{Kind: "opencode", SourceID: "src", NativeSessionID: "native-1"}
	delta := ParseDelta{
		IncarnationSeq: 1,
		NextOffset:     64,
		Turns: []TurnDraft{{
			NativeEntryID:     "tool-call",
			Role:              RoleToolCall,
			ToolClass:         ToolClassShell,
			StructuredPayload: json.RawMessage(`{"command":"poison"}`),
		}},
	}
	scrubber := ScrubberFunc{PayloadE: func(json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("payload scrub rejection")
	}}
	turns, _, state, receipts, err := buildTurnsWithWatermarks(ref, SourceCursor{SourceID: "src"}, delta, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 0 {
		t.Fatalf("payload failure emitted a turn: %+v", turns)
	}
	if state.CommittedOffset != 64 {
		t.Fatalf("payload quarantine did not advance watermark: %+v", state)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts = %d, want 1", len(receipts))
	}
	assertPlaintextFreeQuarantine(t, receipts[0])
}

func TestEngineQuarantineAdvancesCursorWhileTransientScrubHalts(t *testing.T) {
	refs := SourceRef{Kind: "fake", SourceID: "fake:one", Path: "unused", NativeSessionID: "native-1", ModifiedAt: time.Unix(0, 0).UTC()}
	provider := &fixedProvider{ref: refs, deltaFor: func(cursor SourceCursor) ParseDelta {
		return ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     100,
			Turns:          []TurnDraft{{NativeEntryID: "e1", Role: RoleUser, Content: "poison-body"}},
		}
	}}
	store := NewMemoryCursorStore()
	var receipts []QuarantineRequest
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
			return Authorization{Origin: OriginSymmetryRun, RepositorySlug: "team/repo", RunID: "run-1"}, true, nil
		}),
		Scrubber: ScrubberFunc{TextE: func(text string) (string, error) {
			if text == "poison-body" {
				return "", errors.New("deterministic scrub rejection")
			}
			return text, nil
		}},
		Uploader:     &discardUploader{},
		Cursors:      store,
		OnQuarantine: func(request QuarantineRequest) { receipts = append(receipts, request) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatalf("Sync with deterministic quarantine failed: %v", err)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts = %d, want 1", len(receipts))
	}
	assertPlaintextFreeQuarantine(t, receipts[0])
	cursor, ok, err := store.Load(context.Background(), refs.SourceID)
	if err != nil || !ok {
		t.Fatalf("Load cursor = (%+v, %v, %v)", cursor, ok, err)
	}
	if cursor.CommittedOffset != 100 {
		t.Fatalf("quarantine did not advance cursor: %+v", cursor)
	}

	// Transient scrub failure must halt without advancing the watermark.
	provider.deltaFor = func(SourceCursor) ParseDelta {
		return ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     200,
			Turns:          []TurnDraft{{NativeEntryID: "e2", Role: RoleUser, Content: "transient-body"}},
		}
	}
	engine2, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
			return Authorization{Origin: OriginSymmetryRun, RepositorySlug: "team/repo", RunID: "run-1"}, true, nil
		}),
		Scrubber: ScrubberFunc{TextE: func(string) (string, error) {
			return "", fmt.Errorf("%w: scrub engine down", ErrScrubTransient)
		}},
		Uploader: &discardUploader{},
		Cursors:  store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine2.Sync(context.Background()); !errors.Is(err, ErrScrubTransient) {
		t.Fatalf("transient Sync error = %v, want ErrScrubTransient", err)
	}
	cursor, _, _ = store.Load(context.Background(), refs.SourceID)
	if cursor.CommittedOffset != 100 {
		t.Fatalf("transient scrub failure advanced cursor: %+v", cursor)
	}
}

func TestEngineDoesNotEmitQuarantineReceiptWhenMergeSessionFailsTransiently(t *testing.T) {
	ref := SourceRef{Kind: "fake", SourceID: "fake:transient-meta", Path: "unused", NativeSessionID: "native-1", ModifiedAt: time.Unix(0, 0).UTC()}
	provider := &fixedProvider{ref: ref, deltaFor: func(SourceCursor) ParseDelta {
		return ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     100,
			Session:        &CollectedSession{Title: "transient-title"},
			Turns:          []TurnDraft{{NativeEntryID: "e1", Role: RoleUser, Content: "poison-body"}},
		}
	}}
	store := NewMemoryCursorStore()
	var receipts []QuarantineRequest
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
			return Authorization{Origin: OriginSymmetryRun, RepositorySlug: "team/repo", RunID: "run-1"}, true, nil
		}),
		Scrubber: ScrubberFunc{TextE: func(text string) (string, error) {
			switch text {
			case "poison-body":
				return "", errors.New("deterministic scrub rejection")
			case "transient-title":
				return "", fmt.Errorf("%w: registry down", ErrScrubTransient)
			default:
				return text, nil
			}
		}},
		Uploader:     &discardUploader{},
		Cursors:      store,
		OnQuarantine: func(request QuarantineRequest) { receipts = append(receipts, request) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); !errors.Is(err, ErrScrubTransient) {
		t.Fatalf("Sync error = %v, want ErrScrubTransient", err)
	}
	if len(receipts) != 0 {
		t.Fatalf("transient session-metadata failure emitted premature quarantine receipts: %+v", receipts)
	}
	if _, ok, _ := store.Load(context.Background(), ref.SourceID); ok {
		t.Fatal("transient failure persisted cursor")
	}
}

func TestBuildTurnsHaltsOnTransientNativeSessionIDScrubError(t *testing.T) {
	ref := SourceRef{Kind: "codex", SourceID: "src", NativeSessionID: "native-1"}
	delta := ParseDelta{
		IncarnationSeq: 1,
		NextOffset:     64,
		Turns:          []TurnDraft{{Role: RoleUser, Content: "body"}},
	}
	scrubber := ScrubberFunc{TextE: func(text string) (string, error) {
		if text == "native-1" {
			return "", fmt.Errorf("%w: boundary down", ErrScrubTransient)
		}
		return text, nil
	}}
	_, _, _, _, err := buildTurnsWithWatermarks(ref, SourceCursor{SourceID: "src"}, delta, scrubber)
	if !errors.Is(err, ErrScrubTransient) {
		t.Fatalf("expected ErrScrubTransient for native session id, got %v", err)
	}
}

// assertPlaintextFreeQuarantine proves the receipt is closed-schema valid and
// carries no record content, path, or native entry identity.
func assertPlaintextFreeQuarantine(t *testing.T, request QuarantineRequest) {
	t.Helper()
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"poison", "clean-body", "native-1", "poison-entry"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("quarantine receipt leaked %q: %s", forbidden, encoded)
		}
	}
	validator, err := contracts.Shared()
	if err != nil {
		t.Fatal(err)
	}
	value, err := contracts.DecodeWireValue(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if err := validator.Validate("archive-quarantine-request", value); err != nil {
		t.Fatalf("quarantine receipt violates the closed wire schema: %v", err)
	}
}

type fixedProvider struct {
	ref      SourceRef
	deltaFor func(cursor SourceCursor) ParseDelta
}

func (p *fixedProvider) Kind() string { return p.ref.Kind }

func (p *fixedProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return []SourceRef{p.ref}, nil
}

func (p *fixedProvider) ParseIncremental(_ context.Context, _ SourceRef, cursor SourceCursor, _ *PollBudget) (ParseDelta, error) {
	if p.deltaFor == nil {
		return ParseDelta{}, nil
	}
	return p.deltaFor(cursor), nil
}

type discardUploader struct{}

func (discardUploader) Upload(context.Context, EncodedBatch) error { return nil }

// failingStageStore delegates to the in-memory store but can fail the exact
// durable write that a quarantine receipt must wait for.
type failingStageStore struct {
	*MemoryCursorStore
	failSave        bool
	failStageOutbox bool
}

func (s *failingStageStore) Save(ctx context.Context, cursor SourceCursor, expectedRevision uint64) error {
	if s.failSave {
		return errors.New("injected cursor save failure")
	}
	return s.MemoryCursorStore.Save(ctx, cursor, expectedRevision)
}

func (s *failingStageStore) StageOutbox(ctx context.Context, stage OutboxStage, expectedRevision uint64) error {
	if s.failStageOutbox {
		return errors.New("injected stage outbox failure")
	}
	return s.MemoryCursorStore.StageOutbox(ctx, stage, expectedRevision)
}

// TestEngineQuarantineReceiptsRequireDurablePersistence proves deterministic
// scrub quarantine receipts fire only after the page is durably saved or
// staged: a failed cursor save or outbox stage must suppress them so a retry
// cannot duplicate a receipt for the same page.
func TestEngineQuarantineReceiptsRequireDurablePersistence(t *testing.T) {
	poisonedOnly := ParseDelta{
		IncarnationSeq: 1,
		NextOffset:     100,
		Turns:          []TurnDraft{{NativeEntryID: "e1", Role: RoleUser, Content: "poison-body"}},
	}
	poisonedWithNeighbor := ParseDelta{
		IncarnationSeq: 1,
		NextOffset:     100,
		Turns: []TurnDraft{
			{NativeEntryID: "e1", Role: RoleUser, Content: "clean-body", OccurredAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
			{NativeEntryID: "e2", Role: RoleUser, Content: "poison-body"},
		},
	}
	scrubber := ScrubberFunc{TextE: func(text string) (string, error) {
		if text == "poison-body" {
			return "", errors.New("deterministic scrub rejection")
		}
		return text, nil
	}}
	runSync := func(t *testing.T, store CursorStore, delta ParseDelta) (int, error) {
		t.Helper()
		ref := SourceRef{Kind: "claude_code", SourceID: "fake:durable", Path: "unused", NativeSessionID: "native-1", ModifiedAt: time.Unix(0, 0).UTC()}
		var receipts []QuarantineRequest
		engine, err := NewEngine(EngineOptions{
			Providers:    []Provider{&fixedProvider{ref: ref, deltaFor: func(SourceCursor) ParseDelta { return delta }}},
			Authority:    allowAllAuthority{},
			Scrubber:     scrubber,
			Uploader:     &discardUploader{},
			Cursors:      store,
			OnQuarantine: func(request QuarantineRequest) { receipts = append(receipts, request) },
		})
		if err != nil {
			t.Fatal(err)
		}
		syncErr := engine.Sync(context.Background())
		return len(receipts), syncErr
	}

	t.Run("cursor save failure suppresses receipts", func(t *testing.T) {
		store := &failingStageStore{MemoryCursorStore: NewMemoryCursorStore(), failSave: true}
		receipts, err := runSync(t, store, poisonedOnly)
		if err == nil {
			t.Fatal("Sync ignored the injected cursor save failure")
		}
		if receipts != 0 {
			t.Fatalf("receipts = %d, want 0 before durable persistence", receipts)
		}
	})

	t.Run("stage outbox failure suppresses receipts", func(t *testing.T) {
		store := &failingStageStore{MemoryCursorStore: NewMemoryCursorStore(), failStageOutbox: true}
		receipts, err := runSync(t, store, poisonedWithNeighbor)
		if err == nil {
			t.Fatal("Sync ignored the injected stage outbox failure")
		}
		if receipts != 0 {
			t.Fatalf("receipts = %d, want 0 before durable staging", receipts)
		}
	})

	t.Run("durable save still reports one receipt", func(t *testing.T) {
		receipts, err := runSync(t, NewMemoryCursorStore(), poisonedOnly)
		if err != nil {
			t.Fatalf("Sync failed: %v", err)
		}
		if receipts != 1 {
			t.Fatalf("receipts = %d, want 1", receipts)
		}
	})
}
