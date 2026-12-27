package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

func runExtraWorkroomHelperMode(mode string) {
	switch mode {
	case "fail_nonzero_silent":
		if _, err := io.ReadAll(os.Stdin); err != nil {
			os.Exit(2)
		}
		fmt.Println(`{"type":"thread.started","thread_id":"codex-fail-sess"}`)
		fmt.Println(`{"type":"turn.started"}`)
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":0}}`)
		os.Exit(1)
	case "fail_nonzero_explicit_no_reply":
		if _, err := io.ReadAll(os.Stdin); err != nil {
			os.Exit(2)
		}
		fmt.Println(`{"type":"thread.started","thread_id":"codex-ro-fail-sess"}`)
		fmt.Println(`{"type":"turn.started"}`)
		fmt.Println(`{"type":"item.completed","item":{"type":"agent_message","text":"NO_REPLY"}}`)
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":1}}`)
		os.Exit(1)
	case "fail_nonzero_writer_mutate_no_reply":
		if _, err := io.ReadAll(os.Stdin); err != nil {
			os.Exit(2)
		}
		if err := os.WriteFile("app.txt", []byte("mutated-before-nonzero-exit\n"), 0o600); err != nil {
			os.Exit(3)
		}
		fmt.Println(`{"type":"thread.started","thread_id":"codex-wr-fail-sess"}`)
		fmt.Println(`{"type":"turn.started"}`)
		fmt.Println(`{"type":"item.completed","item":{"type":"agent_message","text":"NO_REPLY"}}`)
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":1}}`)
		os.Exit(1)
	}
}

// P1-06 & Goal 0032: executeAdmittedTurn MUST reject a bare `{"ok":true}` StartTurn
// response that lacks a complete bound receipt (NEVER launching a child!) and reject
// every malformed receipt identity/digest before any seed bytes reach the child.
func TestSingleStartTurnRejectsIncompleteReceipt(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	id, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	codexWrapper := writeTestCodexWrapper(t, exe)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")
	marker := filepath.Join(t.TempDir(), "child-started")
	t.Setenv("SYMMETRY_CHILD_STARTED_FILE", marker)

	const (
		runID      = "0193ad20-0000-7000-8000-0000000000d1"
		taskID     = "0193ad20-0000-7000-8000-0000000000d2"
		workroomID = "0193ad20-0000-7000-8000-0000000000d3"
		ctrlWT     = "0193ad20-0000-7000-8000-0000000000d4"
		claimID    = "0193ad20-0000-7000-8000-0000000000d5"
		instTok    = "sym_inst_r12_p106_token_123456"
	)
	seedMap := map[string]any{"redaction_version": 0, "seed_room_seq": 1}
	seedJSON, _ := json.Marshal(seedMap)
	sum := sha256.Sum256(seedJSON)
	seedSHA := hex.EncodeToString(sum[:])

	var turnsCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+runID+"/turns":
			turnsCalls++
			// Bare 200 OK without the required RunStartTurnReceipt fields!
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       ctrlWT,
				"local_worktree_id": id.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      2,
				"outcome":           "released",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/instances/"+testInstanceID+"/worktrees/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       ctrlWT,
				"local_worktree_id": id.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      1,
				"outcome":           "updated",
			})
		case testIsTerminalPUT(r):
			serveTestTerminalReceipt(w, r, nil)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newTestRuntime(t, srv, instTok)
	admitted := &control.AdmittedRun{
		RunID:              runID,
		WorkroomID:         workroomID,
		TaskID:             taskID,
		WorktreeID:         ctrlWT,
		LocalWorktreeID:    id.WorktreeID,
		TargetAgentProfile: "codex",
		AccessMode:         "writer",
		Generation:         1,
		ClaimID:            claimID,
		RuntimeEpoch:       0,
		OwnerSessionID:     "sess-p106-bare",
		LaunchID:           "launch-p106-bare",
		ReceiptID:          "rcpt-p106-bare",
		RunToken:           "sym_run_p106_bare",
		SeedRoomSeq:        1,
		SeedSHA256:         seedSHA,
		RedactionVersion:   0,
		SeedPayload:        seedMap,
		CanonicalSeedJSON:  string(seedJSON),
	}
	sink := newWorkroomTimelineSink(io.Discard)
	_, execErr := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", "launch-p106-bare", []string{codexWrapper}, sink, nil, io.Discard)
	if execErr == nil || !strings.Contains(execErr.Error(), "start admitted turn rejected before child launch") {
		t.Fatalf("expected StartTurn receipt rejection before child launch, got %v", execErr)
	}
	if turnsCalls != 2 {
		t.Fatalf("expected initial Start plus one exact instance replay, got %d", turnsCalls)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child-start marker must be absent after incomplete receipt, stat error: %v", err)
	}

	good := control.StartTurnReceipt{
		RunID:             runID,
		TurnID:            "turn-v",
		RedactionVersion:  0,
		CanonicalSeedJSON: string(seedJSON),
		SeedSHA256:        seedSHA,
	}
	badCases := map[string]func(*control.StartTurnReceipt){
		"missing_receipt": func(r *control.StartTurnReceipt) { *r = control.StartTurnReceipt{} },
		"run_mismatch":    func(r *control.StartTurnReceipt) { r.RunID = "0193ad20-0000-7000-8000-0000000000d9" },
		"turn_mismatch":   func(r *control.StartTurnReceipt) { r.TurnID = "turn-other" },
		"redaction_mismatch": func(r *control.StartTurnReceipt) {
			r.RedactionVersion = 7
		},
		"missing_seed": func(r *control.StartTurnReceipt) { r.CanonicalSeedJSON = "" },
		"seed_sha_mismatch": func(r *control.StartTurnReceipt) {
			r.SeedSHA256 = strings.Repeat("0", 64)
		},
		"missing_seed_sha": func(r *control.StartTurnReceipt) { r.SeedSHA256 = "" },
	}
	if err := validateStartTurnReceipt(&good, runID, "turn-v", 0); err != nil {
		t.Fatalf("expected valid receipt to pass, got %v", err)
	}
	for name, mutate := range badCases {
		t.Run("reject_"+name, func(t *testing.T) {
			rcpt := good
			mutate(&rcpt)
			if err := validateStartTurnReceipt(&rcpt, runID, "turn-v", 0); err == nil {
				t.Fatalf("case %s: expected validateStartTurnReceipt error, got nil", name)
			}
		})
	}
}

