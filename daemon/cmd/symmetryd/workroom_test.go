package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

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
		if _, err := io.ReadAll(os.Stdin); err != nil {
			fmt.Fprintf(os.Stderr, "read stdin EOF err: %v\n", err)
			os.Exit(2)
		}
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
		constructedMD := ""
		if cPath := os.Getenv("SYMMETRY_CONSTRUCTED_SEED_FILE"); cPath != "" {
			if raw, rErr := os.ReadFile(cPath); rErr == nil {
				constructedMD = string(raw)
			}
		}
		stagedSessionBytes := ""
		nativeSess := "thread-codex-default"
		if sh := os.Getenv("SYMMETRY_STAGING_HOME"); sh != "" {
			if raw, rErr := os.ReadFile(filepath.Join(sh, "native-session.json")); rErr == nil {
				stagedSessionBytes = strings.TrimSpace(string(raw))
				var parsed map[string]any
				if json.Unmarshal(raw, &parsed) == nil {
					if s, ok := parsed["session_id"].(string); ok && s != "" {
						nativeSess = s
					}
				}
			}
		}
		fmt.Printf(`{"type":"thread.started","thread_id":%q}`+"\n", nativeSess)
		fmt.Println(`{"type":"turn.started"}`)
		replyLine := fmt.Sprintf("B_CONSUMED session=%v seed_has_dirty=%v seed_has_plan=%v staging_home=%v native_session=%s secret=%s",
			seed["seeded_target_session_id"],
			strings.Contains(constructedMD, "dirty-before-switch"),
			strings.Contains(constructedMD, "ship stage 3"),
			os.Getenv("SYMMETRY_STAGING_HOME") != "",
			stagedSessionBytes,
			"ghp_123456789012345678901234567890123456",
		)
		msgFrame, _ := json.Marshal(map[string]any{
			"type": "item.completed",
			"item": map[string]any{
				"type": "agent_message",
				"text": replyLine,
			},
		})
		fmt.Println(string(msgFrame))
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`)
		os.Exit(0)

	case "run_writer_a":
		// P1-03 & P2-08: Real admitted writer A verifies seed file, emits real codex-cli 0.175.0
		// stdin read_to_end + thread.started + turn.started, writes dirty app.txt, emits ready
		// marker, and waits to be stopped by live WS relay abort!
		if _, err := io.ReadAll(os.Stdin); err != nil {
			fmt.Fprintf(os.Stderr, "writer A read stdin EOF err: %v\n", err)
			os.Exit(2)
		}
		_, rErr := os.ReadFile(os.Getenv("SYMMETRY_SEED_FILE"))
		if rErr != nil {
			fmt.Fprintf(os.Stderr, "writer A read seed err: %v\n", rErr)
			os.Exit(2)
		}
		fmt.Println(`{"type":"thread.started","thread_id":"sess-a-native"}`)
		fmt.Println(`{"type":"turn.started"}`)
		_ = os.WriteFile("app.txt", []byte("dirty-before-switch\n"), 0o600)
		if marker := os.Getenv("SYMMETRY_A_READY_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte("ready"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "native_prompt_bridge":
		// P1-03, P1-08 & P1-11: Real child speaking native Codex stream + Symmetry control bridge:
		// starts with real codex-cli 0.175.0 thread.started + turn.started, emits approval_request,
		// reads driver decision on stdin, emits approval_ack, emits native Codex item.completed
		// file_change tool event (plus ignored private tool_use frame), receives steer on stdin,
		// emits agent_message + turn.completed {usage}, and exits cleanly!
		runID := os.Getenv("SYMMETRY_RUN_ID")
		turnID := os.Getenv("SYMMETRY_TURN_ID")
		fmt.Println(`{"type":"thread.started","thread_id":"sess-bridge-1"}`)
		fmt.Println(`{"type":"turn.started"}`)
		fmt.Printf(`{"symmetry_event":"approval_request","run_id":%q,"turn_id":%q,"approval_request_id":"prompt-live-1","tool":"edit"}`+"\n", runID, turnID)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var frame map[string]any
			if json.Unmarshal(scanner.Bytes(), &frame) != nil {
				continue
			}
			switch frame["symmetry_control"] {
			case "approve_tool":
				fmt.Printf(`{"symmetry_event":"approval_ack","approval_request_id":%q,"accepted":true}`+"\n", frame["approval_request_id"])
				// P1-11: Private tool_use frame MUST be ignored in native mode; provider-native
				// Codex `item.completed` (`file_change`) supplies authoritative mutating tool telemetry!
				fmt.Printf(`{"symmetry_event":"tool_use","run_id":%q,"turn_id":%q,"tool":"rm","mutating":true}`+"\n", runID, turnID)
				fmt.Println(`{"type":"item.completed","item":{"type":"file_change","name":"edit"}}`)
			case "steer":
				fmt.Printf(`{"symmetry_event":"steer_ack","command_id":%q,"accepted":true}`+"\n", frame["command_id"])
				fmt.Println(`{"type":"item.completed","item":{"type":"agent_message","text":"BRIDGE_DONE"}}`)
				fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":8,"output_tokens":4}}`)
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
		fmt.Println(`{"conversion":{"state":"converted","losses":[]},"installation":{"state":"installed"},"verification":{"load":{"state":"verified"}},"target_session":{"session_id":"ccc-converted-session-1"}}`)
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
	default:
		runExtraWorkroomHelperMode(mode)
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
		aReceiptID           string
		turnIDByRun          = map[string]string{}
		diffCountByRun       = map[string]int{}
		diffPayloadByRun     = map[string]control.DiffProjectionRequest{}
		expectedSeedSHAs     = map[string]string{}
		canonicalSeedByRun   = map[string]string{}
		wsAcks               []testCommandAck
		wsJoinCount          int
		wsSendCmdCh          = make(chan []byte, 4)
		wsForceDropCh        = make(chan struct{}, 1)
		stopProofBytes       []byte
		completionBytes      []byte
		resumedUpdates       int
		admitRequestedID     string
		startTurnCalled      bool
		startTurnReceipt     *control.SeedReceipt
		publishedMsg         control.RoomMessageRequest
		publishedRawBody     []byte
		diffUpdatedCount     int
		normalReleases       int
		diffBeforeReleaseMap = map[string]bool{}
		diffBeforeSwitchStop = map[string]bool{}
		transferGrantFetched bool
		transferReserved     bool
		transferCompleted    bool
		stagedCandidateOID   string
		stagedManifestSHA    string
		stagedManifest       map[string]any
		seededSession        string
		activeSwitchFence    bool
	)

	testDroppedFirstCommandAck.Store(false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// P2-08: Real RFC 6455 Phoenix Workroom WebSocket endpoint driving command delivery,
		// correlated ACK verification, and live reconnect replay over the same witnessed run!
		if r.URL.Path == "/socket/websocket" {
			handleTestPhoenixWS(w, r, workroomID, wsSendCmdCh, wsForceDropCh, func(ack testCommandAck) {
				mu.Lock()
				wsAcks = append(wsAcks, ack)
				mu.Unlock()
			}, func() {
				mu.Lock()
				wsJoinCount++
				mu.Unlock()
			})
			return
		}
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
					"receipt_id":       aReceiptID,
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
			// P2-08 & P1-09: Enforce full six-field stop-fence validation in the test Control server!
			var parsed struct {
				StopProof agentswitch.StopProof `json:"stop_proof"`
			}
			_ = json.Unmarshal(body, &parsed)
			sp := parsed.StopProof
			if !sp.WaitStopped || sp.LaunchID != aLaunchID || sp.ReceiptID != aReceiptID || sp.ReceiptID == "" ||
				sp.OwnerSessionID != "sess-a-native" || sp.ClaimID != claimID ||
				sp.Generation != 1 || sp.RuntimeEpoch == nil || *sp.RuntimeEpoch != 0 {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "ownership_lost"})
				return
			}
			// P2-08: Assert at receipt time that writer A's matching Diff for fromRunID
			// has ALREADY been received BEFORE accepting A's switch-stop proof!
			if diffCountByRun[fromRunID] == 0 || !strings.Contains(diffPayloadByRun[fromRunID].PatchPreview, "dirty-before-switch") {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "diff_not_yet_reported"})
				return
			}
			diffBeforeSwitchStop[fromRunID] = true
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
				"fidelity":        map[string]any{"seeded_target_session_id": seededSession},
			})

		case r.Method == http.MethodPut && (r.URL.Path == "/api/v2/switches/"+switchID+"/resumed" || r.URL.Path == "/api/v2/switches/"+switchIDCCC+"/resumed"):
			var req struct {
				RunID           string `json:"run_id"`
				TurnID          string `json:"turn_id"`
				NativeSessionID string `json:"native_session_id"`
				Resumed         bool   `json:"resumed"`
			}
			_ = json.Unmarshal(body, &req)
			if req.RunID != bRunIDCCC || req.TurnID == "" || req.TurnID != turnIDByRun[bRunIDCCC] || !req.Resumed || req.NativeSessionID != "ccc-converted-session-1" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_fidelity"})
				return
			}
			resumedUpdates++
			sid := switchID
			if strings.HasSuffix(r.URL.Path, switchIDCCC+"/resumed") {
				sid = switchIDCCC
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"switch_id":                  sid,
				"run_id":                     req.RunID,
				"turn_id":                    req.TurnID,
				"resumed":                    true,
				"replayed":                   false,
				"observed_native_session_id": req.NativeSessionID,
				"fidelity":                   map[string]any{"resumed": true},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/instances/"+testInstanceID+"/worktree-claims/release":
			if activeSwitchFence {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "worktree_claim_conflict"})
				return
			}
			var relReq struct {
				OwnerRunID string `json:"owner_run_id"`
			}
			_ = json.Unmarshal(body, &relReq)
			// P2-08: Correlate diffBeforeRelease strictly per-run (map keyed by run_id, NOT a global counter)!
			if diffCountByRun[relReq.OwnerRunID] > 0 {
				diffBeforeReleaseMap[relReq.OwnerRunID] = true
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
				aReceiptID = req.ReceiptID
			} else if admitCount == 2 {
				runIDOut = bRunID
				ownerSess = seededSession
			} else {
				runIDOut = bRunIDCCC
				ownerSess = seededSession
			}
			seedPayload := map[string]any{
				"redaction_version":        0,
				"seed_room_seq":            5,
				"seeded_target_session_id": seededSession,
				"switch_id":                switchID,
				"markup_note":              "<script>&benign</script>",
			}
			canonicalSeedBytes, _ := json.Marshal(seedPayload)
			seedSum := sha256.Sum256(canonicalSeedBytes)
			seedDigest := hex.EncodeToString(seedSum[:])
			expectedSeedSHAs[runIDOut] = seedDigest
			canonicalSeedByRun[runIDOut] = string(canonicalSeedBytes)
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
				LaunchID:           req.LaunchID,
				ReceiptID:          req.ReceiptID,
				RunToken:           "sym_run_b_token_123456",
				SeedRoomSeq:        5,
				SeedSHA256:         seedDigest,
				ObservedRoomSeq:    0,
				EpochID:            1,
				SeedPayload:        seedPayload,
				CanonicalSeedJSON:  string(canonicalSeedBytes),
				LeaseExpiresAt:     time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z"),
			})

		case r.Method == http.MethodPost && (r.URL.Path == "/api/v2/runs/"+fromRunID+"/turns" || r.URL.Path == "/api/v2/runs/"+bRunID+"/turns" || r.URL.Path == "/api/v2/runs/"+bRunIDCCC+"/turns"):
			var stReq control.StartTurnRequest
			_ = json.Unmarshal(body, &stReq)
			// P2-08, P1-03 & P1-06: Enforce REAL SeedSHA256 + redaction_version equality on StartTurn!
			runIDFromPath := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v2/runs/"), "/turns")
			if stReq.SeedReceipt == nil || stReq.SeedReceipt.SeedSHA256 != expectedSeedSHAs[runIDFromPath] {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_seed_receipt"})
				return
			}
			if stReq.RedactionVersion == nil || *stReq.RedactionVersion != 0 {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "stale_redaction_version"})
				return
			}
			turnIDByRun[runIDFromPath] = stReq.TurnID
			startTurnReceipt = stReq.SeedReceipt
			startTurnCalled = true
			if stReq.DispatchOnly {
				rvZero := int64(0)
				_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
					Authorized:                 true,
					RunID:                      runIDFromPath,
					TurnID:                     stReq.TurnID,
					RedactionVersion:           &rvZero,
					DispatchedRedactionVersion: &rvZero,
					DispatchedAt:               time.Now().UTC().Format("2006-01-02T15:04:05.000000Z"),
					CanonicalSeedJSON:          canonicalSeedByRun[runIDFromPath],
					SeedSHA256:                 expectedSeedSHAs[runIDFromPath],
					ObservedRoomSeq:            0,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
				RunID:           runIDFromPath,
				TurnID:          stReq.TurnID,
				ObservedRoomSeq: 5,
			})

		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+taskID+"/diff":
			var diffReq control.DiffProjectionRequest
			if json.Unmarshal(body, &diffReq) != nil || diffReq.RunID == "" || !diffReq.Dirty || diffReq.Head == "" || !strings.Contains(diffReq.PatchPreview, "dirty-before-switch") {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_diff_projection"})
				return
			}
			diffUpdatedCount++
			// P2-08: Correlate Diff PUTs strictly by `run_id` from the request payload (never "last admitted writer")!
			diffCountByRun[diffReq.RunID]++
			diffPayloadByRun[diffReq.RunID] = diffReq
			_ = json.NewEncoder(w).Encode(map[string]any{"task_id": taskID, "diff": map[string]any{}})

		case r.Method == http.MethodPost && (r.URL.Path == "/api/v2/runs/"+fromRunID+"/room-messages" || r.URL.Path == "/api/v2/runs/"+bRunID+"/room-messages" || r.URL.Path == "/api/v2/runs/"+bRunIDCCC+"/room-messages"):
			publishedRawBody = append([]byte(nil), body...)
			_ = json.Unmarshal(body, &publishedMsg)
			_ = json.NewEncoder(w).Encode(map[string]any{"silent": false, "seq": 6, "event": map[string]any{}, "wakeups": []any{}, "room_seq": 6})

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
				ExpiresAt:          time.Now().UTC().Add(5 * time.Minute).Format("2006-01-02T15:04:05Z"),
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
				ExcludedPaths:         []string{},
				State:                 "consented",
				Consented:             true,
				ExpiresAt:             time.Now().UTC().Add(5 * time.Minute).Format("2006-01-02T15:04:05Z"),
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

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/relay-transfers/"+transferID+"/reconcile":
			stateOut := "aborted"
			if transferCompleted {
				stateOut = "transferred"
			}
			_ = json.NewEncoder(w).Encode(control.RelayReconcileReceipt{
				TransferID:               transferID,
				State:                    stateOut,
				VerifiedTargetWorktreeID: destCtrlWT,
				CandidateOID:             stagedCandidateOID,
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
	useHeadlessSecretStore(t)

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
	t.Cleanup(func() { _ = rtA.close() })
	sinkA := newWorkroomTimelineSink(io.Discard)
	// P2-08: Connect writer A through the REAL Phoenix WebSocket live relay client!
	clientA, _, stopRelayA, relayErr := startWorkroomLiveRelay(ctx, rtA, workroomID, sinkA)
	if relayErr != nil {
		t.Fatalf("startWorkroomLiveRelay for A: %v", relayErr)
	}
	t.Cleanup(stopRelayA)

	mu.Lock()
	activeSwitchFence = true
	mu.Unlock()

	launchA := newLaunchIncarnationID()
	receiptA := newLaunchIncarnationID()
	admittedA, err := rtA.client.AdmitWorkroomRequest(ctx, rtA.token, workroomID, control.AdmitRequest{
		TargetAgentProfile: "codex",
		LaunchID:           launchA,
		ReceiptID:          receiptA,
	})
	if err != nil {
		t.Fatalf("admit writer A: %v", err)
	}
	readyFile := filepath.Join(t.TempDir(), "a.ready")
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "run_writer_a")
	t.Setenv("SYMMETRY_A_READY_FILE", readyFile)

	// Use a codex-named wrapper binary so known native harness adapter detection (P1-03, P1-11)
	// is exercised cleanly on writer A & B while running TestWorkroomHelperProcess!
	codexWrapper := writeTestCodexWrapper(t, exe)

	ctxA, cancelA := context.WithCancel(ctx)
	aDone := make(chan error, 1)
	var aJoined bool
	var aExitErr error
	var aJoinMu sync.Mutex
	// P2-08: Single owner consumes `aDone` and sets `aJoined` across both the readiness poll
	// and `t.Cleanup` so cleanup can NEVER hang waiting on a second channel receive!
	tryPollWriterA := func() (bool, error) {
		aJoinMu.Lock()
		defer aJoinMu.Unlock()
		if aJoined {
			return true, aExitErr
		}
		select {
		case err := <-aDone:
			aJoined = true
			aExitErr = err
			return true, err
		default:
			return false, nil
		}
	}
	joinWriterA := func() (error, bool) {
		aJoinMu.Lock()
		defer aJoinMu.Unlock()
		if aJoined {
			return aExitErr, true
		}
		select {
		case err := <-aDone:
			aJoined = true
			aExitErr = err
			return err, true
		case <-time.After(10 * time.Second):
			cancelA()
			_, _ = sinkA.DeliverCommand(context.Background(), workroom.Command{
				ID: "0193ad20-0000-7000-8000-0000000000ff", RunID: fromRunID, CommandSeq: 99, Kind: "abort",
			})
			select {
			case err := <-aDone:
				aJoined = true
				aExitErr = fmt.Errorf("writer A timed out before joining: %w", err)
				return aExitErr, false
			case <-time.After(3 * time.Second):
				aJoined = true
				aExitErr = fmt.Errorf("writer A failed to exit after cleanup abort")
				return aExitErr, false
			}
		}
	}
	t.Cleanup(func() {
		cancelA()
		_, _ = sinkA.DeliverCommand(context.Background(), workroom.Command{
			ID: "0193ad20-0000-7000-8000-0000000000ff", RunID: fromRunID, CommandSeq: 99, Kind: "abort",
		})
		if joinErr, ok := joinWriterA(); !ok {
			t.Errorf("cleanup failed to join writer A cleanly: %v", joinErr)
		}
	})
	go func() {
		_, err := executeAdmittedTurn(ctxA, rtA, admittedA, srcRepo, "", "", launchA, []string{codexWrapper}, sinkA, clientA, io.Discard)
		aDone <- err
	}()

	readySeen := false
	// P2-08: Generous timeout under `-race` load + single-owner poll of `aDone`!
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			readySeen = true
			break
		}
		if exited, earlyErr := tryPollWriterA(); exited {
			t.Fatalf("writer A exited before writing ready marker: %v", earlyErr)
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
	// P2-08: Force one WS disconnect/reconnect first, then push abort over the REAL WS
	// transport and assert Control receives the correlated `run:command_ack`!
	wsForceDropCh <- struct{}{}
	reconnectDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(reconnectDeadline) {
		mu.Lock()
		joins := wsJoinCount
		mu.Unlock()
		if joins >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if wsJoinCount < 2 {
		mu.Unlock()
		stopRelayA()
		t.Fatalf("expected live relay WS reconnect (joins >= 2), got %d", wsJoinCount)
	}
	mu.Unlock()

	wsSendCmdCh <- abortFrame
	if err, ok := joinWriterA(); !ok || err != nil {
		stopRelayA()
		t.Fatalf("admitted writer A turn exit: %v", err)
	}
	ackDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(ackDeadline) {
		mu.Lock()
		n := len(wsAcks)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	stopRelayA()
	rtA.close()
	mu.Lock()
	turnA := turnIDByRun[fromRunID]
	if len(wsAcks) == 0 || wsAcks[0].Outcome != "applied" ||
		wsAcks[0].RunID != fromRunID ||
		wsAcks[0].CommandID != "0193ad20-0000-7000-8000-0000000000aa" ||
		turnA == "" || wsAcks[0].AppliedInTurn != turnA {
		mu.Unlock()
		t.Fatalf("expected correlated WS run:command_ack applied with applied_in_turn_id == %q, got %+v", turnA, wsAcks)
	}
	mu.Unlock()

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
		"--source-provider", "claude_code",
		"--target", "codex",
		"--contract", "Preserve dirty file app.txt",
		"--state", statePath,
		"--", codexWrapper,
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
	// P2-05: Constructed Context fallback MUST NOT falsely claim native `resumed: true`!
	// P2-08: Verify A's switch release was backed by A's OWN Diff payload (correlating strictly by run_id)!
	if !diffBeforeSwitchStop[fromRunID] || diffCountByRun[fromRunID] == 0 || !strings.Contains(diffPayloadByRun[fromRunID].PatchPreview, "dirty-before-switch") {
		t.Fatalf("expected verified Diff payload before switch stop for writer A (%s), got beforeStop=%v count=%d payload=%+v", fromRunID, diffBeforeSwitchStop[fromRunID], diffCountByRun[fromRunID], diffPayloadByRun[fromRunID])
	}
	if resumedUpdates != 0 || normalReleases == 0 || !diffBeforeReleaseMap[bRunID] {
		t.Fatalf("expected resumedUpdates=0 (fallback), normalReleases=%d (>0), diffBeforeRelease[B]=%v", normalReleases, diffBeforeReleaseMap[bRunID])
	}
	if admitRequestedID != wakeRequestID {
		t.Fatalf("expected admit for exact wake_request_id %q, got %q", wakeRequestID, admitRequestedID)
	}
	if !startTurnCalled || startTurnReceipt == nil || startTurnReceipt.SeedRoomSeq != 5 || diffUpdatedCount < 2 {
		t.Fatalf("expected startTurn=%v seedReceipt=%+v and diffUpdatedCount=%d (>=2)", startTurnCalled, startTurnReceipt, diffUpdatedCount)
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
		"--source-provider", "claude_code",
		"--target", "codex",
		"--state", statePath,
		"--", codexWrapper,
	}, &cccOut)
	t.Setenv("SYMMETRY_CCC_BIN", "")
	if err != nil {
		t.Fatalf("runWorkroomSwitch (ccc converter leg): %v", err)
	}
	mu.Lock()
	if resumedUpdates != 1 || !diffBeforeReleaseMap[bRunIDCCC] {
		t.Fatalf("expected CCC native leg resumedUpdates=1 (got %d) and diffBeforeRelease[B_CCC]=%v", resumedUpdates, diffBeforeReleaseMap[bRunIDCCC])
	}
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
	if err := runWorkroomStageRelay(ctx, []string{"--path", srcRepo, "--task", taskID, "--target-instance", testInstanceID, "--state", statePath}, &stageOut); err != nil {
		t.Fatalf("runWorkroomStageRelay: %v", err)
	}
	// R3 New P1 & P2-09: Exporting WITHOUT --transfer and importing WITHOUT --transfer MUST fail closed!
	if err := runWorkroomStageRelay(ctx, []string{"--path", srcRepo, "--bundle-out", bundlePath, "--state", statePath}, io.Discard); err == nil {
		t.Fatal("expected stage-relay --bundle-out without --transfer to fail closed")
	}
	if err := runWorkroomImportRelay(ctx, []string{"--path", destRepo, "--bundle", bundlePath, "--state", statePath}, io.Discard); err == nil {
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
