package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func TestP101FrozenPolicyBytesExactBundleAndDurableFailedGateOutboxReplay(t *testing.T) {
	const (
		taskID   = "0193ad10-0000-7000-8000-0000000000e1"
		roomID   = "0193ad10-0000-7000-8000-0000000000e2"
		reqID    = "0193ad10-0000-7000-8000-0000000000e3"
		intentID = "0193ad10-0000-7000-8000-0000000000e4"
		bundle1  = "0193ad10-0000-7000-8000-0000000000b1"
		bundle2  = "0193ad10-0000-7000-8000-0000000000b2"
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

	mutablePolicyPath := filepath.Join(t.TempDir(), "mutable-policy.yaml")
	policyRaw := []byte("checks:\n  - name: unit\n")
	if err := os.WriteFile(mutablePolicyPath, policyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	pSum := sha256.Sum256(policyRaw)
	policyHex := hex.EncodeToString(pSum[:])

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	localWtID := registerTestWriter(t, context.Background(), store, repoDir).WorktreeID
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
		effectCalls     int
		receivedReceipt map[string]any
	)
	actionKey := "gdd:stage:gates:durablefail01"
	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/stage-requests/pending":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{{
					"execution_request_id": reqID,
					"workroom_id":          roomID,
					"task_id":              taskID,
					"kind":                 "gate_check",
					"stage":                "gates",
					"access_mode":          "readonly",
					"mode_generation":      1,
					"contract_rev":         1,
					"check_policy_sha256":  policyHex,
					"bundle_revision_id":   bundle1,
					"local_worktree_id":    localWtID,
					"seed_payload":         map[string]any{"subject_commit_oid": subjectOID},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+roomID+"/admit":
			var req control.AdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id": "0193ad10-0000-7000-8000-000000000099", "execution_request_id": req.RequestID,
				"workroom_id": roomID, "task_id": taskID, "access_mode": "readonly", "kind": "gate_check",
				"target_agent_profile": "gdd", "epoch_id": 0, "redaction_version": 0, "seed_room_seq": 0, "observed_room_seq": 0,
				"seed_sha256": "", "canonical_seed_json": "{}", "seed_payload": map[string]any{},
				"claim_id": req.ClaimID, "run_token": "sym_run_tok000000000000000000000000000", "lease_expires_at": time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z"),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "gates", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey, "state": "pending",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "gates", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey,
				"state": "dispatch_admitted", "admission_disposition": "fresh",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/effects/"+actionKey:
			effectCalls++
			if effectCalls == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "transient_503"})
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&receivedReceipt)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": actionKey, "replayed": false, "outcome": "accepted"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			parts := strings.Split(r.URL.Path, "/")
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": parts[len(parts)-3], "transition_id": parts[len(parts)-1], "state": "failed", "replayed": false, "outcome": "accepted"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer controlSrv.Close()
	enrollment.ControlURL = controlSrv.URL
	if err := store.SaveEnrollment(context.Background(), *enrollment); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	if err := store.AdoptEnrollmentScope(context.Background(), enrollment.Scope()); err != nil {
		t.Fatal(err)
	}
	registerTestWriter(t, context.Background(), store, repoDir)
	for idx, bID := range []string{bundle1, bundle2} {
		b64 := "YnVuZGxlLXYx"
		if idx == 1 {
			b64 = "YnVuZGxlLXYy"
		}
		wire := control.HarnessBundleRevision{
			RevisionID:   bID,
			Revision:     int64(idx + 1),
			GitCommitOID: subjectOID,
			Artifacts: []control.HarnessBundleArtifact{{
				ID:         "rule-1",
				Kind:       "rule",
				Scope:      "project",
				TargetPath: "rules/rule-1.md",
				Files: []control.HarnessBundleFile{{
					Path:          "rule-1.md",
					Mode:          0o644,
					ContentBase64: b64,
				}},
			}},
		}
		rev, wErr := wireRevision(&wire)
		if wErr != nil {
			t.Fatalf("wireRevision %s: %v", bID, wErr)
		}
		wire.ManifestSHA256 = rev.ManifestSHA256
		wire.Artifacts[0].ContentSHA256 = rev.Artifacts[0].ContentSHA256
		if err := cacheBundle(context.Background(), store, &control.HarnessBundleResponse{Bundle: &wire}); err != nil {
			t.Fatalf("cacheBundle %s: %v", bID, err)
		}
	}
	client, err := control.New(controlSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rt := &daemonRuntime{client: client, store: store, enrollment: enrollment, token: "sym_inst_testtoken000000000000000000000000", boundary: boundary}

	var seenPolicyPath, seenBundlePath string
	rawStderrCanary := "SECRET_STDERR_CANARY_MUST_NOT_LEAK_9911"
	deps := automationDeps{
		runner:          treeExecRunner{},
		checkPolicyPath: mutablePolicyPath,
		gateExec: func(_ context.Context, _ gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
			seenPolicyPath = binding.CheckPolicyPath
			seenBundlePath = binding.BundleProjectionPath
			_ = os.WriteFile(mutablePolicyPath, []byte("tampered"), 0o600)
			return nil, fmt.Errorf("gate command failed: exit status 1: %s", rawStderrCanary)
		},
	}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err == nil {
		t.Fatal("expected gate failure error")
	}
	if seenPolicyPath == "" || seenPolicyPath == mutablePolicyPath {
		t.Fatalf("expected immutable frozen policy path distinct from %q, got %q", mutablePolicyPath, seenPolicyPath)
	}
	if seenBundlePath == "" {
		t.Fatal("expected exact staged bundle projection path for bundle1")
	}
	drained, err := replayPendingGddEffectOutbox(context.Background(), rt, 10)
	if err != nil || drained != 1 {
		t.Fatalf("expected durable outbox replay of failed gate receipt, drained=%d err=%v", drained, err)
	}
	rawJSON, _ := json.Marshal(receivedReceipt)
	if strings.Contains(string(rawJSON), rawStderrCanary) {
		t.Fatalf("raw stderr leaked into failed gate receipt: %s", rawJSON)
	}
	if receivedReceipt["state"] != gdd.StateFailed {
		t.Fatalf("expected failed state on replayed receipt, got %+v", receivedReceipt)
	}
	rem, _ := receivedReceipt["remote_receipt"].(map[string]any)
	if rem["failure_code"] != "gates_command_failed" {
		t.Fatalf("expected structured failure_code, got %+v", rem)
	}
}

