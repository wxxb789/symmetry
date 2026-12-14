package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
	var receipts []QuarantineReceipt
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
		OnQuarantine: func(receipt QuarantineReceipt) error { receipts = append(receipts, receipt); return nil },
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
	var receipts []QuarantineReceipt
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
		OnQuarantine: func(receipt QuarantineReceipt) error { receipts = append(receipts, receipt); return nil },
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

// assertPlaintextFreeQuarantine proves the durable receipt carries only opaque
// evidence: no record content, no native entry id, and no fabricated archive
// session UUID pretending to be a resolved Control target.
func assertPlaintextFreeQuarantine(t *testing.T, receipt QuarantineReceipt) {
	t.Helper()
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"poison", "clean-body", "poison-entry", `"session_id"`, "turn_ids"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("quarantine receipt leaked %q: %s", forbidden, encoded)
		}
	}
	if receipt.ReceiptID == "" || receipt.SourceID == "" || receipt.SourceKind == "" || receipt.Reason == "" {
		t.Fatalf("quarantine receipt lacks durable evidence: %+v", receipt)
	}
	if receipt.Reason != QuarantineReasonDeterministicScrubFailure {
		t.Fatalf("quarantine reason = %q, want the closed deterministic code", receipt.Reason)
	}
	if receipt.IncarnationSeq < 1 || receipt.TurnSeq < 1 {
		t.Fatalf("quarantine receipt lacks source coordinates: %+v", receipt)
	}
	if receipt.ContentDigest == "" {
		t.Fatalf("quarantine receipt lacks a content digest: %+v", receipt)
	}
	if duplicate := quarantineReceiptID(receipt); duplicate != receipt.ReceiptID {
		t.Fatalf("receipt id is not a deterministic function of its evidence: %s != %s", duplicate, receipt.ReceiptID)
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

func (s *failingStageStore) Save(ctx context.Context, cursor SourceCursor, expectedRevision uint64, receipts []QuarantineReceipt) error {
	if s.failSave {
		return errors.New("injected cursor save failure")
	}
	return s.MemoryCursorStore.Save(ctx, cursor, expectedRevision, receipts)
}

func (s *failingStageStore) StageOutbox(ctx context.Context, stage OutboxStage, expectedRevision uint64, receipts []QuarantineReceipt) error {
	if s.failStageOutbox {
		return errors.New("injected stage outbox failure")
	}
	return s.MemoryCursorStore.StageOutbox(ctx, stage, expectedRevision, receipts)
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
		var receipts []QuarantineReceipt
		engine, err := NewEngine(EngineOptions{
			Providers:    []Provider{&fixedProvider{ref: ref, deltaFor: func(SourceCursor) ParseDelta { return delta }}},
			Authority:    allowAllAuthority{},
			Scrubber:     scrubber,
			Uploader:     &discardUploader{},
			Cursors:      store,
			OnQuarantine: func(receipt QuarantineReceipt) error { receipts = append(receipts, receipt); return nil },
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

// newQuarantineTestEngine wires one engine whose scrubber deterministically
// rejects the poisoned body used by the durability regressions.
func newQuarantineTestEngine(t *testing.T, provider Provider, store CursorStore, sink func(QuarantineReceipt) error) *Engine {
	t.Helper()
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: allowAllAuthority{},
		Scrubber: ScrubberFunc{TextE: func(text string) (string, error) {
			if text == "poison-body" {
				return "", errors.New("deterministic scrub rejection")
			}
			return text, nil
		}},
		Uploader:     &discardUploader{},
		Cursors:      store,
		OnError:      func(error) {},
		OnQuarantine: sink,
	})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// TestQuarantineReceiptsReplayAfterRestartUntilDeliveredOnce proves the receipt
// is durable in the SAME transaction as the cursor save / outbox stage: a sink
// failure or a daemon exit right after that write loses nothing, the receipt is
// replayed after a restart, and an already delivered receipt is never re-emitted.
func TestQuarantineReceiptsReplayAfterRestartUntilDeliveredOnce(t *testing.T) {
	cases := []struct {
		name  string
		delta ParseDelta
	}{
		{
			name: "cursor save",
			delta: ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     100,
				Turns:          []TurnDraft{{NativeEntryID: "e1", Role: RoleUser, Content: "poison-body"}},
			},
		},
		{
			name: "outbox stage",
			delta: ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     100,
				Turns: []TurnDraft{
					{NativeEntryID: "e1", Role: RoleUser, Content: "clean-body", OccurredAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
					{NativeEntryID: "e2", Role: RoleUser, Content: "poison-body"},
				},
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := context.Background()
			storePath := filepath.Join(t.TempDir(), "collector.db")
			ref := SourceRef{Kind: "claude_code", SourceID: "fake:restart", Path: "unused", NativeSessionID: "native-1", ModifiedAt: time.Unix(0, 0).UTC()}
			delta := testCase.delta
			provider := func() Provider {
				return &fixedProvider{ref: ref, deltaFor: func(SourceCursor) ParseDelta { return delta }}
			}

			store, err := openTestCursorStore(t, storePath)
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			sinkDown := errors.New("quarantine sink unavailable")
			attempts := 0
			first := newQuarantineTestEngine(t, provider(), store, func(QuarantineReceipt) error {
				attempts++
				return sinkDown
			})
			if err := first.Sync(ctx); err != nil {
				t.Fatalf("Sync with a failing quarantine sink: %v", err)
			}
			if attempts != 1 {
				t.Fatalf("sink attempts = %d, want 1", attempts)
			}
			cursor, ok, err := store.Load(ctx, ref.SourceID)
			if err != nil || !ok || cursor.CommittedOffset != delta.NextOffset {
				t.Fatalf("cursor = (%+v, ok=%v, err=%v), want the page durably advanced", cursor, ok, err)
			}
			pending, err := store.ListPendingQuarantineReceipts(ctx)
			if err != nil || len(pending) != 1 {
				t.Fatalf("pending receipts = (%+v, %v), want exactly one undelivered receipt", pending, err)
			}
			undelivered := pending[0]
			if err := store.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}

			store, err = openTestCursorStore(t, storePath)
			if err != nil {
				t.Fatalf("reopen store: %v", err)
			}
			var delivered []QuarantineReceipt
			second := newQuarantineTestEngine(t, provider(), store, func(receipt QuarantineReceipt) error {
				delivered = append(delivered, receipt)
				return nil
			})
			if err := second.UploadPending(ctx); err != nil {
				t.Fatalf("restart replay: %v", err)
			}
			if len(delivered) != 1 || delivered[0].ReceiptID != undelivered.ReceiptID {
				t.Fatalf("replayed receipts = %+v, want exactly the persisted receipt", delivered)
			}
			if remaining, err := store.ListPendingQuarantineReceipts(ctx); err != nil || len(remaining) != 0 {
				t.Fatalf("pending after delivery = (%+v, %v), want none", remaining, err)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}

			store, err = openTestCursorStore(t, storePath)
			if err != nil {
				t.Fatalf("reopen store: %v", err)
			}
			var replayed []QuarantineReceipt
			third := newQuarantineTestEngine(t, provider(), store, func(receipt QuarantineReceipt) error {
				replayed = append(replayed, receipt)
				return nil
			})
			if err := third.UploadPending(ctx); err != nil {
				t.Fatalf("post-delivery restart: %v", err)
			}
			if len(replayed) != 0 {
				t.Fatalf("delivered receipt re-emitted after restart: %+v", replayed)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}
		})
	}
}

// TestQuarantineReceiptNamesNativeSourceWithoutFabricatingArchiveTarget proves a
// quarantined draft yields opaque native-source evidence — never a fabricated
// archive session UUID pretending to be a resolved Control target, and never the
// raw native session id.
func TestQuarantineReceiptNamesNativeSourceWithoutFabricatingArchiveTarget(t *testing.T) {
	ref := SourceRef{Kind: "codex", SourceID: "opaque-source-1", NativeSessionID: "native-secret-1"}
	delta := ParseDelta{
		IncarnationSeq: 2,
		NextOffset:     64,
		Turns: []TurnDraft{{
			NativeEntryID:      "secret-entry",
			Role:               RoleUser,
			Content:            "poison-body",
			SourceOffsetEnd:    64,
			SourceRecordDigest: strings.Repeat("d", 64),
		}},
	}
	scrubber := ScrubberFunc{TextE: func(text string) (string, error) {
		if text == "poison-body" {
			return "", errors.New("deterministic scrub rejection")
		}
		if strings.Contains(text, "native-secret-1") {
			return "[redacted]", nil
		}
		return text, nil
	}}
	cursor := SourceCursor{SourceID: ref.SourceID, IncarnationState: IncarnationState{IncarnationSeq: 2}}
	_, _, _, receipts, err := buildTurnsWithWatermarks(ref, cursor, delta, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts = %d, want 1", len(receipts))
	}
	receipt := receipts[0]
	assertPlaintextFreeQuarantine(t, receipt)
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"native-secret-1", "secret-entry", `"session_id"`, `"turns"`, `"turn_ids"`, `"project_id"`} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("receipt fabricated or leaked %q: %s", forbidden, encoded)
		}
	}
	if receipt.SourceID != ref.SourceID || receipt.SourceKind != "codex" {
		t.Fatalf("receipt does not name the native source: %+v", receipt)
	}
	if receipt.IncarnationSeq != 2 || receipt.TurnSeq != 1 || receipt.RecordOffsetEnd != 64 || receipt.RecordDigest == "" {
		t.Fatalf("receipt does not carry the exact source coordinates: %+v", receipt)
	}
}

