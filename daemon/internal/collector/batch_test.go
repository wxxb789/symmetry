package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testBatchSource() BatchSource {
	return BatchSource{HarnessKind: "claude_code", NativeSessionID: "session", Origin: OriginSymmetryRun}
}

func batchTestTurns(count, contentSize int) []CollectedTurn {
	turns := make([]CollectedTurn, 0, count)
	for index := range count {
		content := strings.Repeat("a", contentSize)
		if contentSize == 0 {
			content = "x"
		}
		turns = append(turns, CollectedTurn{
			SessionID:      "session",
			IncarnationSeq: 1,
			TurnSeq:        index + 1,
			Role:           RoleAssistant,
			ContentText:    content,
			ContentSHA256:  hashHex([]byte(content)),
			OccurredAt:     time.Unix(int64(index), 0).UTC(),
		})
	}
	return turns
}

func TestEncodeIngestBatchSplitsTurnLimit(t *testing.T) {
	batches, err := EncodeIngestBatch(testBatchSource(), 1, batchTestTurns(250, 64))
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 3 {
		t.Fatalf("batches = %d", len(batches))
	}
	total := 0
	lastSeq := 0
	for _, batch := range batches {
		if batch.TurnCount > MaxTurnsPerBatch {
			t.Fatalf("turn count = %d", batch.TurnCount)
		}
		decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(batch.Payload))
		if err != nil {
			t.Fatal(err)
		}
		if len(decoded.Turns) != batch.TurnCount {
			t.Fatalf("decoded turns = %d", len(decoded.Turns))
		}
		if decoded.Turns[0].TurnSeq != lastSeq+1 {
			t.Fatalf("turn sequence gap: %d after %d", decoded.Turns[0].TurnSeq, lastSeq)
		}
		lastSeq = decoded.Turns[len(decoded.Turns)-1].TurnSeq
		total += len(decoded.Turns)
	}
	if total != 250 || lastSeq != 250 {
		t.Fatalf("total = %d, last seq = %d", total, lastSeq)
	}
}

func TestEncodeIngestBatchSplitsDecompressedLimit(t *testing.T) {
	batches, err := EncodeIngestBatch(testBatchSource(), 1, batchTestTurns(120, MaxContentTextBytes))
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) < 2 {
		t.Fatalf("decompressed limit did not split: %d", len(batches))
	}
	total := 0
	for _, batch := range batches {
		if batch.DecompressedBytes > MaxBatchDecompressedBytes {
			t.Fatalf("decompressed = %d", batch.DecompressedBytes)
		}
		if batch.CompressedBytes > MaxBatchCompressedBytes {
			t.Fatalf("compressed = %d", batch.CompressedBytes)
		}
		decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(batch.Payload))
		if err != nil {
			t.Fatal(err)
		}
		total += len(decoded.Turns)
	}
	if total != 120 {
		t.Fatalf("total = %d", total)
	}
}

func TestEncodeIngestBatchRejectsMissingSourceIdentity(t *testing.T) {
	_, err := EncodeIngestBatch(BatchSource{NativeSessionID: "session"}, 1, batchTestTurns(1, 8))
	if !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("missing harness kind accepted: %v", err)
	}
	_, err = EncodeIngestBatch(BatchSource{HarnessKind: "test", Origin: OriginSymmetryRun}, 1, batchTestTurns(1, 8))
	if !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("missing native session accepted: %v", err)
	}
}

func TestDecodeBoundedIngestBatchRejectsZipBomb(t *testing.T) {
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 1<<20)
	for range 10 {
		if _, err := writer.Write(zeros); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if compressed.Len() >= 50<<10 {
		t.Fatalf("fixture is not a zip bomb: %d compressed bytes", compressed.Len())
	}
	counting := &countingReader{reader: bytes.NewReader(compressed.Bytes())}
	_, err = DecodeBoundedIngestBatch(counting)
	if !errors.Is(err, ErrDecompressedBatchTooLarge) {
		t.Fatalf("expected decompressed limit, got %v", err)
	}
	if counting.read > MaxBatchCompressedBytes+1 {
		t.Fatalf("read past compressed limit: %d", counting.read)
	}
}

func TestDecodeBoundedIngestBatchRejectsOversizedCompressedInput(t *testing.T) {
	payload := bytes.Repeat([]byte{0xff}, MaxBatchCompressedBytes+1)
	_, err := DecodeBoundedIngestBatch(bytes.NewReader(payload))
	if !errors.Is(err, ErrCompressedBatchTooLarge) {
		t.Fatalf("expected compressed limit, got %v", err)
	}
}

