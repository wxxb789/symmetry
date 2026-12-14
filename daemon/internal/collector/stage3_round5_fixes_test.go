package collector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

// P1-2: Restore lower-bound rejection `gotTurn.IncarnationSeq < expTurn.incarnationSeq`
// alongside exact `(harness_kind, native_session_id, source_incarnation_seq, turn_seq)`
// verification. A 1-turn batch with source tuple `(2, 1)` MUST be rejected when
// Control returns the exact source tuple `(2, 1)` with an impossible Control
// `incarnation_seq = 1`.
func TestHTTPUploaderRejectsImpossibleControlIncarnationLowerBound(t *testing.T) {
	const batchID = "11111111-1111-4111-8111-111111111111"
	reqBody := []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"` + batchID + `","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"harness_kind":"claude_code","native_session_id":"sess-lb","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":2,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`)

	impossibleAck := []byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"` + batchID + `","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000010","harness_kind":"claude_code","native_session_id":"sess-lb","incarnation_seq":1,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000010","source_incarnation_seq":2,"incarnation_seq":1,"turn_seq":1,"replayed":false}]}]}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(impossibleAck)
	}))
	defer server.Close()

	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatal(err)
	}
	batch := encodedTestBatch(t, reqBody)
	batch.TurnCount = 1
	err = uploader.Upload(context.Background(), batch)
	if err == nil || !strings.Contains(err.Error(), "below sent") {
		t.Fatalf("expected lower-bound rejection for source=(2,1) control=1, got %v", err)
	}
}

// P2-1: Durable per-stage `in_flight_batch` marker persisted BEFORE Upload
// prevents restart/recovery from discarding a revoked stage whose prior upload
// outcome was unresolved (e.g., process died after Control accepted but before
// local ACK write), and does NOT re-upload revoked content.
func TestEnginePreservesUnresolvedInFlightStageAfterCrashAndRevocation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "collector.db")

	store1, err := openTestCursorStore(t, dbPath)
	if err != nil {
		t.Fatalf("openTestCursorStore(t, 1): %v", err)
	}

	const sourceID = "src-p2-1-crash"
	const batchID = "33333333-3333-4333-8333-333333333331"
	stage := OutboxStage{
		SourceID: sourceID,
		StageID:  "stage-p2-1-inflight",
		Auth: OutboxAuthRef{
			Kind:            "claude_code",
			NativeSessionID: "sess-p2-1",
			AuthFingerprint: "fp-original",
			Binding:         Binding{Origin: OriginLocalAdhoc, RepositorySlug: "org/repo-a"},
		},
		BaseCursor: SourceCursor{SourceID: sourceID},
		Cursor:     testCursor(sourceID, 128, 1),
		Batches: []EncodedBatch{{
			BatchID:           batchID,
			IncarnationSeq:    1,
			TurnCount:         1,
			FirstTurnSeq:      1,
			LastTurnSeq:       1,
			DecompressedBytes: 32,
			CompressedBytes:   16,
			Payload:           []byte("payload"),
		}},
	}
	if err := store1.StageOutbox(ctx, stage, 0, nil); err != nil {
		_ = store1.Close()
		t.Fatalf("StageOutbox: %v", err)
	}

	// Simulate uploader receiving batch and crashing/returning transient ambiguity
	// AFTER Control may have accepted it (so in_flight_batch stays persisted).
	var uploadCalls atomic.Int32
	ambiguousUploader := UploaderFunc(func(_ context.Context, _ EncodedBatch) error {
		uploadCalls.Add(1)
		return context.DeadlineExceeded
	})

	allowAuth := &stubVerdictAuthority{verdict: OutboxAuthAllowed}
	eng1, err := NewEngine(EngineOptions{
		InstanceID: "11111111-1111-4111-8111-111111111111",
		Providers:  []Provider{stubNoopProvider{}},
		Authority:  allowAuth,
		Scrubber:   noopScrubber{},
		Cursors:    store1,
		Uploader:   ambiguousUploader,
	})
	if err != nil {
		_ = store1.Close()
		t.Fatalf("NewEngine(1): %v", err)
	}
	_ = eng1.UploadPending(ctx)

	// Verify in_flight_batch was durably written BEFORE Upload and survived ambiguous failure.
	afterCrash, pending, err := store1.LoadOutbox(ctx, sourceID)
	if err != nil || !pending || afterCrash.InFlightBatch == nil || afterCrash.InFlightBatch.BatchID != batchID {
		_ = store1.Close()
		t.Fatalf("expected persisted in_flight_batch=%s, pending=%v stage=%+v err=%v", batchID, pending, afterCrash, err)
	}
	if err := store1.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}

	// Simulate process restart: reopen SQLite store with provenance now REVOKED!
	store2, err := openTestCursorStore(t, dbPath)
	if err != nil {
		t.Fatalf("openTestCursorStore(t, 2): %v", err)
	}
	defer store2.Close()

	var reuploadCalls atomic.Int32
	neverUpload := UploaderFunc(func(_ context.Context, _ EncodedBatch) error {
		reuploadCalls.Add(1)
		return nil
	})
	revokedAuth := &stubVerdictAuthority{verdict: OutboxAuthRevoked}
	eng2, err := NewEngine(EngineOptions{
		InstanceID: "11111111-1111-4111-8111-111111111111",
		Providers:  []Provider{stubNoopProvider{}},
		Authority:  revokedAuth,
		Scrubber:   noopScrubber{},
		Cursors:    store2,
		Uploader:   neverUpload,
	})
	if err != nil {
		t.Fatalf("NewEngine(2): %v", err)
	}

	if err := eng2.UploadPending(ctx); err != nil {
		t.Fatalf("UploadPending after restart/revocation: %v", err)
	}
	if reuploadCalls.Load() != 0 {
		t.Fatalf("must NOT re-upload revoked content, got %d upload calls", reuploadCalls.Load())
	}

	// Stage MUST NOT be discarded; it MUST remain preserved and quarantined as unresolved.
	preserved, stillPending, err := store2.LoadOutbox(ctx, sourceID)
	if err != nil || !stillPending {
		t.Fatalf("unresolved in-flight stage MUST NOT be discarded on revocation: pending=%v err=%v", stillPending, err)
	}
	if preserved.InFlightBatch == nil || preserved.InFlightBatch.BatchID != batchID {
		t.Fatalf("in_flight_batch marker lost: %+v", preserved.InFlightBatch)
	}
	if preserved.Blocked == nil || preserved.Blocked.Kind != "unresolved_in_flight_revoked" {
		t.Fatalf("expected unresolved_in_flight_revoked block, got %+v", preserved.Blocked)
	}
}

