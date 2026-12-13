package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// P0-1(a): Concurrent cross-runtime/launch scrub custody updates under the OS
// file lock MUST NOT clobber each other (zero lost credentials).
func TestScrubCustodyConcurrentUpdatesUnderOSFileLockPreserveAllCredentials(t *testing.T) {
	tmpDir := t.TempDir()
	statePath := filepath.Join(tmpDir, "state.db")
	const (
		scope   = "scope-concurrent-p01"
		token   = "sym_inst_concurrent_p01"
		workers = 12
	)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// Distinct scrubCustody instances simulate overlapping CLI `launch`
			// processes sharing the same on-disk custody file without sharing
			// an in-process mutex.
			c := &scrubCustody{
				path: filepath.Join(tmpDir, "runtime", teamScrubFilePrefix+scope+".enc"),
				key:  deriveScrubCustodyKey(scope, token),
				now:  utcNow,
			}
			secret := fmt.Sprintf("opaque_team_secret_worker_%02d_xyz", idx)
			if err := c.RecordForRun(fmt.Sprintf("run-%02d", idx), []string{secret}, time.Hour); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent RecordForRun failed: %v", err)
	}

	reader := &scrubCustody{
		path: filepath.Join(tmpDir, "runtime", teamScrubFilePrefix+scope+".enc"),
		key:  deriveScrubCustodyKey(scope, token),
		now:  utcNow,
	}
	values, err := reader.ActiveValues()
	if err != nil {
		t.Fatalf("ActiveValues: %v", err)
	}
	if len(values) != workers {
		t.Fatalf("expected %d preserved credentials, got %d: %v", workers, len(values), values)
	}
	got := make(map[string]struct{}, len(values))
	for _, v := range values {
		got[v] = struct{}{}
	}
	for i := range workers {
		want := fmt.Sprintf("opaque_team_secret_worker_%02d_xyz", i)
		if _, ok := got[want]; !ok {
			t.Fatalf("lost credential %q under concurrent updates", want)
		}
	}
	_ = statePath
}

// P0-1(b): Corrupt/unreadable encrypted custody file on disk MUST fail closed
// (blocking transcript upload instead of silently uploading unscrubbed data).
func TestScrubCustodyCorruptFileFailsClosedAndBlocksUpload(t *testing.T) {
	var ingestHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ingestHits.Add(1)
		req, err := collector.DecodeBoundedArchiveIngestRequest(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(validIngestAck(req))
	}))
	defer server.Close()

	tmpDir := t.TempDir()
	repoDir, origin := newGitRepository(t)
	sourceRoot := filepath.Join(tmpDir, "sources")
	writeJSONL(t, filepath.Join(sourceRoot, "projects", "s-corrupt.jsonl"),
		claudeLine("u1", "s-corrupt", repoDir, "sensitive payload should never upload"))

	rt := openTestDaemonRuntime(t, filepath.Join(tmpDir, "state.db"), server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_corrupt")
	if err := rt.custody.Record([]string{"initial_secret_value_abc"}, time.Hour); err != nil {
		t.Fatalf("Record: %v", err)
	}

	// Corrupt the encrypted custody file on disk.
	if err := os.WriteFile(rt.custody.path, []byte("not-a-valid-gcm-ciphertext-blob-at-all"), 0o600); err != nil {
		t.Fatalf("corrupt custody file: %v", err)
	}

	if _, err := rt.custody.ActiveValues(); err == nil {
		t.Fatal("expected ActiveValues to fail closed on corrupt custody file")
	}

	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		DatabasePath: filepath.Join(tmpDir, "collector.db"),
		Once:         true,
	}
	if err := runCollectLoop(context.Background(), rt, opts, io.Discard); err == nil {
		t.Fatal("expected runCollectLoop to fail closed when custody file is corrupt")
	}
	if ingestHits.Load() != 0 {
		t.Fatalf("corrupt custody file MUST block upload, got %d uploads", ingestHits.Load())
	}
}

// P0-1(c): Active run credentials pinned in scrub custody are NOT evicted by
// short TTL or low cap while the run's writer lock remains active.
func TestScrubCustodyProtectsActiveRunCredentialsFromEviction(t *testing.T) {
	tmpDir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	activeRuns := map[string]struct{}{"run-active": {}}
	c := &scrubCustody{
		path:         filepath.Join(tmpDir, "runtime", "scrub-custody-active.enc"),
		key:          deriveScrubCustodyKey("scope-active", "sym_inst_active"),
		now:          func() time.Time { return now },
		activeRunIDs: func() (map[string]struct{}, error) { return activeRuns, nil },
	}
	if err := c.RecordForRun("run-active", []string{"active_run_secret_pinned_123"}, time.Minute); err != nil {
		t.Fatalf("RecordForRun active: %v", err)
	}
	if err := c.RecordForRun("run-finished", []string{"finished_run_secret_456"}, time.Minute); err != nil {
		t.Fatalf("RecordForRun finished: %v", err)
	}

	// Advance clock past TTL; active run credential MUST survive, finished expires.
	now = now.Add(2 * time.Hour)
	vals, err := c.ActiveValues()
	if err != nil {
		t.Fatalf("ActiveValues: %v", err)
	}
	if len(vals) != 1 || vals[0] != "active_run_secret_pinned_123" {
		t.Fatalf("expected only active run credential to survive TTL expiry, got %v", vals)
	}
}

