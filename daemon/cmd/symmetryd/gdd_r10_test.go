package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/gdd"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// TestP101DeferredSettlement503Then409And503Then200AndUncertainAdmit409 reproduces Sol's
// Round 10 P1-01 counterexamples against a loopback Control stand-in:
//  1. 503 on initial effect PUT -> run is NOT settled `succeeded` yet; subsequent 409
//     ownership_lost on replay retires the effect outbox row AND settles the run `failed`
//     (0 `succeeded` terminal transitions, 0 accepted receipts).
//  2. 503 on initial effect PUT -> run is NOT settled `succeeded` yet; subsequent 200
//     acceptance on replay drains the receipt AND settles the run `succeeded`.
//  3. Uncertain 502 on first AdmitGddIntent followed by 409 ownership_lost on retry ->
//     durably journals a failed receipt in SQLite outbox AND settles the run `failed`.
func TestP101DeferredSettlement503Then409And503Then200AndUncertainAdmit409(t *testing.T) {
	const (
		taskID   = "0193ad10-0000-7000-8000-0000000003e1"
		roomID   = "0193ad10-0000-7000-8000-0000000003e2"
		reqID    = "0193ad10-0000-7000-8000-0000000003e3"
		intentID = "0193ad10-0000-7000-8000-0000000003e4"
		bundle1  = "0193ad10-0000-7000-8000-0000000003b1"
	)
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

	repoDir := t.TempDir()
	runGitCmd(t, repoDir, "init", "-b", "main")
	runGitCmd(t, repoDir, "config", "user.name", "Test")
	runGitCmd(t, repoDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "app.txt")
	runGitCmd(t, repoDir, "commit", "-m", "init")
	subjectOut, err := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	subjectOID := strings.TrimSpace(string(subjectOut))

	policyRaw := []byte("checks:\n  - name: p101-r10\n")
	policyPath := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(policyPath, policyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	pSum := sha256.Sum256(policyRaw)
	policyHex := hex.EncodeToString(pSum[:])

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	boundary := egress.New(scrubber.NewRegistry())
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})
	enrollment := &state.Enrollment{
		InstanceID:   "0193ad10-0000-7000-8000-0000000000cc",
		SecretRef:    "test-secret-ref",
		TokenSHA256:  make([]byte, 32),
		ControlURL:   "http://127.0.0.1:1",
		InstanceKind: "automation",
		EnrolledAt:   time.Now().UTC(),
		ExpiresAt:    time.Now().Add(time.Hour),
	}

	var (
		actionKey       string
		runID           string
		effectStatuses  []int
		admitStatuses   []int
		acceptedEffects []string
		terminalStates  map[string][]string
	)
	terminalStates = map[string][]string{}

	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/stage-requests/pending":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{{
					"execution_request_id": reqID, "workroom_id": roomID, "task_id": taskID,
					"kind": "gdd_stage", "stage": "review", "access_mode": "readonly",
					"mode_generation": 1, "contract_rev": 1, "check_policy_sha256": policyHex,
					"bundle_revision_id": bundle1, "worktree_path": repoDir,
					"seed_payload": map[string]any{"subject_commit_oid": subjectOID},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+roomID+"/admit":
			var req control.AdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id": runID, "execution_request_id": req.RequestID,
				"workroom_id": roomID, "task_id": taskID, "access_mode": "readonly", "kind": "gdd_stage",
				"target_agent_profile": "gdd", "epoch_id": 0, "redaction_version": 0, "seed_room_seq": 0, "observed_room_seq": 0,
				"seed_sha256": "", "canonical_seed_json": "{}", "seed_payload": map[string]any{},
				"generation": 1, "claim_id": "0193ad10-0000-7000-8000-000000000388", "runtime_epoch": 0,
				"run_token": "sym_run_tok000000000000000000000000000", "lease_expires_at": time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z"),
				"launch_id": req.LaunchID, "receipt_id": req.ReceiptID,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "review", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey, "state": "pending",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
			if len(admitStatuses) > 0 {
				st := admitStatuses[0]
				admitStatuses = admitStatuses[1:]
				if st != http.StatusOK {
					w.WriteHeader(st)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "ownership_lost"})
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "review", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey,
				"state": "dispatch_admitted", "admission_disposition": "fresh",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/v2/receipts/effects/")
			if len(effectStatuses) > 0 {
				st := effectStatuses[0]
				effectStatuses = effectStatuses[1:]
				if st != http.StatusOK {
					w.WriteHeader(st)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "ownership_lost"})
					return
				}
			}
			acceptedEffects = append(acceptedEffects, key)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": key, "replayed": false, "outcome": "accepted"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			parts := strings.Split(r.URL.Path, "/")
			rID := parts[len(parts)-3]
			st, _ := body["state"].(string)
			terminalStates[rID] = append(terminalStates[rID], st)
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": rID, "transition_id": parts[len(parts)-1], "state": st, "replayed": false, "outcome": "accepted"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer controlSrv.Close()
	enrollment.ControlURL = controlSrv.URL
	if err := store.SaveEnrollment(context.Background(), *enrollment); err != nil {
		t.Fatal(err)
	}
	if err := store.AdoptEnrollmentScope(context.Background(), enrollment.Scope()); err != nil {
		t.Fatal(err)
	}
	wire := control.HarnessBundleRevision{
		RevisionID:   bundle1,
		Revision:     1,
		GitCommitOID: subjectOID,
		Artifacts: []control.HarnessBundleArtifact{{
			ID:         "rule-1",
			Kind:       "rule",
			Scope:      "project",
			TargetPath: "rules/rule-1.md",
			Files: []control.HarnessBundleFile{{
				Path:          "rule-1.md",
				Mode:          0o644,
				ContentBase64: "YnVuZGxlLXYx",
			}},
		}},
	}
	rev, err := wireRevision(&wire)
	if err != nil {
		t.Fatal(err)
	}
	wire.ManifestSHA256 = rev.ManifestSHA256
	wire.Artifacts[0].ContentSHA256 = rev.Artifacts[0].ContentSHA256
	if err := cacheBundle(context.Background(), store, &control.HarnessBundleResponse{Bundle: &wire}); err != nil {
		t.Fatal(err)
	}
	client, err := control.New(controlSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rt := &daemonRuntime{client: client, store: store, enrollment: enrollment, token: "sym_inst_testtoken000000000000000000000000", boundary: boundary}
	deps := automationDeps{
		runner:          treeExecRunner{},
		checkPolicyPath: policyPath,
		reviewExec: func(_ context.Context, _ gddReadOnlyExec, _ string, b gddStageBinding) (map[string]any, error) {
			return map[string]any{"verdict": "approved", "passed": true, "verified_head_oid": b.SubjectOID}, nil
		},
	}

	// Case 1: 503 on initial effect delivery -> 409 ownership_lost on replay!
	run1 := "0193ad10-0000-7000-8000-000000000301"
	runID = run1
	actionKey = "gdd:stage:review:r10_503_then_409"
	effectStatuses = []int{http.StatusServiceUnavailable, http.StatusConflict}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err == nil {
		t.Fatal("expected retryable 503 error on initial effect delivery")
	}
	// MUST NOT have settled run1 as succeeded before Control accepted the effect receipt!
	if len(terminalStates[run1]) != 0 {
		t.Fatalf("run1 MUST NOT settle while effect receipt is still unaccepted (503), got %v", terminalStates[run1])
	}
	// Replay hits 409 ownership_lost -> retires outbox row AND settles run1 as `failed`!
	drained, err := replayPendingGddEffectOutbox(context.Background(), rt, 10)
	if err == nil || drained != 0 {
		t.Fatalf("expected 409 replay rejection with drained=0, got drained=%d err=%v", drained, err)
	}
	if len(acceptedEffects) != 0 {
		t.Fatalf("expected 0 accepted effects, got %v", acceptedEffects)
	}
	if len(terminalStates[run1]) != 1 || terminalStates[run1][0] != "failed" {
		t.Fatalf("expected run1 to settle failed on permanent 409 replay rejection, got %v", terminalStates[run1])
	}
	pending, err := store.PendingOutboxByKindPrefix(context.Background(), "external_effect:", 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected permanently rejected outbox row retired, pending=%d err=%v", len(pending), err)
	}

	// Case 2: 503 on initial effect delivery -> 200 acceptance on replay!
	run2 := "0193ad10-0000-7000-8000-000000000302"
	runID = run2
	actionKey = "gdd:stage:review:r10_503_then_200"
	effectStatuses = []int{http.StatusServiceUnavailable, http.StatusOK}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err == nil {
		t.Fatal("expected retryable 503 error on initial effect delivery")
	}
	if len(terminalStates[run2]) != 0 {
		t.Fatalf("run2 MUST NOT settle while effect receipt is still unaccepted (503), got %v", terminalStates[run2])
	}
	drained, err = replayPendingGddEffectOutbox(context.Background(), rt, 10)
	if err != nil || drained != 1 {
		t.Fatalf("expected 200 replay acceptance to drain 1 receipt, drained=%d err=%v", drained, err)
	}
	if len(acceptedEffects) != 1 || acceptedEffects[0] != actionKey {
		t.Fatalf("expected acceptedEffects=[%s], got %v", actionKey, acceptedEffects)
	}
	if len(terminalStates[run2]) != 1 || terminalStates[run2][0] != "succeeded" {
		t.Fatalf("expected run2 to settle succeeded ONLY after 200 effect acceptance, got %v", terminalStates[run2])
	}

	// Case 3: Uncertain admission (502 then 409 ownership_lost, with 503 on fallback effect PUT):
	// MUST durably journal the failed receipt in SQLite outbox so recovery retries it!
	run3 := "0193ad10-0000-7000-8000-000000000303"
	runID = run3
	actionKey = "gdd:stage:review:r10_admit_502_409"
	admitStatuses = []int{http.StatusBadGateway, http.StatusConflict}
	effectStatuses = []int{http.StatusServiceUnavailable, http.StatusOK}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err == nil {
		t.Fatal("expected uncertain admit 502->409 to fail stage")
	}
	if len(terminalStates[run3]) != 1 || terminalStates[run3][0] != "failed" {
		t.Fatalf("expected run3 to settle failed on uncertain admit, got %v", terminalStates[run3])
	}
	pending, err = store.PendingOutboxByKindPrefix(context.Background(), "external_effect:", 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected uncertain admit 502->409 to durably journal failed receipt in outbox, pending=%d err=%v", len(pending), err)
	}
	drained, err = replayPendingGddEffectOutbox(context.Background(), rt, 10)
	if err != nil || drained != 1 {
		t.Fatalf("expected recovery replay to deliver journaled uncertain-admit failed receipt, drained=%d err=%v", drained, err)
	}
	if len(acceptedEffects) != 2 || acceptedEffects[1] != actionKey {
		t.Fatalf("expected replayed uncertain-admit receipt accepted, got %v", acceptedEffects)
	}
}

