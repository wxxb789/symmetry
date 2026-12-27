package main

import (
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
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// R3 New P1: If writing the `RollbackCompleted: true` journal marker fails during an
// ambiguous-completion rollback, `BackupDir` MUST be preserved, Control `aborted` MUST NOT
// be finalized, and the local SQLite writer fence MUST remain held!
func TestRelayImportRollbackMarkerWriteFailurePreservesBackupAndFences(t *testing.T) {
	ctx := context.Background()
	srcRepo := initWorkroomTestRepo(t)
	destRepo := initWorkroomTestRepo(t)
	if err := os.WriteFile(filepath.Join(srcRepo, "app.txt"), []byte("relayed-v2\n"), 0o600); err != nil {
		t.Fatalf("write src app.txt: %v", err)
	}
	destID, err := worktreeid.Resolve(ctx, destRepo)
	if err != nil {
		t.Fatalf("resolve dest: %v", err)
	}
	cand, err := agentswitch.StageRelayCandidate(ctx, srcRepo, agentswitch.RelayStageOptions{})
	if err != nil {
		t.Fatalf("stage candidate: %v", err)
	}
	bundlePath := filepath.Join(t.TempDir(), "relay.bundle")
	if err := agentswitch.ExportCandidateBundle(ctx, srcRepo, cand, bundlePath); err != nil {
		t.Fatalf("export bundle: %v", err)
	}

	const (
		transferID = "0193ad20-0000-7000-8000-0000000000b1"
		ctrlWT     = "0193ad20-0000-7000-8000-0000000000b2"
		instTok    = "sym_inst_r11_rollback_token_123456"
	)
	var (
		mu                sync.Mutex
		abortConfirmedCnt int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/relay-transfers/"+transferID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"transfer_id":              transferID,
				"source_instance_id":       testInstanceID,
				"source_worktree_id":       ctrlWT,
				"source_local_worktree_id": destID.WorktreeID,
				"target_instance_id":       testInstanceID,
				"state":                    "consented",
				"consented":                true,
				"candidate_oid":            cand.CandidateOID,
				"file_manifest_sha256":     cand.ManifestSHA256,
				"manifest":                 map[string]any{},
				"excluded_paths":           []string{},
				"expires_at":               time.Now().UTC().Add(5 * time.Minute).Format("2006-01-02T15:04:05Z"),
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/instances/"+testInstanceID+"/worktrees/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"worktree_id":       ctrlWT,
				"local_worktree_id": destID.WorktreeID,
				"state":             "unclaimed",
				"lock_version":      1,
				"outcome":           "updated",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/relay-transfers/"+transferID+"/reserve":
			_ = json.NewEncoder(w).Encode(control.RelayReserveReceipt{
				TransferID:       transferID,
				State:            "reserved",
				TargetWorktreeID: ctrlWT,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/relay-transfers/"+transferID+"/complete":
			w.WriteHeader(http.StatusBadGateway)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/relay-transfers/"+transferID+"/reconcile":
			var req struct {
				RollbackCompleted bool `json:"rollback_completed"`
			}
			_ = json.Unmarshal(body, &req)
			if req.RollbackCompleted {
				mu.Lock()
				abortConfirmedCnt++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(control.RelayReconcileReceipt{
					TransferID:               transferID,
					State:                    "aborted",
					VerifiedTargetWorktreeID: ctrlWT,
					CandidateOID:             cand.CandidateOID,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(control.RelayReconcileReceipt{
				TransferID:               transferID,
				State:                    "rolling_back",
				VerifiedTargetWorktreeID: ctrlWT,
				CandidateOID:             cand.CandidateOID,
			})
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

	// Fail ONLY the RollbackCompleted=true journal write while allowing the initial journal write!
	restoreHook := agentswitch.SetSaveRelayRecoveryJournalHookForTest(func(_ string, j agentswitch.RelayRecoveryJournal) error {
		if j.RollbackCompleted {
			return errors.New("simulated disk write failure on rollback_completed")
		}
		return nil
	})
	defer restoreHook()

	err = runWorkroomImportRelay(ctx, []string{
		"--path", destRepo,
		"--bundle", bundlePath,
		"--transfer", transferID,
		"--state", statePath,
	}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "rollback_completed") {
		t.Fatalf("expected rollback_completed persistence error, got %v", err)
	}

	// 1. Control abort confirmation MUST NOT have been called!
	mu.Lock()
	aborts := abortConfirmedCnt
	mu.Unlock()
	if aborts != 0 {
		t.Fatalf("Control aborted was finalized %d times despite rollback_completed journal write failure!", aborts)
	}

	// 2. The durable journal record AND the backup directory MUST survive the failed write!
	rtCheck := newTestRuntimeAt(t, statePath)
	defer rtCheck.close()
	jLoaded, loadErr := agentswitch.LoadRelayRecoveryJournal(ctx, rtCheck.store, transferID)
	if loadErr != nil || jLoaded == nil {
		t.Fatalf("expected recovery journal to be preserved, got (%+v, %v)", jLoaded, loadErr)
	}
	if jLoaded.RollbackCompleted {
		t.Fatalf("expected journal RollbackCompleted=false after failed write")
	}
	if _, statErr := os.Stat(jLoaded.BackupDir); statErr != nil {
		t.Fatalf("expected BackupDir %q to be preserved after failed marker write, stat err=%v", jLoaded.BackupDir, statErr)
	}

	// 3. Local SQLite writer fence MUST still be held!
	if claimed, cErr := rtCheck.store.ReclaimLocalWorktreeSwitchLock(ctx, destID.WorktreeID, "other-writer", "writer", "other-writer"); cErr != nil || claimed {
		t.Fatalf("expected local SQLite fence to remain held after failed marker write, claimed=%v err=%v", claimed, cErr)
	}

	// 4. Destination file was restored to original "base\n".
	if raw, rErr := os.ReadFile(filepath.Join(destRepo, "app.txt")); rErr != nil || string(raw) != "base\n" {
		t.Fatalf("expected destination app.txt restored to base, got %q err=%v", string(raw), rErr)
	}
}

// P1-06 & Goal 0032: Synchronized Go test proving the single StartTurn transition
// blocks child launch on a quarantine race before any seed bytes are disclosed:
//  1. A quarantine committed BEFORE StartTurn rejects stale_redaction_version,
//  2. A quarantine racing at StartTurn commit rejects the transition;
//
// in both cases the child never launches and no seed bytes reach it.
func TestSingleStartTurnQuarantineRejectsBeforeChildLaunch(t *testing.T) {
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

	runCase := func(t *testing.T, quarantineBeforeStart bool) {
		var (
			mu                sync.Mutex
			roomRV            int64
			startTurnCalled   bool
			startTurnRejected bool
			noLaunchCalls     int
		)
		const (
			runID      = "0193ad20-0000-7000-8000-0000000000c1"
			taskID     = "0193ad20-0000-7000-8000-0000000000c2"
			workroomID = "0193ad20-0000-7000-8000-0000000000c3"
			ctrlWT     = "0193ad20-0000-7000-8000-0000000000c4"
			claimID    = "0193ad20-0000-7000-8000-0000000000c5"
			instTok    = "sym_inst_r11_p106_token_123456"
		)
		seedMap := map[string]any{"redaction_version": 0, "seed_room_seq": 1}
		seedJSON, _ := json.Marshal(seedMap)
		sum := sha256.Sum256(seedJSON)
		seedSHA := hex.EncodeToString(sum[:])

		if quarantineBeforeStart {
			roomRV = 1
		}
		childMarker := filepath.Join(t.TempDir(), "child-started")
		t.Setenv("SYMMETRY_CHILD_STARTED_FILE", childMarker)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+runID+"/turns":
				var req control.StartTurnRequest
				_ = json.Unmarshal(body, &req)
				startTurnCalled = true
				if req.RedactionVersion == nil || *req.RedactionVersion != roomRV || !quarantineBeforeStart {
					// In the race case, quarantine commits before Control's commit lock.
					roomRV = 1
					startTurnRejected = true
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "stale_redaction_version"})
					return
				}
				_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
					RunID:             runID,
					TurnID:            req.TurnID,
					RoomSeq:           1,
					StateVersion:      1,
					RedactionVersion:  roomRV,
					CanonicalSeedJSON: string(seedJSON),
					SeedSHA256:        seedSHA,
					ObservedRoomSeq:   0,
				})
			case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+taskID+"/diff":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"task_id": taskID,
					"diff": map[string]any{
						"branch":        "",
						"head":          "0123456789012345678901234567890123456789",
						"dirty":         false,
						"changed_paths": 0,
					},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/no-launch-stop"):
				noLaunchCalls++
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

		rt := newTestRuntime(t, srv, instTok)
		admitted := &control.AdmittedRun{
			RunID:              runID,
			WorkroomID:         workroomID,
			TaskID:             taskID,
			WorktreeID:         ctrlWT,
			LocalWorktreeID:    id.WorktreeID,
			TargetAgentProfile: "codex",
			AccessMode:         "writer",

			ClaimID: claimID,

			RunToken:          "sym_run_p106_token",
			SeedRoomSeq:       1,
			SeedSHA256:        seedSHA,
			RedactionVersion:  0,
			SeedPayload:       seedMap,
			CanonicalSeedJSON: string(seedJSON),
		}
		sink := newWorkroomTimelineSink(io.Discard)
		prepareAdmittedWriter(t, rt, admitted, repo)
		_, execErr := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", []string{codexWrapper}, sink, nil, io.Discard)
		if execErr == nil {
			t.Fatal("expected quarantine to fail turn execution")
		}
		if _, statErr := os.Stat(childMarker); statErr == nil {
			t.Fatal("child process launched despite rejected StartTurn")
		}
		release, relErr := rt.store.WorktreeReleaseFor(ctx, id.WorktreeID, runID)
		if relErr != nil || release != nil {
			t.Fatalf("never-started attempt must not record OS evidence: %+v %v", release, relErr)
		}
		mu.Lock()
		defer mu.Unlock()
		if _, found, lockErr := rt.store.WorktreeLockFor(ctx, id.WorktreeID); lockErr != nil || found || noLaunchCalls != 1 {
			t.Fatalf("NoLaunchStop did not settle occupancy: calls=%d lock=%v err=%v", noLaunchCalls, found, lockErr)
		}
		if !startTurnCalled || !startTurnRejected {
			t.Fatalf("expected startTurnCalled=true and startTurnRejected=true, got (%v, %v)", startTurnCalled, startTurnRejected)
		}
		if !strings.Contains(execErr.Error(), "start admitted turn rejected before child launch") {
			t.Fatalf("expected StartTurn rejection before child launch, got %v", execErr)
		}
	}

	t.Run("quarantine_before_start_turn_blocks_launch", func(t *testing.T) { runCase(t, true) })
	t.Run("quarantine_race_at_start_turn_rejects_transition", func(t *testing.T) { runCase(t, false) })
}