func TestP101UniversalFailedReceiptSQLKindFilterPostExecBundleAndConfiguredBytesWitness(t *testing.T) {
	const (
		taskID   = "0193ad10-0000-7000-8000-0000000001e1"
		roomID   = "0193ad10-0000-7000-8000-0000000001e2"
		reqID    = "0193ad10-0000-7000-8000-0000000001e3"
		intentID = "0193ad10-0000-7000-8000-0000000001e4"
		bundle1  = "0193ad10-0000-7000-8000-0000000001b1"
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

	policyRaw := []byte("checks:\n  - name: exact-policy-bytes-witness\n")
	policyPath := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(policyPath, policyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	pSum := sha256.Sum256(policyRaw)
	policyHex := hex.EncodeToString(pSum[:])

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	localWtID := registerTestWriter(t, context.Background(), store, repoDir).WorktreeID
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

	// Seed 25 unrelated older outbox rows BEFORE any effect receipt so we prove SQL kind
	// filtering happens BEFORE LIMIT (unrelated rows NEVER mask a failed effect receipt!).
	for i := range 25 {
		if err := store.EnqueueOutbox(context.Background(), fmt.Sprintf("unrelated-term-%02d", i), "terminal:run:t", []byte(`{"ok":true}`)); err != nil {
			t.Fatalf("seed unrelated outbox: %v", err)
		}
	}

	var (
		stageName        = "review"
		actionKey        = "gdd:stage:review:p101witness01"
		failFirstEffect  = false
		effectCalls      int
		submittedEffects []map[string]any
		terminalStates   []string
	)
	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/stage-requests/pending":
			kind := "gdd_stage"
			if stageName == "gates" {
				kind = "gate_check"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{{
					"execution_request_id": reqID, "workroom_id": roomID, "task_id": taskID,
					"kind": kind, "stage": stageName, "access_mode": "readonly",
					"mode_generation": 1, "contract_rev": 1, "check_policy_sha256": policyHex,
					"bundle_revision_id": bundle1, "local_worktree_id": localWtID,
					"seed_payload": map[string]any{"subject_commit_oid": subjectOID},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+roomID+"/admit":
			var req control.AdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id": req.ClaimID, "execution_request_id": req.RequestID,
				"workroom_id": roomID, "task_id": taskID, "access_mode": "readonly", "kind": "gdd_stage",
				"target_agent_profile": "gdd", "epoch_id": 0, "redaction_version": 0, "seed_room_seq": 0, "observed_room_seq": 0,
				"seed_sha256": "", "canonical_seed_json": "{}", "seed_payload": map[string]any{},
				"claim_id": req.ClaimID, "run_token": "sym_run_tok000000000000000000000000000", "lease_expires_at": time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z"),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": stageName, "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey, "state": "pending",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": stageName, "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey,
				"state": "dispatch_admitted", "admission_disposition": "fresh",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/effects/"+actionKey:
			effectCalls++
			if failFirstEffect && effectCalls == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "transient_503"})
				return
			}
			var rec map[string]any
			_ = json.NewDecoder(r.Body).Decode(&rec)
			submittedEffects = append(submittedEffects, rec)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": actionKey, "replayed": false, "outcome": "accepted"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if s, _ := body["state"].(string); s != "" {
				terminalStates = append(terminalStates, s)
			}
			parts := strings.Split(r.URL.Path, "/")
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": parts[len(parts)-3], "transition_id": parts[len(parts)-1], "state": body["state"], "replayed": false, "outcome": "accepted"})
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
	registerTestWriter(t, context.Background(), store, repoDir)
	bundleContent := "bundle-exact-rule-bytes-v1\n"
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
				ContentBase64: "YnVuZGxlLWV4YWN0LXJ1bGUtYnl0ZXMtdjEK",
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

	// 1. Non-approved review verdict (`changes_requested`) from buildConfiguredReviewExec:
	//    verify exact policy & bundle bytes visible to command, MUST journal `failed` (NEVER `succeeded`),
	//    and replay via SQL-filtered PendingOutboxByKindPrefix despite 25 older unrelated rows!
	failFirstEffect = true
	var observedPolicyBytes, observedBundleBytes []byte
	reviewExec := buildConfiguredReviewExec([]string{"configured-review"})
	deps := automationDeps{
		runner:          treeExecRunner{},
		checkPolicyPath: policyPath,
		reviewExec: func(ctx context.Context, _ gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error) {
			// Simulate configured CLI reading SYMMETRY_FROZEN_CHECK_POLICY_PATH & SYMMETRY_FROZEN_BUNDLE_PROJECTION_PATH!
			runROStub := func(_ context.Context, extraEnv []string, _ string, _ ...string) ([]byte, error) {
				var pPath, bPath string
				for _, kv := range extraEnv {
					if v, ok := strings.CutPrefix(kv, "SYMMETRY_FROZEN_CHECK_POLICY_PATH="); ok {
						pPath = v
					}
					if v, ok := strings.CutPrefix(kv, "SYMMETRY_FROZEN_BUNDLE_PROJECTION_PATH="); ok {
						bPath = v
					}
				}
				observedPolicyBytes, _ = os.ReadFile(pPath)
				observedBundleBytes, _ = os.ReadFile(filepath.Join(bPath, "artifacts", "rule-1", "rule-1.md"))
				return []byte(`{"verdict":"changes_requested","summary":"needs fix"}`), nil
			}
			return reviewExec(ctx, runROStub, roPath, binding)
		},
	}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err == nil {
		t.Fatal("expected non-approved review verdict to fail stage")
	}
	if string(observedPolicyBytes) != string(policyRaw) {
		t.Fatalf("command saw policy bytes %q, want exact %q", observedPolicyBytes, policyRaw)
	}
	if string(observedBundleBytes) != bundleContent {
		t.Fatalf("command saw bundle bytes %q, want exact %q", observedBundleBytes, bundleContent)
	}
	drained, err := replayPendingGddEffectOutbox(context.Background(), rt, 5)
	if err != nil || drained != 1 {
		t.Fatalf("expected SQL kind-filtered replay to find failed receipt past 25 older rows: drained=%d err=%v", drained, err)
	}
	if len(submittedEffects) != 1 || submittedEffects[0]["state"] != gdd.StateFailed {
		t.Fatalf("non-approved review MUST journal/submit failed receipt, got %+v", submittedEffects)
	}

	// 2. Post-admission preparation failure (dirty source repo causes Materialize to fail AFTER AdmitGddIntent):
	//    MUST STILL journal & submit a `failed` effect receipt rather than stranding intent!
	failFirstEffect = false
	actionKey = "gdd:stage:gates:p101prepfail02"
	stageName = "gates"
	if err := os.WriteFile(filepath.Join(repoDir, "dirty-uncommitted.txt"), []byte("drift\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prepDeps := automationDeps{
		runner:          treeExecRunner{},
		checkPolicyPath: policyPath,
		gateExec: func(_ context.Context, _ gddReadOnlyExec, _ string, _ gddStageBinding) (map[string]any, error) {
			t.Fatal("gateExec should not run when Materialize fails")
			return nil, nil
		},
	}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, prepDeps, 5); err == nil {
		t.Fatal("expected post-admission Materialize failure")
	}
	if len(submittedEffects) != 2 || submittedEffects[1]["state"] != gdd.StateFailed || submittedEffects[1]["action_key"] != actionKey {
		t.Fatalf("post-admission Materialize failure MUST submit failed effect receipt, got %+v", submittedEffects)
	}
	if err := os.Remove(filepath.Join(repoDir, "dirty-uncommitted.txt")); err != nil {
		t.Fatal(err)
	}

	// 3. Post-execution staged bundle mutation detection: if the staged bundle directory is
	//    tampered with during execution, post-exec verify MUST reject and submit `failed` receipt!
	actionKey = "gdd:stage:gates:p101bundletamper03"
	tamperDeps := automationDeps{
		runner:          treeExecRunner{},
		checkPolicyPath: policyPath,
		gateExec: func(_ context.Context, _ gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
			target := filepath.Join(binding.BundleProjectionPath, "artifacts", "rule-1", "rule-1.md")
			_ = os.Chmod(target, 0o600)
			if err := os.WriteFile(target, []byte("TAMPERED-BUNDLE"), 0o600); err != nil {
				t.Fatalf("tamper bundle file: %v", err)
			}
			return map[string]any{"outcome": "passed", "passed": true, "verified_head_oid": binding.SubjectOID}, nil
		},
	}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, tamperDeps, 5); err == nil {
		t.Fatal("expected post-execution staged bundle tampering to fail stage")
	}
	if len(submittedEffects) != 3 || submittedEffects[2]["state"] != gdd.StateFailed || submittedEffects[2]["action_key"] != actionKey {
		t.Fatalf("post-execution bundle tamper MUST submit failed effect receipt, got %+v", submittedEffects)
	}
	rem, _ := submittedEffects[2]["remote_receipt"].(map[string]any)
	if rem["failure_code"] != "gates_integrity_failed" {
		t.Fatalf("expected gates_integrity_failed, got %+v", rem)
	}
}

