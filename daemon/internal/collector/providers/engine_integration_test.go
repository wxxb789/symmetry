package providers

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type recordingUploader struct {
	batches []collector.EncodedBatch
}

func (r *recordingUploader) Upload(_ context.Context, batch collector.EncodedBatch) error {
	r.batches = append(r.batches, batch)
	return nil
}

func TestEngineRewriteKeepsEarlierIncarnationImmutable(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "s1.jsonl")
	writeSession(t, path,
		`{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"original prompt"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"s1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":"original answer"}}`,
	)
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{Claude{}},
		Roots:     []string{root},
		Uploader:  uploader,
		Cursors:   collector.NewMemoryCursorStore(),
		Now:       func() time.Time { return time.Unix(0, 0).UTC() },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("first sync batches = %d", len(uploader.batches))
	}
	firstPayload := append([]byte(nil), uploader.batches[0].Payload...)
	first, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(firstPayload))
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Turns) != 2 || first.Turns[0].IncarnationSeq != 1 || first.Turns[1].TurnSeq != 2 {
		t.Fatalf("first batch = %#v", first.Turns)
	}

	writeSession(t, path,
		`{"type":"user","uuid":"u9","sessionId":"s1","timestamp":"2026-01-01T00:00:09Z","message":{"role":"user","content":"replacement"}}`,
	)
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("rewrite batches = %d", len(uploader.batches))
	}
	second, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Turns) != 1 || second.Turns[0].IncarnationSeq != 2 || second.Turns[0].TurnSeq != 1 {
		t.Fatalf("rewrite batch = %#v", second.Turns)
	}

	replayed, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(firstPayload))
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Turns[0].ContentText != "original prompt" ||
		replayed.Turns[1].ContentText != "original answer" ||
		replayed.Turns[0].IncarnationSeq != 1 {
		t.Fatalf("earlier incarnation mutated: %#v", replayed.Turns)
	}
}
