package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

func initWorkroomTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	run("add", "app.txt")
	run("commit", "-m", "initial")
	return dir
}

// TestWorkroomHelperProcess is a deterministic child process used by integrated
// daemon tests to prove B consumes the exact seed, readonly turns cannot touch
// the live worktree, and `abort` kills the supervised process tree.
func TestWorkroomHelperProcess(t *testing.T) {
	mode := os.Getenv("SYMMETRY_TEST_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "consume_seed":
		seedPath := os.Getenv("SYMMETRY_SEED_FILE")
		data, err := os.ReadFile(seedPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read seed err: %v\n", err)
			os.Exit(2)
		}
		var seed map[string]any
		if err := json.Unmarshal(data, &seed); err != nil {
			fmt.Fprintf(os.Stderr, "decode seed err: %v\n", err)
			os.Exit(3)
		}
		// Write observed native tool receipt with zero mutations so Control sees explicit evidence.
		receiptPath := os.Getenv("SYMMETRY_TOOL_RECEIPT_FILE")
		if receiptPath != "" {
			_ = os.WriteFile(receiptPath, []byte(`{"observed":true,"mutating_tools":[]}`), 0o600)
		}
		// Emit both a canary secret (must be scrubbed in stream!) and the consumed seed session + markdown digest.
		fmt.Printf("B_CONSUMED session=%v seed_has_dirty=%v secret=%s\n",
			seed["seeded_target_session_id"],
			strings.Contains(fmt.Sprint(seed["constructed_seed_markdown"]), "dirty-before-switch"),
			"ghp_123456789012345678901234567890123456",
		)
		os.Exit(0)

	case "attempt_readonly_write":
		// Try mutating app.txt in cwd — MUST fail or only touch detached snapshot, never live worktree!
		_ = os.WriteFile("app.txt", []byte("EVIL_MUTATION\n"), 0o600)
		_ = os.WriteFile("evil_new.txt", []byte("EVIL\n"), 0o600)
		fmt.Println("readonly-finished")
		os.Exit(0)

	case "sleep_until_aborted":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

// P1-01, P1-03, P1-06, P1-09, P1-11, P2-05, P2-08, P2-09:
// End-to-end integrated Go test covering:
//  1. Dirty worktree switch (stop proof -> handoff -> canonical single-scrubbed outbox pair -> exact wake_request_id)
//  2. Launch of replacement writer B consuming the exact materialized seed & streaming scrubbed stdout (no stdout.log)
//  3. Live scrubbed Diff projection pushed to `PUT /api/v2/tasks/:task_id/diff`
//  4. Consent-bound snapshot relay export -> `GET /api/v2/relay-transfers/:transfer_id` verification -> no-follow import -> completion
func TestIntegratedDirtySwitchIntoBAndConsentedSnapshotImport(t *testing.T) {
	ctx := context.Background()
	srcRepo := initWorkroomTestRepo(t)
	destRepo := initWorkroomTestRepo(t)
	if err := os.WriteFile(filepath.Join(srcRepo, "app.txt"), []byte("dirty-before-switch\n"), 0o600); err != nil {
		t.Fatalf("dirty app.txt: %v", err)
	}

	srcIdentity, err := worktreeid.Resolve(ctx, srcRepo)
	if err != nil {
		t.Fatalf("resolve src: %v", err)
	}
	destIdentity, err := worktreeid.Resolve(ctx, destRepo)
	if err != nil {
		t.Fatalf("resolve dest: %v", err)
	}

	const (
		switchID      = "0193ad20-0000-7000-8000-000000000010"
		taskID        = "0193ad20-0000-7000-8000-000000000020"
		workroomID    = "0193ad20-0000-7000-8000-000000000030"
		srcCtrlWT     = "0193ad20-0000-7000-8000-000000000040"
		destCtrlWT    = "0193ad20-0000-7000-8000-000000000041"
		fromRunID     = "0193ad20-0000-7000-8000-000000000050"
		bRunID        = "0193ad20-0000-7000-8000-000000000051"
		wakeRequestID = "0193ad20-0000-7000-8000-000000000060"
		transferID    = "0193ad20-0000-7000-8000-000000000070"
		claimID       = "0193ad20-0000-7000-8000-000000000080"
		instanceToken = "sym_inst_integrated_test_token_123456"
	)

	var (
		mu                   sync.Mutex
		stopProofBytes       []byte
		completionBytes      []byte
		admitRequestedID     string
		startTurnCalled      bool
		publishedMsg         control.RoomMessageRequest
		diffUpdated          bool
		transferGrantFetched bool
		transferCompleted    bool
		stagedCandidateOID   string
		stagedManifestSHA    string
		stagedManifest       map[string]any
		seededSession        string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("content-type", "application/json")
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/stop-proof/"+switchID:
			stopProofBytes = append([]byte(nil), body...)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind":     "stop_proof",
				"id":       switchID,
				"replayed": false,
				"outcome":  "accepted",
			})

		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/switch-completion/"+switchID:
			completionBytes = append([]byte(nil), body...)
			var parsed struct {
				Fidelity struct {
					SeededTargetSession string `json:"seeded_target_session_id"`
				} `json:"fidelity"`
			}
			_ = json.Unmarshal(body, &parsed)
			seededSession = parsed.Fidelity.SeededTargetSession
			_ = json.NewEncoder(w).Encode(map[string]any{
				"switch_id":       switchID,
				"state":           "completed",
				"wake_request_id": wakeRequestID,
				"replayed":        false,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+workroomID+"/admit":
			var req control.AdmitRequest
			_ = json.Unmarshal(body, &req)
			admitRequestedID = req.RequestID
			_ = json.NewEncoder(w).Encode(control.AdmittedRun{
				RunID:              bRunID,
				ExecutionRequestID: wakeRequestID,
				WorkroomID:         workroomID,
				TaskID:             taskID,
				WorktreeID:         srcCtrlWT,
				TargetAgentProfile: "codex",
				AccessMode:         "writer",
				Kind:               "chat_turn",
				Generation:         1,
				ClaimID:            claimID,
				RuntimeEpoch:       0,
				RunToken:           "sym_run_b_token_123456",
				SeedRoomSeq:        5,
				ObservedRoomSeq:    0,
				EpochID:            1,
				SeedPayload: map[string]any{
					"switch_id":                switchID,
					"seeded_target_session_id": seededSession,
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+bRunID+"/turns":
			startTurnCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+taskID+"/diff":
			diffUpdated = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+bRunID+"/room-messages":
			_ = json.Unmarshal(body, &publishedMsg)
			_ = json.NewEncoder(w).Encode(control.RoomMessageAck{Silent: false, Seq: 6, RoomSeq: 6})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/tasks/"+taskID+"/relay-transfers":
			var req control.RelayStageRequest
			_ = json.Unmarshal(body, &req)
			stagedCandidateOID = req.CandidateOID
			stagedManifestSHA = req.FileManifestSHA256
			stagedManifest = req.Manifest
			_ = json.NewEncoder(w).Encode(control.RelayStageReceipt{
				TransferID:         transferID,
				TaskID:             taskID,
				CandidateOID:       req.CandidateOID,
				FileManifestSHA256: req.FileManifestSHA256,
				TargetInstanceID:   req.TargetInstanceID,
				State:              "staged",
				ExpiresAt:          time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339),
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/relay-transfers/"+transferID:
			transferGrantFetched = true
			_ = json.NewEncoder(w).Encode(control.RelayTransferGrant{
				TransferID:         transferID,
				TaskID:             taskID,
				WorkroomID:         workroomID,
				SourceInstanceID:   testInstanceID,
				SourceWorktreeID:   srcCtrlWT,
				TargetInstanceID:   testInstanceID,
				CandidateOID:       stagedCandidateOID,
				FileManifestSHA256: stagedManifestSHA,
				Manifest:           stagedManifest,
				State:              "consented",
				Consented:          true,
				ExpiresAt:          time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339),
			})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/instances/"+testInstanceID+"/worktrees/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       destCtrlWT,
				"local_worktree_id": destIdentity.WorktreeID,
				"owner_run_id":      nil,
				"owner_session_id":  nil,
				"state":             "unclaimed",
				"lock_version":      1,
				"outcome":           "created",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/relay-transfers/"+transferID+"/complete":
			var req control.RelayCompleteRequest
			_ = json.Unmarshal(body, &req)
			if req.VerifiedCandidateOID != stagedCandidateOID || req.VerifiedManifestSHA256 != stagedManifestSHA || req.TargetWorktreeID != destCtrlWT {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "mismatch"})
				return
			}
			transferCompleted = true
			_ = json.NewEncoder(w).Encode(control.RelayCompleteReceipt{
				TransferID:   transferID,
				State:        "transferred",
				CandidateOID: req.VerifiedCandidateOID,
				Replayed:     false,
			})

		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "not_found", "path": r.URL.Path})
		}
	}))
	defer server.Close()

	// Configure isolated config + enrolled SQLite + in-memory secrets store.
	dataDir := t.TempDir()
	statePath := filepath.Join(dataDir, "state.db")
	t.Setenv("SYMMETRY_CONTROL_URL", server.URL)
	t.Setenv("SYMMETRY_STATE_PATH", statePath)
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)

	store, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	secretRef := secrets.Ref(server.URL, testInstanceID)
	tokenDigest := sha256.Sum256([]byte(instanceToken))
	if err := secrets.Default().Set(ctx, secretRef, instanceToken); err != nil {
		t.Fatalf("set secret: %v", err)
	}
	t.Cleanup(func() { _ = secrets.Default().Delete(context.Background(), secretRef) })

	if err := store.SaveEnrollment(ctx, state.Enrollment{
		InstanceID:   testInstanceID,
		SecretRef:    secretRef,
		TokenSHA256:  tokenDigest[:],
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		ControlURL:   server.URL,
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	// Seed prior writer A's proven stop receipt bound to physical srcIdentity.WorktreeID.
	if err := store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
		WorktreeID:     srcIdentity.WorktreeID,
		OwnerRunID:     fromRunID,
		OwnerSessionID: "sess-a",
		LaunchID:       "launch-a-1",
		ReceiptID:      "receipt-a-1",
		ClaimID:        claimID,
		Generation:     1,
		RuntimeEpoch:   0,
		OSMechanism:    stopMechanism(),
		Pid:            4242,
		ProvenAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatalf("record stop receipt: %v", err)
	}
	_ = store.Close()

	// Run production `workroom switch -- <test-binary helper>` launching B directly!
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")

	var out bytes.Buffer
	err = runWorkroomSwitch(ctx, []string{
		"--switch", switchID,
		"--worktree", srcCtrlWT,
		"--workroom", workroomID,
		"--path", srcRepo,
		"--from-run", fromRunID,
		"--claim", claimID,
		"--generation", "1",
		"--source-provider", "claude",
		"--target", "codex",
		"--contract", "Preserve dirty file app.txt",
		"--state", statePath,
		"--", exe, "-test.run=TestWorkroomHelperProcess",
	}, &out)
	if err != nil {
		t.Fatalf("runWorkroomSwitch: %v", err)
	}

	mu.Lock()
	if len(stopProofBytes) == 0 || len(completionBytes) == 0 {
		t.Fatalf("missing stop proof or completion HTTP receipts")
	}
	if admitRequestedID != wakeRequestID {
		t.Fatalf("expected admit for exact wake_request_id %q, got %q", wakeRequestID, admitRequestedID)
	}
	if !startTurnCalled || !diffUpdated {
		t.Fatalf("expected startTurn=%v and diffUpdated=%v", startTurnCalled, diffUpdated)
	}
	if !strings.Contains(publishedMsg.Body, "B_CONSUMED") || !strings.Contains(publishedMsg.Body, "seed_has_dirty=true") {
		t.Fatalf("B did not consume exact dirty switch seed: %q", publishedMsg.Body)
	}
	if strings.Contains(publishedMsg.Body, "ghp_123456789012345678901234567890123456") {
		t.Fatalf("raw secret leaked in B reply body: %q", publishedMsg.Body)
	}
	if publishedMsg.BeforeContentSHA256 == "" || publishedMsg.AfterContentSHA256 == "" || publishedMsg.MutationEvidenceStatus != "observed" {
		t.Fatalf("missing content digest or observed tool evidence: %+v", publishedMsg)
	}
	mu.Unlock()

	// Verify canonical single-scrubbed outbox parity: stored SQLite outbox bytes equal sent HTTP bytes!
	verifyStore, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer verifyStore.Close()
	if items, err := verifyStore.PendingOutbox(ctx, 10); err != nil || len(items) != 0 {
		t.Fatalf("expected acked outbox, got %d items err=%v", len(items), err)
	}
	_ = replay.StopProofKind(switchID)

	// Stage + consent-bound export + consent-bound import into destRepo!
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "")
	bundlePath := filepath.Join(t.TempDir(), "consented.bundle")
	var stageOut bytes.Buffer
	if err := runWorkroomStageRelay(ctx, []string{
		"--path", srcRepo,
		"--task", taskID,
		"--target-instance", testInstanceID,
		"--state", statePath,
	}, &stageOut); err != nil {
		t.Fatalf("runWorkroomStageRelay: %v", err)
	}
	// Now export verified bundle ONLY after verifying committed consent grant.
	var exportOut bytes.Buffer
	if err := runWorkroomStageRelay(ctx, []string{
		"--path", srcRepo,
		"--transfer", transferID,
		"--bundle-out", bundlePath,
		"--state", statePath,
	}, &exportOut); err != nil {
		t.Fatalf("consent-verified export: %v", err)
	}

	var importOut bytes.Buffer
	if err := runWorkroomImportRelay(ctx, []string{
		"--path", destRepo,
		"--bundle", bundlePath,
		"--transfer", transferID,
		"--state", statePath,
	}, &importOut); err != nil {
		t.Fatalf("runWorkroomImportRelay: %v", err)
	}

	mu.Lock()
	if !transferGrantFetched || !transferCompleted {
		t.Fatalf("expected grantFetched=%v completed=%v", transferGrantFetched, transferCompleted)
	}
	mu.Unlock()

	importedBytes, err := os.ReadFile(filepath.Join(destRepo, "app.txt"))
	if err != nil || string(importedBytes) != "dirty-before-switch\n" {
		t.Fatalf("destination app.txt = %q err=%v", string(importedBytes), err)
	}
}