// P0-1(d): A credential registered mid-pass (after Sync started draining an
// earlier source / pending outbox, BEFORE reading the next source) IS refreshed
// per-source and redacted before staging/upload.
func TestCredentialRegisteredMidPassIsRedactedBeforeReadingSource(t *testing.T) {
	const (
		midPassSecret = "midpass_opaque_team_secret_canary_777"
		instanceID    = "11111111-1111-4111-8111-111111111111"
		instanceToken = "sym_inst_midpass"
	)
	tmpDir := t.TempDir()
	statePath := filepath.Join(tmpDir, "state.db")
	repoDir, origin := newGitRepository(t)
	sourceRoot := filepath.Join(tmpDir, "sources")
	// Source A is already discovered before Sync begins; while Source A is
	// being uploaded, a separate launch process registers midPassSecret into
	// the encrypted custody file AND writes Source B (or Source B is the second
	// source in deterministic SourceID order). Use a pending outbox stage for
	// Source A so drainPendingOutbox uploads Source A first (triggering the
	// mid-pass credential registration) strictly before Source B is read and
	// scrubbed in the exact same Sync pass.
	writeJSONL(t, filepath.Join(sourceRoot, "projects", "first-source.jsonl"),
		claudeLine("u1", "first-source", repoDir, "first harmless source"))

	var (
		mu        sync.Mutex
		uploaded  []string
		failFirst atomic.Bool
		custodyFn func()
	)
	failFirst.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failFirst.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"stage_pending_outbox"}`))
			return
		}
		req, err := collector.DecodeBoundedArchiveIngestRequest(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(req)
		mu.Lock()
		uploaded = append(uploaded, string(raw))
		first := len(uploaded) == 1
		mu.Unlock()
		if first && custodyFn != nil {
			custodyFn()
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(validIngestAck(req))
	}))
	defer server.Close()

	collectRT := openTestDaemonRuntime(t, statePath, server.URL, instanceID, "member", instanceToken)
	// Separate custody handle simulating a concurrent `symmetryd launch` process.
	otherLaunchCustody := &scrubCustody{
		path: collectRT.custody.path,
		key:  collectRT.custody.key,
		now:  utcNow,
	}
	custodyFn = func() {
		if err := otherLaunchCustody.Record([]string{midPassSecret}, time.Hour); err != nil {
			t.Errorf("mid-pass Record: %v", err)
		}
	}

	opts := collectorOptions{
		Roots: []string{sourceRoot},
		// Pin WorktreeRoot so drainPendingOutbox on the second cold run
		// proves and uploads first-source's staged outbox BEFORE discoverSources
		// reads second-source (regardless of SHA-256 SourceID ordering).
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin, WorktreeRoot: repoDir}},
		DatabasePath: filepath.Join(tmpDir, "collector.db"),
		Once:         true,
	}
	// Stage first-source in outbox via a transient 503.
	if err := runCollectLoop(context.Background(), collectRT, opts, io.Discard); err == nil {
		t.Fatal("expected initial upload to fail transiently and stage outbox")
	}

	// Now add second-source and allow uploads: during the single Sync pass,
	// drainPendingOutbox uploads first-source FIRST, triggering otherLaunchCustody
	// to register midPassSecret AFTER the pass started and BEFORE second-source
	// is read/scrubbed.
	writeJSONL(t, filepath.Join(sourceRoot, "projects", "second-source.jsonl"),
		claudeLine("u2", "second-source", repoDir, "leaked secret="+midPassSecret+" end"))
	failFirst.Store(false)

	if err := runCollectLoop(context.Background(), collectRT, opts, io.Discard); err != nil {
		t.Fatalf("runCollectLoop: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(uploaded) != 2 {
		t.Fatalf("expected 2 uploaded batches, got %d", len(uploaded))
	}
	for i, body := range uploaded {
		if strings.Contains(body, midPassSecret) {
			t.Fatalf("batch[%d] leaked mid-pass registered secret: %s", i, body)
		}
	}
	if !strings.Contains(uploaded[1], "[REDACTED:") {
		t.Fatalf("expected redaction marker in second source batch, got: %s", uploaded[1])
	}
}

// P1-9: A managed launch recorded in state.Store AFTER buildCollector started
// MUST be recognized live as origin="symmetry_run" without restarting serve.
func TestBuildCollectorRecognizesManagedLaunchRecordedAfterStartup(t *testing.T) {
	const (
		instanceID = "11111111-1111-4111-8111-111111111111"
		runID      = "55555555-5555-4555-8555-555555555555"
	)
	var (
		mu   sync.Mutex
		reqs []collector.ArchiveIngestRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := collector.DecodeBoundedArchiveIngestRequest(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(validIngestAck(req))
	}))
	defer server.Close()

	tmpDir := t.TempDir()
	repoDir, origin := newGitRepository(t)
	physID, err := collector.CaptureWorktreeIdentity(context.Background(), repoDir)
	if err != nil {
		t.Fatalf("CaptureWorktreeIdentity: %v", err)
	}
	sourceRoot := filepath.Join(tmpDir, "sources")
	if err := os.MkdirAll(filepath.Join(sourceRoot, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}

	rt := openTestDaemonRuntime(t, filepath.Join(tmpDir, "state.db"), server.URL, instanceID, "member", "sym_inst_live_p19")
	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		DatabasePath: filepath.Join(tmpDir, "collector.db"),
	}

	// Build the collector BEFORE any managed launch exists in SQLite.
	engine, store, hints, err := buildCollector(context.Background(), rt, opts)
	if err != nil {
		t.Fatalf("buildCollector: %v", err)
	}
	if hints != nil {
		defer hints.Close()
	}
	defer store.Close()

	// Now record a managed launch AFTER buildCollector has already started.
	if err := rt.store.RecordManagedLaunch(context.Background(), state.ManagedLaunch{
		RunID:           runID,
		HarnessKind:     "claude_code",
		NativeSessionID: "sess-post-start",
		WorktreePath:    repoDir,
		ToplevelFSID:    physID.ToplevelID,
		GitDirFSID:      physID.GitDirID,
		CommonDirFSID:   physID.CommonDirID,
	}); err != nil {
		t.Fatalf("RecordManagedLaunch: %v", err)
	}
	writeJSONL(t, filepath.Join(sourceRoot, "projects", "sess-post-start.jsonl"),
		claudeLine("u1", "sess-post-start", repoDir, "launched after serve startup"))

	if err := engine.Sync(context.Background()); err != nil {
		t.Fatalf("engine.Sync: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 1 || len(reqs[0].Sessions) != 1 {
		t.Fatalf("expected 1 session request, got %+v", reqs)
	}
	sess := reqs[0].Sessions[0]
	if sess.Origin != collector.OriginSymmetryRun || sess.RunID != runID {
		t.Fatalf("post-startup managed launch was not recognized live: origin=%q run_id=%q", sess.Origin, sess.RunID)
	}
}

// P2-7: MCP proxy MUST register the minted Recall token in runtime.boundary
// AND scrub every JSON-RPC reply through runtime.boundary before writing to
// stdio so neither active team secrets nor the Recall token can leak.
func TestMCPProxyScrubsTeamSecretsAndRecallTokenBeforeStdioOutput(t *testing.T) {
	const (
		recallToken = "sym_recall_secret_token_canary_888"
		teamSecret  = "opaque_team_secret_canary_mcp_999"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/recall-tokens":
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      recallToken,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case "/mcp/symmetry":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result": map[string]any{
					"content": []map[string]any{{
						"type": "text",
						"text": "leaked team=" + teamSecret + " recall=" + recallToken + " ok",
					}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tmpDir := t.TempDir()
	rt := openTestDaemonRuntime(t, filepath.Join(tmpDir, "member.db"), server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_mcp_scrub")
	if err := rt.registerTeamSecret(teamSecret); err != nil {
		t.Fatalf("registerTeamSecret: %v", err)
	}

	var stdout bytes.Buffer
	stdin := strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"recall"}}` + "\n")
	if err := serveMCPProxy(context.Background(), rt, defaultMCPPath, 3600, stdin, &stdout); err != nil {
		t.Fatalf("serveMCPProxy: %v", err)
	}

	out := stdout.String()
	if strings.Contains(out, teamSecret) {
		t.Fatalf("MCP reply leaked active team secret to stdio: %s", out)
	}
	if strings.Contains(out, recallToken) {
		t.Fatalf("MCP reply leaked minted Recall token to stdio: %s", out)
	}
	if !strings.Contains(out, "[REDACTED:") {
		t.Fatalf("expected redaction markers in scrubbed MCP reply, got: %s", out)
	}
	// Verify valid JSON-RPC envelope survived scrubbing.
	var decoded map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &decoded); err != nil {
		t.Fatalf("scrubbed MCP reply is not valid JSON: %v (%s)", err, out)
	}
	if decoded["jsonrpc"] != "2.0" {
		t.Fatalf("unexpected jsonrpc envelope: %+v", decoded)
	}
}
