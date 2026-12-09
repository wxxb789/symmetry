package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func batchTestTurns(count, contentSize int) []CollectedTurn {
	turns := make([]CollectedTurn, 0, count)
	for i := range count {
		content := strings.Repeat("a", contentSize)
		if contentSize == 0 {
			content = "x"
		}
		turns = append(turns, CollectedTurn{
			SessionID:      "session",
			IncarnationSeq: 1,
			TurnSeq:        i + 1,
			Role:           RoleAssistant,
			ContentText:    content,
			ContentSHA256:  hashHex([]byte(content)),
			OccurredAt:     time.Unix(int64(i), 0).UTC(),
		})
	}
	return turns
}

func TestEncodeIngestBatchSplitsTurnLimit(t *testing.T) {
	batches, err := EncodeIngestBatch("session", 1, batchTestTurns(250, 64))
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
	batches, err := EncodeIngestBatch("session", 1, batchTestTurns(120, MaxContentTextBytes))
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
	raw, _, err := marshalBatch("session", 1, turns)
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

func TestEncodeIngestBatchRoundTrip(t *testing.T) {
	turns := batchTestTurns(3, 32)
	turns[0].FilesTouched = []string{"control/lib/a.ex"}
	turns[0].FilesTouchedText = "control/lib/a.ex control lib a ex"
	turns[0].StructuredPayload = []byte(`{"exit_code":0}`)
	batches, err := EncodeIngestBatch("session", 1, turns)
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
		t.Fatalf("content digest mismatch")
	}
}

type countingReader struct {
	reader *bytes.Reader
	read   int
}

func (r *countingReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	r.read += n
	return n, err
}

func TestEngineRetriesAfterAckLossWithoutAdvancingCursor(t *testing.T) {
	provider := &stubProvider{
		ref: SourceRef{SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()},
		parse: func(_ context.Context, _ SourceRef, cursor SourceCursor) (ParseDelta, error) {
			if cursor.LastTurnSeq >= 2 {
				return ParseDelta{IncarnationSeq: 1, NextOffset: 100}, nil
			}
			return ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     100,
				Turns: []TurnDraft{
					{Role: RoleUser, Content: "one"},
					{Role: RoleAssistant, Content: "two"},
				},
			}, nil
		},
	}
	uploader := &flakyUploader{failFirst: true}
	store := NewMemoryCursorStore()
	engine, err := NewEngine(EngineOptions{Providers: []Provider{provider}, Uploader: uploader, Cursors: store})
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
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cursor, ok, err := store.Load(ctx, "src")
	if err != nil || !ok || cursor.LastTurnSeq != 2 || cursor.CommittedOffset != 100 {
		t.Fatalf("cursor not advanced: %#v ok=%v err=%v", cursor, ok, err)
	}
	if len(uploader.attempts) != 2 || uploader.attempts[0] != uploader.attempts[1] {
		t.Fatalf("retry batch id changed: %#v", uploader.attempts)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("committed batches = %d", len(uploader.batches))
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Turns[0].TurnSeq != 1 || decoded.Turns[1].TurnSeq != 2 {
		t.Fatalf("turn sequence gap: %#v", decoded.Turns)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("duplicate upload after ACK: %d", len(uploader.batches))
	}
}

func TestEngineAdvancesCursorForZeroTurnDeltaWithoutUpload(t *testing.T) {
	provider := &stubProvider{
		ref: SourceRef{SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()},
		parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{IncarnationSeq: 1, NextOffset: 42}, nil
		},
	}
	uploader := &flakyUploader{}
	store := NewMemoryCursorStore()
	engine, err := NewEngine(EngineOptions{Providers: []Provider{provider}, Uploader: uploader, Cursors: store})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	cursor, ok, err := store.Load(context.Background(), "src")
	if err != nil || !ok || cursor.CommittedOffset != 42 {
		t.Fatalf("cursor = %#v ok=%v err=%v", cursor, ok, err)
	}
	if len(uploader.attempts) != 0 {
		t.Fatalf("uploaded a zero-turn delta: %#v", uploader.attempts)
	}
}

func TestEngineRunWakesOnHintsAndStopsOnCancel(t *testing.T) {
	var calls atomic.Int64
	provider := &stubProvider{
		ref: SourceRef{SourceID: "src", NativeSessionID: "session", ModifiedAt: time.Unix(0, 0).UTC()},
		parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			calls.Add(1)
			return ParseDelta{IncarnationSeq: 1}, nil
		},
	}
	hints := make(chan struct{}, 1)
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Uploader:  &flakyUploader{},
		Cursors:   NewMemoryCursorStore(),
		Hints:     hints,
		Now:       func() time.Time { return time.Unix(0, 0) },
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

type stubProvider struct {
	ref   SourceRef
	parse func(context.Context, SourceRef, SourceCursor) (ParseDelta, error)
}

func (p *stubProvider) Kind() string { return "stub" }

func (p *stubProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	return []SourceRef{p.ref}, nil
}

func (p *stubProvider) ParseIncremental(
	ctx context.Context,
	ref SourceRef,
	cursor SourceCursor,
) (ParseDelta, error) {
	return p.parse(ctx, ref, cursor)
}

type flakyUploader struct {
	failFirst bool
	attempts  []string
	batches   []EncodedBatch
}

func (u *flakyUploader) Upload(_ context.Context, batch EncodedBatch) error {
	u.attempts = append(u.attempts, batch.BatchID)
	if u.failFirst {
		u.failFirst = false
		return errors.New("ack lost")
	}
	u.batches = append(u.batches, batch)
	return nil
}