func TestP104ControlAttestedIsolatedCustodyAndFailClosedSharedPath(t *testing.T) {
	const (
		taskID    = "0193ad10-0000-7000-8000-0000000000f1"
		actionKey = "gdd:stage:publish:custody0001"
		subject   = "1111111111111111111111111111111111111111"
	)
	tokenFile := filepath.Join(t.TempDir(), "isolated.token")
	if err := os.WriteFile(tokenFile, []byte("ghp_isolated_token_value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYMMETRY_GDD_ISOLATED_PRINCIPAL", "symmetry-bot")
	t.Setenv("SYMMETRY_GDD_ISOLATED_REMOTE_URL", "https://github.com/acme/widgets.git")
	t.Setenv("SYMMETRY_GDD_ISOLATED_TOKEN_FILE", tokenFile)

	rt := &daemonRuntime{
		enrollment: &state.Enrollment{InstanceID: "0193ad10-0000-7000-8000-0000000000cc", InstanceKind: "automation"},
	}
	deps := defaultAutomationDeps(rt)
	if deps.isolatedConfig == nil || deps.isolatedConfig.ControlVerifiedCustody {
		t.Fatalf("expected isolatedConfig with ControlVerifiedCustody=false by default, got %+v", deps.isolatedConfig)
	}

	repo := "acme/widgets"
	srcBr := "symmetry/gdd/p104"
	tgtBr := "main"
	author := "symmetry-bot"
	baseIntent := control.GddIntentProjection{
		ID: "0193ad10-0000-7000-8000-0000000000f2", TaskID: taskID, Stage: "publish",
		SubjectCommitOID: subject, ActionKey: actionKey, AdmissionDisposition: "fresh",
		Destination: &control.GddIntentDestination{
			Provider: "github", Repository: &repo, SourceBranch: &srcBr, TargetBranch: &tgtBr, ExpectedAuthor: &author,
		},
	}

	unattestedReq, _, ok := buildPublishRequest(context.Background(), rt, baseIntent, t.TempDir(), deps)
	if !ok || unattestedReq.CredentialProfile != gdd.CredentialSharedPersonal || unattestedReq.IsolatedCredentials != nil {
		t.Fatalf("unattested intent MUST fail closed to shared_personal, got ok=%v profile=%s iso=%+v", ok, unattestedReq.CredentialProfile, unattestedReq.IsolatedCredentials)
	}

	attestedIntent := baseIntent
	attestedIntent.IsolatedVCSCustodyVerified = true
	attestedProvider := "github"
	attestedPrincipal := "symmetry-bot"
	tokSum := sha256.Sum256([]byte("ghp_isolated_token_value"))
	attestedFP := hex.EncodeToString(tokSum[:])
	attestedIntent.IsolatedVCSProvider = &attestedProvider
	attestedIntent.IsolatedVCSPrincipal = &attestedPrincipal

	// P1-04: Omitted Control credential fingerprint MUST fail closed to shared_personal!
	omittedFPReq, _, ok := buildPublishRequest(context.Background(), rt, attestedIntent, t.TempDir(), deps)
	if !ok || omittedFPReq.CredentialProfile != gdd.CredentialSharedPersonal || omittedFPReq.IsolatedCredentials != nil {
		t.Fatalf("omitted Control credential fingerprint MUST fail closed to shared_personal, got ok=%v profile=%s iso=%+v", ok, omittedFPReq.CredentialProfile, omittedFPReq.IsolatedCredentials)
	}

	attestedIntent.IsolatedVCSCredentialFingerprint = &attestedFP
	attestedReq, _, ok := buildPublishRequest(context.Background(), rt, attestedIntent, t.TempDir(), deps)
	if !ok || attestedReq.CredentialProfile != gdd.CredentialIsolated || attestedReq.IsolatedCredentials == nil ||
		!attestedReq.IsolatedCredentials.ControlVerifiedCustody || attestedReq.IsolatedCredentials.FrozenToken != "ghp_isolated_token_value" {
		t.Fatalf("attested intent MUST enable isolated credential profile with frozen token, got ok=%v profile=%s iso=%+v", ok, attestedReq.CredentialProfile, attestedReq.IsolatedCredentials)
	}

	// Mismatched attested principal MUST fail closed to shared_personal!
	wrongPrincipal := "other-bot"
	mismatchIntent := attestedIntent
	mismatchIntent.IsolatedVCSPrincipal = &wrongPrincipal
	mismatchReq, _, ok := buildPublishRequest(context.Background(), rt, mismatchIntent, t.TempDir(), deps)
	if !ok || mismatchReq.CredentialProfile != gdd.CredentialSharedPersonal || mismatchReq.IsolatedCredentials != nil {
		t.Fatalf("mismatched attested principal MUST fail closed to shared_personal, got ok=%v profile=%s iso=%+v", ok, mismatchReq.CredentialProfile, mismatchReq.IsolatedCredentials)
	}

	// End-to-end fresh authorized publication from Control custody grant + pre-write active
	// token principal check (rejecting wrong active token principal BEFORE git push or PR POST)!
	var (
		activeLogin    = "symmetry-bot"
		sawAuthHeader  string
		createCalls    int
		pushCalls      int
		principalCalls int
	)
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		sawAuthHeader = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			principalCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"login": activeLogin})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			createCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 77, "state": "open", "body": fmt.Sprintf("<!-- symmetry-action-key: %s -->\nAuto", actionKey),
				"user": map[string]any{"login": "symmetry-bot"},
				"head": map[string]any{"sha": subject, "ref": srcBr, "repo": map[string]any{"full_name": "acme/widgets"}},
				"base": map[string]any{"ref": tgtBr, "repo": map[string]any{"full_name": "acme/widgets"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/77":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 77, "state": "open", "body": fmt.Sprintf("<!-- symmetry-action-key: %s -->\nAuto", actionKey),
				"user": map[string]any{"login": "symmetry-bot"},
				"head": map[string]any{"sha": subject, "ref": srcBr, "repo": map[string]any{"full_name": "acme/widgets"}},
				"base": map[string]any{"ref": tgtBr, "repo": map[string]any{"full_name": "acme/widgets"}},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/widgets/git/ref/heads/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ref": "refs/heads/" + srcBr, "object": map[string]any{"sha": subject}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	deps.githubBaseURL = ghSrv.URL
	deps.githubToken = "ambient_wrong_token_must_not_be_used"
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rt.store = store

	// (a) Active token belongs to a DIFFERENT principal ("rogue-user") -> MUST fail closed to
	//     human_confirmation_required BEFORE any git push or CreatePullRequest!
	activeLogin = "rogue-user"
	runner := &fakeCmdRunner{fn: func(name string, args []string, _ []byte) ([]byte, error) {
		if name == "git" && strings.Contains(strings.Join(args, " "), "ls-remote --get-url") {
			return []byte("https://github.com/acme/widgets.git\n"), nil
		}
		if name == "git" && strings.Contains(strings.Join(args, " "), "push") {
			pushCalls++
		}
		return nil, nil
	}}
	reqWrongActive, provWrongActive, ok := buildPublishRequest(context.Background(), rt, attestedIntent, t.TempDir(), deps)
	if !ok {
		t.Fatal("expected buildPublishRequest ok")
	}
	resWrong, _ := (gdd.Publisher{Runner: runner, Provider: provWrongActive, Journal: store}).Publish(context.Background(), reqWrongActive)
	if resWrong.State != gdd.StateFailed || resWrong.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("wrong active token principal MUST fail closed to human_confirmation_required, got %+v", resWrong)
	}
	if pushCalls != 0 || createCalls != 0 || principalCalls != 1 {
		t.Fatalf("expected pre-write principal check to block before push/create: push=%d create=%d principal=%d", pushCalls, createCalls, principalCalls)
	}
	if sawAuthHeader != "Bearer ghp_isolated_token_value" {
		t.Fatalf("expected provider client to use exact isolated token file, got auth header %q", sawAuthHeader)
	}

	// (b) Active token matches Control-attested principal ("symmetry-bot") -> fresh publication succeeds!
	activeLogin = "symmetry-bot"
	reqGood, provGood, ok := buildPublishRequest(context.Background(), rt, attestedIntent, t.TempDir(), deps)
	if !ok {
		t.Fatal("expected buildPublishRequest ok")
	}
	resGood, err := (gdd.Publisher{Runner: runner, Provider: provGood, Journal: store}).Publish(context.Background(), reqGood)
	if err != nil || resGood.State != gdd.StateSucceeded {
		t.Fatalf("fresh authorized publication from Control custody grant failed: state=%q err=%v res=%+v", resGood.State, err, resGood)
	}
	if pushCalls != 1 || createCalls != 1 {
		t.Fatalf("expected 1 push and 1 PR create, got push=%d create=%d", pushCalls, createCalls)
	}
}

