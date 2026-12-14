package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// P0-1: A credential registered AFTER ParseIncremental starts/opens a source
// (between pre-parse refresh and scrubbing/staging) MUST still be refreshed
// immediately before BuildTurns/scrubbing and redacted before outbox staging.
type lateSecretProvider struct {
	ref           SourceRef
	delta         ParseDelta
	onParseOpened func()
}

func (p *lateSecretProvider) Kind() string { return p.ref.Kind }
func (p *lateSecretProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return []SourceRef{p.ref}, nil
}
func (p *lateSecretProvider) ParseIncremental(_ context.Context, _ SourceRef, cursor SourceCursor, _ *PollBudget) (ParseDelta, error) {
	if cursor.CommittedOffset >= p.delta.NextOffset {
		return ParseDelta{IncarnationSeq: cursor.IncarnationSeq, NextOffset: cursor.CommittedOffset}, nil
	}
	if p.onParseOpened != nil {
		p.onParseOpened()
	}
	return p.delta, nil
}

type dynamicMapScrubber struct {
	mu      sync.RWMutex
	secrets []string
}

func (s *dynamicMapScrubber) set(vals []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = append([]string(nil), vals...)
}

func (s *dynamicMapScrubber) ScrubText(text string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := text
	for _, secret := range s.secrets {
		if secret != "" {
			out = strings.ReplaceAll(out, secret, "[REDACTED:SECRET]")
		}
	}
	return out, nil
}

func (s *dynamicMapScrubber) ScrubPayload(payload json.RawMessage) (json.RawMessage, error) {
	if len(payload) == 0 {
		return payload, nil
	}
	text, err := s.ScrubText(string(payload))
	if err != nil {
		return nil, err
	}
	return json.RawMessage(text), nil
}