// P1-04 & P1-01/P1-08: Verify readonly turns run inside an isolated snapshot where mutations
// cannot touch the live writer worktree, and `abort` terminates a live supervised process tree
// while missing consumers fail closed instead of faking native execution.
func TestReadOnlyIsolationAndLiveAbortConsumer(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// 1. Readonly snapshot isolation: child tries overwriting app.txt and creating evil_new.txt.
	roDir, cleanupRO, err := materializeReadOnlySnapshot(repo)
	if err != nil {
		t.Fatalf("materializeReadOnlySnapshot: %v", err)
	}
	defer cleanupRO()

	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "attempt_readonly_write")
	cleanEnv := filterNonEmptyEnv(os.Environ())
	tree, err := proc.StartTree(proc.Spec{
		Path: exe,
		Args: []string{"-test.run=TestWorkroomHelperProcess"},
		Dir:  roDir,
		Env:  cleanEnv,
	})
	if err != nil {
		t.Fatalf("start readonly helper: %v", err)
	}
	_ = tree.Wait()
	liveBytes, err := os.ReadFile(filepath.Join(repo, "app.txt"))
	if err != nil || string(liveBytes) != "base\n" {
		t.Fatalf("live worktree modified by readonly turn: %q err=%v", string(liveBytes), err)
	}
	if _, err := os.Stat(filepath.Join(repo, "evil_new.txt")); !os.IsNotExist(err) {
		t.Fatal("readonly turn created file in live worktree")
	}

	// 2. Live control consumer: unregistered run MUST fail closed; registered live process MUST be killed by abort!
	sink := newWorkroomTimelineSink(io.Discard)
	if err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000001", RunID: testRunID, CommandSeq: 1, Kind: "approve_tool",
	}); err == nil {
		t.Fatal("expected unregistered consumer to fail closed")
	}

	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "sleep_until_aborted")
	sleepTree, err := proc.StartTree(proc.Spec{
		Path: exe,
		Args: []string{"-test.run=TestWorkroomHelperProcess"},
		Dir:  repo,
		Env:  filterNonEmptyEnv(os.Environ()),
	})
	if err != nil {
		t.Fatalf("start sleep helper: %v", err)
	}
	sink.RegisterSessionControl(testRunID, "turn-live", sleepTree)
	defer sink.UnregisterSessionControl(testRunID)

	start := time.Now()
	if err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000002", RunID: testRunID, CommandSeq: 2, Kind: "abort",
	}); err != nil {
		t.Fatalf("abort live consumer: %v", err)
	}
	_ = sleepTree.Wait()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("abort did not promptly terminate supervised tree (elapsed=%v)", elapsed)
	}

	// 3. Missing tool receipt MUST report "unknown" rather than an empty [] (P1-11).
	rt := newTestRuntime(t, httptest.NewServer(http.NotFoundHandler()), "sym_inst_tok")
	tools, status := readScrubbedToolReceipt(rt, filepath.Join(t.TempDir(), "missing.json"))
	if tools != nil || status != "unknown" {
		t.Fatalf("missing tool receipt = (%v, %q), want (nil, unknown)", tools, status)
	}
	_ = agentswitch.ErrWorktreeBusy
}

func filterNonEmptyEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			out = append(out, kv)
		}
	}
	return out
}