func TestDecodeBoundedIngestBatchRejectsTurnLimit(t *testing.T) {
	turns := batchTestTurns(MaxTurnsPerBatch+1, 8)
	raw, _, err := marshalBatch(testBatchSource(), 1, turns)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := compressPayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, err = DecodeBoundedIngestBatch(bytes.NewReader(compressed))
	if !errors.Is(err, ErrBatchTurnLimit) {
		t.Fatalf("expected turn limit, got %v", err)
	}
}

func TestDecodeBoundedIngestBatchRejectsPayloadCapViolation(t *testing.T) {
	turns := batchTestTurns(1, 8)
	turns[0].StructuredPayload = []byte(`{"value":"` + strings.Repeat("<", MaxStructuredPayloadBytes) + `"}`)
	if _, _, err := marshalBatch(testBatchSource(), 1, turns); !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("structured payload cap not enforced by encoder: %v", err)
	}
	// Also verify decoder rejects a crafted wire payload violating content_text cap.
	badReq := ArchiveIngestRequest{
		SchemaVersion: ArchiveIngestSchemaVersion,
		InstanceID:    DefaultInstanceID,
		Sessions: []ArchiveIngestSession{{
			NativeSessionID: "session",
			HarnessKind:     "claude_code",
			Origin:          OriginSymmetryRun,
			StartedAt:       "2026-01-01T00:00:00Z",
			LastActivityAt:  "2026-01-01T00:00:00Z",
			Turns: []ArchiveIngestTurn{{
				IncarnationSeq: 1,
				TurnSeq:        1,
				Role:           RoleAssistant,
				ContentText:    strings.Repeat("x", MaxContentTextBytes+1),
				ContentSHA256:  hashHex([]byte("x")),
			}},
		}},
	}
	raw, err := encodeJSON(badReq)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := compressPayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBoundedIngestBatch(bytes.NewReader(compressed)); !errors.Is(err, ErrInvalidBatch) {
		t.Fatalf("wire content_text cap not enforced by the decoder: %v", err)
	}
}

func TestEncodeIngestBatchRoundTrip(t *testing.T) {
	turns := batchTestTurns(3, 32)
	turns[0].FilesTouched = []string{"control/lib/a.ex"}
	turns[0].FilesTouchedText = "control/lib/a.ex control lib a ex"
	turns[0].StructuredPayload = []byte(`{"exit_code":0}`)
	batches, err := EncodeIngestBatch(testBatchSource(), 1, turns)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.BatchID != batches[0].BatchID || len(decoded.Turns) != 3 {
		t.Fatalf("round trip mismatch: %#v", decoded)
	}
	if decoded.Turns[0].ContentSHA256 != turns[0].ContentSHA256 {
		t.Fatal("content digest mismatch")
	}
	if decoded.Source.HarnessKind != "claude_code" || decoded.Source.Origin != OriginSymmetryRun {
		t.Fatalf("source binding lost: %#v", decoded.Source)
	}
}

func TestEncodeIngestBatchIsStableAcrossRepeats(t *testing.T) {
	turns := batchTestTurns(4, 512)
	first, err := EncodeIngestBatch(testBatchSource(), 1, turns)
	if err != nil {
		t.Fatal(err)
	}
	second, err := EncodeIngestBatch(testBatchSource(), 1, turns)
	if err != nil {
		t.Fatal(err)
	}
	if first[0].BatchID != second[0].BatchID || !bytes.Equal(first[0].Payload, second[0].Payload) {
		t.Fatal("encoding is not byte-stable")
	}
}

func TestReadBoundedCapacity(t *testing.T) {
	limit := 16
	input := strings.Repeat("a", limit*3)
	buffer, ok, err := readBounded(strings.NewReader(input), limit)
	if err != nil {
		t.Fatal(err)
	}
	if ok || len(buffer) != limit+1 {
		t.Fatalf("bounded read = %d ok=%v", len(buffer), ok)
	}
	buffer, ok, err = readBounded(strings.NewReader("short"), limit)
	if err != nil || !ok || string(buffer) != "short" {
		t.Fatalf("short read = %q ok=%v err=%v", buffer, ok, err)
	}
}

type countingReader struct {
	reader *bytes.Reader
	read   int
}