func TestEngineRefreshesSecretsAfterParseIncrementalBeforeStaging(t *testing.T) {
	const lateSecret = "late_registered_secret_between_parse_and_scrub_9001"

	var (
		custodyMu sync.Mutex
		custody   []string
	)
	scrubber := &dynamicMapScrubber{}
	refreshSecrets := func() error {
		custodyMu.Lock()
		snapshot := append([]string(nil), custody...)
		custodyMu.Unlock()
		scrubber.set(snapshot)
		return nil
	}

	prov := &lateSecretProvider{
		ref: SourceRef{Kind: "claude_code", SourceID: "src-late", NativeSessionID: "sess-late"},
		delta: ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     64,
			Turns: []TurnDraft{{
				Role:       RoleUser,
				Content:    "token=" + lateSecret + " end",
				OccurredAt: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC),
			}},
		},
		onParseOpened: func() {
			// Simulate a concurrent managed `launch` recording a brand-new
			// credential AFTER pre-parse refresh and right as/while
			// ParseIncremental reads the file.
			custodyMu.Lock()
			custody = append(custody, lateSecret)
			custodyMu.Unlock()
		},
	}

	store := NewMemoryCursorStore()
	var uploaded []EncodedBatch
	uploader := uploadFunc(func(_ context.Context, batch EncodedBatch) error {
		uploaded = append(uploaded, batch)
		return nil
	})

	engine, err := NewEngine(EngineOptions{
		InstanceID:     "11111111-1111-4111-8111-111111111111",
		Providers:      []Provider{prov},
		Authority:      allowAllAuthority{},
		Scrubber:       scrubber,
		RefreshSecrets: refreshSecrets,
		Uploader:       uploader,
		Cursors:        store,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := engine.DiscoverAndStage(context.Background()); err != nil {
		t.Fatalf("DiscoverAndStage: %v", err)
	}
	stage, pending, err := store.LoadOutbox(context.Background(), "src-late")
	if err != nil || !pending || len(stage.Batches) != 1 {
		t.Fatalf("expected 1 staged batch, pending=%v err=%v", pending, err)
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(stage.Batches[0].Payload))
	if err != nil {
		t.Fatalf("DecodeBoundedIngestBatch: %v", err)
	}
	if strings.Contains(decoded.Turns[0].ContentText, lateSecret) {
		t.Fatalf("late-registered credential leaked into staged outbox: %q", decoded.Turns[0].ContentText)
	}
	if !strings.Contains(decoded.Turns[0].ContentText, "[REDACTED:SECRET]") {
		t.Fatalf("expected redaction marker in staged turn, got %q", decoded.Turns[0].ContentText)
	}
	_ = uploaded
}

type uploadFunc func(context.Context, EncodedBatch) error

func (f uploadFunc) Upload(ctx context.Context, batch EncodedBatch) error { return f(ctx, batch) }

// P1-2: Exact (harness_kind, native_session_id, src_incarnation_seq, turn_seq)
// bijection verification in HTTPUploader: reject swapped multi-session
// receipts, mismatched session identities, two-to-one source->Control
// incarnation collisions, and missing batch_id in strict request decode.
func TestHTTPUploaderEnforcesExactSessionAndIncarnationBijection(t *testing.T) {
	const batchID = "11111111-1111-4111-8111-111111111111"

	t.Run("swapped_multi_session_receipt_rejected", func(t *testing.T) {
		reqBody := []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"` + batchID + `","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"harness_kind":"claude_code","native_session_id":"sess-alpha","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]},{"harness_kind":"codex","native_session_id":"sess-beta","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`)
		// Swap sess-beta and sess-alpha in the 2xx ACK even though turn positions match.
		swappedAck := []byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"` + batchID + `","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","harness_kind":"codex","native_session_id":"sess-beta","incarnation_seq":1,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001","source_incarnation_seq":1,"incarnation_seq":1,"turn_seq":1,"replayed":false}]},{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000002","harness_kind":"claude_code","native_session_id":"sess-alpha","incarnation_seq":1,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","source_incarnation_seq":1,"incarnation_seq":1,"turn_seq":1,"replayed":false}]}]}`)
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
		if err == nil || !strings.Contains(err.Error(), "does not match sent") {
			t.Fatalf("swapped multi-session ack must be rejected, got %v", err)
		}
	})

	t.Run("two_to_one_source_to_control_incarnation_collision_rejected", func(t *testing.T) {
		reqBody := []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","batch_id":"` + batchID + `","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"harness_kind":"claude_code","native_session_id":"sess-collide","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"},{"incarnation_seq":2,"turn_seq":2,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`)
		// Both source incarnation 1 and source incarnation 2 claim Control incarnation 3.
		collidingAck := []byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"` + batchID + `","replayed":false,"sessions":[{"session_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","harness_kind":"claude_code","native_session_id":"sess-collide","incarnation_seq":3,"turns":[{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001","source_incarnation_seq":1,"incarnation_seq":3,"turn_seq":1,"replayed":false},{"turn_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","source_incarnation_seq":2,"incarnation_seq":3,"turn_seq":2,"replayed":false}]}]}`)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write(collidingAck)
		}))
		defer server.Close()

		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		batch := encodedTestBatch(t, reqBody)
		batch.TurnCount = 2
		err = uploader.Upload(context.Background(), batch)
		if err == nil || !strings.Contains(err.Error(), "claimed by multiple source incarnations") {
			t.Fatalf("two-to-one source->control incarnation collision must be rejected, got %v", err)
		}
	})

	t.Run("wrong_session_identity_in_2xx_ack_does_not_settle_outbox", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, err := DecodeBoundedArchiveIngestRequest(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// Return syntactically valid UUIDs and matching turn positions,
			// but wrong native_session_id -> MUST reject and NOT settle!
			wrongSessAck, _ := json.Marshal(map[string]any{
				"schema_version": "symmetry.v2.archive_ingest_response",
				"batch_id":       req.BatchID,
				"replayed":       false,
				"sessions": []map[string]any{{
					"session_id":        "aaaaaaaa-aaaa-4aaa-8aaa-000000000001",
					"harness_kind":      "claude_code",
					"native_session_id": "sess-someone-else",
					"incarnation_seq":   1,
					"turns": []map[string]any{{
						"turn_id":                "bbbbbbbb-bbbb-4bbb-8bbb-000000000001",
						"source_incarnation_seq": 1,
						"incarnation_seq":        1,
						"turn_seq":               1,
						"replayed":               false,
					}},
				}},
			})
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write(wrongSessAck)
		}))
		defer server.Close()

		store, err := openTestCursorStore(t, filepath.Join(t.TempDir(), "collector.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
		if err != nil {
			t.Fatal(err)
		}
		prov := staticProvider{
			ref: SourceRef{Kind: "claude_code", SourceID: "src-biject", NativeSessionID: "sess-real"},
			delta: ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     50,
				Turns: []TurnDraft{{
					Role:       RoleUser,
					Content:    "must not settle on wrong session ack",
					OccurredAt: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC),
				}},
			},
		}
		engine, err := NewEngine(EngineOptions{
			InstanceID: "11111111-1111-4111-8111-111111111111",
			Providers:  []Provider{prov},
			Authority:  allowAllAuthority{},
			Scrubber:   noopScrubber{},
			Uploader:   uploader,
			Cursors:    store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Sync(context.Background()); err == nil {
			t.Fatal("expected Sync to reject wrong native_session_id ack")
		}
		stages, _ := store.ListOutbox(context.Background())
		if len(stages) != 1 {
			t.Fatalf("expected unsettled outbox stage after wrong session ack, got %d", len(stages))
		}
		if cur, ok, _ := store.Load(context.Background(), "src-biject"); ok && cur.CommittedOffset != 0 {
			t.Fatalf("cursor advanced despite wrong session ack: %+v", cur)
		}
	})

	t.Run("decoder_rejects_missing_batch_id", func(t *testing.T) {
		raw := []byte(`{"schema_version":"symmetry.v2.archive_ingest_request","instance_id":"11111111-1111-4111-8111-111111111111","sessions":[{"native_session_id":"sess-1","harness_kind":"claude_code","origin":"symmetry_run","started_at":"2026-12-01T10:00:00Z","last_activity_at":"2026-12-01T10:00:00Z","turns":[{"incarnation_seq":1,"turn_seq":1,"role":"user","content_text":"hi","content_sha256":"8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"}]}]}`)
		if _, err := decodeStrictArchiveIngestRequest(raw); !errors.Is(err, ErrInvalidBatch) {
			t.Fatalf("expected ErrInvalidBatch for missing batch_id, got %v", err)
		}
	})
}

