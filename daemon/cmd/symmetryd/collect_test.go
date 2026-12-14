package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type capturedIngest struct {
	BatchID string
	Repo    string
	Turns   []string
}

type ingestRecorder struct {
	mu       sync.Mutex
	batches  []capturedIngest
	attempts []string
	fail     atomic.Bool
}

func (r *ingestRecorder) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, request *http.Request) {
		reader, err := gzip.NewReader(request.Body)
		if err != nil {
			t.Errorf("ingest body is not gzip: %v", err)
			return
		}
		defer reader.Close()
		raw, _ := io.ReadAll(reader)
		var batch collector.ArchiveIngestRequest
		if err := json.Unmarshal(raw, &batch); err != nil {
			t.Errorf("decode ingest request: %v", err)
			return
		}
		captured := capturedIngest{BatchID: batch.BatchID}
		if len(batch.Sessions) > 0 {
			captured.Repo = batch.Sessions[0].RepositorySlug
		}

		r.mu.Lock()
		r.attempts = append(r.attempts, batch.BatchID)
		r.mu.Unlock()

		if r.fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
			return
		}

		for _, session := range batch.Sessions {
			for _, turn := range session.Turns {
				captured.Turns = append(captured.Turns, turn.ContentText)
			}
		}
		r.mu.Lock()
		r.batches = append(r.batches, captured)
		r.mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(validIngestAck(batch))
	}
}

func validIngestAck(req collector.ArchiveIngestRequest) []byte {
	sessions := make([]map[string]any, 0, len(req.Sessions))
	for si, s := range req.Sessions {
		turns := make([]map[string]any, 0, len(s.Turns))
		maxInc := 1
		for ti, tr := range s.Turns {
			if tr.IncarnationSeq > maxInc {
				maxInc = tr.IncarnationSeq
			}
			turns = append(turns, map[string]any{
				"turn_id":                "00000000-0000-4000-8000-" + hexUint48(uint64(si+1)<<32|uint64(ti+1)),
				"source_incarnation_seq": tr.IncarnationSeq,
				"incarnation_seq":        tr.IncarnationSeq,
				"turn_seq":               tr.TurnSeq,
				"replayed":               false,
			})
		}
		sessions = append(sessions, map[string]any{
			"session_id":        "aaaaaaaa-aaaa-4aaa-8aaa-" + hexUint48(uint64(si+1)),
			"harness_kind":      s.HarnessKind,
			"native_session_id": s.NativeSessionID,
			"incarnation_seq":   maxInc,
			"turns":             turns,
		})
	}
	ack, _ := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.archive_ingest_response",
		"batch_id":       req.BatchID,
		"replayed":       false,
		"sessions":       sessions,
	})
	return ack
}

func hexUint48(v uint64) string {
	const digits = "0123456789abcdef"
	var out [12]byte
	for i := 11; i >= 0; i-- {
		out[i] = digits[v&0xf]
		v >>= 4
	}
	return string(out[:])
}

func (r *ingestRecorder) attempted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.attempts))
	copy(out, r.attempts)
	return out
}

func (r *ingestRecorder) snapshot() []capturedIngest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]capturedIngest, len(r.batches))
	copy(out, r.batches)
	return out
}

func TestCollectOnceUploadsAndResumesFromSQLiteWithoutDuplicates(t *testing.T) {
	repoDir, origin := newGitRepository(t)
	sourceRoot := t.TempDir()
	sessionFile := filepath.Join(sourceRoot, "projects", "s1.jsonl")
	writeJSONL(t, sessionFile, claudeLine("u1", "s1", repoDir, "hello archive"))

	recorder := &ingestRecorder{}
	server := httptest.NewServer(recorder.handler(t))
	defer server.Close()

	statePath := filepath.Join(t.TempDir(), "state.db")
	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		Once:         true,
	}

	runCollectOnce(t, server.URL, statePath, opts)
	first := recorder.snapshot()
	if len(first) == 0 {
		t.Fatal("no ingest batch uploaded")
	}
	if !containsTurn(first[0].Turns, "hello archive") {
		t.Fatalf("first batch missing turn: %+v", first)
	}
	if first[0].Repo != "org/e2e" {
		t.Fatalf("repository attribution missing from ingest: %+v", first[0])
	}

	appendJSONL(t, sessionFile, claudeLine("a1", "s1", repoDir, "second turn"))

	runCollectOnce(t, server.URL, statePath, opts)
	all := recorder.snapshot()
	if len(all) < 2 {
		t.Fatalf("expected a second batch after append, got %+v", all)
	}
	second := all[len(all)-1]
	if containsTurn(second.Turns, "hello archive") {
		t.Fatalf("replayed an acknowledged turn after restart: %+v", second)
	}
	if !containsTurn(second.Turns, "second turn") {
		t.Fatalf("new turn not uploaded: %+v", second)
	}
}