func TestP101AllowlistedReceiptPermanent4xxRetirementAdmissionReconcileAndBundleModeChange(t *testing.T) {
	const (
		taskID   = "0193ad10-0000-7000-8000-0000000002e1"
		roomID   = "0193ad10-0000-7000-8000-0000000002e2"
		reqID    = "0193ad10-0000-7000-8000-0000000002e3"
		intentID = "0193ad10-0000-7000-8000-0000000002e4"
		bundle1  = "0193ad10-0000-7000-8000-0000000002b1"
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

	policyRaw := []byte("checks:\n  - name: p101-r9\n")
	policyPath := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(policyPath, policyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	pSum := sha256.Sum256(policyRaw)
	policyHex := hex.EncodeToString(pSum[:])

	// (a) CLI returning 70+ arbitrary extra properties -> allowlisted compact remote_receipt
	//     passes the receipt schema (<= 64 properties).
	bigCLI := map[string]any{"verdict": "approved", "summary": "ok", "findings": []any{}}
	for i := range 75 {
		bigCLI[fmt.Sprintf("extra_metric_%02d", i)] = i
	}
	bigCLIBytes, _ := json.Marshal(bigCLI)
	reviewExec := buildConfiguredReviewExec([]string{"review-cli"})
	binding := gddStageBinding{
		SubjectOID:        subjectOID,
		CheckPolicySHA256: policyHex,
		BundleRevisionID:  bundle1,
	}
	compact, err := reviewExec(context.Background(), func(_ context.Context, _ []string, _ string, _ ...string) ([]byte, error) {
		return bigCLIBytes, nil
	}, repoDir, binding)
	if err != nil {
		t.Fatalf("allowlisted review exec failed: %v", err)
	}
	if len(compact) > 10 {
		t.Fatalf("expected compact allowlisted receipt, got %d keys: %+v", len(compact), compact)
	}
	envRaw, _ := json.Marshal(map[string]any{
		"schema_version":     "symmetry.v2.gdd_stage_receipt",
		"action_key":         "gdd:stage:review:allowlist001",
		"task_id":            taskID,
		"stage":              "review",
		"subject_commit_oid": subjectOID,
		"state":              gdd.StateSucceeded,
		"remote_receipt":     compact,
	})
	if err := validateStageReceiptSchema(envRaw); err != nil {
		t.Fatalf("allowlisted receipt failed schema validation: %v", err)
	}

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	localWtID := registerTestWriter(t, context.Background(), store, repoDir).WorktreeID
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
		actionKey      = "gdd:stage:review:perm4xx0001"
		rejectEffect4x = true
		admitCalls     int
		failFirstAdmit = false
		terminalStates []string
		acceptedKeys   []string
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
					"bundle_revision_id": bundle1, "local_worktree_id": localWtID,
					"seed_payload": map[string]any{"subject_commit_oid": subjectOID},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+roomID+"/admit":
			var req control.AdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id": req.ClaimID, "execution_request_id": req.RequestID,
				"workroom_id": roomID, "task_id": taskID, "access_mode": "readonly", "kind": "gdd_stage",
				"target_agent_profile": "gdd", "epoch_id": 0, "redaction_version": 0, "seed_room_seq": 0, "observed_room_seq": 0,
				"seed_sha256": "", "canonical_seed_json": "{}", "seed_payload": map[string]any{},
				"claim_id": req.ClaimID, "run_token": "sym_run_tok000000000000000000000000000", "lease_expires_at": time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z"),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "review", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey, "state": "pending",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
			admitCalls++
			if failFirstAdmit {
				failFirstAdmit = false
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "lost_response"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 1, "stage": "review", "subject_commit_oid": subjectOID, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundle1, "action_key": actionKey,
				"state": "dispatch_admitted", "admission_disposition": "fresh",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/v2/receipts/effects/")
			if rejectEffect4x && strings.Contains(key, "perm4xx") {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "schema_invalid"})
				return
			}
			acceptedKeys = append(acceptedKeys, key)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": key, "replayed": false, "outcome": "accepted"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if s, _ := body["state"].(string); s != "" {
				terminalStates = append(terminalStates, s)
			}
			parts := strings.Split(r.URL.Path, "/")
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": parts[len(parts)-3], "transition_id": parts[len(parts)-1], "state": body["state"], "replayed": false, "outcome": "accepted"})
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
	registerTestWriter(t, context.Background(), store, repoDir)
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

	// (b) Permanent 400 rejection of effect receipt MUST settle the run as `failed` (NEVER `succeeded`)
	//     and retire the rejected outbox row so it NEVER blocks subsequent valid effect receipts!
	deps := automationDeps{
		runner:          treeExecRunner{},
		checkPolicyPath: policyPath,
		reviewExec: func(_ context.Context, _ gddReadOnlyExec, _ string, b gddStageBinding) (map[string]any, error) {
			return map[string]any{"verdict": "approved", "passed": true, "verified_head_oid": b.SubjectOID}, nil
		},
	}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err == nil {
		t.Fatal("expected permanent 400 effect rejection to fail stage")
	}
	if len(terminalStates) != 1 || terminalStates[0] != "failed" {
		t.Fatalf("permanent 400 effect rejection MUST settle run as failed, got %v", terminalStates)
	}
	// Seed 3 permanently-rejected outbox rows BEFORE 1 valid row and drain with limit=2:
	// cursor pagination + 4xx retirement MUST drain the valid row without blocking!
	for i := range 3 {
		badKey := fmt.Sprintf("gdd:stage:review:perm4xx%04d", i+2)
		if err := store.EnqueueOutbox(context.Background(), "gdd-effect:"+badKey, "external_effect:"+badKey, envRaw); err != nil {
			t.Fatal(err)
		}
	}
	goodKey := "gdd:stage:review:goodafter4xx01"
	if err := store.EnqueueOutbox(context.Background(), "gdd-effect:"+goodKey, "external_effect:"+goodKey, envRaw); err != nil {
		t.Fatal(err)
	}
	drained, _ := replayPendingGddEffectOutbox(context.Background(), rt, 2)
	if drained != 1 || len(acceptedKeys) != 1 || acceptedKeys[0] != goodKey {
		t.Fatalf("expected valid receipt after 4xx rows to drain cleanly: drained=%d accepted=%v", drained, acceptedKeys)
	}
	remaining, err := store.PendingOutboxByKindPrefix(context.Background(), "external_effect:", 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected permanently rejected 4xx rows retired, remaining=%d err=%v", len(remaining), err)
	}

	// (c) Uncertain HTTP 502 on first AdmitGddIntent retries idempotently on the SAME run and succeeds!
	rejectEffect4x = false
	failFirstAdmit = true
	actionKey = "gdd:stage:review:admitretry01"
	if n, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err != nil || n != 1 {
		t.Fatalf("expected uncertain admit 502 to reconcile via idempotent retry, n=%d err=%v", n, err)
	}
	if admitCalls != 3 { // 1 from (b) + 2 from (c)
		t.Fatalf("expected idempotent retry on uncertain admit, admitCalls=%d", admitCalls)
	}

	// (d) Mode-only change (0644 -> 0444 read-only toggle, enforced on BOTH Windows & POSIX!)
	//     on a staged bundle file during execution MUST be detected by post-exec verifier!
	failFirstAdmit = false
	actionKey = "gdd:stage:review:modeonly01"
	modeTamperDeps := deps
	modeTamperDeps.reviewExec = func(_ context.Context, _ gddReadOnlyExec, _ string, b gddStageBinding) (map[string]any, error) {
		target := filepath.Join(b.BundleProjectionPath, "artifacts", "rule-1", "rule-1.md")
		if err := os.Chmod(target, 0o444); err != nil {
			t.Fatalf("chmod staged bundle file: %v", err)
		}
		return map[string]any{"verdict": "approved", "passed": true, "verified_head_oid": b.SubjectOID}, nil
	}
	if _, err := pollAndExecuteGddStages(context.Background(), rt, modeTamperDeps, 5); err == nil {
		t.Fatal("expected mode-only change on staged bundle file to fail post-execution verification")
	}
	if terminalStates[len(terminalStates)-1] != "failed" {
		t.Fatalf("expected mode-only tamper to settle run as failed, got %v", terminalStates)
	}
}