// TestP101RecoverRunnerAndCrashFaultAndJournalNamespaceIsolation verifies the three Round 11
// P1-01 invariants:
//  1. Restart/`symmetryd recover` (`replay.Runner`) after an initial 503 leaves both the
//     `external_effect` outbox row and `gdd_settlement:<actionKey>`, then `replay.Runner`
//     gets 200 and durably enqueues + delivers `run_terminal` (`succeeded`) in the same pass!
//  2. Fault/crash between effect acceptance and terminal outbox enqueue (simulated by
//     failing outbox scrub/enqueue during `prepareDeferredGddRunTerminal`) MUST abort WITHOUT
//     acknowledging the `external_effect` row or marking `gdd_settlement:<actionKey>` settled,
//     so the subsequent recovery succeeds with zero lost settlements!
//  3. Publication updating the bare `action_key` (e.g. `Publisher.reconcileFound`
//     writing `kind=publish, phase=settled`) MUST NOT clobber `gdd_settlement:<actionKey>`!
func TestP101RecoverRunnerAndCrashFaultAndJournalNamespaceIsolation(t *testing.T) {
	const (
		instanceID = "0193ad10-0000-7000-8000-0000000000dd"
		token      = "sym_inst_r11_recover_test_token_0000000000"
		taskID     = "0193ad10-0000-7000-8000-0000000004e1"
		roomID     = "0193ad10-0000-7000-8000-0000000004e2"
		reqID      = "0193ad10-0000-7000-8000-0000000004e3"
		intentID   = "0193ad10-0000-7000-8000-0000000004e4"
		bundle1    = "0193ad10-0000-7000-8000-0000000004b1"
		claimID    = "0193ad10-0000-7000-8000-000000000488"
	)
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

	repoDir := t.TempDir()
	runGitCmd(t, repoDir, "init", "-b", "main")
	runGitCmd(t, repoDir, "config", "user.name", "Test")
	runGitCmd(t, repoDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("r11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "app.txt")
	runGitCmd(t, repoDir, "commit", "-m", "init")
	subjectOut, err := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	subjectOID := strings.TrimSpace(string(subjectOut))

	policyRaw := []byte("checks:\n  - name: p101-r11\n")
	policyPath := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(policyPath, policyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	pSum := sha256.Sum256(policyRaw)
	policyHex := hex.EncodeToString(pSum[:])

	dbPath := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	boundary := egress.New(scrubber.NewRegistry())
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})

	var (
		actionKey       string
		runID           string
		effectStatuses  []int
		acceptedEffects []string
		terminalStates  = map[string][]string{}
	)
	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/stage-requests/pending":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{{
					"execution_request_id": reqID, "workroom_id": roomID, "task_id": taskID,
					"kind": "gdd_stage", "stage": "review", "access_mode": "readonly",
					"mode_generation": 1, "contract_rev": 1, "check_policy_sha256": policyHex,
					"bundle_revision_id": bundle1, "worktree_path": repoDir,
					"seed_payload": map[string]any{"subject_commit_oid": subjectOID},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+roomID+"/admit":
			var req control.AdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id": runID, "execution_request_id": req.RequestID,
				"workroom_id": roomID, "task_id": taskID, "access_mode": "readonly", "kind": "gdd_stage",
				"target_agent_profile": "gdd", "epoch_id": 0, "redaction_version": 0, "seed_room_seq": 0, "observed_room_seq": 0,
				"seed_sha256": "", "canonical_seed_json": "{}", "seed_payload": map[string]any{},
				"generation": 1, "claim_id": claimID, "runtime_epoch": 0,
				"run_token": "sym_run_tok000000000000000000000000000", "lease_expires_at": time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z"),
				"launch_id": req.LaunchID, "receipt_id": req.ReceiptID,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "review", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey, "state": "pending",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "review", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey,
				"state": "dispatch_admitted", "admission_disposition": "fresh",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/v2/receipts/effects/")
			if len(effectStatuses) > 0 {
				st := effectStatuses[0]
				effectStatuses = effectStatuses[1:]
				if st != http.StatusOK {
					w.WriteHeader(st)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "temporary_unavailable"})
					return
				}
			}
			acceptedEffects = append(acceptedEffects, key)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": key, "replayed": false, "outcome": "accepted"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			parts := strings.Split(r.URL.Path, "/")
			rID := parts[len(parts)-3]
			st, _ := body["state"].(string)
			terminalStates[rID] = append(terminalStates[rID], st)
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": rID, "transition_id": parts[len(parts)-1], "state": st, "replayed": false, "outcome": "accepted"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer controlSrv.Close()

	secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	ref := secrets.Ref(controlSrv.URL, instanceID)
	if err := secretStore.Set(context.Background(), ref, token); err != nil {
		t.Fatal(err)
	}
	tokDigest := sha256.Sum256([]byte(token))
	enrollment := &state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    ref,
		TokenSHA256:  tokDigest[:],
		ControlURL:   controlSrv.URL,
		InstanceKind: "automation",
		EnrolledAt:   time.Now().UTC(),
		ExpiresAt:    time.Now().Add(time.Hour),
	}
	if err := store.SaveEnrollment(context.Background(), *enrollment); err != nil {
		t.Fatal(err)
	}
	if err := store.AdoptEnrollmentScope(context.Background(), enrollment.Scope()); err != nil {
		t.Fatal(err)
	}

	wire := control.HarnessBundleRevision{
		RevisionID:   bundle1,
		Revision:     1,
		GitCommitOID: subjectOID,
		Artifacts: []control.HarnessBundleArtifact{{
			ID:         "rule-1",
			Kind:       "rule",
			Scope:      "project",
			TargetPath: "rules/rule-1.md",
			Files: []control.HarnessBundleFile{{
				Path:          "rule-1.md",
				Mode:          0o644,
				ContentBase64: "YnVuZGxlLXYx",
			}},
		}},
	}
	rev, err := wireRevision(&wire)
	if err != nil {
		t.Fatal(err)
	}
	wire.ManifestSHA256 = rev.ManifestSHA256
	wire.Artifacts[0].ContentSHA256 = rev.Artifacts[0].ContentSHA256
	if err := cacheBundle(context.Background(), store, &control.HarnessBundleResponse{Bundle: &wire}); err != nil {
		t.Fatal(err)
	}

	client, err := control.New(controlSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rt := &daemonRuntime{client: client, store: store, enrollment: enrollment, token: token, boundary: boundary}
	deps := automationDeps{
		runner:          treeExecRunner{},
		checkPolicyPath: policyPath,
		reviewExec: func(_ context.Context, _ gddReadOnlyExec, _ string, b gddStageBinding) (map[string]any, error) {
			return map[string]any{"verdict": "approved", "passed": true, "verified_head_oid": b.SubjectOID}, nil
		},
	}

	// 1. Initial 503 -> leaves BOTH `external_effect` outbox row AND `gdd_settlement:<actionKey>`,
	//    AND publication updating the bare `actionKey` MUST NOT clobber the settlement!
	run1 := "0193ad10-0000-7000-8000-000000000401"
	runID = run1
	actionKey = "gdd:stage:publish:r11_recover_and_namespace"
	effectStatuses = []int{http.StatusServiceUnavailable, http.StatusOK}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err == nil {
		t.Fatal("expected initial 503 error")
	}
	if len(terminalStates[run1]) != 0 {
		t.Fatalf("run1 MUST NOT settle while effect is unaccepted, got %v", terminalStates[run1])
	}

	// Simulate `Publisher.reconcileFound` writing `kind=publish, phase=settled` to bare `actionKey`!
	pubJournal := store
	if err := pubJournal.UpsertExternalEffectJournal(context.Background(), state.ExternalEffectJournal{
		ActionKey: actionKey,
		Kind:      "publish",
		Phase:     state.EffectPhaseSettled,
		State:     gdd.StateAlreadyIssued,
		Detail:    "PR verified",
	}); err != nil {
		t.Fatal(err)
	}
	// Verify bare publication row AND prefixed settlement row coexist independently!
	pubRow, err := store.GetExternalEffectJournal(context.Background(), actionKey)
	if err != nil || pubRow == nil || pubRow.Kind != "publish" || pubRow.Phase != state.EffectPhaseSettled {
		t.Fatalf("expected publication journal row intact at bare key, got %+v err=%v", pubRow, err)
	}
	settleRow, err := store.GetExternalEffectJournal(context.Background(), gddSettlementKey(actionKey))
	if err != nil || settleRow == nil || settleRow.Kind != "gdd_stage_settlement" || settleRow.Phase != "pending_receipt" {
		t.Fatalf("publication journal clobbered deferred settlement row! got %+v err=%v", settleRow, err)
	}

	// Close & reopen SQLite to simulate a process restart, then run `replay.Runner` (exact `symmetryd recover` wiring)!
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	restartedBoundary := egress.New(scrubber.NewRegistry())
	restarted.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := restartedBoundary.StructuredPayload(raw)
		return scrubbed, err
	})
	recoverRT := &daemonRuntime{store: restarted, client: client, enrollment: enrollment, boundary: restartedBoundary}
	runner := &replay.Runner{
		Store:                restarted,
		Secrets:              secretStore,
		Client:               client,
		OnEffectDisposition:  settleGddEffectForRunner(recoverRT),
		OnEffectAcknowledged: completeGddSettlementAfterAck(recoverRT),
	}
	res, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("replay.Runner failed: %v", err)
	}
	if res.Acknowledged != 2 || res.Pending != 0 {
		t.Fatalf("expected replay.Runner to drain BOTH effect and enqueued run_terminal (ack=2, pending=0), got %+v", res)
	}
	if len(acceptedEffects) != 1 || acceptedEffects[0] != actionKey {
		t.Fatalf("expected accepted effect %q, got %v", actionKey, acceptedEffects)
	}
	if len(terminalStates[run1]) != 1 || terminalStates[run1][0] != "succeeded" {
		t.Fatalf("expected symmetryd recover to enqueue & deliver run1 succeeded terminal, got %v", terminalStates[run1])
	}
	settledAfter, err := restarted.GetExternalEffectJournal(context.Background(), gddSettlementKey(actionKey))
	if err != nil || settledAfter == nil || settledAfter.Phase != state.EffectPhaseSettled || settledAfter.State != "succeeded" {
		t.Fatalf("expected settlement row marked settled/succeeded after recover, got %+v err=%v", settledAfter, err)
	}

	// 2. Crash/fault between effect acceptance (200) and terminal outbox enqueue:
	//    Inject a failing outbox scrubber during replay so `prepareDeferredGddRunTerminal`
	//    cannot durably persist `run_terminal`. The `external_effect` row MUST remain
	//    UNACKNOWLEDGED and `gdd_settlement:<actionKey>` MUST stay `pending_receipt`!
	run2 := "0193ad10-0000-7000-8000-000000000402"
	runID = run2
	actionKey = "gdd:stage:review:r11_fault_before_terminal_enqueue"
	effectStatuses = []int{http.StatusServiceUnavailable, http.StatusOK, http.StatusOK}
	rt2 := &daemonRuntime{client: client, store: restarted, enrollment: enrollment, token: token, boundary: restartedBoundary}
	if _, err := pollAndExecuteGddStages(context.Background(), rt2, deps, 5); err == nil {
		t.Fatal("expected initial 503 error for run2")
	}

	// Fault: make outbox enqueue fail right after effect 200 acceptance!
	restarted.SetOutboxScrubber(func(_ []byte) ([]byte, error) {
		return nil, errors.New("simulated sqlite/scrubber crash before terminal enqueue")
	})
	drained, faultErr := replayPendingGddEffectOutbox(context.Background(), rt2, 10)
	if faultErr == nil || drained != 0 {
		t.Fatalf("expected faulted terminal enqueue to abort without draining, drained=%d err=%v", drained, faultErr)
	}
	// Effect row MUST still be pending (unacked) AND settlement MUST still be pending_receipt!
	pendingEffects, err := restarted.PendingOutboxByKindPrefix(context.Background(), replay.EffectKindPrefix+":", 10)
	if err != nil || len(pendingEffects) != 1 {
		t.Fatalf("effect row MUST stay unacked when terminal enqueue fails, pending=%d err=%v", len(pendingEffects), err)
	}
	settleRow2, err := restarted.GetExternalEffectJournal(context.Background(), gddSettlementKey(actionKey))
	if err != nil || settleRow2 == nil || settleRow2.Phase != "pending_receipt" {
		t.Fatalf("settlement row MUST remain pending_receipt after terminal enqueue fault, got %+v err=%v", settleRow2, err)
	}
	if len(terminalStates[run2]) != 0 {
		t.Fatalf("expected 0 terminals for run2 after fault, got %v", terminalStates[run2])
	}

	// Restore healthy storage/scrubber and recover -> zero lost settlements!
	restarted.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := restartedBoundary.StructuredPayload(raw)
		return scrubbed, err
	})
	res2, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("post-fault recovery failed: %v", err)
	}
	if res2.Acknowledged != 2 || res2.Pending != 0 {
		t.Fatalf("expected post-fault recovery to drain effect + run_terminal, got %+v", res2)
	}
	if len(terminalStates[run2]) != 1 || terminalStates[run2][0] != "succeeded" {
		t.Fatalf("expected run2 to settle succeeded after fault recovery, got %v", terminalStates[run2])
	}
}

