package collector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// P1-2: Restore lower-bound rejection `gotTurn.IncarnationSeq < expTurn.incarnationSeq`
// alongside exact `(harness_kind, native_session_id, source_incarnation_seq, turn_seq)`
// verification. A 1-turn batch with source tuple `(2, 1)` MUST be rejected when
// Control returns the exact source tuple `(2, 1)` with an impossible Control
// `incarnation_seq = 1`.
func TestHTTPUploaderRejectsImpossibleControlIncarnationLowerBound(t *testing.T) {
	const batchID = "11111111-1111-4111-8111-111111111111"
	reqBody := []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"` + batchID + `","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"harness_kind":"claude","native_session_id":"sess-lb","turns":[{"incarnation_seq":2,"turn_seq":1}]}]}`)

	impossibleAck := []byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"` + batchID + `","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000010","harness_kind":"claude","native_session_id":"sess-lb","incarnation_seq":1,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000010","source_incarnation_seq":2,"incarnation_seq":1,"turn_seq":1,"replayed":false}]}]}`)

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

	store1, err := OpenSQLiteCursorStore(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteCursorStore(1): %v", err)
	}

	const sourceID = "src-p2-1-crash"
	const batchID = "33333333-3333-4333-8333-333333333331"
	stage := OutboxStage{
		SourceID: sourceID,
		StageID:  "stage-p2-1-inflight",
		Auth: OutboxAuthRef{
			Kind:            "claude",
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
	if err := store1.StageOutbox(ctx, stage, 0); err != nil {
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
	store2, err := OpenSQLiteCursorStore(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteCursorStore(2): %v", err)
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

func (stubNoopProvider) Kind() string { return "claude" }
func (stubNoopProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return nil, nil
}
func (stubNoopProvider) ParseIncremental(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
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

// P2-3: Plain float exponents like `1e1` serialize via Control's Jason as `10.0`
// (4 bytes, NOT 3 bytes) and PostgreSQL 18 `jsonb::text` preserves `10.0` (4B).
// Verify exact 16,383 / 16,384 / 16,385 byte boundaries for BOTH `1e1` and `1e-20`.
func TestPGJSONBNumberBytesAccountsForJasonPlainFloat1e1Boundary(t *testing.T) {
	if got := pgJSONBNumberBytes("1e1"); got != 4 {
		t.Fatalf("pgJSONBNumberBytes(1e1) = %d, want 4 (Jason/PG 10.0)", got)
	}
	if got := pgJSONBNumberBytes("1e-20"); got != 23 {
		t.Fatalf("pgJSONBNumberBytes(1e-20) = %d, want 23 (PG 0.000000000000000000010)", got)
	}

	// `{"n": 10.0, "p": "<pad>"}`:
	// Overhead = len(`{"n": `) [6] + 4 + len(`, "p": "`) [8] + len(`"}`) [2] = 20 bytes.
	for _, tc := range []struct {
		target int
		wantOK bool
	}{
		{target: MaxStructuredPayloadBytes - 1, wantOK: true},  // 16383
		{target: MaxStructuredPayloadBytes, wantOK: true},      // 16384
		{target: MaxStructuredPayloadBytes + 1, wantOK: false}, // 16385
	} {
		padLen := tc.target - 20
		raw := json.RawMessage(`{"n":1e1,"p":"` + strings.Repeat("a", padLen) + `"}`)
		if gotPG := pgJSONBTextBytes(raw); gotPG != tc.target {
			t.Fatalf("1e1 target=%d: pgJSONBTextBytes = %d, want %d", tc.target, gotPG, tc.target)
		}
		turns, _, err := BuildTurns(SourceRef{Kind: "claude", SourceID: "src-p23-1e1", NativeSessionID: "sess-p23-1e1"}, SourceCursor{}, ParseDelta{
			IncarnationSeq: 1,
			Turns: []TurnDraft{{
				Role:              RoleToolResult,
				Content:           "ok",
				StructuredPayload: raw,
				OccurredAt:        time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			}},
		}, noopScrubber{})
		if err != nil || len(turns) != 1 {
			t.Fatalf("1e1 target=%d: BuildTurns err=%v len=%d", tc.target, err, len(turns))
		}
		if tc.wantOK {
			if turns[0].ContentTruncated || strings.Contains(string(turns[0].StructuredPayload), `"truncated":true`) {
				t.Fatalf("1e1 target=%d should fit within 16384B cap, got truncated=%v", tc.target, turns[0].ContentTruncated)
			}
		} else {
			if !turns[0].ContentTruncated || !strings.Contains(string(turns[0].StructuredPayload), `"truncated":true`) {
				t.Fatalf("1e1 target=%d must exceed 16384B cap and be replaced with truncated marker", tc.target)
			}
		}
	}
}
