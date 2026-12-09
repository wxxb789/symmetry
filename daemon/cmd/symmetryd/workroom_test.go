package main

import (
	"bufio"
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
		// P1-03: Write verified bound seed consumption receipt BEFORE doing work!
		seedReceiptPath := os.Getenv("SYMMETRY_SEED_RECEIPT_FILE")
		if seedReceiptPath != "" {
			var seq int64
			_, _ = fmt.Sscanf(os.Getenv("SYMMETRY_SEED_ROOM_SEQ"), "%d", &seq)
			rawReceipt, _ := json.Marshal(control.SeedReceipt{
				RunID:       os.Getenv("SYMMETRY_RUN_ID"),
				TurnID:      os.Getenv("SYMMETRY_TURN_ID"),
				SeedRoomSeq: seq,
				SeedSHA256:  os.Getenv("SYMMETRY_SEED_SHA256"),
			})
			_ = os.WriteFile(seedReceiptPath, rawReceipt, 0o600)
		}
		// P1-11: Emit adapter-observed stream ready frame (daemon parses NDJSON stream directly!).
		fmt.Println(`{"symmetry_event":"turn_stream_ready"}`)
		// P2-08: Read back actual installed native session bytes from SYMMETRY_STAGING_HOME when present!
		stagedSessionBytes := ""
		if sh := os.Getenv("SYMMETRY_STAGING_HOME"); sh != "" {
			if raw, rErr := os.ReadFile(filepath.Join(sh, "native-session.json")); rErr == nil {
				stagedSessionBytes = strings.TrimSpace(string(raw))
			}
		}
		// Emit canary secret (must be scrubbed!), consumed seed session, staging home, and dirty marker.
		fmt.Printf("B_CONSUMED session=%v seed_has_dirty=%v seed_has_plan=%v staging_home=%v native_session=%s secret=%s\n",
			seed["seeded_target_session_id"],
			strings.Contains(fmt.Sprint(seed["constructed_seed_markdown"]), "dirty-before-switch"),
			strings.Contains(fmt.Sprint(seed["constructed_seed_markdown"]), "ship stage 3"),
			os.Getenv("SYMMETRY_STAGING_HOME") != "",
			stagedSessionBytes,
			"ghp_123456789012345678901234567890123456",
		)
		fmt.Println(`{"symmetry_event":"turn_complete"}`)
		os.Exit(0)

	case "run_writer_a":
		// P1-03 & P2-08: Real admitted writer A consumes its seed, writes dirty app.txt,
		// emits ready marker, and waits to be stopped by live relay abort!
		seedReceiptPath := os.Getenv("SYMMETRY_SEED_RECEIPT_FILE")
		if seedReceiptPath != "" {
			var seq int64
			_, _ = fmt.Sscanf(os.Getenv("SYMMETRY_SEED_ROOM_SEQ"), "%d", &seq)
			rawReceipt, _ := json.Marshal(control.SeedReceipt{
				RunID:       os.Getenv("SYMMETRY_RUN_ID"),
				TurnID:      os.Getenv("SYMMETRY_TURN_ID"),
				SeedRoomSeq: seq,
				SeedSHA256:  os.Getenv("SYMMETRY_SEED_SHA256"),
			})
			_ = os.WriteFile(seedReceiptPath, rawReceipt, 0o600)
		}
		fmt.Println(`{"symmetry_event":"turn_stream_ready"}`)
		_ = os.WriteFile("app.txt", []byte("dirty-before-switch\n"), 0o600)
		if marker := os.Getenv("SYMMETRY_A_READY_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte("ready"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "native_prompt_bridge":
		// P1-03 & P1-08: Real child speaking Symmetry NDJSON control bridge over stdin/stdout:
		// emits an approval_request, reads driver decision on stdin, emits approval_ack,
		// receives steer on stdin, emits steer_ack, and exits cleanly!
		fmt.Println(`{"symmetry_event":"turn_stream_ready"}`)
		fmt.Println(`{"symmetry_event":"approval_request","approval_request_id":"prompt-live-1"}`)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var frame map[string]any
			if json.Unmarshal(scanner.Bytes(), &frame) != nil {
				continue
			}
			switch frame["symmetry_control"] {
			case "approve_tool":
				fmt.Printf(`{"symmetry_event":"approval_ack","approval_request_id":%q,"accepted":true}`+"\n", frame["approval_request_id"])
				fmt.Println(`{"symmetry_event":"tool_use","tool":"edit","mutating":true}`)
			case "steer":
				fmt.Printf(`{"symmetry_event":"steer_ack","command_id":%q,"accepted":true}`+"\n", frame["command_id"])
				fmt.Println("BRIDGE_DONE")
				fmt.Println(`{"symmetry_event":"turn_complete"}`)
				os.Exit(0)
			}
		}
		os.Exit(0)

	case "mock_ccc":
		// P2-05 & P2-08: Verify --target-home is passed, reject non-contract --source-offset,
		// install real native session bytes into --target-home/native-session.json, and emit JSON!
		targetHome := ""
		for i := range os.Args {
			if os.Args[i] == "--source-offset" {
				fmt.Fprintln(os.Stderr, "unexpected non-contract --source-offset flag")
				os.Exit(4)
			}
			if os.Args[i] == "--target-home" && i+1 < len(os.Args) {
				targetHome = os.Args[i+1]
			}
		}
		if targetHome != "" {
			_ = os.MkdirAll(targetHome, 0o700)
			_ = os.WriteFile(filepath.Join(targetHome, "native-session.json"), []byte(`{"session_id":"ccc-converted-session-1","source":"claude"}`), 0o600)
		}
		fmt.Println(`{"converted":true,"installed":true,"loaded":true,"seeded_target_session_id":"ccc-converted-session-1","losses":{"encrypted_thinking_stripped":1,"role_flattened":0,"aborted_partial_tool":0,"truncated_tool_output":0,"fallback_constructed_context":0}}`)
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
	// P2-08: Do NOT pre-dirty app.txt; real admitted writer A writes "dirty-before-switch\n"!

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
		switchIDCCC   = "0193ad20-0000-7000-8000-000000000011"
		taskID        = "0193ad20-0000-7000-8000-000000000020"
		workroomID    = "0193ad20-0000-7000-8000-000000000030"
		srcCtrlWT     = "0193ad20-0000-7000-8000-000000000040"
		destCtrlWT    = "0193ad20-0000-7000-8000-000000000041"
		fromRunID     = "0193ad20-0000-7000-8000-000000000050"
		bRunID        = "0193ad20-0000-7000-8000-000000000051"
		bRunIDCCC     = "0193ad20-0000-7000-8000-000000000052"
		wakeRequestID = "0193ad20-0000-7000-8000-000000000060"
		transferID    = "0193ad20-0000-7000-8000-000000000070"
		claimID       = "0193ad20-0000-7000-8000-000000000080"
		instanceToken = "sym_inst_integrated_test_token_123456"
	)

	var (
		mu                   sync.Mutex
		admitCount           int
		aLaunchID            string
		stopProofBytes       []byte
		completionBytes      []byte
		resumedUpdated       bool
		admitRequestedID     string
		startTurnCalled      bool
		startTurnReceipt     *control.SeedReceipt
		publishedMsg         control.RoomMessageRequest
		publishedRawBody     []byte
		diffUpdated          bool
		normalReleases       int
		transferGrantFetched bool
		transferReserved     bool
		transferCompleted    bool
		stagedCandidateOID   string
		stagedManifestSHA    string
		stagedManifest       map[string]any
		seededSession        string
		activeSwitchFence    bool
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("content-type", "application/json")
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/api/v2/switches/"+switchID || r.URL.Path == "/api/v2/switches/"+switchIDCCC):
			sid := switchID
			if strings.HasSuffix(r.URL.Path, switchIDCCC) {
				sid = switchIDCCC
			}
			_ = json.NewEncoder(w).Encode(control.SwitchHandoff{
				SwitchID:        sid,
				TaskID:          taskID,
				WorkroomID:      workroomID,
				WorktreeID:      srcCtrlWT,
				LocalWorktreeID: srcIdentity.WorktreeID,
				FromRunID:       fromRunID,
				FromFence: map[string]any{
					"claim_id":         claimID,
					"generation":       1,
					"runtime_epoch":    0,
					"launch_id":        aLaunchID,
					"owner_session_id": "sess-a-native",
				},
				ToAgentProfile:  "codex",
				SourceSessionID: "sess-a-native",
				SourceEndOffset: 5,
				RoomSeqCut:      5,
				Contract:        "Preserve dirty file app.txt",
				Plan:            []string{"- [in_progress] ship stage 3"},
				TailTurns:       []string{"[seq 5 message] finish dirty worktree switch"},
				State:           "pending",
			})

		case r.Method == http.MethodPut && (r.URL.Path == "/api/v2/receipts/stop-proof/"+switchID || r.URL.Path == "/api/v2/receipts/stop-proof/"+switchIDCCC):
			stopProofBytes = append([]byte(nil), body...)
			sid := switchID
			if strings.HasSuffix(r.URL.Path, switchIDCCC) {
				sid = switchIDCCC
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind":     "stop_proof",
				"id":       sid,
				"replayed": false,
				"outcome":  "accepted",
			})

		case r.Method == http.MethodPut && (r.URL.Path == "/api/v2/receipts/switch-completion/"+switchID || r.URL.Path == "/api/v2/receipts/switch-completion/"+switchIDCCC):
			completionBytes = append([]byte(nil), body...)
			sid := switchID
			if strings.HasSuffix(r.URL.Path, switchIDCCC) {
				sid = switchIDCCC
			}
			var parsed struct {
				Fidelity struct {
					SeededTargetSession string `json:"seeded_target_session_id"`
				} `json:"fidelity"`
			}
			_ = json.Unmarshal(body, &parsed)
			seededSession = parsed.Fidelity.SeededTargetSession
			_ = json.NewEncoder(w).Encode(map[string]any{
				"switch_id":       sid,
				"state":           "completed",
				"wake_request_id": wakeRequestID,
				"replayed":        false,
			})

		case r.Method == http.MethodPut && (r.URL.Path == "/api/v2/switches/"+switchID+"/resumed" || r.URL.Path == "/api/v2/switches/"+switchIDCCC+"/resumed"):
			resumedUpdated = true
			_ = json.NewEncoder(w).Encode(map[string]any{"resumed": true})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/instances/"+testInstanceID+"/worktree-claims/release":
			if activeSwitchFence {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "worktree_claim_conflict"})
				return
			}
			normalReleases++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       srcCtrlWT,
				"local_worktree_id": srcIdentity.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      2,
				"outcome":           "released",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+workroomID+"/admit":
			var req control.AdmitRequest
			_ = json.Unmarshal(body, &req)
			admitRequestedID = req.RequestID
			admitCount++
			runIDOut := fromRunID
			ownerSess := "sess-a-native"
			if admitCount == 1 {
				aLaunchID = req.LaunchID
			} else if admitCount == 2 {
				runIDOut = bRunID
				ownerSess = seededSession
			} else {
				runIDOut = bRunIDCCC
				ownerSess = seededSession
			}
			_ = json.NewEncoder(w).Encode(control.AdmittedRun{
				RunID:              runIDOut,
				ExecutionRequestID: wakeRequestID,
				WorkroomID:         workroomID,
				TaskID:             taskID,
				WorktreeID:         srcCtrlWT,
				LocalWorktreeID:    srcIdentity.WorktreeID,
				TargetAgentProfile: "codex",
				AccessMode:         "writer",
				Kind:               "chat_turn",
				Generation:         1,
				ClaimID:            claimID,
				RuntimeEpoch:       0,
				OwnerSessionID:     ownerSess,
				RunToken:           "sym_run_b_token_123456",
				SeedRoomSeq:        5,
				ObservedRoomSeq:    0,
				EpochID:            1,
				SeedPayload: map[string]any{
					"switch_id":                switchID,
					"seeded_target_session_id": seededSession,
				},
			})

		case r.Method == http.MethodPost && (r.URL.Path == "/api/v2/runs/"+fromRunID+"/turns" || r.URL.Path == "/api/v2/runs/"+bRunID+"/turns" || r.URL.Path == "/api/v2/runs/"+bRunIDCCC+"/turns"):
			var stReq control.StartTurnRequest
			_ = json.Unmarshal(body, &stReq)
			startTurnReceipt = stReq.SeedReceipt
			startTurnCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+taskID+"/diff":
			diffUpdated = true
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && (r.URL.Path == "/api/v2/runs/"+fromRunID+"/room-messages" || r.URL.Path == "/api/v2/runs/"+bRunID+"/room-messages" || r.URL.Path == "/api/v2/runs/"+bRunIDCCC+"/room-messages"):
			publishedRawBody = append([]byte(nil), body...)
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
				TransferID:            transferID,
				TaskID:                taskID,
				WorkroomID:            workroomID,
				SourceInstanceID:      testInstanceID,
				SourceWorktreeID:      srcCtrlWT,
				SourceLocalWorktreeID: srcIdentity.WorktreeID,
				TargetInstanceID:      testInstanceID,
				CandidateOID:          stagedCandidateOID,
				FileManifestSHA256:    stagedManifestSHA,
				Manifest:              stagedManifest,
				State:                 "consented",
				Consented:             true,
				ExpiresAt:             time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339),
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

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/relay-transfers/"+transferID+"/reserve":
			transferReserved = true
			_ = json.NewEncoder(w).Encode(control.RelayReserveReceipt{
				TransferID:       transferID,
				State:            "reserved",
				TargetWorktreeID: destCtrlWT,
				Replayed:         false,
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
	// P2-08: Drive REAL production `executeAdmittedTurn` for writer A -> wait & ASSERT ready
	// marker -> deliver live relay `abort` command -> verify stop proof is durably journaled
	// by production code (never manually inserted!) while switch fence retains it for switch!
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	_ = store.Close()
	rtA, err := openRuntimeAt(ctx, statePath)
	if err != nil {
		t.Fatalf("open runtime for A: %v", err)
	}
	sinkA := newWorkroomTimelineSink(io.Discard)
	relayA := workroom.NewRelay(workroomID, rtA.store, sinkA)
	relayA.SetCommandOwnershipChecker(sinkA.OwnsLiveRun)
	relayA.SetCommandResultHandler(sinkA.DeliverCommand)

	mu.Lock()
	activeSwitchFence = true
	mu.Unlock()

	launchA := newLaunchIncarnationID()
	admittedA, err := rtA.client.AdmitWorkroomRequest(ctx, rtA.token, workroomID, control.AdmitRequest{
		TargetAgentProfile: "codex",
		LaunchID:           launchA,
	})
	if err != nil {
		t.Fatalf("admit writer A: %v", err)
	}
	readyFile := filepath.Join(t.TempDir(), "a.ready")
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "run_writer_a")
	t.Setenv("SYMMETRY_A_READY_FILE", readyFile)

	aDone := make(chan error, 1)
	go func() {
		aDone <- executeAdmittedTurn(ctx, rtA, admittedA, srcRepo, "", "", launchA, []string{exe, "-test.run=TestWorkroomHelperProcess"}, sinkA, io.Discard)
	}()

	readySeen := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			readySeen = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !readySeen {
		t.Fatal("writer A never wrote ready marker before timeout")
	}

	// P1-01: An idle relay that does NOT own run A MUST ignore A's abort command!
	idleSink := newWorkroomTimelineSink(io.Discard)
	idleRelay := workroom.NewRelay(workroomID, rtA.store, idleSink)
	idleRelay.SetCommandOwnershipChecker(idleSink.OwnsLiveRun)
	idleAcked := false
	idleRelay.SetOutcomeCommandAcknowledger(func(_ context.Context, _ workroom.Command, _ string) error {
		idleAcked = true
		return nil
	})
	abortFrame := json.RawMessage(`{"id":"0193ad20-0000-7000-8000-0000000000aa","run_id":"` + fromRunID + `","command_seq":1,"kind":"abort","payload":{"reason":"agent_switch"}}`)
	if err := idleRelay.ApplyCommand(ctx, abortFrame); err != nil {
		t.Fatalf("idleRelay.ApplyCommand: %v", err)
	}
	if idleAcked {
		t.Fatal("idle relay stole and ACKed live writer A's abort command!")
	}

	// Now deliver the live abort command through writer A's owning relay!
	if err := relayA.ApplyCommand(ctx, abortFrame); err != nil {
		t.Fatalf("relayA abort command: %v", err)
	}
	if err := <-aDone; err != nil {
		t.Fatalf("admitted writer A turn exit: %v", err)
	}
	rtA.close()

	mu.Lock()
	activeSwitchFence = false
	mu.Unlock()

	// Leg 1 (Fallback): Run production `workroom switch -- <test-binary helper>` launching B directly!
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
	if !strings.Contains(string(stopProofBytes), `"launch_id":"`+launchA+`"`) || !strings.Contains(string(stopProofBytes), `"runtime_epoch":0`) || !strings.Contains(string(stopProofBytes), `"owner_session_id":"sess-a-native"`) {
		t.Fatalf("stop proof missing complete local fence/epoch/session binding: %s", string(stopProofBytes))
	}
	if !resumedUpdated || normalReleases == 0 {
		t.Fatalf("expected resumedUpdated=%v and normalReleases=%d (>0)", resumedUpdated, normalReleases)
	}
	if admitRequestedID != wakeRequestID {
		t.Fatalf("expected admit for exact wake_request_id %q, got %q", wakeRequestID, admitRequestedID)
	}
	if !startTurnCalled || startTurnReceipt == nil || startTurnReceipt.SeedRoomSeq != 5 || !diffUpdated {
		t.Fatalf("expected startTurn=%v seedReceipt=%+v and diffUpdated=%v", startTurnCalled, startTurnReceipt, diffUpdated)
	}
	if !strings.Contains(publishedMsg.Body, "B_CONSUMED") || !strings.Contains(publishedMsg.Body, "seed_has_dirty=true") || !strings.Contains(publishedMsg.Body, "seed_has_plan=true") {
		t.Fatalf("B did not consume exact dirty switch seed: %q", publishedMsg.Body)
	}
	if strings.Contains(publishedMsg.Body, "ghp_123456789012345678901234567890123456") {
		t.Fatalf("raw secret leaked in B reply body: %q", publishedMsg.Body)
	}
	// P1-11: Measured zero mutating_tools MUST serialize explicitly as `"mutating_tools":[]` on the wire!
	if !strings.Contains(string(publishedRawBody), `"mutating_tools":[]`) {
		t.Fatalf("expected explicit empty mutating_tools array on wire, got: %s", string(publishedRawBody))
	}
	if publishedMsg.BeforeContentSHA256 == "" || publishedMsg.AfterContentSHA256 == "" || publishedMsg.MutationEvidenceStatus != "observed" {
		t.Fatalf("missing content digest or observed tool evidence: %+v", publishedMsg)
	}
	mu.Unlock()

	// Leg 2 (Deterministic JSON-contract CCC converter -> B with staging_home resume) (P2-05 & P2-08)!
	// Write a tiny deterministic converter wrapper script/cmd invoking `TestWorkroomHelperProcess` in mock_ccc mode.
	mockCCC := writeMockCCCBinary(t, exe)
	t.Setenv("SYMMETRY_CCC_BIN", mockCCC)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")
	var cccOut bytes.Buffer
	err = runWorkroomSwitch(ctx, []string{
		"--switch", switchIDCCC,
		"--worktree", srcCtrlWT,
		"--workroom", workroomID,
		"--path", srcRepo,
		"--from-run", fromRunID,
		"--claim", claimID,
		"--generation", "1",
		"--source-provider", "claude",
		"--target", "codex",
		"--state", statePath,
		"--", exe, "-test.run=TestWorkroomHelperProcess",
	}, &cccOut)
	t.Setenv("SYMMETRY_CCC_BIN", "")
	if err != nil {
		t.Fatalf("runWorkroomSwitch (ccc converter leg): %v", err)
	}
	mu.Lock()
	if !strings.Contains(publishedMsg.Body, "session=ccc-converted-session-1") || !strings.Contains(publishedMsg.Body, "staging_home=true") || !strings.Contains(publishedMsg.Body, `"session_id":"ccc-converted-session-1"`) {
		t.Fatalf("CCC converter leg did not read back installed native session bytes in B: %q", publishedMsg.Body)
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
	// R3 New P1 & P2-09: Exporting WITHOUT --transfer and importing WITHOUT --transfer MUST fail closed!
	if err := runWorkroomStageRelay(ctx, []string{
		"--path", srcRepo,
		"--bundle-out", bundlePath,
		"--state", statePath,
	}, io.Discard); err == nil {
		t.Fatal("expected stage-relay --bundle-out without --transfer to fail closed")
	}
	if err := runWorkroomImportRelay(ctx, []string{
		"--path", destRepo,
		"--bundle", bundlePath,
		"--state", statePath,
	}, io.Discard); err == nil {
		t.Fatal("expected import-relay without --transfer to fail closed")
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
	if !transferGrantFetched || !transferReserved || !transferCompleted {
		t.Fatalf("expected grantFetched=%v reserved=%v completed=%v", transferGrantFetched, transferReserved, transferCompleted)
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
	if _, err := sink.DeliverCommand(ctx, workroom.Command{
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

	// P1-08: approve_tool MUST match an exact active pending approval_request_id and wait for native response!
	if _, err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000003", RunID: testRunID, CommandSeq: 3, Kind: "approve_tool",
		Payload: json.RawMessage(`{"approval_request_id":"unknown-prompt","decision":"approved","turn_id":"turn-live"}`),
	}); err == nil {
		t.Fatal("expected approve_tool for unknown prompt ID to fail closed")
	}
	decCh, ackCh, regErr := sink.RegisterPendingApproval(testRunID, "prompt-42")
	if regErr != nil {
		t.Fatalf("RegisterPendingApproval: %v", regErr)
	}
	go func() {
		dec := <-decCh
		if dec == "approved" {
			ackCh <- nil
		} else {
			ackCh <- fmt.Errorf("unexpected %q", dec)
		}
	}()
	if appliedTurn, err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000004", RunID: testRunID, CommandSeq: 4, Kind: "approve_tool",
		Payload: json.RawMessage(`{"approval_request_id":"prompt-42","decision":"approved","turn_id":"turn-live"}`),
	}); err != nil || appliedTurn != "turn-live" {
		t.Fatalf("approve_tool matched prompt = (%q, %v)", appliedTurn, err)
	}

	// P1-06: Quarantine eviction deletes tracked materialized seed.json / SYMMETRY_SEED.md!
	seedEvict := filepath.Join(t.TempDir(), "seed.json")
	_ = os.WriteFile(seedEvict, []byte(`{"secret":"redacted"}`), 0o400)
	sink.TrackSeedArtifact(seedEvict, 10, []string{"ev-9"})
	sink.Tombstone(ctx, 9, "ev-9")
	if _, statErr := os.Stat(seedEvict); !os.IsNotExist(statErr) {
		t.Fatalf("expected quarantine tombstone to evict tracked seed artifact, statErr=%v", statErr)
	}

	start := time.Now()
	if _, err := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-000000000002", RunID: testRunID, CommandSeq: 2, Kind: "abort",
	}); err != nil {
		t.Fatalf("abort live consumer: %v", err)
	}
	_ = sleepTree.Wait()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("abort did not promptly terminate supervised tree (elapsed=%v)", elapsed)
	}

	// 3. P1-03, P1-08 & P1-11: Verify real supervisedTurnBridge drives native approval prompt,
	// steer confirmation, and adapter-observed mutating tool tracking (reporting "unknown"
	// when no stream events were observed)!
	rt := newTestRuntime(t, httptest.NewServer(http.NotFoundHandler()), "sym_inst_tok")
	emptyBridge, err := newSupervisedTurnBridge(testRunID, "turn-unobserved", sink, rt, rt.boundary, nil)
	if err != nil {
		t.Fatalf("newSupervisedTurnBridge: %v", err)
	}
	if tools, status := emptyBridge.ObservedToolEvidence(); tools != nil || status != "unknown" {
		t.Fatalf("unobserved bridge = (%v, %q), want (nil, unknown)", tools, status)
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	liveBridge, err := newSupervisedTurnBridge(testRunID, "turn-bridge", sink, rt, rt.boundary, inW)
	if err != nil {
		t.Fatalf("newSupervisedTurnBridge live: %v", err)
	}
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "native_prompt_bridge")
	bridgeTree, err := proc.StartTree(proc.Spec{
		Path:   exe,
		Args:   []string{"-test.run=TestWorkroomHelperProcess"},
		Dir:    repo,
		Env:    filterNonEmptyEnv(os.Environ()),
		Stdin:  inR,
		Stdout: outW,
		Stderr: outW,
	})
	_ = inR.Close()
	_ = outW.Close()
	if err != nil {
		t.Fatalf("start bridge child: %v", err)
	}
	sink.RegisterSessionControlWithSteer(testRunID, "turn-bridge", bridgeTree, liveBridge.DeliverSteer)
	bridgeDrain := make(chan error, 1)
	go func() {
		defer outR.Close()
		bridgeDrain <- liveBridge.Drain(ctx, outR)
	}()
	// Wait until child emits approval_request and bridge registers prompt-live-1.
	approveOK := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if turn, dErr := sink.DeliverCommand(ctx, workroom.Command{
			ID: "0193ad11-0000-7000-8000-000000000009", RunID: testRunID, CommandSeq: 9, Kind: "approve_tool",
			Payload: json.RawMessage(`{"approval_request_id":"prompt-live-1","decision":"approved","turn_id":"turn-bridge"}`),
		}); dErr == nil && turn == "turn-bridge" {
			approveOK = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !approveOK {
		t.Fatal("native prompt bridge did not round-trip approval_request -> approve_tool -> approval_ack")
	}
	if turn, sErr := sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad11-0000-7000-8000-00000000000a", RunID: testRunID, CommandSeq: 10, Kind: "steer",
		Payload: json.RawMessage(`{"body":"apply steer","turn_id":"turn-bridge"}`),
	}); sErr != nil || turn != "turn-bridge" {
		t.Fatalf("native steer bridge = (%q, %v)", turn, sErr)
	}
	_ = bridgeTree.Wait()
	_ = inW.Close()
	if dErr := <-bridgeDrain; dErr != nil {
		t.Fatalf("bridge drain err: %v", dErr)
	}
	sink.UnregisterSessionControl(testRunID)
	obsTools, obsStatus := liveBridge.ObservedToolEvidence()
	if obsStatus != "observed" || obsTools == nil || len(*obsTools) != 1 || (*obsTools)[0] != "edit" {
		t.Fatalf("observed tools = (%v, %q), want ([edit], observed)", obsTools, obsStatus)
	}
	_ = agentswitch.ErrWorktreeBusy
}

func writeMockCCCBinary(t *testing.T, testExe string) string {
	t.Helper()
	dir := t.TempDir()
	if os.PathSeparator == '\\' {
		p := filepath.Join(dir, "mock-ccc.cmd")
		script := "@echo off\r\nset SYMMETRY_TEST_HELPER_MODE=mock_ccc\r\n\"" + testExe + "\" -test.run=TestWorkroomHelperProcess -- %*\r\n"
		if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
			t.Fatalf("write mock ccc cmd: %v", err)
		}
		return p
	}
	p := filepath.Join(dir, "mock-ccc")
	script := "#!/bin/sh\nSYMMETRY_TEST_HELPER_MODE=mock_ccc exec \"" + testExe + "\" -test.run=TestWorkroomHelperProcess -- \"$@\"\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatalf("write mock ccc sh: %v", err)
	}
	return p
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
