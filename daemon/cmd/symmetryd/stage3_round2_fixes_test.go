package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	// being uploaded, the resident launch path registers midPassSecret in the
	// in-memory registry AND writes Source B (or Source B is the second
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
	// The launch command registers the credential in the same resident registry
	// while the collector pass is already running.
	custodyFn = func() {
		processScrubRegistry.Record([]string{midPassSecret}, time.Hour)
	}

	opts := collectorOptions{
		Roots: []string{sourceRoot},
		// Pin WorktreeRoot so drainPendingOutbox on the second cold run
		// proves and uploads first-source's staged outbox BEFORE discoverSources
		// reads second-source (regardless of SHA-256 SourceID ordering).
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin, WorktreeRoot: repoDir}},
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
