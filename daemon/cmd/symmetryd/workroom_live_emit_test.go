package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

// stalledLivePublish stalls every publish until the test releases it or the
// publish context ends, and records what actually reached the transport.
type stalledLivePublish struct {
	release chan struct{}
	entered chan struct{}
	once    sync.Once

	mu     sync.Mutex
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

func (publish *stalledLivePublish) RunChunk(ctx context.Context, chunk gen.RunChunk) error {
	if err := publish.stall(ctx); err != nil {
		return err
	}
	publish.mu.Lock()
	defer publish.mu.Unlock()
	publish.chunks = append(publish.chunks, chunk)
	return nil
}

func (publish *stalledLivePublish) snapshot() []gen.RunChunk {
	publish.mu.Lock()
	defer publish.mu.Unlock()
	return append([]gen.RunChunk(nil), publish.chunks...)
}

func emitterFor(publish livePublish) *liveWorkroomEmitter {
	return newLiveEmitter(func() (livePublish, error) { return publish, nil })
}

// A stalled transport must never backpressure the child's stdout drain, and the
// chunks that do reach the wire must carry gap-free ascending chunk_seq values.
func TestLiveWorkroomEmitterDropsInsteadOfBlocking(t *testing.T) {
	publish := newStalledLivePublish()
	emitter := emitterFor(publish)
	emitter.Chunk("run-1", "turn-1", "first")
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
	chunks := publish.snapshot()
	if len(chunks) != liveEmitQueueCap+1 {
		t.Fatalf("delivered %d chunks, want bounded queue capacity + initial = %d", len(chunks), liveEmitQueueCap+1)
	}
	for index, chunk := range chunks {
		if chunk.ChunkSeq != int64(index+1) {
			t.Fatalf("chunk %d carries chunk_seq %d, want a gap-free %d", index, chunk.ChunkSeq, index+1)
		}
		if index > 0 && chunk.Text != "delta" {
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
	chunks := publish.snapshot()
	if len(chunks) != 0 {
		t.Fatalf("closed emitter still delivered %+v", chunks)
	}
}

// scriptedLivePublish fails chosen RunChunk attempts and records both attempted
// and accepted frames, so tests can assert which chunk_seq each publish carried.
type scriptedLivePublish struct {
	fail func(attempt int, chunk gen.RunChunk) error
	seen chan struct{}

	mu        sync.Mutex
	attempts  int
	attempted []gen.RunChunk
	accepted  []gen.RunChunk
}

func newScriptedLivePublish(fail func(attempt int, chunk gen.RunChunk) error) *scriptedLivePublish {
	return &scriptedLivePublish{fail: fail, seen: make(chan struct{}, liveEmitQueueCap)}
}

func (publish *scriptedLivePublish) RunChunk(_ context.Context, chunk gen.RunChunk) error {
	publish.mu.Lock()
	publish.attempts++
	attempt := publish.attempts
	publish.attempted = append(publish.attempted, chunk)
	publish.mu.Unlock()
	var err error
	if publish.fail != nil {
		err = publish.fail(attempt, chunk)
	}
	publish.mu.Lock()
	if err == nil {
		publish.accepted = append(publish.accepted, chunk)
	}
	publish.mu.Unlock()
	publish.seen <- struct{}{}
	return err
}

func (publish *scriptedLivePublish) snapshot() (attempted, accepted []gen.RunChunk) {
	publish.mu.Lock()
	defer publish.mu.Unlock()
	return append([]gen.RunChunk(nil), publish.attempted...), append([]gen.RunChunk(nil), publish.accepted...)
}

func awaitLiveAttempts(t *testing.T, publish *scriptedLivePublish, want int) {
	t.Helper()
	for range want {
		select {
		case <-publish.seen:
		case <-time.After(5 * time.Second):
			attempted, _ := publish.snapshot()
			t.Fatalf("emitter worker stalled after %d publish attempts", len(attempted))
		}
	}
}

// A failed publish must not consume a chunk sequence: Control never saw that
// frame, so the next accepted chunk has to reuse the same chunk_seq or every
// later chunk of the turn is rejected with chunk_seq_gap.
func TestLiveWorkroomEmitterReusesChunkSeqAfterFailedPublish(t *testing.T) {
	publish := newScriptedLivePublish(func(attempt int, _ gen.RunChunk) error {
		if attempt == 2 {
			return errors.New("socket disconnected")
		}
		return nil
	})
	emitter := emitterFor(publish)
	for _, text := range []string{"one", "two", "three"} {
		emitter.Chunk("run-1", "turn-1", text)
	}
	awaitLiveAttempts(t, publish, 3)
	emitter.Close(time.Second)

	attempted, accepted := publish.snapshot()
	if len(attempted) != 3 || len(accepted) != 2 {
		t.Fatalf("attempted=%d accepted=%d, want 3 and 2", len(attempted), len(accepted))
	}
	for index, seq := range []int64{1, 2, 2} {
		if attempted[index].ChunkSeq != seq {
			t.Fatalf("attempt %d carried chunk_seq %d, want %d", index, attempted[index].ChunkSeq, seq)
		}
	}
	if accepted[0].ChunkSeq != 1 || accepted[0].Text != "one" || accepted[1].ChunkSeq != 2 || accepted[1].Text != "three" {
		t.Fatalf("accepted chunks = %+v", accepted)
	}
}

// A frame can reach Control even when its reply is lost to a timeout. Control
// then reports the watermark it expects; the emitter adopts it so the next chunk
// continues contiguously instead of replaying the rejected sequence all turn.
func TestLiveWorkroomEmitterAdoptsControlWatermarkAfterLostReply(t *testing.T) {
	publish := newScriptedLivePublish(func(attempt int, _ gen.RunChunk) error {
		switch attempt {
		case 1:
			return errors.New("push reply timed out")
		case 2:
			return &workroom.ChunkSeqGapError{Expected: 2}
		}
		return nil
	})
	emitter := emitterFor(publish)
	for _, text := range []string{"one", "two", "three"} {
		emitter.Chunk("run-1", "turn-1", text)
	}
	awaitLiveAttempts(t, publish, 3)
	emitter.Close(time.Second)

	attempted, accepted := publish.snapshot()
	if len(attempted) != 3 {
		t.Fatalf("attempted %d chunks, want 3", len(attempted))
	}
	for index, seq := range []int64{1, 1, 2} {
		if attempted[index].ChunkSeq != seq {
			t.Fatalf("attempt %d carried chunk_seq %d, want %d", index, attempted[index].ChunkSeq, seq)
		}
	}
	if len(accepted) != 1 || accepted[0].ChunkSeq != 2 || accepted[0].Text != "three" {
		t.Fatalf("accepted chunks = %+v", accepted)
	}
}

func TestHTTPScubbedDiffProjectionRedactsSecrets(t *testing.T) {
	const (
		secret = "sk-ant-live-diff-0123456789abcdef"
		taskID = "0193ad11-0000-7000-8000-000000000044"
		runID  = "0193ad11-0000-7000-8000-000000000011"
		claim  = "0193ad11-0000-7000-8000-000000000033"
		wtID   = "0193ad11-0000-7000-8000-000000000055"
		head   = "0123456789012345678901234567890123456789"
	)
	var seenBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPut || request.URL.Path != "/api/v2/tasks/"+taskID+"/diff" {
			http.NotFound(writer, request)
			return
		}
		if err := json.NewDecoder(request.Body).Decode(&seenBody); err != nil {
			t.Errorf("decode diff request: %v", err)
		}
		writer.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"task_id": taskID,
			"diff": map[string]any{
				"branch":        "main",
				"head":          head,
				"dirty":         true,
				"changed_paths": 2,
			},
		})
	}))
	defer server.Close()
	runtime := newTestRuntime(t, server, secret)

	snapshot := agentswitch.GitSnapshot{
		HEAD:         head,
		Branch:       "feature/" + secret,
		Dirty:        2,
		DiffStat:     "2 files changed " + secret,
		PatchPreview: "+token " + secret,
	}
	if err := pushScrubbedDiffProjection(context.Background(), runtime, taskID, runID, claim, wtID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", snapshot); err != nil {
		t.Fatalf("push diff projection: %v", err)
	}
	raw, err := json.Marshal(seenBody)
	if err != nil {
		t.Fatalf("marshal seen body: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("live diff projection leaked the registered secret: %s", raw)
	}
	if !strings.Contains(string(raw), "[REDACTED:") {
		t.Fatalf("live diff projection carries no redaction marker: %s", raw)
	}
	if seenBody["run_id"] != runID || seenBody["local_worktree_id"] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" ||
		seenBody["worktree_id"] != wtID || seenBody["claim_id"] != claim {
		t.Fatalf("projection identity was not preserved: %s", raw)
	}
}