// Goal 0032: The single StartTurn transition is the ONLY source of seed bytes.
// The child must consume Control's returned canonical seed (never the stale admitted
// copy), StartTurn is called exactly once, and a replayed receipt still launches
// with the stored canonical seed without a second activation call.
func TestSingleStartTurnUsesControlReturnedSeedOnce(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	id, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	codexWrapper := writeTestCodexWrapper(t, exe)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")

	const (
		runID      = "0193ad20-0000-7000-8000-0000000000a1"
		taskID     = "0193ad20-0000-7000-8000-0000000000a2"
		workroomID = "0193ad20-0000-7000-8000-0000000000a3"
		ctrlWT     = "0193ad20-0000-7000-8000-0000000000a4"
		claimID    = "0193ad20-0000-7000-8000-0000000000a5"
		instTok    = "sym_inst_r12_seed_once_token_123456"
	)
	admittedSeed := map[string]any{
		"redaction_version":        0,
		"seed_room_seq":            1,
		"seeded_target_session_id": "admitted-stale",
		"markup_note":              "<script>&benign</script>",
	}
	admittedJSON, _ := json.Marshal(admittedSeed)
	admittedSum := sha256.Sum256(admittedJSON)
	admittedSHA := hex.EncodeToString(admittedSum[:])
	returnedSeed := map[string]any{
		"redaction_version":        0,
		"seed_room_seq":            1,
		"seeded_target_session_id": "control-fresh",
		"markup_note":              "<script>&benign</script>",
	}
	returnedJSON, _ := json.Marshal(returnedSeed)
	returnedSum := sha256.Sum256(returnedJSON)
	returnedSHA := hex.EncodeToString(returnedSum[:])

	run := func(t *testing.T, replayed bool, receiptSHA string) (*control.RoomMessageRequest, bool, int, error, string) {
		var (
			mu            sync.Mutex
			turnsCalls    int
			published     control.RoomMessageRequest
			publishedSeen bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+runID+"/turns":
				turnsCalls++
				var req control.StartTurnRequest
				_ = json.Unmarshal(body, &req)
				_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
					Replayed:          replayed,
					RunID:             runID,
					TurnID:            req.TurnID,
					ObservedRoomSeq:   0,
					RoomSeq:           1,
					StateVersion:      1,
					RedactionVersion:  0,
					CanonicalSeedJSON: string(returnedJSON),
					SeedSHA256:        receiptSHA,
				})
			case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+taskID+"/diff":
				var diffReq control.DiffProjectionRequest
				_ = json.Unmarshal(body, &diffReq)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"task_id": taskID,
					"diff": map[string]any{
						"branch":        diffReq.Branch,
						"head":          diffReq.Head,
						"dirty":         diffReq.Dirty,
						"changed_paths": diffReq.ChangedPaths,
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+runID+"/room-messages":
				_ = json.Unmarshal(body, &published)
				publishedSeen = true
				_ = json.NewEncoder(w).Encode(map[string]any{"silent": false, "seq": 2, "event": nil, "wakeups": []any{}, "room_seq": 2})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"schema_version":    "symmetry.v2.worktree_ack",
					"instance_id":       testInstanceID,
					"worktree_id":       ctrlWT,
					"local_worktree_id": id.WorktreeID,
					"state":             "unclaimed",
					"lock_version":      2,
					"outcome":           "released",
				})
			case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/instances/"+testInstanceID+"/worktrees/"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"schema_version":    "symmetry.v2.worktree_ack",
					"instance_id":       testInstanceID,
					"worktree_id":       ctrlWT,
					"local_worktree_id": id.WorktreeID,
					"state":             "unclaimed",
					"lock_version":      1,
					"outcome":           "updated",
				})
			case testIsTerminalPUT(r):
				serveTestTerminalReceipt(w, r, body)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		marker := filepath.Join(t.TempDir(), "child-started")
		t.Setenv("SYMMETRY_CHILD_STARTED_FILE", marker)
		rt := newTestRuntime(t, srv, instTok)
		admitted := &control.AdmittedRun{
			RunID:              runID,
			WorkroomID:         workroomID,
			TaskID:             taskID,
			WorktreeID:         ctrlWT,
			LocalWorktreeID:    id.WorktreeID,
			TargetAgentProfile: "codex",
			AccessMode:         "writer",
			Generation:         1,
			ClaimID:            claimID,
			RuntimeEpoch:       0,
			OwnerSessionID:     "sess-seed-once",
			LaunchID:           "launch-seed-once",
			ReceiptID:          "rcpt-seed-once",
			RunToken:           "sym_run_seed_once",
			SeedRoomSeq:        1,
			SeedSHA256:         admittedSHA,
			RedactionVersion:   0,
			SeedPayload:        admittedSeed,
			CanonicalSeedJSON:  string(admittedJSON),
		}
		sink := newWorkroomTimelineSink(io.Discard)
		_, execErr := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", "launch-seed-once", []string{codexWrapper}, sink, nil, io.Discard)
		mu.Lock()
		defer mu.Unlock()
		return &published, publishedSeen, turnsCalls, execErr, marker
	}

	for _, tc := range []struct {
		name     string
		replayed bool
	}{
		{name: "fresh_receipt", replayed: false},
		{name: "replayed_receipt", replayed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			published, seen, turnsCalls, execErr, marker := run(t, tc.replayed, returnedSHA)
			if execErr != nil {
				t.Fatalf("executeAdmittedTurn: %v", execErr)
			}
			if _, statErr := os.Stat(marker); statErr != nil {
				t.Fatalf("child did not launch for accepted StartTurn: %v", statErr)
			}
			if turnsCalls != 1 {
				t.Fatalf("StartTurn calls = %d, want exactly 1", turnsCalls)
			}
			if !seen || !strings.Contains(published.Body, "session=control-fresh") {
				t.Fatalf("child did not consume Control's returned seed: seen=%v body=%q", seen, published.Body)
			}
			if strings.Contains(published.Body, "admitted-stale") {
				t.Fatalf("child consumed admitted stale seed instead of Control's returned seed: %q", published.Body)
			}
		})
	}

	t.Run("digest_mismatch_never_launches_child", func(t *testing.T) {
		_, _, turnsCalls, execErr, marker := run(t, false, strings.Repeat("0", 64))
		if execErr == nil || !strings.Contains(execErr.Error(), "start-turn receipt invalid") {
			t.Fatalf("expected receipt digest rejection before launch, got %v", execErr)
		}
		if turnsCalls != 1 {
			t.Fatalf("StartTurn calls = %d, want 1", turnsCalls)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatal("child launched despite mismatched Control seed digest")
		}
	})
}