type UploaderFunc func(ctx context.Context, batch EncodedBatch) error

func (f UploaderFunc) Upload(ctx context.Context, batch EncodedBatch) error { return f(ctx, batch) }

type stubNoopProvider struct{}

func (stubNoopProvider) Kind() string { return "claude_code" }
func (stubNoopProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return nil, nil
}
func (stubNoopProvider) ParseIncremental(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
	return ParseDelta{}, nil
}

type stubVerdictAuthority struct {
	verdict OutboxAuthVerdict
}

func (s *stubVerdictAuthority) Authorize(_ context.Context, _ SourceRef) (Authorization, bool, error) {
	return Authorization{}, s.verdict == OutboxAuthAllowed, nil
}

func (s *stubVerdictAuthority) VerifyOutbox(_ context.Context, _ OutboxAuthRef) (OutboxAuthVerdict, error) {
	return s.verdict, nil
}

// faultInjectingSettleStore wraps SQLiteCursorStore and forces SettleOutbox to
// fail after Upload succeeds so we verify in_flight_batch remains durably
// persisted on disk (no pre-settlement clearInFlightMarker gap!).
type faultInjectingSettleStore struct {
	*SQLiteCursorStore
	failSettle atomic.Bool
}

func (s *faultInjectingSettleStore) SettleOutbox(ctx context.Context, stage OutboxStage) error {
	if s.failSettle.Load() {
		return errors.New("injected sqlite settle failure")
	}
	return s.SQLiteCursorStore.SettleOutbox(ctx, stage)
}