func (r *countingReader) Read(buffer []byte) (int, error) {
	read, err := r.reader.Read(buffer)
	r.read += read
	return read, err
}

func TestMemoryCursorStoreRejectsStaleRevision(t *testing.T) {
	store := NewMemoryCursorStore()
	ctx := context.Background()
	cursor := SourceCursor{SourceID: "src"}
	if err := store.Save(ctx, cursor, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, cursor, 0, nil); !errors.Is(err, ErrCursorConflict) {
		t.Fatalf("second insert reused revision zero: %v", err)
	}
	loaded, ok, err := store.Load(ctx, "src")
	if err != nil || !ok || loaded.Revision != 1 {
		t.Fatalf("stored cursor = %#v err=%v", loaded, err)
	}
	if err := store.Save(ctx, loaded, 0, nil); !errors.Is(err, ErrCursorConflict) {
		t.Fatalf("stale revision committed: %v", err)
	}
	if err := store.Save(ctx, loaded, loaded.Revision, nil); err != nil {
		t.Fatalf("current revision rejected: %v", err)
	}
}

type stubProvider struct {
	ref   SourceRef
	parse func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error)
	calls atomic.Int64
}

func (p *stubProvider) Kind() string { return "stub" }

func (p *stubProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return []SourceRef{p.ref}, nil
}

func (p *stubProvider) ParseIncremental(
	ctx context.Context,
	ref SourceRef,
	cursor SourceCursor,
	budget *PollBudget,
) (ParseDelta, error) {
	p.calls.Add(1)
	if p.parse == nil {
		return ParseDelta{IncarnationSeq: 1}, nil
	}
	return p.parse(ctx, ref, cursor, budget)
}

type flakyUploader struct {
	mu        sync.Mutex
	failures  int
	attempts  []string
	payloads  [][]byte
	batches   []EncodedBatch
	onAttempt func(EncodedBatch)
}

func (u *flakyUploader) Upload(_ context.Context, batch EncodedBatch) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.attempts = append(u.attempts, batch.BatchID)
	u.payloads = append(u.payloads, append([]byte(nil), batch.Payload...))
	if u.onAttempt != nil {
		u.onAttempt(batch)
	}
	if u.failures > 0 {
		u.failures--
		return errors.New("ack lost")
	}
	u.batches = append(u.batches, batch)
	return nil
}

func testAuthority(ref SourceRef) SourceAuthority {
	return AuthorityFunc(func(_ context.Context, candidate SourceRef) (Authorization, bool, error) {
		if candidate.SourceID != ref.SourceID {
			return Authorization{}, false, nil
		}
		return Authorization{
			Origin: OriginSymmetryRun, RepositorySlug: "symmetry", RunID: "run-1", WorktreeRoot: "",
		}, true, nil
	})
}

func TestEngineAckLossReplaysDurableBatchWhenSourceGrows(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()}
	var version atomic.Int64
	var compacted atomic.Bool
	provider := &stubProvider{ref: ref}
	provider.parse = func(_ context.Context, _ SourceRef, cursor SourceCursor, _ *PollBudget) (ParseDelta, error) {
		if cursor.LastTurnSeq >= 2 {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 100 + version.Load()}, nil
		}
		if compacted.Load() {
			return ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     50,
				Turns:          []TurnDraft{{Role: RoleUser, Content: "compacted"}},
			}, nil
		}
		return ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     100,
			Turns:          []TurnDraft{{Role: RoleUser, Content: "one"}, {Role: RoleAssistant, Content: "two"}},
		}, nil
	}
	store := NewMemoryCursorStore()
	var stagedBeforeSend atomic.Bool
	uploader := &flakyUploader{failures: 1, onAttempt: func(EncodedBatch) {
		if _, ok, err := store.LoadOutbox(context.Background(), "src"); err == nil && ok {
			stagedBeforeSend.Store(true)
		}
	}}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: uploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected first upload failure")
	}
	if _, ok, err := store.Load(ctx, "src"); err != nil || ok {
		t.Fatalf("cursor advanced after ACK loss: ok=%v err=%v", ok, err)
	}
	if !stagedBeforeSend.Load() {
		t.Fatal("batch was not staged before the first send")
	}
	staged, ok, err := store.LoadOutbox(ctx, "src")
	if err != nil || !ok || len(staged.Batches) != 1 {
		t.Fatalf("outbox not durable before the first send: %#v ok=%v err=%v", staged, ok, err)
	}
	version.Store(1)
	compacted.Store(true)
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(uploader.attempts) < 2 || uploader.attempts[0] != uploader.attempts[1] {
		t.Fatalf("replay changed the batch id: %#v", uploader.attempts)
	}
	if !bytes.Equal(uploader.payloads[0], uploader.payloads[1]) {
		t.Fatal("replay changed the staged bytes")
	}
	cursor, ok, err := store.Load(ctx, "src")
	if err != nil || !ok || cursor.LastTurnSeq < 2 {
		t.Fatalf("cursor not advanced: %#v ok=%v err=%v", cursor, ok, err)
	}
	if _, ok, _ := store.LoadOutbox(ctx, "src"); ok {
		t.Fatal("outbox not cleared after acknowledgement")
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("committed batches = %d", len(uploader.batches))
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Turns) != 2 || decoded.Turns[0].ContentText != "one" || decoded.Turns[1].ContentText != "two" {
		t.Fatalf("replayed batch followed the compacted source: %#v", decoded.Turns)
	}
}