// TestR13Admit4xxKnownNotAdmittedDoesNotRetryOrJournalFailedReceipt verifies that
// pre-controller 401 credential_expired and 403 group_revalidation_required denials on
// AdmitGddIntent are treated as known-not-admitted: exactly 1 admission request, 0 effect
// PUTs, and 0 SQLite effect rows journaled.
func TestR13Admit4xxKnownNotAdmittedDoesNotRetryOrJournalFailedReceipt(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		code      string
		actionKey string
	}{
		{
			name:      "401_credential_expired",
			status:    http.StatusUnauthorized,
			code:      "credential_expired",
			actionKey: "gdd:stage:review:r13_admit_401",
		},
		{
			name:      "403_group_revalidation_required",
			status:    http.StatusForbidden,
			code:      "group_revalidation_required",
			actionKey: "gdd:stage:review:r13_admit_403",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const (
				intentID = "0193ad10-0000-7000-8000-0000000005e4"
				runID    = "0193ad10-0000-7000-8000-000000000501"
			)
			var (
				admitRequests int
				effectPuts    int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
					admitRequests++
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": tc.code})
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
					effectPuts++
					_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": tc.actionKey, "replayed": false, "outcome": "accepted"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			boundary := egress.New(scrubber.NewRegistry())
			store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
				scrubbed, _, err := boundary.StructuredPayload(raw)
				return scrubbed, err
			})

			client, err := control.New(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			rt := &daemonRuntime{
				client:   client,
				store:    store,
				token:    "sym_inst_r13_admit_test_token_0000000000",
				boundary: boundary,
			}
			sr := control.PendingGddStageRequest{
				TaskID:         "0193ad10-0000-7000-8000-0000000005e1",
				Stage:          "review",
				ModeGeneration: 1,
				ContractRev:    1,
			}
			intent := &control.GddIntentProjection{
				ID:        intentID,
				ActionKey: tc.actionKey,
			}
			binding := gddStageBinding{
				SubjectOID:        "0123456789abcdef0123456789abcdef01234567",
				BundleRevisionID:  "0193ad10-0000-7000-8000-0000000005b1",
				CheckPolicySHA256: strings.Repeat("a", 64),
			}

			admitted, err := admitGddIntentWithReconcile(context.Background(), rt, sr, intent, &control.AdmittedRun{
				RunID:        runID,
				ClaimID:      "0193ad10-0000-7000-8000-0000000005c1",
				Generation:   1,
				RuntimeEpoch: 0,
			}, binding)
			if admitted != nil || err == nil {
				t.Fatalf("expected error and nil admitted intent on %d %s, got admitted=%+v err=%v", tc.status, tc.code, admitted, err)
			}
			var apiErr *control.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.Code != tc.code {
				t.Fatalf("expected APIError(%d %s), got %v", tc.status, tc.code, err)
			}
			if admitRequests != 1 {
				t.Fatalf("expected exactly 1 admission request on %d %s, got %d", tc.status, tc.code, admitRequests)
			}
			if effectPuts != 0 {
				t.Fatalf("expected 0 effect PUTs on %d %s, got %d", tc.status, tc.code, effectPuts)
			}
			pending, pErr := store.PendingOutboxByKindPrefix(context.Background(), replay.EffectKindPrefix+":", 10)
			if pErr != nil || len(pending) != 0 {
				t.Fatalf("expected 0 SQLite effect rows on %d %s, got pending=%d err=%v", tc.status, tc.code, len(pending), pErr)
			}
		})
	}
}

