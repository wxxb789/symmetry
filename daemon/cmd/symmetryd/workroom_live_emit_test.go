package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
)

// stalledLivePublish stalls every publish until the test releases it or the
// publish context ends, and records what actually reached the transport.
type stalledLivePublish struct {
	release chan struct{}
	entered chan struct{}
	once    sync.Once

	mu     sync.Mutex
	turns  []gen.RunTurnStarted
	chunks []gen.RunChunk
}

func newStalledLivePublish() *stalledLivePublish {
	return &stalledLivePublish{release: make(chan struct{}), entered: make(chan struct{})}
}

func (publish *stalledLivePublish) stall(ctx context.Context) error {
	publish.once.Do(func() { close(publish.entered) })
	select {
	case <-publish.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (publish *stalledLivePublish) TurnStarted(ctx context.Context, started gen.RunTurnStarted) error {
	if err := publish.stall(ctx); err != nil {
		return err
	}
	publish.mu.Lock()
	defer publish.mu.Unlock()
	publish.turns = append(publish.turns, started)
	return nil
}

func (publish *stalledLivePublish) RunChunk(ctx context.Context, chunk gen.RunChunk) error {
	if err := publish.stall(ctx); err != nil {
		return err
	}
	publish.mu.Lock()
	defer publish.mu.Unlock()
	publish.chunks = append(publish.chunks, chunk)
	return nil
}

func (publish *stalledLivePublish) DiffUpdated(context.Context, gen.DiffProjectionRequest) error {
	return nil
}

func (publish *stalledLivePublish) snapshot() ([]gen.RunTurnStarted, []gen.RunChunk) {
	publish.mu.Lock()
	defer publish.mu.Unlock()
	return append([]gen.RunTurnStarted(nil), publish.turns...), append([]gen.RunChunk(nil), publish.chunks...)
}

func emitterFor(publish livePublish) *liveWorkroomEmitter {
	return newLiveEmitter(func() (livePublish, error) { return publish, nil })
}

// A stalled transport must never backpressure the child's stdout drain, and the
// chunks that do reach the wire must carry gap-free ascending chunk_seq values.
func TestLiveWorkroomEmitterDropsInsteadOfBlocking(t *testing.T) {
	publish := newStalledLivePublish()
	emitter := emitterFor(publish)
	emitter.TurnStarted("run-1", "turn-1")
	select {
	case <-publish.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("emitter worker never started publishing")
	}
	start := time.Now()
	for range 500 {
		emitter.Chunk("run-1", "turn-1", "delta")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("500 chunks against a stalled socket blocked for %s", elapsed)
	}
	close(publish.release)
	emitter.Close(2 * time.Second)
	turns, chunks := publish.snapshot()
	if len(turns) != 1 || turns[0].RunId != "run-1" || turns[0].TurnId != "turn-1" {
		t.Fatalf("turn_started frames = %+v", turns)
	}
	if len(chunks) != liveEmitQueueCap {
		t.Fatalf("delivered %d chunks, want the bounded queue capacity %d", len(chunks), liveEmitQueueCap)
	}
	for index, chunk := range chunks {
		if chunk.ChunkSeq != int64(index+1) {
			t.Fatalf("chunk %d carries chunk_seq %d, want a gap-free %d", index, chunk.ChunkSeq, index+1)
		}
		if chunk.Text != "delta" {
			t.Fatalf("chunk %d text = %q", index, chunk.Text)
		}
	}
}

// Close must stay bounded even while a publish is stuck, then reject new events.
func TestLiveWorkroomEmitterCloseIsBounded(t *testing.T) {
	publish := newStalledLivePublish()
	emitter := emitterFor(publish)
	emitter.Chunk("run-1", "turn-1", "first")
	select {
	case <-publish.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("emitter worker never started publishing")
	}
	start := time.Now()
	emitter.Close(50 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close against a stalled socket took %s", elapsed)
	}
	emitter.Close(time.Second)
	emitter.Chunk("run-1", "turn-1", "late")
	emitter.DiffUpdated(gen.DiffProjectionRequest{RunId: "run-1"})
	_, chunks := publish.snapshot()
	if len(chunks) != 0 {
		t.Fatalf("closed emitter still delivered %+v", chunks)
	}
}

func TestScrubbedLiveDiffProjectionRedactsSecrets(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	const secret = "sk-ant-live-diff-0123456789abcdef"
	runtime := newTestRuntime(t, server, secret)

	admitted := &control.AdmittedRun{RunID: "run-live-1", LocalWorktreeID: "wt-local"}
	snapshot := agentswitch.GitSnapshot{
		HEAD:         "deadbeef",
		Branch:       "feature/" + secret,
		Dirty:        2,
		DiffStat:     "2 files changed " + secret,
		PatchPreview: "+token " + secret,
	}
	projection, err := scrubbedLiveDiffProjection(runtime, admitted, "wt-physical", "launch-1", "rcpt-1", snapshot)
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	raw, err := json.Marshal(projection)
	if err != nil {
		t.Fatalf("marshal projection: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("live diff projection leaked the registered secret: %s", raw)
	}
	if !strings.Contains(string(raw), "[REDACTED:") {
		t.Fatalf("live diff projection carries no redaction marker: %s", raw)
	}
	if projection.RunId != "run-live-1" || projection.LocalWorktreeId != "wt-local" ||
		projection.PhysicalWorktreeId == nil || *projection.PhysicalWorktreeId != "wt-physical" ||
		projection.LaunchId != "launch-1" || projection.ReceiptId != "rcpt-1" {
		t.Fatalf("projection identity was not preserved: %s", raw)
	}
}

func TestShouldPublishLiveDiffSuppressesReadonlyTurns(t *testing.T) {
	snapshot := agentswitch.GitSnapshot{HEAD: "deadbeef"}
	if !shouldPublishLiveDiff("writer", snapshot) {
		t.Fatal("writer turn with a HEAD must publish the live diff")
	}
	if shouldPublishLiveDiff("readonly", snapshot) {
		t.Fatal("readonly turn must never publish a live diff")
	}
	if shouldPublishLiveDiff("writer", agentswitch.GitSnapshot{}) {
		t.Fatal("writer turn without a HEAD must not publish a live diff")
	}
}