func TestEngineReplaysOutboxAfterRestartBeforeReadingSource(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()}
	store := NewMemoryCursorStore()
	firstUploader := &flakyUploader{failures: 1}
	firstProvider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     10,
			Turns:          []TurnDraft{{Role: RoleUser, Content: "prompt"}},
		}, nil
	}}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{firstProvider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: firstUploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := engine.Sync(ctx); err == nil {
		t.Fatal("expected the first upload to fail")
	}

	restartedProvider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{
			IncarnationSeq: 1,
			NextOffset:     20,
			Turns:          []TurnDraft{{Role: RoleAssistant, Content: "later"}},
		}, nil
	}}
	secondUploader := &flakyUploader{}
	engine, err = NewEngine(EngineOptions{
		Providers: []Provider{restartedProvider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: secondUploader, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(secondUploader.attempts) == 0 || secondUploader.attempts[0] != firstUploader.attempts[0] {
		t.Fatalf("pending bytes were not replayed first: %#v", secondUploader.attempts)
	}
	if !bytes.Equal(secondUploader.payloads[0], firstUploader.payloads[0]) {
		t.Fatal("restart replay changed the staged bytes")
	}
	if len(secondUploader.batches) != 2 {
		t.Fatalf("batches after restart = %d", len(secondUploader.batches))
	}
}

func TestEngineSerializesConcurrentSync(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()}
	var concurrent atomic.Int64
	var overlap atomic.Bool
	release := make(chan struct{})
	provider := &stubProvider{ref: ref}
	provider.parse = func(ctx context.Context, _ SourceRef, _ SourceCursor, _ *PollBudget) (ParseDelta, error) {
		if concurrent.Add(1) > 1 {
			overlap.Store(true)
		}
		defer concurrent.Add(-1)
		select {
		case <-release:
		case <-ctx.Done():
			return ParseDelta{}, ctx.Err()
		}
		return ParseDelta{IncarnationSeq: 1, NextOffset: 1}, nil
	}
	store := NewMemoryCursorStore()
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: &flakyUploader{}, Cursors: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var wait sync.WaitGroup
	wait.Add(2)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			defer wait.Done()
			errs <- engine.Sync(ctx)
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if overlap.Load() {
		t.Fatal("two collector passes overlapped")
	}
}

func TestEngineAdvancesCursorForZeroTurnDeltaWithoutUpload(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()}
	provider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{IncarnationSeq: 1, NextOffset: 42}, nil
	}}
	uploader := &flakyUploader{}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: uploader, Cursors: NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	cursor, ok, err := engine.cursors.Load(context.Background(), "src")
	if err != nil || !ok || cursor.CommittedOffset != 42 {
		t.Fatalf("cursor = %#v ok=%v err=%v", cursor, ok, err)
	}
	if len(uploader.attempts) != 0 {
		t.Fatalf("uploaded a zero-turn delta: %#v", uploader.attempts)
	}
}

func TestEngineSkipsUnauthorizedSource(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session"}
	provider := &stubProvider{ref: ref}
	uploader := &flakyUploader{}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
			return Authorization{}, false, nil
		}),
		Uploader: uploader, Cursors: NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 0 || len(uploader.attempts) != 0 {
		t.Fatalf("unauthorized source was read: calls=%d uploads=%d", provider.calls.Load(), len(uploader.attempts))
	}
}