// TestR14Admit4xxTruncatedBodyPreservesStatusAndDoesNotRetryOrJournal verifies that
// when Control sends 401 or 403 status headers on AdmitGddIntent and the response body
// truncates before its advertised Content-Length (unexpected EOF), the observed 4xx status
// is preserved so admission does not retry or journal a failed effect receipt.
func TestR14Admit4xxTruncatedBodyPreservesStatusAndDoesNotRetryOrJournal(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		code      string
		actionKey string
	}{
		{
			name:      "401_truncated_body",
			status:    http.StatusUnauthorized,
			code:      "credential_expired",
			actionKey: "gdd:stage:review:r14_admit_401_eof",
		},
		{
			name:      "403_truncated_body",
			status:    http.StatusForbidden,
			code:      "group_revalidation_required",
			actionKey: "gdd:stage:review:r14_admit_403_eof",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const (
				intentID = "0193ad10-0000-7000-8000-0000000006e4"
				runID    = "0193ad10-0000-7000-8000-000000000601"
			)
			var (
				admitRequests int
				effectPuts    int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
					admitRequests++
					w.Header().Set("Content-Length", "128")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":"` + tc.code[:4]))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, hErr := hj.Hijack(); hErr == nil {
							_ = conn.Close()
						}
					}
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
					effectPuts++
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": tc.code})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			boundary := egress.New(scrubber.NewRegistry())
			store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
				scrubbed, _, err := boundary.StructuredPayload(raw)
				return scrubbed, err
			})

			client, err := control.New(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			rt := &daemonRuntime{
				client:   client,
				store:    store,
				token:    "sym_inst_r14_admit_test_token_0000000000",
				boundary: boundary,
			}
			sr := control.PendingGddStageRequest{
				TaskID:         "0193ad10-0000-7000-8000-0000000006e1",
				Stage:          "review",
				ModeGeneration: 1,
				ContractRev:    1,
			}
			intent := &control.GddIntentProjection{
				ID:        intentID,
				ActionKey: tc.actionKey,
			}
			binding := gddStageBinding{
				SubjectOID:        "0123456789abcdef0123456789abcdef01234567",
				BundleRevisionID:  "0193ad10-0000-7000-8000-0000000006b1",
				CheckPolicySHA256: strings.Repeat("b", 64),
			}

			admitted, err := admitGddIntentWithReconcile(context.Background(), rt, sr, intent, &control.AdmittedRun{
				RunID:        runID,
				ClaimID:      "0193ad10-0000-7000-8000-0000000006c1",
				Generation:   1,
				RuntimeEpoch: 0,
			}, binding)
			if admitted != nil || err == nil {
				t.Fatalf("expected error and nil admitted intent on truncated %d, got admitted=%+v err=%v", tc.status, admitted, err)
			}
			var apiErr *control.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.BodyReadErr == nil || apiErr.Code != "" {
				t.Fatalf("expected APIError(%d) with BodyReadErr and empty Code, got %#v (err=%v)", tc.status, apiErr, err)
			}
			if admitRequests != 1 {
				t.Fatalf("expected exactly 1 admission POST on truncated %d, got %d", tc.status, admitRequests)
			}
			if effectPuts != 0 {
				t.Fatalf("expected 0 effect PUTs on truncated %d, got %d", tc.status, effectPuts)
			}
			pending, pErr := store.PendingOutboxByKindPrefix(context.Background(), replay.EffectKindPrefix+":", 10)
			if pErr != nil || len(pending) != 0 {
				t.Fatalf("expected 0 pending SQLite effect rows on truncated %d, got pending=%d err=%v", tc.status, len(pending), pErr)
			}
		})
	}
}
