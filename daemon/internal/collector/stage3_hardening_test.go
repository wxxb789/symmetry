package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

type staticProvider struct {
	ref   SourceRef
	delta ParseDelta
}

func (p staticProvider) Kind() string { return p.ref.Kind }
func (p staticProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return []SourceRef{p.ref}, nil
}
func (p staticProvider) ParseIncremental(_ context.Context, _ SourceRef, cursor SourceCursor) (ParseDelta, error) {
	if cursor.CommittedOffset >= p.delta.NextOffset {
		return ParseDelta{IncarnationSeq: cursor.IncarnationSeq, NextOffset: cursor.CommittedOffset}, nil
	}
	return p.delta, nil
}

type allowAllAuthority struct{}

func (allowAllAuthority) Authorize(context.Context, SourceRef) (Authorization, bool, error) {
	return Authorization{Origin: OriginSymmetryRun, RepositorySlug: "org/repo"}, true, nil
}

type noopScrubber struct{}

func (noopScrubber) ScrubText(s string) string                      { return s }
func (noopScrubber) ScrubPayload(p json.RawMessage) json.RawMessage { return p }

// P1-2: Invalid 2xx ACK (empty / wrong batch_id / empty sessions / missing turn) MUST NOT settle outbox or advance cursor.
func TestEngineDoesNotSettleOutboxOnInvalid2xxAck(t *testing.T) {
	var mode atomic.Int32 // 0 = empty 200, 1 = wrong batch_id, 2 = empty sessions, 3 = missing turn, 4 = full receipt
	var lastBatchID atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := DecodeBoundedArchiveIngestRequest(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		lastBatchID.Store(req.BatchID)
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusOK)
		case 1:
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"99999999-9999-4999-8999-999999999999","sessions":[]}`))
		case 2:
			// Exact batch_id but empty sessions list for a non-empty batch MUST be rejected!
			w.Header().Set("content-type", "application/json")
			ack, _ := json.Marshal(map[string]any{
				"schema_version": "symmetry.v2.archive_ingest_response",
				"batch_id":       req.BatchID,
				"replayed":       false,
				"sessions":       []any{},
			})
			_, _ = w.Write(ack)
		case 3:
			// Exact batch_id and session, but wrong turn_seq coordinate MUST be rejected!
			w.Header().Set("content-type", "application/json")
			ack, _ := json.Marshal(map[string]any{
				"schema_version": "symmetry.v2.archive_ingest_response",
				"batch_id":       req.BatchID,
				"replayed":       false,
				"sessions": []map[string]any{{
					"session_id":        "aaaaaaaa-aaaa-4aaa-8aaa-000000000001",
					"harness_kind":      "claude",
					"native_session_id": "sess-ack",
					"incarnation_seq":   1,
					"turns": []map[string]any{{
						"turn_id":                "bbbbbbbb-bbbb-4bbb-8bbb-000000000001",
						"source_incarnation_seq": 1,
						"incarnation_seq":        1,
						"turn_seq":               99,
						"replayed":               false,
					}},
				}},
			})
			_, _ = w.Write(ack)
		default:
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write(validIngestAckForRequest(req))
		}
	}))
	defer server.Close()

	store, err := OpenSQLiteCursorStore(filepath.Join(t.TempDir(), "collector.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatal(err)
	}

	prov := staticProvider{
		ref: SourceRef{Kind: "claude", SourceID: "src-ack", NativeSessionID: "sess-ack"},
		delta: ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     42,
			Turns: []TurnDraft{{
				Role:       RoleUser,
				Content:    "persist me",
				OccurredAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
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

	ctx := context.Background()
	// Empty 200 MUST fail and leave outbox pending with cursor untouched.
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected error on empty 200")
	}
	stages, _ := store.ListOutbox(ctx)
	if len(stages) != 1 || stages[0].Blocked != nil {
		t.Fatalf("expected 1 unblocked pending stage after empty 200, got %+v", stages)
	}
	if cur, ok, _ := store.Load(ctx, "src-ack"); ok && cur.CommittedOffset != 0 {
		t.Fatalf("cursor advanced despite empty 200: %+v", cur)
	}

	// Mismatched batch_id MUST also keep stage pending.
	mode.Store(1)
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected error on mismatched batch_id")
	}
	stages, _ = store.ListOutbox(ctx)
	if len(stages) != 1 {
		t.Fatalf("stage dropped after mismatched batch_id: %+v", stages)
	}

	// Empty sessions list for a non-empty batch MUST be rejected and NOT settle outbox.
	mode.Store(2)
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected error on empty sessions receipt for non-empty batch")
	}
	stages, _ = store.ListOutbox(ctx)
	if len(stages) != 1 {
		t.Fatalf("stage settled despite empty sessions receipt: %+v", stages)
	}
	if cur, ok, _ := store.Load(ctx, "src-ack"); ok && cur.CommittedOffset != 0 {
		t.Fatalf("cursor advanced despite empty sessions receipt: %+v", cur)
	}

	// Missing/mismatched turn coordinate in receipt MUST also be rejected.
	mode.Store(3)
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected error on mismatched turn coordinate receipt")
	}
	stages, _ = store.ListOutbox(ctx)
	if len(stages) != 1 {
		t.Fatalf("stage settled despite mismatched turn receipt: %+v", stages)
	}

	// Complete receipt covering exact batch_id, session, and turn settles outbox and commits cursor.
	mode.Store(4)
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("expected valid ack to settle: %v", err)
	}
	stages, _ = store.ListOutbox(ctx)
	if len(stages) != 0 {
		t.Fatalf("expected empty outbox after exact ack, got %+v", stages)
	}
	cur, ok, _ := store.Load(ctx, "src-ack")
	if !ok || cur.CommittedOffset != 42 {
		t.Fatalf("cursor not committed after exact ack: ok=%v cur=%+v", ok, cur)
	}
}

// P2-2: Permanent 4xx and 401 auth rejections persist durable blocked state on
// the pending outbox stage and stop busy-retrying identical bytes on Sync ticks
// until explicit Flush recovery clears the block.
func TestEnginePersistsDurableBlockOnPermanentRejectAndAuthFailure(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		wantKind  string
		wantError error
	}{
		{name: "permanent_422", status: http.StatusUnprocessableEntity, wantKind: "terminal_reject", wantError: ErrTerminalReject},
		{name: "auth_401", status: http.StatusUnauthorized, wantKind: "auth_rejected", wantError: ErrUploadUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var allow atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if !allow.Load() {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":"rejected_by_control"}`))
					return
				}
				req, err := DecodeBoundedArchiveIngestRequest(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("content-type", "application/json")
				_, _ = w.Write(validIngestAckForRequest(req))
			}))
			defer server.Close()

			store, err := OpenSQLiteCursorStore(filepath.Join(t.TempDir(), "collector.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
			if err != nil {
				t.Fatal(err)
			}
			prov := staticProvider{
				ref: SourceRef{Kind: "claude", SourceID: "src-block", NativeSessionID: "sess-block"},
				delta: ParseDelta{
					IncarnationSeq: 1,
					NextOffset:     99,
					Turns: []TurnDraft{{
						Role:       RoleUser,
						Content:    "blocked turn",
						OccurredAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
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

			ctx := context.Background()
			err = engine.Sync(ctx)
			if err == nil || !errors.Is(err, tc.wantError) {
				t.Fatalf("first Sync error = %v, want %v", err, tc.wantError)
			}
			if calls.Load() != 1 {
				t.Fatalf("expected 1 upload attempt, got %d", calls.Load())
			}

			stage, pending, err := store.LoadOutbox(ctx, "src-block")
			if err != nil || !pending || stage.Blocked == nil {
				t.Fatalf("expected durable blocked outbox stage, got pending=%v stage=%+v err=%v", pending, stage, err)
			}
			if stage.Blocked.Kind != tc.wantKind || stage.Blocked.Status != tc.status || stage.Blocked.Code != "rejected_by_control" {
				t.Fatalf("unexpected block metadata: %+v", stage.Blocked)
			}

			// Subsequent Sync ticks MUST NOT busy-retry the blocked stage or advance the cursor.
			for range 3 {
				if err := engine.Sync(ctx); err != nil {
					t.Fatalf("blocked stage should not busy-retry on Sync: %v", err)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("blocked stage was busy-retried on Sync: calls=%d", calls.Load())
			}
			if cur, ok, _ := store.Load(ctx, "src-block"); ok && cur.CommittedOffset != 0 {
				t.Fatalf("blocked stage must never silently skip mixed/normal batch: cur=%+v", cur)
			}

			// Explicit Flush recovery unblocks and replays once Control accepts.
			allow.Store(true)
			if err := engine.Flush(ctx); err != nil {
				t.Fatalf("Flush recovery failed: %v", err)
			}
			if calls.Load() != 2 {
				t.Fatalf("expected Flush to retry once, calls=%d", calls.Load())
			}
			if stages, _ := store.ListOutbox(ctx); len(stages) != 0 {
				t.Fatalf("expected settled outbox after Flush, got %+v", stages)
			}
			if cur, ok, _ := store.Load(ctx, "src-block"); !ok || cur.CommittedOffset != 99 {
				t.Fatalf("cursor not committed after Flush recovery: ok=%v cur=%+v", ok, cur)
			}
		})
	}
}

// P2-3: Verify new optional wire fields (parent_entry_id, model,
// structured_payload, content_truncated, omitted_bytes, seeded_from_harness_kind),
// empty content_text on tool-only turns, PG int32 bounds, and Draft 7 schema conformance.
func TestIngestWireConformsToUpdatedSchemaWithNewFieldsAndInt32Bounds(t *testing.T) {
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

	src := BatchSource{
		InstanceID:            "11111111-1111-4111-8111-111111111111",
		HarnessKind:           "codex",
		NativeSessionID:       "sess-p23",
		Origin:                OriginSymmetryRun,
		RepositorySlug:        "org/repo",
		RunID:                 "22222222-2222-4222-8222-222222222222",
		SeedSourceSessionID:   "src-claude-1",
		SeedSourceHarnessKind: "claude",
		SeedIncarnationSeq:    1,
		SeedUpToTurnSeq:       2,
		StartedAt:             time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	}
	turns := []CollectedTurn{
		{
			SessionID:         "sess-p23",
			IncarnationSeq:    1,
			TurnSeq:           1,
			NativeEntryID:     "entry-1",
			ParentEntryID:     "entry-0",
			Role:              RoleAssistant,
			Model:             "claude-opus-5.5",
			ContentText:       "hello truncated",
			ContentSHA256:     hashHex([]byte("hello truncated")),
			StructuredPayload: json.RawMessage(`{"truncated":true,"omitted_bytes":512}`),
			ContentTruncated:  true,
			OmittedBytes:      512,
			OccurredAt:        time.Date(2026, 12, 1, 10, 0, 1, 0, time.UTC),
		},
		{
			SessionID:         "sess-p23",
			IncarnationSeq:    1,
			TurnSeq:           2,
			NativeEntryID:     "entry-2",
			ParentEntryID:     "entry-1",
			Role:              RoleToolCall,
			ToolName:          "read",
			ContentText:       "",
			ContentSHA256:     hashHex([]byte("")),
			StructuredPayload: json.RawMessage(`{"path":"daemon/cmd/symmetryd/main.go"}`),
			OccurredAt:        time.Date(2026, 12, 1, 10, 0, 2, 0, time.UTC),
		},
	}

	batches, err := EncodeIngestBatch(src, 1, turns)
	if err != nil {
		t.Fatalf("EncodeIngestBatch: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(batches))
	}

	req, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(batches[0].Payload))
	if err != nil {
		t.Fatalf("DecodeBoundedArchiveIngestRequest: %v", err)
	}
	rawJSON, err := encodeJSON(req)
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(doc); err != nil {
		t.Fatalf("encoded wire batch violates archive-ingest-request.schema.json: %v", err)
	}

	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(batches[0].Payload))
	if err != nil {
		t.Fatalf("DecodeBoundedIngestBatch: %v", err)
	}
	if decoded.Source.SeedSourceHarnessKind != "claude" {
		t.Fatalf("seeded_from_harness_kind lost: %+v", decoded.Source)
	}
	t0 := decoded.Turns[0]
	if t0.ParentEntryID != "entry-0" || t0.Model != "claude-opus-5.5" || !t0.ContentTruncated || t0.OmittedBytes != 512 {
		t.Fatalf("turn 0 metadata lost: %+v", t0)
	}
	if !strings.Contains(string(t0.StructuredPayload), `"omitted_bytes":512`) {
		t.Fatalf("turn 0 structured_payload lost: %s", t0.StructuredPayload)
	}
	t1 := decoded.Turns[1]
	if t1.ContentText != "" || !strings.Contains(string(t1.StructuredPayload), "main.go") {
		t.Fatalf("tool-only turn with empty content_text failed round-trip: %+v", t1)
	}

	// PG int32 upper bound checks on seed coordinates too.
	badSeed := src
	badSeed.SeedIncarnationSeq = MaxPGInt32 + 1
	if _, err := EncodeIngestBatch(badSeed, 1, turns[:1]); err == nil {
		t.Fatal("accepted seeded_from_incarnation_seq > MaxPGInt32")
	}
	badSeed = src
	badSeed.SeedUpToTurnSeq = MaxPGInt32 + 1
	if _, err := EncodeIngestBatch(badSeed, 1, turns[:1]); err == nil {
		t.Fatal("accepted seeded_up_to_turn_seq > MaxPGInt32")
	}
}

type countingProvider struct {
	ref         SourceRef
	mu          sync.Mutex
	discoveries int
	deltas      map[string]ParseDelta
}

func (p *countingProvider) Kind() string { return p.ref.Kind }
func (p *countingProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.discoveries++
	refs := make([]SourceRef, 0, len(p.deltas))
	for id := range p.deltas {
		r := p.ref
		r.SourceID = id
		r.NativeSessionID = "sess-" + id
		refs = append(refs, r)
	}
	return refs, nil
}
func (p *countingProvider) ParseIncremental(_ context.Context, ref SourceRef, cursor SourceCursor) (ParseDelta, error) {
	p.mu.Lock()
	delta := p.deltas[ref.SourceID]
	p.mu.Unlock()
	if cursor.CommittedOffset >= delta.NextOffset {
		return ParseDelta{IncarnationSeq: cursor.IncarnationSeq, NextOffset: cursor.CommittedOffset}, nil
	}
	return delta, nil
}
func (p *countingProvider) discoveryCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.discoveries
}

type stalledUploader struct {
	started chan struct{}
	release chan struct{}
}

func (u *stalledUploader) Upload(ctx context.Context, _ EncodedBatch) error {
	select {
	case u.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-u.release:
		return nil
	}
}

// P2-1: Stalled HTTP uploads MUST NOT starve authoritative discovery across
// rescan ticker periods.
func TestStalledUploadsDoNotBlockAuthoritativeDiscovery(t *testing.T) {
	store, err := OpenSQLiteCursorStore(filepath.Join(t.TempDir(), "collector.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	prov := &countingProvider{
		ref: SourceRef{Kind: "claude"},
		deltas: map[string]ParseDelta{
			"src-stalled": {
				IncarnationSeq: 1,
				NextOffset:     10,
				Turns: []TurnDraft{{
					Role:       RoleUser,
					Content:    "first stalled upload",
					OccurredAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
				}},
			},
		},
	}
	uploader := &stalledUploader{
		started: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	engine, err := NewEngine(EngineOptions{
		InstanceID:     "11111111-1111-4111-8111-111111111111",
		Providers:      []Provider{prov},
		Authority:      allowAllAuthority{},
		Scrubber:       noopScrubber{},
		Uploader:       uploader,
		Cursors:        store,
		RescanInterval: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx) }()

	// Wait until upload worker is blocked inside Upload().
	select {
	case <-uploader.started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("upload worker never started")
	}

	// Add a brand-new source while the upload for src-stalled is still blocked.
	prov.mu.Lock()
	prov.deltas["src-new"] = ParseDelta{
		IncarnationSeq: 1,
		NextOffset:     20,
		Turns: []TurnDraft{{
			Role:       RoleUser,
			Content:    "discovered while upload stalled",
			OccurredAt: time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC),
		}},
	}
	prov.mu.Unlock()

	// Authoritative discovery MUST continue ticking AND stage src-new even while
	// the upload goroutine remains completely stalled.
	deadline := time.Now().Add(3 * time.Second)
	stagedNew := false
	for time.Now().Before(deadline) {
		if _, ok, _ := store.LoadOutbox(context.Background(), "src-new"); ok && prov.discoveryCount() >= 3 {
			stagedNew = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	close(uploader.release)
	cancel()
	<-done

	if !stagedNew {
		t.Fatalf("stalled upload starved authoritative discovery: discoveries=%d", prov.discoveryCount())
	}
}

// P2-2: A transient failure or invalid ACK during explicit Flush recovery MUST
// keep the exact (source_id, stage_id) batch durably blocked so subsequent
// ordinary Sync passes do not resume busy-retrying it.
func TestFlushRecoveryKeepsBatchDurablyBlockedOnTransientOrInvalidAck(t *testing.T) {
	var mode atomic.Int32 // 0 = 422 permanent reject, 1 = 503 transient during Flush, 2 = invalid empty 200 during Flush, 3 = valid ACK
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"bad_record"}`))
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"transient_outage"}`))
		case 2:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.archive_ingest_response","batch_id":"11111111-1111-4111-8111-111111111111","replayed":false,"sessions":[]}`))
		default:
			req, err := DecodeBoundedArchiveIngestRequest(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write(validIngestAckForRequest(req))
		}
	}))
	defer server.Close()

	store, err := OpenSQLiteCursorStore(filepath.Join(t.TempDir(), "collector.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	uploader, err := NewHTTPUploader(HTTPUploaderOptions{BaseURL: server.URL, InstanceToken: "sym_inst_test"})
	if err != nil {
		t.Fatal(err)
	}
	prov := staticProvider{
		ref: SourceRef{Kind: "claude", SourceID: "src-p22", NativeSessionID: "sess-p22"},
		delta: ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     55,
			Turns: []TurnDraft{{
				Role:       RoleUser,
				Content:    "stay blocked on failed recovery",
				OccurredAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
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

	ctx := context.Background()
	if err := engine.Sync(ctx); !errors.Is(err, ErrTerminalReject) {
		t.Fatalf("expected initial terminal reject, got %v", err)
	}
	stage, ok, err := store.LoadOutbox(ctx, "src-p22")
	if err != nil || !ok || stage.Blocked == nil {
		t.Fatalf("expected durably blocked stage, got ok=%v stage=%+v err=%v", ok, stage, err)
	}
	origStageID := stage.StageID

	// ClearOutboxBlock with wrong stage_id MUST fail with ErrOutboxStageMismatch.
	if err := store.ClearOutboxBlock(ctx, "src-p22", "wrong-stage-id"); !errors.Is(err, ErrOutboxStageMismatch) {
		t.Fatalf("expected ErrOutboxStageMismatch for wrong stage_id, got %v", err)
	}

	// 1. Explicit Flush hits transient 503 -> stage MUST remain durably blocked!
	mode.Store(1)
	if err := engine.Flush(ctx); err == nil {
		t.Fatal("expected Flush to fail on 503")
	}
	stage, ok, err = store.LoadOutbox(ctx, "src-p22")
	if err != nil || !ok || stage.Blocked == nil || stage.StageID != origStageID {
		t.Fatalf("stage block was prematurely cleared on 503 during Flush: ok=%v stage=%+v err=%v", ok, stage, err)
	}

	// 2. Explicit Flush hits invalid 200 ACK -> stage MUST still remain durably blocked!
	mode.Store(2)
	if err := engine.Flush(ctx); err == nil {
		t.Fatal("expected Flush to fail on invalid ACK")
	}
	stage, ok, err = store.LoadOutbox(ctx, "src-p22")
	if err != nil || !ok || stage.Blocked == nil || stage.StageID != origStageID {
		t.Fatalf("stage block was prematurely cleared on invalid ACK during Flush: ok=%v stage=%+v err=%v", ok, stage, err)
	}

	// Ordinary Sync ticks MUST continue skipping the durably blocked stage.
	beforeSyncCalls := calls.Load()
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("ordinary Sync after failed Flush should skip blocked stage: %v", err)
	}
	if calls.Load() != beforeSyncCalls {
		t.Fatalf("ordinary Sync retried stage that should have remained blocked: before=%d after=%d", beforeSyncCalls, calls.Load())
	}

	// 3. Explicit Flush receives confirmed valid ACK -> clears block & settles outbox.
	mode.Store(3)
	if err := engine.Flush(ctx); err != nil {
		t.Fatalf("expected Flush with valid ACK to settle: %v", err)
	}
	if stages, _ := store.ListOutbox(ctx); len(stages) != 0 {
		t.Fatalf("expected empty outbox after valid Flush, got %+v", stages)
	}
}
