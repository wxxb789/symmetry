package collector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// P1-2: Swapped (source_incarnation_seq, turn_seq) turns like (1,1) vs (2,1)
// inside ONE session MUST be rejected by HTTPUploader because every ACK turn
// carries and validates explicit source_incarnation_seq.
func TestHTTPUploaderRejectsSwappedSourceIncarnationTurnsInSameSession(t *testing.T) {
	const batchID = "11111111-1111-4111-8111-111111111111"
	reqBody := []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"` + batchID + `","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"harness_kind":"claude_code","native_session_id":"sess-swap","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"},{"incarnation_seq":2,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`)

	// Swap the two complete turn entries: (src=2, ctrl=8, seq=1) before (src=1, ctrl=7, seq=1).
	swappedAck := []byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"` + batchID + `","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","harness_kind":"claude_code","native_session_id":"sess-swap","incarnation_seq":8,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","source_incarnation_seq":2,"incarnation_seq":8,"turn_seq":1,"replayed":false},{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001","source_incarnation_seq":1,"incarnation_seq":7,"turn_seq":1,"replayed":false}]}]}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(swappedAck)
	}))
	defer server.Close()

	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatal(err)
	}
	batch := encodedTestBatch(t, reqBody)
	batch.TurnCount = 2
	err = uploader.Upload(context.Background(), batch)
	if err == nil || !strings.Contains(err.Error(), "source_incarnation_seq") {
		t.Fatalf("swapped (1,1) vs (2,1) turns in same session must be rejected, got %v", err)
	}

	// Verify exact-order matching ACK with distinct bumped Control incarnations (7, 8) succeeds.
	validAck := []byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"` + batchID + `","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","harness_kind":"claude_code","native_session_id":"sess-swap","incarnation_seq":8,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001","source_incarnation_seq":1,"incarnation_seq":7,"turn_seq":1,"replayed":false},{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","source_incarnation_seq":2,"incarnation_seq":8,"turn_seq":1,"replayed":false}]}]}`)
	serverValid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(validAck)
	}))
	defer serverValid.Close()

	uploaderValid, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: serverValid.URL, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := uploaderValid.Upload(context.Background(), batch); err != nil {
		t.Fatalf("valid explicit source_incarnation_seq ack must succeed, got %v", err)
	}
}

// P1-9: A stale historical launch candidate on a removed checkout MUST NOT
// shadow a valid second candidate whose live physical identity matches the
// active source.
func TestAuthoritySelectsValidSecondManagedCandidatePastStaleRemovedCheckout(t *testing.T) {
	staleDir := filepath.Join(t.TempDir(), "stale-removed")
	initTestGitRepo(t, staleDir, "https://github.com/org/p19-multi.git")
	staleID, err := CaptureWorktreeIdentity(context.Background(), staleDir)
	if err != nil {
		t.Fatalf("capture stale: %v", err)
	}
	if err := os.RemoveAll(staleDir); err != nil {
		t.Fatalf("remove stale checkout: %v", err)
	}

	liveDir := filepath.Join(t.TempDir(), "live-valid")
	initTestGitRepo(t, liveDir, "https://github.com/org/p19-multi.git")
	liveID, err := CaptureWorktreeIdentity(context.Background(), liveDir)
	if err != nil {
		t.Fatalf("capture live: %v", err)
	}

	const staleRunID = "11111111-1111-4111-8111-000000000001"
	const liveRunID = "22222222-2222-4222-8222-000000000002"

	auth, err := NewEnrolledAuthority([]Repository{{
		Slug:      "org/p19-multi",
		OriginURL: "https://github.com/org/p19-multi.git",
	}}, nil)
	if err != nil {
		t.Fatalf("NewEnrolledAuthority: %v", err)
	}

	// Return stale removed checkout FIRST (newest historical launch) and live valid checkout SECOND.
	auth.SetManagedLookup(func(_ context.Context, harnessKind, nativeSessionID, ownerSessionID string) ([]ManagedWorktree, error) {
		if harnessKind == "claude_code" && (nativeSessionID == "sess-p19-multi" || ownerSessionID == "sess-p19-multi") {
			return []ManagedWorktree{
				{
					RunID:           staleRunID,
					RepositorySlug:  "org/p19-multi",
					Path:            staleDir,
					HarnessKind:     "claude_code",
					NativeSessionID: "sess-p19-multi",
					Identity:        staleID,
				},
				{
					RunID:           liveRunID,
					RepositorySlug:  "org/p19-multi",
					Path:            liveDir,
					HarnessKind:     "claude_code",
					NativeSessionID: "sess-p19-multi",
					Identity:        liveID,
				},
			}, nil
		}
		return nil, nil
	})

	ref := SourceRef{Kind: "claude_code", SourceID: "src-p19-multi", NativeSessionID: "sess-p19-multi", CWD: liveDir}
	gotAuth, admitted, err := auth.Authorize(context.Background(), ref)
	if err != nil || !admitted {
		t.Fatalf("expected valid second candidate to be admitted, admitted=%v err=%v", admitted, err)
	}
	if gotAuth.Origin != OriginSymmetryRun || gotAuth.RunID != liveRunID || gotAuth.RepositorySlug != "org/p19-multi" {
		t.Fatalf("unexpected authorization: %+v", gotAuth)
	}

	// Confirm a non-matching third checkout is still denied without falling through to ad-hoc.
	otherDir := filepath.Join(t.TempDir(), "unmatched-checkout")
	initTestGitRepo(t, otherDir, "https://github.com/org/p19-multi.git")
	_, admittedOther, errOther := auth.Authorize(context.Background(), SourceRef{
		Kind: "claude_code", SourceID: "src-p19-other", NativeSessionID: "sess-p19-multi", CWD: otherDir,
	})
	if errOther != nil || admittedOther {
		t.Fatalf("unmatched checkout must be denied (not ad-hoc), admitted=%v err=%v", admittedOther, errOther)
	}
}

// P2-1: Exclusive OS advisory file lock on `collector.db.lock` ensures a second
// collector store/engine cannot open the same collector.db and discard an
// in-flight stage while the primary collector holds the lock.
func TestSQLiteStoreExclusiveLockBlocksSecondEngineFromDiscardingInFlightStage(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "collector.db")
	store1, err := OpenSQLiteCursorStore(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteCursorStore(1): %v", err)
	}

	ctx := context.Background()
	stage := OutboxStage{
		SourceID: "src-lock-test",
		StageID:  "stage-in-flight",
		Cursor:   testCursor("src-lock-test", 100, 1),
		Batches: []EncodedBatch{{
			BatchID: "33333333-3333-4333-8333-333333333333", TurnCount: 1,
			FirstTurnSeq: 1, LastTurnSeq: 1, DecompressedBytes: 10, CompressedBytes: 5, Payload: []byte("p"),
		}},
	}
	if err := store1.StageOutbox(ctx, stage, 0, nil); err != nil {
		_ = store1.Close()
		t.Fatalf("StageOutbox: %v", err)
	}

	// Second engine/process trying to open the same collector.db MUST fail with ErrCollectorLockHeld.
	store2, err := OpenSQLiteCursorStore(dbPath)
	if !errors.Is(err, ErrCollectorLockHeld) {
		if store2 != nil {
			_ = store2.Close()
		}
		_ = store1.Close()
		t.Fatalf("expected ErrCollectorLockHeld from second collector store, got store=%v err=%v", store2, err)
	}

	// Primary store still owns its in-flight stage intact and settles cleanly.
	gotStage, pending, err := store1.LoadOutbox(ctx, "src-lock-test")
	if err != nil || !pending || gotStage.StageID != "stage-in-flight" {
		_ = store1.Close()
		t.Fatalf("in-flight stage missing: pending=%v stage=%+v err=%v", pending, gotStage, err)
	}
	if err := store1.Close(); err != nil {
		t.Fatalf("Close store1: %v", err)
	}

	// After primary releases the lock, a subsequent recovery/collector opens cleanly and sees the stage.
	store3, err := OpenSQLiteCursorStore(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteCursorStore after close: %v", err)
	}
	defer store3.Close()
	reopenedStage, pending, err := store3.LoadOutbox(ctx, "src-lock-test")
	if err != nil || !pending || reopenedStage.StageID != "stage-in-flight" {
		t.Fatalf("stage not preserved after lock handoff: pending=%v stage=%+v err=%v", pending, reopenedStage, err)
	}
}

// P2-3: Fractional exponent floats like `1e-20` expand via Control's Jason
// `1.0e-20` into PG 18 `0.000000000000000000010` (23 bytes, NOT 22). Verify
// exact boundary behavior at 16,383 / 16,384 / 16,385 bytes!
func TestPGJSONBNumberBytesPreservesFractionalTrailingZeroFor1eMinus20(t *testing.T) {
	if got := pgJSONBNumberBytes("1e-20"); got != 23 {
		t.Fatalf("pgJSONBNumberBytes(1e-20) = %d, want 23 (PG 0.000000000000000000010)", got)
	}
	if got := pgJSONBNumberBytes("1.0e-20"); got != 23 {
		t.Fatalf("pgJSONBNumberBytes(1.0e-20) = %d, want 23", got)
	}
	if got := pgJSONBNumberBytes("0.00000000000000000001"); got != 23 {
		t.Fatalf("pgJSONBNumberBytes(0.00000000000000000001) = %d, want 23", got)
	}

	// Build `{"n": 1e-20, "p": "<pad>"}`:
	// PG jsonb::text: `{"n": 0.000000000000000000010, "p": "<pad>"}`
	// Overhead = len(`{"n": `) [6] + 23 + len(`, "p": "`) [8] + len(`"}`) [2] = 39 bytes.
	for _, tc := range []struct {
		target int
		wantOK bool
	}{
		{target: MaxStructuredPayloadBytes - 1, wantOK: true},  // 16383
		{target: MaxStructuredPayloadBytes, wantOK: true},      // 16384
		{target: MaxStructuredPayloadBytes + 1, wantOK: false}, // 16385
	} {
		padLen := tc.target - 39
		raw := json.RawMessage(`{"n":1e-20,"p":"` + strings.Repeat("a", padLen) + `"}`)
		gotPG := pgJSONBTextBytes(raw)
		if gotPG != tc.target {
			t.Fatalf("target=%d: pgJSONBTextBytes = %d, want %d", tc.target, gotPG, tc.target)
		}
		turns, _, err := BuildTurns(SourceRef{Kind: "claude_code", SourceID: "src-p23", NativeSessionID: "sess-p23"}, SourceCursor{}, ParseDelta{
			IncarnationSeq: 1,
			Turns: []TurnDraft{{
				Role:              RoleToolResult,
				Content:           "ok",
				StructuredPayload: raw,
				OccurredAt:        time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			}},
		}, noopScrubber{})
		if err != nil || len(turns) != 1 {
			t.Fatalf("target=%d: BuildTurns err=%v len=%d", tc.target, err, len(turns))
		}
		if tc.wantOK {
			if len(turns[0].StructuredPayload) == 0 || turns[0].ContentTruncated || strings.Contains(string(turns[0].StructuredPayload), `"truncated":true`) {
				t.Fatalf("target=%d should fit within 16384B cap, got payload=%d truncated=%v", tc.target, len(turns[0].StructuredPayload), turns[0].ContentTruncated)
			}
		} else {
			if !turns[0].ContentTruncated || !strings.Contains(string(turns[0].StructuredPayload), `"truncated":true`) {
				t.Fatalf("target=%d must exceed 16384B cap and be replaced with truncated marker, got payload=%s truncated=%v", tc.target, string(turns[0].StructuredPayload), turns[0].ContentTruncated)
			}
			if wired := wireStructuredPayload(raw); string(wired) != OmittedStructuredPayloadRaw {
				t.Fatalf("target=%d wireStructuredPayload = %s, want %s", tc.target, string(wired), OmittedStructuredPayloadRaw)
			}
		}
	}
}