func TestEngineReportsUnsupportedRecords(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session"}
	provider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		return ParseDelta{IncarnationSeq: 1, Unsupported: 2}, nil
	}}
	var reported atomic.Int64
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: &flakyUploader{}, Cursors: NewMemoryCursorStore(),
		OnError: func(err error) {
			if errors.Is(err, ErrUnsupportedRecord) {
				reported.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reported.Load() != 1 {
		t.Fatalf("unsupported records were silent: %d", reported.Load())
	}
}

func TestEngineRunWakesOnHintsAndStopsOnCancel(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()}
	var calls atomic.Int64
	provider := &stubProvider{ref: ref, parse: func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error) {
		calls.Add(1)
		return ParseDelta{IncarnationSeq: 1}, nil
	}}
	hints := make(chan struct{}, 1)
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: &flakyUploader{},
		Cursors: NewMemoryCursorStore(), Hints: hints,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx) }()
	deadline := time.After(5 * time.Second)
	for calls.Load() < 1 {
		select {
		case <-deadline:
			t.Fatal("initial sync did not run")
		case <-time.After(10 * time.Millisecond):
		}
	}
	hints <- struct{}{}
	for calls.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("hint did not trigger a sync")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestSyncStopsBetweenSourcesOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	refs := []SourceRef{
		{Kind: "test", SourceID: "src-1", NativeSessionID: "s1"},
		{Kind: "test", SourceID: "src-2", NativeSessionID: "s2"},
	}
	provider := &multiRefProvider{refs: refs, parse: func(_ context.Context, ref SourceRef, _ SourceCursor, _ *PollBudget) (ParseDelta, error) {
		cancel()
		return ParseDelta{IncarnationSeq: 1}, nil
	}}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
			return Authorization{Origin: OriginSymmetryRun, RepositorySlug: "symmetry"}, true, nil
		}),
		Uploader: &flakyUploader{}, Cursors: NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = engine.Sync(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync returned %v", err)
	}
	if provider.parsedSources() != 1 {
		t.Fatalf("cancellation did not stop discovery/drain: %d sources parsed", provider.parsedSources())
	}
}

type multiRefProvider struct {
	refs  []SourceRef
	parse func(context.Context, SourceRef, SourceCursor, *PollBudget) (ParseDelta, error)
	mu    sync.Mutex
	seen  []string
}

func (p *multiRefProvider) Kind() string { return "multi" }

func (p *multiRefProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return p.refs, nil
}

func (p *multiRefProvider) ParseIncremental(
	ctx context.Context,
	ref SourceRef,
	cursor SourceCursor,
	budget *PollBudget,
) (ParseDelta, error) {
	p.mu.Lock()
	p.seen = append(p.seen, ref.SourceID)
	p.mu.Unlock()
	return p.parse(ctx, ref, cursor, budget)
}

func (p *multiRefProvider) parsedSources() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.seen)
}

func TestEngineKeepsSessionProvenanceStableAcrossDrainPasses(t *testing.T) {
	ref := SourceRef{Kind: "test", SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()}
	started := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	pass := 0
	provider := &stubProvider{ref: ref}
	provider.parse = func(_ context.Context, _ SourceRef, cursor SourceCursor, _ *PollBudget) (ParseDelta, error) {
		if pass == 0 {
			pass++
			return ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     1,
				More:           true,
				Session: &CollectedSession{
					HarnessKind: "test", HarnessVersion: "v1", NativeSessionID: "session",
					GitBranch: "main", Title: "work", StartedAt: started,
				},
				Turns: []TurnDraft{{Role: RoleUser, Content: "one"}},
			}, nil
		}
		return ParseDelta{IncarnationSeq: 1, NextOffset: 2, Turns: []TurnDraft{{Role: RoleAssistant, Content: "two"}}}, nil
	}
	uploader := &flakyUploader{}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider}, Scrubber: ScrubberFunc{},
		Authority: testAuthority(ref), Uploader: uploader, Cursors: NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("batches = %d", len(uploader.batches))
	}
	first, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	second, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first.Source, second.Source) {
		t.Fatalf("session provenance changed between passes: %#v vs %#v", first.Source, second.Source)
	}
	if second.Source.GitBranch != "main" || !second.Source.StartedAt.Equal(started) {
		t.Fatalf("session provenance lost: %#v", second.Source)
	}
}