// P2-1 (Round 6): SettleOutbox fails AFTER Upload succeeds -> in_flight_batch
// MUST remain set on disk (cleared ONLY atomically inside AdvanceOutbox /
// SettleOutbox) AND reopening with revoked provenance MUST NOT discard the stage.
// Also verify a retry returning HTTP 500 or 401 does NOT clear a prior
// unresolved in_flight_batch marker.
func TestEngineSettleFailurePreservesInFlightMarkerAndBlocksRevokedDiscard(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "collector-settle-fault.db")

	rawStore1, err := openTestCursorStore(t, dbPath)
	if err != nil {
		t.Fatalf("openTestCursorStore(t, 1): %v", err)
	}
	faultStore := &faultInjectingSettleStore{SQLiteCursorStore: rawStore1}
	faultStore.failSettle.Store(true)

	const sourceID = "src-p2-1-settle-fault"
	const batchID = "44444444-4444-4444-8444-444444444441"
	stage := OutboxStage{
		SourceID: sourceID,
		StageID:  "stage-p2-1-settle-fault",
		Auth: OutboxAuthRef{
			Kind:            "claude_code",
			NativeSessionID: "sess-p2-1-sf",
			AuthFingerprint: "fp-orig",
			Binding:         Binding{Origin: OriginLocalAdhoc, RepositorySlug: "org/repo-a"},
		},
		BaseCursor: SourceCursor{SourceID: sourceID},
		Cursor:     testCursor(sourceID, 128, 1),
		Batches: []EncodedBatch{{
			BatchID:           batchID,
			IncarnationSeq:    1,
			TurnCount:         1,
			FirstTurnSeq:      1,
			LastTurnSeq:       1,
			DecompressedBytes: 32,
			CompressedBytes:   16,
			Payload:           []byte("payload"),
		}},
	}
	if err := rawStore1.StageOutbox(ctx, stage, 0, nil); err != nil {
		_ = rawStore1.Close()
		t.Fatalf("StageOutbox: %v", err)
	}

	allowAuth := &stubVerdictAuthority{verdict: OutboxAuthAllowed}
	eng1, err := NewEngine(EngineOptions{
		InstanceID: "11111111-1111-4111-8111-111111111111",
		Providers:  []Provider{stubNoopProvider{}},
		Authority:  allowAuth,
		Scrubber:   noopScrubber{},
		Cursors:    faultStore,
		Uploader:   UploaderFunc(func(_ context.Context, _ EncodedBatch) error { return nil }),
	})
	if err != nil {
		_ = rawStore1.Close()
		t.Fatalf("NewEngine(1): %v", err)
	}

	if err := eng1.UploadPending(ctx); err == nil || !strings.Contains(err.Error(), "injected sqlite settle failure") {
		_ = rawStore1.Close()
		t.Fatalf("expected injected settle error, got %v", err)
	}

	// Immediately after failed SettleOutbox, in_flight_batch MUST still be set on disk!
	afterFail, pending, err := rawStore1.LoadOutbox(ctx, sourceID)
	if err != nil || !pending || afterFail.InFlightBatch == nil || afterFail.InFlightBatch.BatchID != batchID {
		_ = rawStore1.Close()
		t.Fatalf("expected persisted in_flight_batch=%s after SettleOutbox failure, pending=%v stage=%+v err=%v", batchID, pending, afterFail, err)
	}

	// A retry that hits HTTP 503 or 401 MUST NOT clear the prior ambiguous in_flight_batch!
	for _, retryErr := range []error{
		&control.ProtocolError{Status: http.StatusServiceUnavailable, Code: "unavailable"},
		errors.Join(ErrUploadUnauthorized, &control.ProtocolError{Status: http.StatusUnauthorized, Code: "unauthorized"}),
	} {
		retryEng, err := NewEngine(EngineOptions{
			InstanceID: "11111111-1111-4111-8111-111111111111",
			Providers:  []Provider{stubNoopProvider{}},
			Authority:  allowAuth,
			Scrubber:   noopScrubber{},
			Cursors:    rawStore1,
			Uploader:   UploaderFunc(func(_ context.Context, _ EncodedBatch) error { return retryErr }),
		})
		if err != nil {
			_ = rawStore1.Close()
			t.Fatalf("NewEngine(retry): %v", err)
		}
		_ = retryEng.UploadPending(ctx)
		stillMarked, ok, err := rawStore1.LoadOutbox(ctx, sourceID)
		if err != nil || !ok || stillMarked.InFlightBatch == nil || stillMarked.InFlightBatch.BatchID != batchID {
			_ = rawStore1.Close()
			t.Fatalf("retry err %v cleared prior in_flight_batch: ok=%v stage=%+v err=%v", retryErr, ok, stillMarked, err)
		}
		// Clear any auth block so the next check tests revocation cleanly.
		_ = rawStore1.ClearOutboxBlock(ctx, sourceID, stage.StageID)
	}

	if err := rawStore1.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}

	// Reopen DB with provenance REVOKED -> stage MUST NOT be discarded and MUST NOT re-upload!
	store2, err := openTestCursorStore(t, dbPath)
	if err != nil {
		t.Fatalf("openTestCursorStore(t, 2): %v", err)
	}
	defer store2.Close()

	var reuploadCalls atomic.Int32
	eng2, err := NewEngine(EngineOptions{
		InstanceID: "11111111-1111-4111-8111-111111111111",
		Providers:  []Provider{stubNoopProvider{}},
		Authority:  &stubVerdictAuthority{verdict: OutboxAuthRevoked},
		Scrubber:   noopScrubber{},
		Cursors:    store2,
		Uploader: UploaderFunc(func(_ context.Context, _ EncodedBatch) error {
			reuploadCalls.Add(1)
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("NewEngine(2): %v", err)
	}
	if err := eng2.UploadPending(ctx); err != nil {
		t.Fatalf("UploadPending(revoked): %v", err)
	}
	if reuploadCalls.Load() != 0 {
		t.Fatalf("must NOT re-upload revoked stage, got %d calls", reuploadCalls.Load())
	}
	preserved, stillPending, err := store2.LoadOutbox(ctx, sourceID)
	if err != nil || !stillPending {
		t.Fatalf("stage with failed SettleOutbox MUST NOT be discarded on revocation: pending=%v err=%v", stillPending, err)
	}
	if preserved.InFlightBatch == nil || preserved.InFlightBatch.BatchID != batchID {
		t.Fatalf("in_flight_batch lost after reopen: %+v", preserved.InFlightBatch)
	}
	if preserved.Blocked == nil || preserved.Blocked.Kind != "unresolved_in_flight_revoked" {
		t.Fatalf("expected unresolved_in_flight_revoked block, got %+v", preserved.Blocked)
	}
}

// P2-1 (Round 7): Two-attempt fault canary on an isolated oversized single-line
// stage. Attempt 1 returns ErrUploadOutcomeUncertain (persisting in_flight_batch);
// attempt 2 returns a wrapped HTTP 413 PermanentRejectError. The engine MUST NOT
// call DiscardOutbox on a retry with a prior unresolved marker — the stage and
// its in_flight_batch marker MUST remain preserved/blocked on disk.
func TestEnginePreservesUnresolvedOversizedStageOnTerminalRetry(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "collector-oversized-retry.db")

	store, err := openTestCursorStore(t, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteCursorStore: %v", err)
	}
	defer store.Close()

	const sourceID = "src-p2-1-oversized-413"
	const batchID = "55555555-5555-4555-8555-555555555551"
	stage := OutboxStage{
		SourceID:            sourceID,
		StageID:             "stage-p2-1-oversized-413",
		OversizedSingleLine: true,
		Auth: OutboxAuthRef{
			Kind:            "claude_code",
			NativeSessionID: "sess-p2-1-oversized",
			AuthFingerprint: "fp-oversized",
			Binding:         Binding{Origin: OriginLocalAdhoc, RepositorySlug: "org/repo-a"},
		},
		BaseCursor: SourceCursor{SourceID: sourceID},
		Cursor:     testCursor(sourceID, 256, 1),
		Batches: []EncodedBatch{{
			BatchID:           batchID,
			IncarnationSeq:    1,
			TurnCount:         1,
			FirstTurnSeq:      1,
			LastTurnSeq:       1,
			DecompressedBytes: 64,
			CompressedBytes:   32,
			Payload:           []byte("oversized-payload"),
		}},
		BatchWatermarks: []BatchWatermark{{
			OversizedIsolated: true,
		}},
	}
	if err := store.StageOutbox(ctx, stage, 0, nil); err != nil {
		t.Fatalf("StageOutbox: %v", err)
	}

	var attempt atomic.Int32
	uploader := UploaderFunc(func(_ context.Context, _ EncodedBatch) error {
		switch attempt.Add(1) {
		case 1:
			return ErrUploadOutcomeUncertain
		default:
			return &PermanentRejectError{
				Reason: "control rejected archive batch",
				Err:    &control.ProtocolError{Status: http.StatusRequestEntityTooLarge, Code: "compressed_body_too_large"},
			}
		}
	})

	eng, err := NewEngine(EngineOptions{
		InstanceID: "11111111-1111-4111-8111-111111111111",
		Providers:  []Provider{stubNoopProvider{}},
		Authority:  &stubVerdictAuthority{verdict: OutboxAuthAllowed},
		Scrubber:   noopScrubber{},
		Cursors:    store,
		Uploader:   uploader,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Attempt 1: uncertain outcome persists in_flight_batch.
	if err := eng.UploadPending(ctx); err == nil {
		t.Fatalf("attempt 1: expected error, got nil")
	}
	afterAttempt1, pending1, err := store.LoadOutbox(ctx, sourceID)
	if err != nil || !pending1 || afterAttempt1.InFlightBatch == nil || afterAttempt1.InFlightBatch.BatchID != batchID {
		t.Fatalf("attempt 1: expected persisted in_flight_batch=%s, pending=%v stage=%+v err=%v", batchID, pending1, afterAttempt1, err)
	}

	// Attempt 2: wrapped HTTP 413 PermanentRejectError MUST NOT discard the unresolved stage!
	if err := eng.UploadPending(ctx); err == nil {
		t.Fatalf("attempt 2: expected terminal error preserving unresolved stage, got nil")
	}
	afterAttempt2, pending2, err := store.LoadOutbox(ctx, sourceID)
	if err != nil || !pending2 {
		t.Fatalf("attempt 2: unresolved stage MUST NOT be discarded on 413 retry: pending=%v err=%v", pending2, err)
	}
	if afterAttempt2.InFlightBatch == nil || afterAttempt2.InFlightBatch.BatchID != batchID {
		t.Fatalf("attempt 2: in_flight_batch marker lost: %+v", afterAttempt2.InFlightBatch)
	}
	if afterAttempt2.Blocked == nil {
		t.Fatalf("attempt 2: expected stage to be persisted as blocked, got nil")
	}
}

// P2-3: Plain float exponents like `1e1` serialize via Control's Jason as `10.0`
// (4B), `1e3` as `1.0e3` -> PG `1000` (4B), `1e-3` as `0.001` (5B), and `1e-20`
// as `1.0e-20` -> PG `0.000000000000000000010` (23B).
// Verify exact 16,383 / 16,384 / 16,385 byte boundaries for ALL FOUR values!
func TestPGJSONBNumberBytesExactPG18ParityBoundaries(t *testing.T) {
	cases := []struct {
		raw       string
		wantBytes int
	}{
		{raw: "1e3", wantBytes: 4},    // OTP 1.0e3 -> PG 1000
		{raw: "1.2e3", wantBytes: 4},  // OTP 1.2e3 -> PG 1200
		{raw: "1e-3", wantBytes: 5},   // OTP 0.001 -> PG 0.001
		{raw: "1e1", wantBytes: 4},    // OTP 10.0  -> PG 10.0
		{raw: "1e-20", wantBytes: 23}, // OTP 1.0e-20 -> PG 0.000000000000000000010
		{raw: "1.5e2", wantBytes: 5},  // OTP 150.0 -> PG 150.0
		{raw: "1.25e4", wantBytes: 5}, // OTP 1.25e4 -> PG 12500
	}

	for _, numCase := range cases {
		if got := pgJSONBNumberBytes(numCase.raw); got != numCase.wantBytes {
			t.Fatalf("pgJSONBNumberBytes(%s) = %d, want %d", numCase.raw, got, numCase.wantBytes)
		}
		// `{"n": <val>, "p": "<pad>"}` overhead = len(`{"n": `) [6] + wantBytes + len(`, "p": "`) [8] + len(`"}`) [2] = 16 + wantBytes.
		overhead := 16 + numCase.wantBytes
		for _, tc := range []struct {
			target int
			wantOK bool
		}{
			{target: MaxStructuredPayloadBytes - 1, wantOK: true},  // 16383
			{target: MaxStructuredPayloadBytes, wantOK: true},      // 16384
			{target: MaxStructuredPayloadBytes + 1, wantOK: false}, // 16385
		} {
			padLen := tc.target - overhead
			raw := json.RawMessage(`{"n":` + numCase.raw + `,"p":"` + strings.Repeat("a", padLen) + `"}`)
			if gotPG := pgJSONBTextBytes(raw); gotPG != tc.target {
				t.Fatalf("%s target=%d: pgJSONBTextBytes = %d, want %d", numCase.raw, tc.target, gotPG, tc.target)
			}
			turns, _, err := BuildTurns(SourceRef{Kind: "claude_code", SourceID: "src-p23-" + numCase.raw, NativeSessionID: "sess-p23-" + numCase.raw}, SourceCursor{}, ParseDelta{
				IncarnationSeq: 1,
				Turns: []TurnDraft{{
					Role:              RoleToolResult,
					Content:           "ok",
					StructuredPayload: raw,
					OccurredAt:        time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
				}},
			}, noopScrubber{})
			if err != nil || len(turns) != 1 {
				t.Fatalf("%s target=%d: BuildTurns err=%v len=%d", numCase.raw, tc.target, err, len(turns))
			}
			if tc.wantOK {
				if turns[0].ContentTruncated || strings.Contains(string(turns[0].StructuredPayload), `"truncated":true`) {
					t.Fatalf("%s target=%d should fit within 16384B cap, got truncated=%v", numCase.raw, tc.target, turns[0].ContentTruncated)
				}
			} else {
				if !turns[0].ContentTruncated || !strings.Contains(string(turns[0].StructuredPayload), `"truncated":true`) {
					t.Fatalf("%s target=%d must exceed 16384B cap and be replaced with truncated marker", numCase.raw, tc.target)
				}
			}
		}
	}
}
