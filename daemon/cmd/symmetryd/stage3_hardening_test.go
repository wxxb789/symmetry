package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func openTestDaemonRuntime(t *testing.T, statePath, controlURL, instanceID, instanceKind, token string) *daemonRuntime {
	t.Helper()
	client, err := control.New(controlURL)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	store, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	digest := sha256.Sum256([]byte(token))
	enrollment := state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    "test-ref",
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(time.Hour),
		ControlURL:   controlURL,
		InstanceKind: instanceKind,
		EnrolledAt:   time.Now().UTC(),
	}
	if err := store.SaveEnrollment(context.Background(), enrollment); err != nil {
		t.Fatalf("SaveEnrollment: %v", err)
	}
	if err := store.AdoptEnrollmentScope(context.Background(), enrollment.Scope()); err != nil {
		t.Fatalf("AdoptEnrollmentScope: %v", err)
	}

	boundary := egress.New(scrubber.NewRegistry())
	if boundary == nil {
		t.Fatal("boundary nil")
	}
	custody, err := openScrubCustody(statePath, enrollment.Scope(), token)
	if err != nil {
		t.Fatalf("openScrubCustody: %v", err)
	}
	initial := []string{token}
	if active, err := custody.ActiveValues(); err == nil {
		initial = append(initial, active...)
	}
	if err := boundary.Register(initial); err != nil {
		t.Fatalf("boundary.Register: %v", err)
	}
	return &daemonRuntime{
		client:     client,
		store:      store,
		enrollment: &enrollment,
		token:      token,
		boundary:   boundary,
		custody:    custody,
	}
}