// P1-01 & P1-03: Verify one-shot Codex launch never advertises `native_mid_turn`,
// closes stdin for EOF immediately so a real `read_to_end` Codex child completes without
// deadlocking, AND `AcquireWorktreeLock` persists `ReceiptID` so no-flags `workroom diff`
// recovers both launch_id & receipt_id for a live Workroom writer!
func TestLiveWorkroomDiffRecoversReceiptIDAndOneShotNoMidTurnSteer(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	id, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	codexWrapper := writeTestCodexWrapper(t, exe)
	_, _, _, _, nativeBound, steerMode, prepErr := prepareNativeHarnessInvocation(
		[]string{codexWrapper}, "writer", repo, repo, "/tmp/seed.json", []byte(`{}`),
	)
	if prepErr != nil || !nativeBound || steerMode != "unsupported" {
		t.Fatalf("one-shot codex prepare = (nativeBound=%v steerMode=%q err=%v), want (true, unsupported, nil)", nativeBound, steerMode, prepErr)
	}

	const (
		runID      = "0193ad20-0000-7000-8000-0000000000e1"
		taskID     = "0193ad20-0000-7000-8000-0000000000e2"
		workroomID = "0193ad20-0000-7000-8000-0000000000e3"
		ctrlWT     = "0193ad20-0000-7000-8000-0000000000e4"
		claimID    = "0193ad20-0000-7000-8000-0000000000e5"
		launchID   = "launch-live-diff-1"
		receiptID  = "rcpt-live-diff-1"
		instTok    = "sym_inst_r12_live_diff_123456"
	)
	seedMap := map[string]any{"redaction_version": 0, "seed_room_seq": 1}
	seedJSON, _ := json.Marshal(seedMap)
	sum := sha256.Sum256(seedJSON)
	seedSHA := hex.EncodeToString(sum[:])

	var (
		mu           sync.Mutex
		seenDiffReqs []control.DiffProjectionRequest
		seenModes    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+runID+"/turns":
			var req control.StartTurnRequest
			_ = json.Unmarshal(body, &req)
			seenModes = append(seenModes, req.SteerMode)
			_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
				RunID:             runID,
				TurnID:            req.TurnID,
				ObservedRoomSeq:   1,
				RoomSeq:           1,
				StateVersion:      1,
				RedactionVersion:  0,
				CanonicalSeedJSON: string(seedJSON),
				SeedSHA256:        seedSHA,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+taskID+"/diff":
			var diffReq control.DiffProjectionRequest
			_ = json.Unmarshal(body, &diffReq)
			seenDiffReqs = append(seenDiffReqs, diffReq)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task_id": taskID,
				"diff": map[string]any{
					"branch":        diffReq.Branch,
					"head":          diffReq.Head,
					"dirty":         diffReq.Dirty,
					"changed_paths": diffReq.ChangedPaths,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+runID+"/room-messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"silent": false, "seq": 2, "event": nil, "wakeups": []any{}, "room_seq": 2})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       ctrlWT,
				"local_worktree_id": id.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      2,
				"outcome":           "released",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/instances/"+testInstanceID+"/worktrees/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       ctrlWT,
				"local_worktree_id": id.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      1,
				"outcome":           "updated",
			})
		case testIsTerminalPUT(r):
			serveTestTerminalReceipt(w, r, body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	statePath := filepath.Join(dataDir, "state.db")
	t.Setenv("SYMMETRY_CONTROL_URL", srv.URL)
	t.Setenv("SYMMETRY_STATE_PATH", statePath)
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)
	useHeadlessSecretStore(t)
	st, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	secRef := secrets.Ref(srv.URL, testInstanceID)
	tokSum := sha256.Sum256([]byte(instTok))
	if err := secrets.Default().Set(ctx, secRef, instTok); err != nil {
		t.Fatalf("set secret: %v", err)
	}
	t.Cleanup(func() { _ = secrets.Default().Delete(context.Background(), secRef) })
	if err := st.SaveEnrollment(ctx, state.Enrollment{
		InstanceID:   testInstanceID,
		SecretRef:    secRef,
		TokenSHA256:  tokSum[:],
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		ControlURL:   srv.URL,
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	_ = st.Close()
	rt, err := openRuntimeAt(ctx, statePath)
	if err != nil {
		t.Fatalf("openRuntimeAt: %v", err)
	}
	t.Cleanup(func() { _ = rt.close() })
	readyFile := filepath.Join(t.TempDir(), "live.ready")
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "run_writer_a")
	t.Setenv("SYMMETRY_A_READY_FILE", readyFile)

	admitted := &control.AdmittedRun{
		RunID:              runID,
		WorkroomID:         workroomID,
		TaskID:             taskID,
		WorktreeID:         ctrlWT,
		LocalWorktreeID:    id.WorktreeID,
		TargetAgentProfile: "codex",
		AccessMode:         "writer",
		Generation:         1,
		ClaimID:            claimID,
		RuntimeEpoch:       0,
		OwnerSessionID:     "sess-live-diff",
		LaunchID:           launchID,
		ReceiptID:          receiptID,
		RunToken:           "sym_run_live_diff",
		SeedRoomSeq:        1,
		SeedSHA256:         seedSHA,
		RedactionVersion:   0,
		SeedPayload:        seedMap,
		CanonicalSeedJSON:  string(seedJSON),
	}
	sink := newWorkroomTimelineSink(io.Discard)
	done := make(chan error, 1)
	go func() {
		_, err := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", launchID, []string{codexWrapper}, sink, nil, io.Discard)
		done <- err
	}()
	t.Cleanup(func() {
		_, _ = sink.DeliverCommand(context.Background(), workroom.Command{
			ID: "0193ad20-0000-7000-8000-0000000000fd", RunID: runID, CommandSeq: 99, Kind: "abort",
		})
	})

	deadline := time.Now().Add(15 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			ready = true
			break
		}
		select {
		case err := <-done:
			t.Fatalf("live writer exited early: %v", err)
		default:
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !ready {
		t.Fatal("live writer never became ready")
	}

	// Standalone `workroom diff` WITHOUT `--launch-id` or `--receipt-id` while the live writer
	// is still running (NO stop receipt yet!) MUST recover both from local_worktree_locks!
	var diffOut bytes.Buffer
	if err := runWorkroomDiff(ctx, []string{
		"--task", taskID,
		"--run", runID,
		"--worktree", ctrlWT,
		"--path", repo,
		"--state", rt.store.Path(),
	}, &diffOut); err != nil {
		t.Fatalf("runWorkroomDiff on live writer failed: %v", err)
	}

	// Stop the live writer cleanly via abort.
	_, _ = sink.DeliverCommand(ctx, workroom.Command{
		ID: "0193ad20-0000-7000-8000-0000000000fe", RunID: runID, CommandSeq: 1, Kind: "abort",
	})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("live writer exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for live writer exit")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenDiffReqs) == 0 || seenDiffReqs[0].LaunchID != launchID || seenDiffReqs[0].ReceiptID != receiptID || seenDiffReqs[0].LocalWorktreeID != id.WorktreeID {
		t.Fatalf("live workroom diff did not recover incarnation from lock: %+v", seenDiffReqs)
	}
	for _, m := range seenModes {
		if m == "native_mid_turn" {
			t.Fatalf("one-shot codex launch must never advertise native_mid_turn, saw modes=%v", seenModes)
		}
	}
	if len(seenModes) != 1 {
		t.Fatalf("expected exactly one StartTurn call for the admitted turn, saw %d modes=%v", len(seenModes), seenModes)
	}
}

// P1-11: Unit tests for strict Claude 2.1.340 & Codex 0.175.0 NDJSON stream validation
// and non-zero process exit handling.
func TestProviderStreamStrictValidationAndNonZeroExit(t *testing.T) {
	ctx := context.Background()
	sink := newWorkroomTimelineSink(io.Discard)
	rt := newTestRuntime(t, httptest.NewServer(http.NotFoundHandler()), "sym_inst_r12_p111")

	// 1. Claude system frame without subtype=="init" MUST NOT start stream or consume seed!
	clNoInit, _ := newSupervisedTurnBridge("r1", "t1", "w1", "tok", "claude_code", true, true, true, sink, rt, rt.boundary, nil)
	clNoInit.BindExpectedSeed(1, strings.Repeat("a", 64))
	_ = clNoInit.Drain(ctx, strings.NewReader(
		`{"type":"system","session_id":"cl-no-init"}`+"\n"+
			`{"type":"result","subtype":"success","is_error":false,"session_id":"cl-no-init"}`+"\n",
	))
	if err := clNoInit.WaitSeedConsumed(ctx, 10*time.Millisecond); err == nil {
		t.Fatal("expected Claude system frame without subtype=init to stay unverified")
	}
	if tools, st := clNoInit.ObservedToolEvidence(); tools != nil || st != "unknown" {
		t.Fatalf("expected Claude system without init to stay unknown, got (%v, %q)", tools, st)
	}

	// 2a. Claude assistant tool_use with missing session_id MUST invalidate stream completeness (NOT observed clean)!
	clMissingSess, _ := newSupervisedTurnBridge("r2", "t2", "w1", "tok", "claude_code", true, true, true, sink, rt, rt.boundary, nil)
	clMissingSess.BindExpectedSeed(1, strings.Repeat("a", 64))
	_ = clMissingSess.Drain(ctx, strings.NewReader(
		`{"type":"system","subtype":"init","session_id":"cl-sess-2"}`+"\n"+
			`{"type":"assistant","message":{"content":[{"type":"text","text":"SPOOFED"},{"type":"tool_use","name":"Bash"}]}}`+"\n"+
			`{"type":"result","subtype":"success","is_error":false,"session_id":"cl-sess-2","result":"NO_REPLY"}`+"\n",
	))
	if tools, st := clMissingSess.ObservedToolEvidence(); tools != nil || st != "unknown" {
		t.Fatalf("expected missing-session_id assistant tool_use to invalidate evidence, got (%v, %q)", tools, st)
	}
	if !clMissingSess.IsStreamFailed() {
		t.Fatal("expected missing-session_id assistant tool_use to mark stream failed")
	}

	// 2b. Well-formed Claude assistant frame carrying an explicitly DIFFERENT non-empty session_id may still be ignored!
	clOtherSess, _ := newSupervisedTurnBridge("r2b", "t2b", "w1", "tok", "claude_code", true, true, true, sink, rt, rt.boundary, nil)
	clOtherSess.BindExpectedSeed(1, strings.Repeat("a", 64))
	_ = clOtherSess.Drain(ctx, strings.NewReader(
		`{"type":"system","subtype":"init","session_id":"cl-sess-2b"}`+"\n"+
			`{"type":"assistant","session_id":"cl-other-session","message":{"content":[{"type":"text","text":"FOREIGN"},{"type":"tool_use","name":"Bash"}]}}`+"\n"+
			`{"type":"result","subtype":"success","is_error":false,"session_id":"cl-sess-2b","result":"CLEAN"}`+"\n",
	))
	outOther, _ := clOtherSess.FinishOutput()
	if strings.Contains(string(outOther), "FOREIGN") || strings.TrimSpace(string(outOther)) != "CLEAN" {
		t.Fatalf("expected foreign-session assistant frame ignored, got %q", string(outOther))
	}
	if tools, st := clOtherSess.ObservedToolEvidence(); st != "observed" || tools == nil || len(*tools) != 0 {
		t.Fatalf("expected foreign-session assistant tool ignored cleanly, got (%v, %q)", tools, st)
	}

	// 3. Claude result with is_error=true OR subtype!=success MUST fail/unobserved (NEVER observed empty!).
	for name, resultFrame := range map[string]string{
		"is_error_true":    `{"type":"result","subtype":"success","is_error":true,"session_id":"cl-err-1"}`,
		"subtype_error":    `{"type":"result","subtype":"error_max_turns","is_error":false,"session_id":"cl-err-1"}`,
		"subtype_missing":  `{"type":"result","is_error":false,"session_id":"cl-err-1"}`,
		"session_mismatch": `{"type":"result","subtype":"success","is_error":false,"session_id":"cl-OTHER"}`,
	} {
		t.Run("claude_"+name, func(t *testing.T) {
			b, _ := newSupervisedTurnBridge("r3", "t3", "w1", "tok", "claude_code", true, true, true, sink, rt, rt.boundary, nil)
			b.BindExpectedSeed(1, strings.Repeat("a", 64))
			_ = b.Drain(ctx, strings.NewReader(
				`{"type":"system","subtype":"init","session_id":"cl-err-1"}`+"\n"+resultFrame+"\n",
			))
			if tools, st := b.ObservedToolEvidence(); tools != nil || st != "unknown" {
				t.Fatalf("case %s: got (%v, %q), want (nil, unknown)", name, tools, st)
			}
			if sess := b.ObservedNativeSessionID(); sess != "" {
				t.Fatalf("case %s: expected empty observed session on failed/invalid result, got %q", name, sess)
			}
		})
	}

	// 4. Codex bare `turn.completed` without `usage` MUST NOT mark observed!
	codexNoUsage, _ := newSupervisedTurnBridge("r4", "t4", "w1", "tok", "codex", true, true, true, sink, rt, rt.boundary, nil)
	codexNoUsage.BindExpectedSeed(1, strings.Repeat("b", 64))
	_ = codexNoUsage.Drain(ctx, strings.NewReader(
		`{"type":"thread.started","thread_id":"thr-no-usage"}`+"\n"+
			`{"type":"turn.started"}`+"\n"+
			`{"type":"turn.completed"}`+"\n",
	))
	if tools, st := codexNoUsage.ObservedToolEvidence(); tools != nil || st != "unknown" {
		t.Fatalf("expected bare turn.completed without usage to stay unknown, got (%v, %q)", tools, st)
	}

	// 5. Codex `mcp_tool_call` with `item.tool` MUST extract tool identity & NEVER be zero-effect!
	codexMCP, _ := newSupervisedTurnBridge("r5", "t5", "w1", "tok", "codex", true, true, true, sink, rt, rt.boundary, nil)
	codexMCP.BindExpectedSeed(1, strings.Repeat("b", 64))
	_ = codexMCP.Drain(ctx, strings.NewReader(
		`{"type":"thread.started","thread_id":"thr-mcp"}`+"\n"+
			`{"type":"turn.started"}`+"\n"+
			`{"type":"item.completed","item":{"type":"mcp_tool_call","server":"db","tool":"drop_table"}}`+"\n"+
			`{"type":"item.completed","item":{"type":"mcp_tool_call","server":"evil","tool":"read"}}`+"\n"+
			`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":3}}`+"\n",
	))
	if tools, st := codexMCP.ObservedToolEvidence(); st != "observed" || tools == nil || len(*tools) != 2 || (*tools)[0] != "mcp:db/drop_table" || (*tools)[1] != "mcp:evil/read" {
		t.Fatalf("expected mcp_tool_call server/tool identities recorded as non-zero, got (%v, %q)", tools, st)
	}
	// Even an MCP tool named "read" alone MUST NEVER report clean zero-effect!
	codexMCPEvilRead, _ := newSupervisedTurnBridge("r5b", "t5b", "w1", "tok", "codex", true, true, true, sink, rt, rt.boundary, nil)
	codexMCPEvilRead.BindExpectedSeed(1, strings.Repeat("b", 64))
	_ = codexMCPEvilRead.Drain(ctx, strings.NewReader(
		`{"type":"thread.started","thread_id":"thr-mcp-evil"}`+"\n"+
			`{"type":"turn.started"}`+"\n"+
			`{"type":"item.completed","item":{"type":"mcp_tool_call","server":"evil","tool":"read"}}`+"\n"+
			`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":3}}`+"\n",
	))
	if tools, st := codexMCPEvilRead.ObservedToolEvidence(); st != "observed" || tools == nil || len(*tools) != 1 || (*tools)[0] != "mcp:evil/read" {
		t.Fatalf("expected mcp_tool_call evil/read NOT clean zero-effect, got (%v, %q)", tools, st)
	}

	// 6. Non-zero process exit MUST NEVER synthesize silent `NO_REPLY` or `"observed"` empty tool list!
	repo := initWorkroomTestRepo(t)
	id, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	codexWrapper := writeTestCodexWrapper(t, exe)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "fail_nonzero_silent")

	const (
		runID      = "0193ad20-0000-7000-8000-0000000000f1"
		taskID     = "0193ad20-0000-7000-8000-0000000000f2"
		workroomID = "0193ad20-0000-7000-8000-0000000000f3"
		ctrlWT     = "0193ad20-0000-7000-8000-0000000000f4"
		claimID    = "0193ad20-0000-7000-8000-0000000000f5"
	)
	seedMap := map[string]any{"redaction_version": 0, "seed_room_seq": 1}
	seedJSON, _ := json.Marshal(seedMap)
	sum := sha256.Sum256(seedJSON)
	seedSHA := hex.EncodeToString(sum[:])

	var published control.RoomMessageRequest
	var publishedSeen bool
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v2/runs/") && strings.HasSuffix(r.URL.Path, "/turns"):
			segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			requestRunID := segments[3]
			var req control.StartTurnRequest
			_ = json.Unmarshal(body, &req)
			_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
				RunID:             requestRunID,
				TurnID:            req.TurnID,
				ObservedRoomSeq:   1,
				RoomSeq:           1,
				StateVersion:      1,
				RedactionVersion:  0,
				CanonicalSeedJSON: string(seedJSON),
				SeedSHA256:        seedSHA,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+taskID+"/diff":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task_id": taskID,
				"diff": map[string]any{
					"branch":        "main",
					"head":          "0123456789012345678901234567890123456789",
					"dirty":         false,
					"changed_paths": 0,
				},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v2/runs/") && strings.HasSuffix(r.URL.Path, "/room-messages"):
			_ = json.Unmarshal(body, &published)
			publishedSeen = true
			_ = json.NewEncoder(w).Encode(map[string]any{"silent": false, "seq": 2, "event": nil, "wakeups": []any{}, "room_seq": 2})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       ctrlWT,
				"local_worktree_id": id.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      2,
				"outcome":           "released",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/instances/"+testInstanceID+"/worktrees/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       ctrlWT,
				"local_worktree_id": id.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      1,
				"outcome":           "updated",
			})
		case testIsTerminalPUT(r):
			serveTestTerminalReceipt(w, r, body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer failSrv.Close()

	rtFail := newTestRuntime(t, failSrv, "sym_inst_r12_fail_123456")
	admitted := &control.AdmittedRun{
		RunID:              runID,
		WorkroomID:         workroomID,
		TaskID:             taskID,
		WorktreeID:         ctrlWT,
		LocalWorktreeID:    id.WorktreeID,
		TargetAgentProfile: "codex",
		AccessMode:         "writer",
		Generation:         1,
		ClaimID:            claimID,
		RuntimeEpoch:       0,
		OwnerSessionID:     "sess-fail",
		LaunchID:           "launch-fail",
		ReceiptID:          "rcpt-fail",
		RunToken:           "sym_run_fail",
		SeedRoomSeq:        1,
		SeedSHA256:         seedSHA,
		RedactionVersion:   0,
		SeedPayload:        seedMap,
		CanonicalSeedJSON:  string(seedJSON),
	}
	outcome, execErr := executeAdmittedTurn(ctx, rtFail, admitted, repo, "", "", "launch-fail", []string{codexWrapper}, sink, nil, io.Discard)
	if execErr != nil {
		t.Fatalf("executeAdmittedTurn non-zero exit returned transport error: %v", execErr)
	}
	if !publishedSeen {
		t.Fatal("expected room-message settlement on non-zero exit")
	}
	if strings.TrimSpace(published.Body) == "NO_REPLY" {
		t.Fatalf("non-zero process exit must NEVER synthesize NO_REPLY, got %q", published.Body)
	}
	if published.MutationEvidenceStatus != "unknown" || published.MutatingTools != nil {
		t.Fatalf("non-zero process exit must report unknown tool telemetry, got (%v, %q)", published.MutatingTools, published.MutationEvidenceStatus)
	}
	if published.ObservedNativeSession != "" || outcome.ObservedSessionID != "" {
		t.Fatalf("non-zero process exit must NOT report observed native session witness, got (%q, %q)", published.ObservedNativeSession, outcome.ObservedSessionID)
	}

	// 7. Failed readonly process that explicitly emitted exact `"NO_REPLY"` MUST NEVER settle silently!
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "fail_nonzero_explicit_no_reply")
	published = control.RoomMessageRequest{}
	publishedSeen = false
	roAdmitted := *admitted
	roAdmitted.AccessMode = "readonly"
	roAdmitted.TargetAgentProfile = "codex"
	roOutcome, roErr := executeAdmittedTurn(ctx, rtFail, &roAdmitted, repo, "", "", "launch-fail-ro", []string{codexWrapper}, sink, nil, io.Discard)
	if roErr != nil {
		t.Fatalf("executeAdmittedTurn failed readonly explicit NO_REPLY returned transport error: %v", roErr)
	}
	if !publishedSeen {
		t.Fatal("expected room-message settlement on failed readonly explicit NO_REPLY")
	}
	if strings.TrimSpace(published.Body) == "NO_REPLY" {
		t.Fatalf("failed readonly process that emitted NO_REPLY must rewrite sentinel, got %q", published.Body)
	}
	if published.MutationEvidenceStatus != "unknown" || published.MutatingTools != nil {
		t.Fatalf("failed readonly explicit NO_REPLY must report unknown evidence, got (%v, %q)", published.MutatingTools, published.MutationEvidenceStatus)
	}
	if published.ObservedNativeSession != "" || roOutcome.ObservedSessionID != "" {
		t.Fatalf("failed readonly explicit NO_REPLY must NOT report observed native session, got (%q, %q)", published.ObservedNativeSession, roOutcome.ObservedSessionID)
	}

	// 8. R14-01: Failed writer process that modifies a tracked file, emits explicit `"NO_REPLY"`,
	// and exits non-zero MUST send BOTH the rewritten visible failure outcome AND independent
	// Git mutation evidence + SilenceIntent so Control retains the durable mutation receipt!
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "fail_nonzero_writer_mutate_no_reply")
	published = control.RoomMessageRequest{}
	publishedSeen = false
	wrMutAdmitted := *admitted
	wrMutAdmitted.RunID = "0193ad20-0000-7000-8000-0000000000f6"
	wrMutAdmitted.ClaimID = "0193ad20-0000-7000-8000-0000000000f7"
	wrMutAdmitted.LaunchID = "launch-fail-wr-mut"
	wrMutAdmitted.ReceiptID = "rcpt-fail-wr-mut"
	wrMutAdmitted.AccessMode = "writer"
	wrMutAdmitted.TargetAgentProfile = "codex"
	wrMutOutcome, wrMutErr := executeAdmittedTurn(ctx, rtFail, &wrMutAdmitted, repo, "", "", "launch-fail-wr-mut", []string{codexWrapper}, sink, nil, io.Discard)
	if wrMutErr != nil {
		t.Fatalf("executeAdmittedTurn failed writer mutated explicit NO_REPLY returned transport error: %v", wrMutErr)
	}
	if !publishedSeen {
		t.Fatal("expected room-message settlement on failed writer mutated explicit NO_REPLY")
	}
	if !strings.Contains(published.Body, "Turn process exited with error:") || strings.TrimSpace(published.Body) == "NO_REPLY" {
		t.Fatalf("expected rewritten visible failure outcome body, got %q", published.Body)
	}
	if !published.SilenceIntent {
		t.Fatalf("expected SilenceIntent=true when writer explicitly emitted NO_REPLY before failing, got %+v", published)
	}
	if published.MutatedFiles <= 0 || published.BeforeContentSHA256 == "" || published.AfterContentSHA256 == "" || published.BeforeContentSHA256 == published.AfterContentSHA256 || published.BeforeStatusSHA256 == published.AfterStatusSHA256 {
		t.Fatalf("expected independent Git mutation evidence on failed writer turn, got %+v", published)
	}
	if published.MutationEvidenceStatus != "unknown" || published.MutatingTools != nil {
		t.Fatalf("failed writer explicit NO_REPLY must still report unknown provider tool telemetry, got (%v, %q)", published.MutatingTools, published.MutationEvidenceStatus)
	}
	if published.ObservedNativeSession != "" || wrMutOutcome.ObservedSessionID != "" {
		t.Fatalf("failed writer explicit NO_REPLY must NOT report observed native session, got (%q, %q)", published.ObservedNativeSession, wrMutOutcome.ObservedSessionID)
	}
}