// TestQuarantineReceiptsDeliverOnceUnderConcurrentPasses proves the decoupled
// discovery and upload loops cannot both hand the same durable receipt to
// OnQuarantine: delivery is serialized by quarantineMu and always re-read from
// the cursor store inside that lock, so each ReceiptID reaches a slow sink
// exactly once.
func TestQuarantineReceiptsDeliverOnceUnderConcurrentPasses(t *testing.T) {
	ctx := context.Background()
	ref := SourceRef{Kind: "claude_code", SourceID: "fake:concurrent", Path: "unused", NativeSessionID: "native-1", ModifiedAt: time.Unix(0, 0).UTC()}
	const poisonedTurns = 4
	delta := ParseDelta{IncarnationSeq: 1, NextOffset: 100}
	for i := range poisonedTurns {
		delta.Turns = append(delta.Turns, TurnDraft{
			NativeEntryID:   fmt.Sprintf("e%d", i),
			Role:            RoleUser,
			Content:         "poison-body",
			SourceOffsetEnd: int64(i + 1),
		})
	}
	provider := &fixedProvider{ref: ref, deltaFor: func(SourceCursor) ParseDelta { return delta }}
	store := NewMemoryCursorStore()

	// Persist the receipts in the same transaction as the cursor advance while
	// every sink attempt fails, leaving all rows durably pending.
	sinkDown := errors.New("quarantine sink unavailable")
	seeded := newQuarantineTestEngine(t, provider, store, func(QuarantineReceipt) error { return sinkDown })
	if err := seeded.DiscoverAndStage(ctx); err != nil {
		t.Fatalf("seeding discovery: %v", err)
	}
	pending, err := store.ListPendingQuarantineReceipts(ctx)
	if err != nil || len(pending) != poisonedTurns {
		t.Fatalf("pending receipts = (%d, %v), want %d durable rows", len(pending), err, poisonedTurns)
	}

	// Both passes replay the same durable rows concurrently through a slow sink
	// that records received ReceiptIDs and sink call concurrency.
	var (
		sinkMu      sync.Mutex
		deliveries  = make(map[string]int, poisonedTurns)
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)
	slowSink := func(receipt QuarantineReceipt) error {
		active := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			observed := maxInFlight.Load()
			if active <= observed || maxInFlight.CompareAndSwap(observed, active) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		sinkMu.Lock()
		deliveries[receipt.ReceiptID]++
		sinkMu.Unlock()
		return nil
	}
	engine := newQuarantineTestEngine(t, provider, store, slowSink)

	start := make(chan struct{})
	passErrors := make(chan error, 2)
	var passes sync.WaitGroup
	passes.Add(2)
	go func() {
		defer passes.Done()
		<-start
		passErrors <- engine.DiscoverAndStage(ctx)
	}()
	go func() {
		defer passes.Done()
		<-start
		passErrors <- engine.UploadPending(ctx)
	}()
	close(start)
	passes.Wait()
	close(passErrors)
	for passErr := range passErrors {
		if passErr != nil {
			t.Fatalf("concurrent pass failed: %v", passErr)
		}
	}

	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("OnQuarantine calls in flight = %d, want serialized delivery", got)
	}
	sinkMu.Lock()
	defer sinkMu.Unlock()
	if len(deliveries) != poisonedTurns {
		t.Fatalf("delivered %d distinct receipts, want %d", len(deliveries), poisonedTurns)
	}
	for _, receipt := range pending {
		if got := deliveries[receipt.ReceiptID]; got != 1 {
			t.Fatalf("receipt %s delivered %d times, want exactly once", receipt.ReceiptID, got)
		}
	}
	if remaining, err := store.ListPendingQuarantineReceipts(ctx); err != nil || len(remaining) != 0 {
		t.Fatalf("pending after delivery = (%+v, %v), want none", remaining, err)
	}
}