// P1-9: A transient Git/worktree probe failure for a durable managed launch
// MUST return OutboxAuthProofMissing and retain the already-staged managed
// batch for retry instead of treating probe failure as revocation.
func TestManagedStageRetainedOnTransientGitProbeFailure(t *testing.T) {
	repoDir := filepath.Join(t.TempDir(), "managed-p19")
	initTestGitRepo(t, repoDir, "https://github.com/org/managed-p19.git")
	physID, err := CaptureWorktreeIdentity(context.Background(), repoDir)
	if err != nil {
		t.Fatalf("CaptureWorktreeIdentity: %v", err)
	}
	const runID = "66666666-6666-4666-8666-666666666666"

	auth, err := NewEnrolledAuthority([]Repository{{
		Slug:      "org/managed-p19",
		OriginURL: "https://github.com/org/managed-p19.git",
	}}, nil)
	if err != nil {
		t.Fatalf("NewEnrolledAuthority: %v", err)
	}
	var lookupCalls atomic.Int32
	auth.SetManagedLookup(func(_ context.Context, harnessKind, nativeSessionID, ownerSessionID string) ([]ManagedWorktree, error) {
		lookupCalls.Add(1)
		if harnessKind == "claude_code" && (nativeSessionID == "sess-managed-p19" || ownerSessionID == "sess-managed-p19") {
			return []ManagedWorktree{{
				RunID:           runID,
				RepositorySlug:  "org/managed-p19",
				Path:            repoDir,
				HarnessKind:     "claude_code",
				NativeSessionID: "sess-managed-p19",
				Identity:        physID,
			}}, nil
		}
		return nil, nil
	})

	store := NewMemoryCursorStore()
	prov := staticProvider{
		ref: SourceRef{Kind: "claude_code", SourceID: "src-managed-p19", NativeSessionID: "sess-managed-p19", CWD: repoDir},
		delta: ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     88,
			Turns: []TurnDraft{{
				Role:       RoleUser,
				Content:    "staged managed evidence must survive transient probe error",
				OccurredAt: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC),
			}},
		},
	}

	var uploadAttempts atomic.Int32
	engine, err := NewEngine(EngineOptions{
		InstanceID: "11111111-1111-4111-8111-111111111111",
		Providers:  []Provider{prov},
		Authority:  auth,
		Scrubber:   noopScrubber{},
		Uploader: uploadFunc(func(_ context.Context, _ EncodedBatch) error {
			uploadAttempts.Add(1)
			return nil
		}),
		Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage the managed batch cleanly while Git probe is healthy.
	if err := engine.DiscoverAndStage(context.Background()); err != nil {
		t.Fatalf("DiscoverAndStage: %v", err)
	}
	stageBefore, pending, err := store.LoadOutbox(context.Background(), "src-managed-p19")
	if err != nil || !pending || stageBefore.Auth.Binding.Origin != OriginSymmetryRun {
		t.Fatalf("expected staged managed batch, pending=%v stage=%+v err=%v", pending, stageBefore, err)
	}

	// Inject a transient Git probe failure (e.g. git timeout / exec error).
	origGit := runGitReadOnlyFn
	runGitReadOnlyFn = func(context.Context, string, ...string) (string, error) {
		return "", errors.New("transient git probe timeout")
	}
	defer func() { runGitReadOnlyFn = origGit }()

	verdict, verr := auth.VerifyOutbox(context.Background(), stageBefore.Auth)
	if verdict != OutboxAuthProofMissing || verr == nil {
		t.Fatalf("VerifyOutbox on transient git failure = (%v, %v), want (OutboxAuthProofMissing, non-nil err)", verdict, verr)
	}

	// Both UploadPending and DiscoverAndStage MUST retain the staged managed
	// batch without discarding or uploading it while live proof is unavailable.
	_ = engine.UploadPending(context.Background())
	_ = engine.DiscoverAndStage(context.Background())

	stageAfter, stillPending, err := store.LoadOutbox(context.Background(), "src-managed-p19")
	if err != nil || !stillPending || stageAfter.StageID != stageBefore.StageID {
		t.Fatalf("transient git probe failure destroyed staged managed batch: stillPending=%v stage=%+v err=%v", stillPending, stageAfter, err)
	}
	if uploadAttempts.Load() != 0 {
		t.Fatalf("managed stage uploaded while live probe failed transiently: attempts=%d", uploadAttempts.Load())
	}

	// Restore Git probe -> UploadPending MUST succeed and settle the retained stage.
	runGitReadOnlyFn = origGit
	if err := engine.UploadPending(context.Background()); err != nil {
		t.Fatalf("UploadPending after probe recovery: %v", err)
	}
	if _, stillPending, _ := store.LoadOutbox(context.Background(), "src-managed-p19"); stillPending {
		t.Fatal("retained managed stage did not settle after Git probe recovered")
	}
	if uploadAttempts.Load() != 1 {
		t.Fatalf("expected 1 upload after recovery, got %d", uploadAttempts.Load())
	}
}

// P2-1: Concurrent discovery reauthorization MUST NOT discard a stage while
// the upload worker has an in-flight/just-ACKed send for that same source.
type flippableAuthority struct {
	revoked atomic.Bool
}

func (a *flippableAuthority) Authorize(context.Context, SourceRef) (Authorization, bool, error) {
	if a.revoked.Load() {
		return Authorization{Origin: OriginSymmetryRun, RepositorySlug: "org/repo", RunID: "77777777-7777-4777-8777-777777777777", AuthFingerprint: hashHex([]byte("managed"))}, true, nil
	}
	return Authorization{Origin: OriginLocalAdhoc, RepositorySlug: "org/repo", AuthFingerprint: hashHex([]byte("adhoc"))}, true, nil
}

func (a *flippableAuthority) VerifyOutbox(_ context.Context, ref OutboxAuthRef) (OutboxAuthVerdict, error) {
	if ref.Binding.Origin == OriginLocalAdhoc && a.revoked.Load() {
		return OutboxAuthRevoked, nil
	}
	return OutboxAuthAllowed, nil
}

func (a *flippableAuthority) VerifyUnpinnedRediscovery(ctx context.Context, _ SourceRef, ref OutboxAuthRef) (OutboxAuthVerdict, error) {
	return a.VerifyOutbox(ctx, ref)
}

func TestConcurrentDiscoveryCannotDiscardStageWithInFlightUpload(t *testing.T) {
	store, err := openTestCursorStore(t, filepath.Join(t.TempDir(), "collector.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	auth := &flippableAuthority{}
	prov := staticProvider{
		ref: SourceRef{Kind: "claude_code", SourceID: "src-p21-race", NativeSessionID: "sess-p21-race"},
		delta: ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     120,
			Turns: []TurnDraft{
				{Role: RoleUser, Content: "turn one", OccurredAt: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)},
				{Role: RoleAssistant, Content: "turn two", OccurredAt: time.Date(2026, 12, 10, 10, 0, 1, 0, time.UTC)},
			},
		},
	}

	uploadEntered := make(chan struct{})
	releaseUpload := make(chan struct{})
	uploader := uploadFunc(func(_ context.Context, _ EncodedBatch) error {
		close(uploadEntered)
		<-releaseUpload
		return nil
	})

	engine, err := NewEngine(EngineOptions{
		InstanceID: "11111111-1111-4111-8111-111111111111",
		Providers:  []Provider{prov},
		Authority:  auth,
		Scrubber:   noopScrubber{},
		Uploader:   uploader,
		Cursors:    store,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// 1. Stage the ad-hoc batch via DiscoverAndStage.
	if err := engine.DiscoverAndStage(ctx); err != nil {
		t.Fatalf("DiscoverAndStage: %v", err)
	}
	origStage, pending, err := store.LoadOutbox(ctx, "src-p21-race")
	if err != nil || !pending {
		t.Fatalf("expected pending stage, pending=%v err=%v", pending, err)
	}

	// 2. Start UploadPending in background and pause while the HTTP send is in flight.
	uploadDone := make(chan error, 1)
	go func() {
		uploadDone <- engine.UploadPending(ctx)
	}()
	select {
	case <-uploadEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("upload worker did not enter Upload()")
	}

	// 3. While Upload() is in flight, a newly recorded managed launch revokes
	// the ad-hoc binding, and DiscoverAndStage runs concurrently!
	auth.revoked.Store(true)
	if err := engine.DiscoverAndStage(ctx); err != nil {
		t.Fatalf("concurrent DiscoverAndStage returned error: %v", err)
	}

	// The in-flight stage MUST NOT have been discarded by concurrent discovery!
	stillStage, stillPending, err := store.LoadOutbox(ctx, "src-p21-race")
	if err != nil || !stillPending || stillStage.StageID != origStage.StageID {
		t.Fatalf("concurrent discovery discarded in-flight stage: pending=%v stage=%+v err=%v", stillPending, stillStage, err)
	}

	// 4. Verify store-level CAS guard rejects a stale Acked discard directly.
	if err := store.DiscardOutboxIfAcked(ctx, origStage.SourceID, origStage.StageID, origStage.Acked+1, nil); !errors.Is(err, ErrOutboxStageMismatch) {
		t.Fatalf("expected ErrOutboxStageMismatch on stale Acked CAS discard, got %v", err)
	}

	// 5. Release the in-flight upload -> it settles cleanly and advances cursor to 120.
	close(releaseUpload)
	if err := <-uploadDone; err != nil {
		t.Fatalf("UploadPending failed after release: %v", err)
	}
	if _, pending, _ := store.LoadOutbox(ctx, "src-p21-race"); pending {
		t.Fatal("outbox stage should be settled after in-flight upload completed")
	}
	cur, ok, err := store.Load(ctx, "src-p21-race")
	if err != nil || !ok || cur.CommittedOffset != 120 || cur.LastTurnSeq != 2 {
		t.Fatalf("expected settled cursor offset=120 lastTurn=2, got ok=%v cur=%+v err=%v", ok, cur, err)
	}
}

// P2-3: Go sender accounts for PostgreSQL `jsonb::text` separator spacing
// (`": "`, `", "`) and exponent-form float decimal expansion so a near-16 KiB
// nested object + exponent float is trimmed/omitted cleanly at the sender with
// `truncated: true` instead of being staged and rejected by Control with 422.
func TestStructuredPayloadSizingMatchesPGJSONBTextForNestedAndExponentFloat(t *testing.T) {
	// Construct a nested JSON object with many keys/elements AND an exponent
	// float (`1e200`) whose compact JSON is well under 16 KiB, but whose
	// PostgreSQL `jsonb::text` representation exceeds 16 KiB.
	var sb strings.Builder
	sb.WriteString(`{"exp":1e200,"nested":{`)
	for i := range 900 {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"k%03d":[1,2,3]`, i)
	}
	sb.WriteString(`}}`)
	raw := json.RawMessage(sb.String())

	compactLen := len(raw)
	pgLen := pgJSONBTextBytes(raw)
	if compactLen > MaxStructuredPayloadBytes {
		t.Fatalf("test fixture compact JSON (%d) must be <= %d", compactLen, MaxStructuredPayloadBytes)
	}
	if pgLen <= MaxStructuredPayloadBytes {
		t.Fatalf("test fixture PG jsonb::text estimate (%d) must exceed %d", pgLen, MaxStructuredPayloadBytes)
	}

	// Verify BuildTurns omits the oversized payload cleanly and marks the turn
	// truncated (without producing an invalid >16 KiB jsonb payload).
	ref := managedRef("src-p23-pg", "sess-p23-pg")
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:              RoleToolCall,
		ToolName:          "analyze",
		ToolClass:         ToolClassFile,
		Content:           "tool call with near-16KiB nested payload",
		StructuredPayload: raw,
	})
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	if !turns[0].ContentTruncated {
		t.Fatal("expected ContentTruncated=true when oversized structured_payload is omitted")
	}
	if gotPG := encodedPayloadBytes(turns[0].StructuredPayload); gotPG <= 0 || gotPG > MaxStructuredPayloadBytes {
		t.Fatalf("emitted structured_payload PG size = %d, want in (0, %d]", gotPG, MaxStructuredPayloadBytes)
	}
	if !strings.Contains(string(turns[0].StructuredPayload), `"truncated":true`) {
		t.Fatalf("expected truncated:true in structured_payload, got %s", turns[0].StructuredPayload)
	}

	// Direct wireStructuredPayload safety net must also omit any compact<=16KiB
	// object whose PG jsonb::text exceeds 16 KiB.
	wired := wireStructuredPayload(raw)
	if string(wired) != OmittedStructuredPayloadRaw {
		t.Fatalf("wireStructuredPayload = %s, want %s", wired, OmittedStructuredPayloadRaw)
	}

	// Round-trip through EncodeIngestBatch + DecodeBoundedArchiveIngestRequest.
	batches, err := EncodeIngestBatch(testBatchSource(), 1, turns)
	if err != nil {
		t.Fatalf("EncodeIngestBatch: %v", err)
	}
	if _, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(batches[0].Payload)); err != nil {
		t.Fatalf("DecodeBoundedArchiveIngestRequest rejected sender batch: %v", err)
	}

	// Also verify exponent-float sizing directly against PG numeric_out decimal width.
	expObj := json.RawMessage(`{"big":1e50,"small":1e-20}`)
	// `{"big": ` (8) + 51 + `, ` (2) + `"small": ` (9) + 23 (`0.` + 19 zeros + `10`, preserving PG fractional trailing zero) + `}` (1) = 94
	if got := pgJSONBTextBytes(expObj); got != 94 {
		t.Fatalf("pgJSONBTextBytes(%s) = %d, want 94", expObj, got)
	}
}