func TestLostAckReplaysTheSameBatchIdempotently(t *testing.T) {
	repoDir, origin := newGitRepository(t)
	sourceRoot := t.TempDir()
	sessionFile := filepath.Join(sourceRoot, "projects", "s2.jsonl")
	writeJSONL(t, sessionFile, claudeLine("u1", "s2", repoDir, "ack loss turn"))

	recorder := &ingestRecorder{}
	recorder.fail.Store(true)
	server := httptest.NewServer(recorder.handler(t))
	defer server.Close()

	statePath := filepath.Join(t.TempDir(), "state.db")
	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		Once:         true,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	runtime := collectorRuntime(server.URL, statePath, t)
	err := runCollectLoop(ctx, runtime, opts, io.Discard)
	if err == nil {
		t.Fatal("expected the first pass to report the transient failure")
	}
	if len(recorder.snapshot()) != 0 {
		t.Fatal("rejected upload must not be recorded as acknowledged")
	}
	attempts := recorder.attempted()
	if len(attempts) != 1 {
		t.Fatalf("expected one rejected attempt, got %+v", attempts)
	}

	recorder.fail.Store(false)
	runCollectOnce(t, server.URL, statePath, opts)

	batches := recorder.snapshot()
	if len(batches) != 1 {
		t.Fatalf("expected one acknowledged batch, got %+v", batches)
	}
	if batches[0].BatchID != attempts[0] {
		t.Fatalf("lost ACK was not replayed with the same batch id: first=%s replay=%s", attempts[0], batches[0].BatchID)
	}
	if !containsTurn(batches[0].Turns, "ack loss turn") {
		t.Fatalf("replayed batch missing turn: %+v", batches)
	}

	runCollectOnce(t, server.URL, statePath, opts)
	after := recorder.snapshot()
	if len(after) != 1 {
		t.Fatalf("settled cursor re-uploaded the batch: %+v", after)
	}
}

func runCollectOnce(t *testing.T, controlURL, statePath string, opts collectorOptions) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := runCollectLoop(ctx, collectorRuntime(controlURL, statePath, t), opts, io.Discard); err != nil {
		t.Fatalf("collect pass: %v", err)
	}
}

func collectorRuntime(controlURL, statePath string, t *testing.T) *daemonRuntime {
	t.Helper()
	boundary := egress.New(scrubber.NewRegistry())
	if boundary == nil {
		t.Fatal("boundary unavailable")
	}
	store, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &daemonRuntime{
		enrollment: &state.Enrollment{InstanceID: "11111111-1111-4111-8111-111111111111", ControlURL: controlURL},
		store:      store,
		token:      "sym_inst_test",
		boundary:   boundary,
	}
}

func newGitRepository(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	origin := "https://example.com/org/e2e.git"
	run := func(args ...string) {
		command := exec.Command("git", args...)
		command.Dir = dir
		command.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
	}
	run("init", "-q")
	run("remote", "add", "origin", origin)
	return dir, origin
}

func claudeLine(uuid, sessionID, cwd, text string) string {
	payload := map[string]any{
		"type":      "user",
		"uuid":      uuid,
		"sessionId": sessionID,
		"cwd":       cwd,
		"gitBranch": "main",
		"timestamp": "2026-12-01T10:00:00Z",
		"message":   map[string]any{"role": "user", "content": text},
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded) + "\n"
}

func writeJSONL(t *testing.T, path, line string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func appendJSONL(t *testing.T, path, line string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	defer file.Close()
	if _, err := file.WriteString(line); err != nil {
		t.Fatalf("append: %v", err)
	}
}

func containsTurn(turns []string, target string) bool {
	for _, turn := range turns {
		if strings.Contains(turn, target) {
			return true
		}
	}
	return false
}

// A background collector pass and a concurrent `collect --once` build separate
// engines over one resident state.db. They must share the resident per-source
// lock set so one stage is never uploaded twice or advanced concurrently.
func TestConcurrentBackgroundAndOnceCollectorPassesSerializeSourceUpload(t *testing.T) {
	repoDir, origin := newGitRepository(t)
	sourceRoot := t.TempDir()
	sessionFile := filepath.Join(sourceRoot, "projects", "s3.jsonl")
	writeJSONL(t, sessionFile, claudeLine("u1", "s3", repoDir, "serialized upload turn"))

	recorder := &ingestRecorder{}
	inner := recorder.handler(t)
	var inFlight, maxInFlight atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		current := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			previous := maxInFlight.Load()
			if current <= previous || maxInFlight.CompareAndSwap(previous, current) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		inner(w, request)
	}))
	defer server.Close()

	statePath := filepath.Join(t.TempDir(), "state.db")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	runtime := collectorRuntime(server.URL, statePath, t)
	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		Once:         true,
	}
	background, backgroundStore, backgroundHints, err := buildCollector(ctx, runtime, opts)
	if err != nil {
		t.Fatalf("build background collector: %v", err)
	}
	defer func() {
		if backgroundHints != nil {
			_ = backgroundHints.Close()
		}
		_ = backgroundStore.Close()
	}()
	once, onceStore, onceHints, err := buildCollector(ctx, runtime, opts)
	if err != nil {
		t.Fatalf("build once collector: %v", err)
	}
	defer func() {
		if onceHints != nil {
			_ = onceHints.Close()
		}
		_ = onceStore.Close()
	}()

	// Stage one source without uploading, exactly like the background
	// discovery loop's decoupled pass.
	if err := background.DiscoverAndStage(ctx); err != nil {
		t.Fatalf("background discovery: %v", err)
	}
	var passes sync.WaitGroup
	passes.Add(2)
	passErrs := make(chan error, 2)
	go func() {
		defer passes.Done()
		passErrs <- background.UploadPending(ctx)
	}()
	go func() {
		defer passes.Done()
		passErrs <- once.Sync(ctx)
	}()
	passes.Wait()
	close(passErrs)
	for err := range passErrs {
		if err != nil {
			t.Fatalf("collector pass: %v", err)
		}
	}
	if max := maxInFlight.Load(); max != 1 {
		t.Fatalf("same source uploaded concurrently: max in-flight %d", max)
	}
	batches := recorder.snapshot()
	if len(batches) != 1 {
		t.Fatalf("same source stage uploaded %d times: %+v", len(batches), batches)
	}
	if !containsTurn(batches[0].Turns, "serialized upload turn") {
		t.Fatalf("uploaded batch missing turn: %+v", batches)
	}
}