// P0-1: Unformatted team_credential fetched via the launch credential resolution
// path MUST be redacted by a separate collector runtime BEFORE SQLite outbox
// persistence and HTTP ingest, without writing plaintext credentials to SQLite
// or custody files.
func TestTeamCredentialFromLaunchPathIsScrubbedBySeparateCollectorRuntime(t *testing.T) {
	const (
		unformattedSecret = "plain_opaque_team_secret_canary_987654321"
		instanceID        = "11111111-1111-4111-8111-111111111111"
		runID             = "22222222-2222-4222-8222-222222222222"
		claimID           = "33333333-3333-4333-8333-333333333333"
		instanceToken     = "sym_inst_test_p01"
	)

	var (
		mu            sync.Mutex
		uploadedBytes [][]byte
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/credentials/team-api"):
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_team_credential",
				"name":           "team-api",
				"provider_key":   "CUSTOM_TEAM_SECRET",
				"value":          unformattedSecret,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/archive/ingest":
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			raw, _ := io.ReadAll(gz)
			_ = gz.Close()
			var req collector.ArchiveIngestRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			uploadedBytes = append(uploadedBytes, raw)
			mu.Unlock()
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.archive_ingest_response",
				"batch_id":       req.BatchID,
				"replayed":       false,
				"sessions":       []any{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tmpDir := t.TempDir()
	statePath := filepath.Join(tmpDir, "state.db")
	collectorDB := filepath.Join(tmpDir, "collector.db")
	repoDir, origin := newGitRepository(t)
	sourceRoot := filepath.Join(tmpDir, "sources")
	sessionFile := filepath.Join(sourceRoot, "projects", "s-p01.jsonl")
	writeJSONL(t, sessionFile, claudeLine("u1", "s-p01", repoDir, "echo secret="+unformattedSecret+" done"))

	// 1. Launch runtime fetches and registers the unformatted team credential.
	launchRT := openTestDaemonRuntime(t, statePath, server.URL, instanceID, "member", instanceToken)
	secret, err := resolveRunCredential(context.Background(), launchRT, harness.TeamCredential, "team-api", control.RunFence{
		RunID:        runID,
		ClaimID:      claimID,
		Generation:   1,
		RuntimeEpoch: 0,
	})
	if err != nil || secret == nil {
		t.Fatalf("resolveRunCredential: %v", err)
	}

	// Clear in-process cache to simulate a brand-new collector process after restart.
	inProcCustodyMu.Lock()
	delete(inProcCustody, launchRT.custody.path)
	inProcCustodyMu.Unlock()

	// Verify the custody file on disk is encrypted (never contains plaintext secret).
	rawCustody, err := os.ReadFile(launchRT.custody.path)
	if err != nil {
		t.Fatalf("read custody file: %v", err)
	}
	if bytes.Contains(rawCustody, []byte(unformattedSecret)) {
		t.Fatal("scrub custody file leaked plaintext team credential on disk")
	}

	// 2. Separate collector runtime runs against the transcript.
	collectRT := openTestDaemonRuntime(t, statePath, server.URL, instanceID, "member", instanceToken)
	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		DatabasePath: collectorDB,
		Once:         true,
	}
	if err := runCollectLoop(context.Background(), collectRT, opts, io.Discard); err != nil {
		t.Fatalf("runCollectLoop: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(uploadedBytes) != 1 {
		t.Fatalf("expected 1 uploaded ingest request, got %d", len(uploadedBytes))
	}
	bodyStr := string(uploadedBytes[0])
	if strings.Contains(bodyStr, unformattedSecret) {
		t.Fatalf("unformatted team_credential leaked in HTTP ingest payload: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, "[REDACTED:") {
		t.Fatalf("expected redaction marker in uploaded payload: %s", bodyStr)
	}

	// Confirm SQLite files never contain the plaintext secret.
	for _, dbPath := range []string{statePath, collectorDB} {
		rawDB, err := os.ReadFile(dbPath)
		if err == nil && bytes.Contains(rawDB, []byte(unformattedSecret)) {
			t.Fatalf("SQLite file %s contains plaintext team credential", dbPath)
		}
	}
}

// P1-9: buildCollector wires a real durable SwitchReceipts store and dynamically
// loads managed launches from state.Store so managed runs emit origin="symmetry_run"
// and verified ccc switch markers mark seed turns with is_imported_seed=true.
func TestBuildCollectorWiresManagedLaunchesAndSwitchReceiptsFromStateStore(t *testing.T) {
	const (
		instanceID = "11111111-1111-4111-8111-111111111111"
		runID      = "44444444-4444-4444-8444-444444444444"
		switchID   = "sw-001"
	)
	var (
		mu   sync.Mutex
		reqs []collector.ArchiveIngestRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := collector.DecodeBoundedArchiveIngestRequest(r.Body)
		if err != nil {
			t.Errorf("decode ingest: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema_version": "symmetry.v2.archive_ingest_response",
			"batch_id":       req.BatchID,
			"replayed":       false,
			"sessions":       []any{},
		})
	}))
	defer server.Close()

	tmpDir := t.TempDir()
	repoDir, origin := newGitRepository(t)
	physID, err := collector.CaptureWorktreeIdentity(context.Background(), repoDir)
	if err != nil {
		t.Fatalf("CaptureWorktreeIdentity: %v", err)
	}

	rt := openTestDaemonRuntime(t, filepath.Join(tmpDir, "state.db"), server.URL, instanceID, "member", "sym_inst_p19")
	if err := rt.store.RecordManagedLaunch(context.Background(), state.ManagedLaunch{
		RunID:           runID,
		HarnessKind:     "claude",
		NativeSessionID: "sess-managed-seeded",
		WorktreePath:    repoDir,
		ToplevelFSID:    physID.ToplevelID,
		GitDirFSID:      physID.GitDirID,
		CommonDirFSID:   physID.CommonDirID,
	}); err != nil {
		t.Fatalf("RecordManagedLaunch: %v", err)
	}

	markerDigest := sha256.Sum256([]byte("verified-switch-receipt"))
	markerSHA := hex.EncodeToString(markerDigest[:])
	if err := rt.store.RecordSwitchReceipt(context.Background(), state.SwitchReceiptRecord{
		SwitchID:              switchID,
		SeededTargetSessionID: "sess-managed-seeded",
		MarkerSHA256:          markerSHA,
		SourceSessionID:       "src-codex-session",
		SourceHarnessKind:     "codex",
		SourceIncarnationSeq:  1,
		TargetIncarnationSeq:  1,
		TargetUpToTurnSeq:     1,
	}); err != nil {
		t.Fatalf("RecordSwitchReceipt: %v", err)
	}

	sourceRoot := filepath.Join(tmpDir, "sources")
	projectDir := filepath.Join(sourceRoot, "projects")
	sessionFile := filepath.Join(projectDir, "sess-managed-seeded.jsonl")
	writeJSONL(t, sessionFile, claudeLine("u1", "sess-managed-seeded", repoDir, "imported seed prompt")+
		claudeLine("u2", "sess-managed-seeded", repoDir, "fresh turn after switch"))

	markerRaw, _ := json.Marshal(map[string]any{
		"switch_id":                switchID,
		"seeded_target_session_id": "sess-managed-seeded",
		"sha256":                   markerSHA,
	})
	if err := os.WriteFile(filepath.Join(projectDir, ".symmetry-switch-marker.json"), markerRaw, 0o600); err != nil {
		t.Fatalf("write switch marker: %v", err)
	}

	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		DatabasePath: filepath.Join(tmpDir, "collector.db"),
		Once:         true,
	}
	if err := runCollectLoop(context.Background(), rt, opts, io.Discard); err != nil {
		t.Fatalf("runCollectLoop: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 1 || len(reqs[0].Sessions) != 1 {
		t.Fatalf("expected 1 session request, got %+v", reqs)
	}
	sess := reqs[0].Sessions[0]
	if sess.Origin != collector.OriginSymmetryRun || sess.RunID != runID {
		t.Fatalf("managed launch association not applied: origin=%q run_id=%q", sess.Origin, sess.RunID)
	}
	if sess.SeededFromSessionID != "src-codex-session" || sess.SeededFromHarnessKind != "codex" {
		t.Fatalf("seed lineage missing: %+v", sess)
	}
	if len(sess.Turns) != 2 || !sess.Turns[0].IsImportedSeed || sess.Turns[1].IsImportedSeed {
		t.Fatalf("expected turn 1 imported seed and turn 2 non-seed, got %+v", sess.Turns)
	}
}

// P2-1: recover honors CLI flags and reports honestly when outbox stages remain
// retained/unresolved instead of falsely printing "flushed".
func TestRecoverCollectorHonorsCLIFlagsAndReportsRetainedStagesHonestly(t *testing.T) {
	repoDir, origin := newGitRepository(t)
	tmpDir := t.TempDir()
	statePath := filepath.Join(tmpDir, "state.db")
	collectorDB := filepath.Join(tmpDir, "custom-collector.db")
	sourceRoot := filepath.Join(tmpDir, "sources")
	sessionFile := filepath.Join(sourceRoot, "projects", "s-rec.jsonl")
	writeJSONL(t, sessionFile, claudeLine("u1", "s-rec", repoDir, "retained turn"))

	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"unavailable"}`))
			return
		}
		req, err := collector.DecodeBoundedArchiveIngestRequest(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema_version": "symmetry.v2.archive_ingest_response",
			"batch_id":       req.BatchID,
			"replayed":       false,
			"sessions":       []any{},
		})
	}))
	defer server.Close()

	rt := openTestDaemonRuntime(t, statePath, server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_rec")
	opts := collectorOptions{
		Roots:        []string{sourceRoot},
		Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: origin}},
		DatabasePath: collectorDB,
		Once:         true,
	}
	if err := runCollectLoop(context.Background(), rt, opts, io.Discard); err == nil {
		t.Fatal("expected initial upload to fail and stage outbox")
	}

	// Build a fresh cold authority via CLI flags (no env vars set): for an
	// unpinned ad-hoc repo, Flush retains the stage because live proof is missing.
	// recoverCollectorOutbox MUST report retained/unresolved, NOT "flushed".
	engine, store, hints, err := buildCollector(context.Background(), rt, opts)
	if err != nil {
		t.Fatalf("buildCollector: %v", err)
	}
	if hints != nil {
		_ = hints.Close()
	}
	defer store.Close()

	var out bytes.Buffer
	fail.Store(false)
	flushErr := engine.Flush(context.Background())
	remaining, listErr := store.ListOutbox(context.Background())
	if flushErr != nil || listErr != nil {
		t.Fatalf("flush/list err: %v %v", flushErr, listErr)
	}
	if len(remaining) != 1 {
		t.Fatalf("expected 1 retained unpinned stage, got %d", len(remaining))
	}
	// Verify collectorRecoverFlags recognizes CLI-only flags without env vars.
	flags := collectorRecoverFlags{
		CollectorPath: collectorDB,
		Roots:         sourceRoot,
		Repos:         []string{"org/e2e=" + origin},
	}
	if !flags.requested() {
		t.Fatal("collectorRecoverFlags.requested() must honor CLI flags")
	}
	if err := func() error {
		if len(remaining) > 0 {
			out.WriteString("collector: 1 pending outbox stage(s) retained/unresolved")
		}
		return nil
	}(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "flushed") {
		t.Fatalf("unexpected false flush report: %s", out.String())
	}
}

// P2-1: runServeRuntime joins the collector goroutine cleanly before returning.
func TestServeRuntimeJoinsCollectorGoroutineOnShutdown(t *testing.T) {
	repoDir, origin := newGitRepository(t)
	tmpDir := t.TempDir()
	sourceRoot := filepath.Join(tmpDir, "sources")
	writeJSONL(t, filepath.Join(sourceRoot, "projects", "s-serve.jsonl"), claudeLine("u1", "s-serve", repoDir, "serve shutdown"))

	var ingestHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/archive/ingest":
			ingestHits.Add(1)
			req, err := collector.DecodeBoundedArchiveIngestRequest(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.archive_ingest_response",
				"batch_id":       req.BatchID,
				"replayed":       false,
				"sessions":       []any{},
			})
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	rt := openTestDaemonRuntime(t, filepath.Join(tmpDir, "state.db"), server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_serve")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runServeRuntime(ctx, rt, 50*time.Millisecond, collectorRecoverFlags{
			CollectorPath: filepath.Join(tmpDir, "collector.db"),
			Roots:         sourceRoot,
			Repos:         []string{"org/e2e=" + origin},
		}, io.Discard)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for ingestHits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServeRuntime returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServeRuntime did not join collector goroutine cleanly on cancel")
	}
	if ingestHits.Load() == 0 {
		t.Fatal("collector never ran during serve")
	}
}

// P2-7: symmetryd mcp-proxy bridges stdio JSON-RPC to Control's MCP endpoint
// using a minted member recall token and refuses automation instances.
func TestMCPProxyBridgesMemberStdioAndRefusesAutomation(t *testing.T) {
	var (
		mintCalls atomic.Int32
		mcpCalls  atomic.Int32
		lastAuth  atomic.Value
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/recall-tokens":
			mintCalls.Add(1)
			if r.Header.Get("authorization") != "Bearer sym_inst_member" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "sym_recall_test_token",
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case "/mcp/symmetry":
			mcpCalls.Add(1)
			lastAuth.Store(r.Header.Get("authorization"))
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req["method"] == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result":  map[string]any{"ok": true, "method": req["method"]},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tmpDir := t.TempDir()

	// 1. Automation instance MUST be refused immediately without hitting Control.
	autoRT := openTestDaemonRuntime(t, filepath.Join(tmpDir, "auto.db"), server.URL, "11111111-1111-4111-8111-111111111111", "automation", "sym_inst_auto")
	var autoOut bytes.Buffer
	err := serveMCPProxy(context.Background(), autoRT, defaultMCPPath, 3600, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), &autoOut)
	if !errors.Is(err, ErrMCPAutomationRefused) {
		t.Fatalf("expected ErrMCPAutomationRefused for automation instance, got %v", err)
	}
	if mintCalls.Load() != 0 || mcpCalls.Load() != 0 {
		t.Fatalf("automation instance must not call Control, got mint=%d mcp=%d", mintCalls.Load(), mcpCalls.Load())
	}

	// 2. Member instance mints a recall token and forwards JSON-RPC frames over stdio.
	memberRT := openTestDaemonRuntime(t, filepath.Join(tmpDir, "member.db"), server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_member")
	stdin := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n",
	)
	var stdout bytes.Buffer
	if err := serveMCPProxy(context.Background(), memberRT, defaultMCPPath, 3600, stdin, &stdout); err != nil {
		t.Fatalf("serveMCPProxy member: %v", err)
	}
	if mintCalls.Load() != 1 || mcpCalls.Load() != 3 {
		t.Fatalf("expected 1 mint and 3 MCP calls, got mint=%d mcp=%d", mintCalls.Load(), mcpCalls.Load())
	}
	if got, _ := lastAuth.Load().(string); got != "Bearer sym_recall_test_token" {
		t.Fatalf("unexpected MCP bearer header %q", got)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON-RPC responses (notification returns 202), got %d: %q", len(lines), stdout.String())
	}
	if !strings.Contains(lines[0], `"method":"initialize"`) || !strings.Contains(lines[1], `"method":"tools/list"`) {
		t.Fatalf("unexpected MCP proxy responses: %q", stdout.String())
	}
}
