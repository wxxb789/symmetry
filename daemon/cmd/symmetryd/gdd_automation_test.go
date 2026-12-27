package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/gdd"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type fakeCmdRunner struct {
	calls [][]string
	fn    func(name string, args []string, stdin []byte) ([]byte, error)
}

func (f *fakeCmdRunner) Run(_ context.Context, dir, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if f.fn == nil {
		return nil, nil
	}
	return f.fn(name, args, nil)
}

func (f *fakeCmdRunner) RunWithStdin(_ context.Context, dir string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	var data []byte
	if stdin != nil {
		data, _ = io.ReadAll(stdin)
	}
	f.calls = append(f.calls, append([]string{name}, args...))
	if f.fn == nil {
		return nil, nil
	}
	return f.fn(name, args, data)
}

func (f *fakeCmdRunner) RunWithEnv(_ context.Context, _ string, _ []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	var data []byte
	if stdin != nil {
		data, _ = io.ReadAll(stdin)
	}
	f.calls = append(f.calls, append([]string{name}, args...))
	if f.fn == nil {
		return nil, nil
	}
	return f.fn(name, args, data)
}

func TestDaemonAutomationPosterLoopEndToEnd(t *testing.T) {
	const (
		reqID     = "0193ad10-0000-7000-8000-0000000000aa"
		taskID    = "0193ad10-0000-7000-8000-0000000000bb"
		actionKey = "prreview:submit:loopback0001"
		commitOID = "2222222222222222222222222222222222222222"
	)

	var receiptReceived map[string]any
	var admitCount int

	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/pr-reviews/pending":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{
					{
						"id":         reqID,
						"task_id":    taskID,
						"action_key": actionKey,
						"provider":   "github",
						"repository": "acme/widgets",
						"pr_number":  15,
						"head_oid":   commitOID,
						"state":      "awaiting_poster",
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/pr-reviews/"+reqID+"/admit":
			admitCount++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":        "symmetry.v2.pr_review_submission",
				"task_id":               taskID,
				"request_id":            reqID,
				"action_key":            actionKey,
				"admission_disposition": "fresh",
				"provider":              "github",
				"repository":            "acme/widgets",
				"expected_actor":        "symmetry-bot",
				"pr_number":             15,
				"commit_oid":            commitOID,
				"event":                 "COMMENT",
				"body_markdown":         "Automated review draft.",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/pr-reviews/"+actionKey:
			_ = json.NewDecoder(r.Body).Decode(&receiptReceived)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "pr_review_poster", "id": actionKey, "state": "succeeded", "outcome": "accepted"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer controlSrv.Close()

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	boundary := egress.New(scrubber.NewRegistry())
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})

	client, err := control.New(controlSrv.URL)
	if err != nil {
		t.Fatalf("new control client: %v", err)
	}

	rt := &daemonRuntime{
		client: client,
		store:  store,
		enrollment: &state.Enrollment{
			InstanceID:   "0193ad10-0000-7000-8000-0000000000cc",
			ControlURL:   controlSrv.URL,
			InstanceKind: "automation",
			ExpiresAt:    time.Now().Add(time.Hour),
		},
		token:    "sym_inst_testtoken000000000000000000000000",
		boundary: boundary,
	}

	runner := &fakeCmdRunner{
		fn: func(name string, args []string, stdin []byte) ([]byte, error) {
			if name == "gh" && strings.Contains(strings.Join(args, " "), "user --jq .login") {
				return []byte("symmetry-bot\n"), nil
			}
			if name != "gh" || !strings.Contains(string(stdin), actionKey) {
				t.Fatalf("unexpected poster call: %s %v stdin=%s", name, args, stdin)
			}
			return []byte(`{"id": 321, "commit_id": "` + commitOID + `", "user": {"login": "symmetry-bot"}}`), nil
		},
	}

	processed, err := pollAndPostPrReviews(context.Background(), rt, automationDeps{runner: runner, githubToken: "ghp_poster_pinned_tok"}, 5)
	if err != nil {
		t.Fatalf("pollAndPostPrReviews: %v", err)
	}
	if processed != 1 || admitCount != 1 {
		t.Fatalf("processed=%d admitCount=%d, want 1/1", processed, admitCount)
	}
	if receiptReceived == nil || receiptReceived["schema_version"] != "symmetry.v2.gdd_publication_result" || receiptReceived["state"] != "succeeded" {
		t.Fatalf("receiptReceived = %+v", receiptReceived)
	}

	// Non-automation member instance MUST be refused before contacting Control.
	memberEnroll := *rt.enrollment
	memberEnroll.InstanceKind = "member"
	memberRT := &daemonRuntime{
		client:     rt.client,
		store:      rt.store,
		enrollment: &memberEnroll,
		token:      rt.token,
		boundary:   rt.boundary,
		custody:    rt.custody,
	}
	if _, err := pollAndPostPrReviews(context.Background(), memberRT, automationDeps{runner: runner, githubToken: "ghp_poster_pinned_tok"}, 5); err == nil {
		t.Fatal("expected member instance to be denied from posting PR reviews")
	}
}

func TestDaemonMode2PipelineAndCrashRecoveryEndToEnd(t *testing.T) {
	const (
		taskID      = "0193ad10-0000-7000-8000-000000000001"
		roomID      = "0193ad10-0000-7000-8000-000000000002"
		bundleID    = "0193ad10-0000-7000-8000-0000000000b1"
		reqImplID   = "0193ad10-0000-7000-8000-000000000010"
		reqSimpID   = "0193ad10-0000-7000-8000-000000000014"
		reqRevID    = "0193ad10-0000-7000-8000-000000000011"
		reqGateID   = "0193ad10-0000-7000-8000-000000000012"
		reqPubID    = "0193ad10-0000-7000-8000-000000000013"
		intentPubID = "0193ad10-0000-7000-8000-000000000023"
		policyHex   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		localWtID   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		customBase  = "release/2026"
	)

	// Create real git repo with consented deliverable file.
	repoDir := t.TempDir()
	runGitCmd(t, repoDir, "init", "-b", "main")
	runGitCmd(t, repoDir, "config", "user.name", "Test")
	runGitCmd(t, repoDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "README.md")
	runGitCmd(t, repoDir, "commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repoDir, "deliverable.txt"), []byte("goal-0017\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		runSeq          int
		frozenSubject   string
		implSubject     string
		simplifySubject string
		stageSubjects   = map[string]string{}
		failedIntents   []map[string]any
		pendingStage    = "implement"
		settledStages   []string
		settledRuns     int
		releasedClaims  int
		noLaunchClaims  int
		writerClaimed   bool
		reconciledCnt   int
		pubActionKey    = "gdd:stage:publish:pipeline0001"
		persistedDest   *control.GddIntentDestination
		crashState      string
	)

	githubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		branch := fmt.Sprintf("symmetry/gdd/%s-gen2", taskID[:8])
		prPayload := map[string]any{
			"number": 51,
			"state":  "open",
			"body":   fmt.Sprintf("<!-- symmetry-action-key: %s -->\nAutomated", pubActionKey),
			"user":   map[string]any{"login": "symmetry-bot"},
			"head": map[string]any{
				"sha":  frozenSubject,
				"ref":  branch,
				"repo": map[string]any{"full_name": "acme/widgets"},
			},
			"base": map[string]any{
				"ref":  customBase,
				"repo": map[string]any{"full_name": "acme/widgets"},
			},
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"login": "symmetry-bot"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			if crashState != "" {
				_ = json.NewEncoder(w).Encode([]map[string]any{prPayload})
			} else {
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			_ = json.NewEncoder(w).Encode(prPayload)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/51":
			_ = json.NewEncoder(w).Encode(prPayload)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/widgets/git/ref/heads/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ref":    "refs/heads/" + branch,
				"object": map[string]any{"sha": frozenSubject},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer githubSrv.Close()

	schemaValidator, err := contracts.NewValidator()
	if err != nil {
		t.Fatalf("new schema validator: %v", err)
	}

	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/stage-requests/pending":
			if pendingStage == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
				return
			}
			reqID := reqImplID
			kind := "gdd_stage"
			access := "writer"
			seed := map[string]any{"base_branch": customBase, "provider": "github", "repository": "acme/widgets"}
			switch pendingStage {
			case "simplify":
				reqID, kind, access = reqSimpID, "gdd_stage", "writer"
				seed["input_subject_commit_oid"] = frozenSubject
			case "review":
				reqID, kind, access = reqRevID, "gdd_stage", "readonly"
				seed["subject_commit_oid"] = frozenSubject
			case "gates":
				reqID, kind, access = reqGateID, "gate_check", "readonly"
				seed["subject_commit_oid"] = frozenSubject
			case "publish":
				reqID, kind, access = reqPubID, "external_effect", "readonly"
				seed["subject_commit_oid"] = frozenSubject
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{{
					"execution_request_id": reqID,
					"workroom_id":          roomID,
					"task_id":              taskID,
					"kind":                 kind,
					"stage":                pendingStage,
					"access_mode":          access,
					"mode_generation":      2,
					"contract_rev":         1,
					"check_policy_sha256":  policyHex,
					"bundle_revision_id":   bundleID,
					"worktree_path":        repoDir,
					"seed_payload":         seed,
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+roomID+"/admit":
			access := "readonly"
			if pendingStage == "implement" || pendingStage == "simplify" {
				if writerClaimed {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "worktree_claimed"})
					return
				}
				writerClaimed = true
				access = "writer"
			}
			runSeq++
			runID := fmt.Sprintf("0193ad10-0000-7000-8000-0000000000%02x", 0x90+runSeq)
			var req control.AdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id":               runID,
				"execution_request_id": req.RequestID,
				"workroom_id":          roomID,
				"task_id":              taskID,
				"local_worktree_id":    localWtID,
				"target_agent_profile": "gdd",
				"access_mode":          access,
				"kind":                 "gdd_stage",
				"generation":           1,
				"claim_id":             "0193ad10-0000-7000-8000-000000000088",
				"runtime_epoch":        0,
				"run_token":            "sym_run_tok000000000000000000000000000",
				"lease_expires_at":     time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z"),
				"seed_room_seq":        1,
				"owner_session_id":     "sess-mode2",
				"launch_id":            req.LaunchID,
				"receipt_id":           req.ReceiptID,
				"redaction_version":    0,
				"seed_sha256":          "",
				"canonical_seed_json":  "{}",
				"seed_payload":         map[string]any{},
				"observed_room_seq":    0,
				"epoch_id":             0,
			})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			// P1-01: Validate the daemon's exact terminal JSON against the protocol schema.
			rawTerm, _ := io.ReadAll(r.Body)
			var termDoc any
			if err := json.Unmarshal(rawTerm, &termDoc); err != nil {
				t.Errorf("unmarshal terminal body: %v", err)
			} else if err := schemaValidator.Validate("terminal-transition", termDoc); err != nil {
				t.Errorf("terminal-transition schema rejected daemon payload: %v\n%s", err, rawTerm)
			}
			settledRuns++
			parts := strings.Split(r.URL.Path, "/")
			tid := parts[len(parts)-1]
			runIDFromPath := parts[len(parts)-3]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id":        runIDFromPath,
				"transition_id": tid,
				"state":         "succeeded",
				"replayed":      false,
				"outcome":       "accepted",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			// P1-01: Validate the daemon's exact worktree release JSON against the protocol schema.
			rawRel, _ := io.ReadAll(r.Body)
			var relDoc any
			if err := json.Unmarshal(rawRel, &relDoc); err != nil {
				t.Errorf("unmarshal release body: %v", err)
			} else if err := schemaValidator.Validate("worktree-release", relDoc); err != nil {
				t.Errorf("worktree-release schema rejected daemon payload: %v\n%s", err, rawRel)
			}
			writerClaimed = false
			releasedClaims++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       "0193ad10-0000-7000-8000-0000000000cc",
				"local_worktree_id": localWtID,
				"owner_run_id":      nil,
				"owner_session_id":  nil,
				"state":             "unclaimed",
				"lock_version":      2,
				"outcome":           "released",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/no-launch-stop"):
			rawStop, _ := io.ReadAll(r.Body)
			var stopDoc any
			if err := json.Unmarshal(rawStop, &stopDoc); err != nil {
				t.Errorf("unmarshal no-launch-stop body: %v", err)
			} else if err := schemaValidator.Validate("no-launch-stop", stopDoc); err != nil {
				t.Errorf("no-launch-stop schema rejected daemon payload: %v\n%s", err, rawStop)
			}
			noLaunchClaims++
			writerClaimed = false
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       "0193ad10-0000-7000-8000-0000000000cc",
				"local_worktree_id": localWtID,
				"owner_run_id":      nil,
				"state":             "unclaimed",
				"lock_version":      2,
				"outcome":           "released",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/freeze-subject"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			frozenSubject, _ = body["subject_commit_oid"].(string)
			parts := strings.Split(r.URL.Path, "/")
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": parts[len(parts)-2], "subject_commit_oid": frozenSubject})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents":
			var req control.CreateGddIntentRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Destination != nil {
				persistedDest = req.Destination
			}
			ak := fmt.Sprintf("gdd:stage:%s:pipeline00%02d", req.Stage, runSeq)
			if req.Stage == "publish" {
				ak = pubActionKey
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                  intentPubID,
				"schema_version":      "symmetry.v2.gdd_stage_intent",
				"task_id":             req.TaskID,
				"mode_generation":     req.ModeGeneration,
				"stage":               req.Stage,
				"subject_commit_oid":  req.SubjectCommitOID,
				"contract_rev":        req.ContractRev,
				"check_policy_sha256": req.CheckPolicySHA256,
				"bundle_revision_id":  bundleID,
				"action_key":          ak,
				"destination":         persistedDest,
				"state":               "pending",
				"outcome":             "created",
				"remote_receipt":      nil,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentPubID+"/admit":
			ak := fmt.Sprintf("gdd:stage:%s:pipeline00%02d", pendingStage, runSeq)
			if pendingStage == "publish" {
				ak = pubActionKey
			}
			tokSum := sha256.Sum256([]byte("ghp_e2e_isolated_tok"))
			tokFP := hex.EncodeToString(tokSum[:])
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                                  intentPubID,
				"schema_version":                      "symmetry.v2.gdd_stage_intent",
				"task_id":                             taskID,
				"mode_generation":                     2,
				"stage":                               pendingStage,
				"subject_commit_oid":                  frozenSubject,
				"contract_rev":                        1,
				"check_policy_sha256":                 policyHex,
				"bundle_revision_id":                  bundleID,
				"action_key":                          ak,
				"destination":                         persistedDest,
				"state":                               "dispatch_admitted",
				"admission_disposition":               "fresh",
				"remote_receipt":                      nil,
				"isolated_vcs_custody_verified":       true,
				"isolated_vcs_provider":               "github",
				"isolated_vcs_principal":              "symmetry-bot",
				"isolated_vcs_credential_fingerprint": tokFP,
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			var rec map[string]any
			_ = json.NewDecoder(r.Body).Decode(&rec)
			stage, _ := rec["stage"].(string)
			st, _ := rec["state"].(string)
			if st == gdd.StateFailed {
				failedIntents = append(failedIntents, rec)
				_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": rec["action_key"], "replayed": false, "outcome": "accepted"})
				return
			}
			if subj, _ := rec["subject_commit_oid"].(string); subj != "" {
				stageSubjects[stage] = subj
			}
			settledStages = append(settledStages, stage)
			switch stage {
			case "implement":
				implSubject = frozenSubject
				pendingStage = "simplify"
			case "simplify":
				simplifySubject = frozenSubject
				pendingStage = "review"
			case "review":
				pendingStage = "gates"
			case "gates":
				pendingStage = "publish"
			case "publish":
				pendingStage = ""
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": rec["action_key"], "replayed": false, "outcome": "accepted"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/intents/pending":
			if crashState == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"intents": []any{}})
				return
			}
			// Simulate crash recovery (including `dispatch_admitted` crash before receipt!)
			// where remote_receipt is NULL on Control, relying on persisted Destination / SQLite journal (P1-05)!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"intents": []map[string]any{{
					"id":                  intentPubID,
					"schema_version":      "symmetry.v2.gdd_stage_intent",
					"task_id":             taskID,
					"mode_generation":     2,
					"stage":               "publish",
					"subject_commit_oid":  frozenSubject,
					"contract_rev":        1,
					"check_policy_sha256": policyHex,
					"bundle_revision_id":  bundleID,
					"action_key":          pubActionKey,
					"destination":         persistedDest,
					"state":               crashState,
					"remote_receipt":      nil,
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentPubID+"/reconcile":
			reconciledCnt++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": intentPubID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID,
				"mode_generation": 2, "stage": "publish", "subject_commit_oid": frozenSubject, "contract_rev": 1,
				"check_policy_sha256": policyHex, "bundle_revision_id": bundleID, "action_key": pubActionKey,
				"destination": persistedDest, "state": "already_issued", "outcome": "accepted", "remote_receipt": nil,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer controlSrv.Close()

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()
	boundary := egress.New(scrubber.NewRegistry())
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})

	client, err := control.New(controlSrv.URL)
	if err != nil {
		t.Fatalf("new control client: %v", err)
	}

	rt := &daemonRuntime{
		client: client,
		store:  store,
		enrollment: &state.Enrollment{
			InstanceID:   "0193ad10-0000-7000-8000-0000000000cc",
			ControlURL:   controlSrv.URL,
			InstanceKind: "automation",
			ExpiresAt:    time.Now().Add(time.Hour),
		},
		token:    "sym_inst_testtoken000000000000000000000000",
		boundary: boundary,
	}

	// Intercept only `git push` while delegating real checkpoint/materialize git commands to ExecRunner!
	hybridRunner := &hybridGitRunner{}
	var reviewExecCalls, gateExecCalls int
	isoGitConfig := filepath.Join(t.TempDir(), "isolated.gitconfig")
	if err := os.WriteFile(isoGitConfig, []byte("[user]\n\tname = Symmetry Bot\n\temail = bot@example.com\n"), 0o600); err != nil {
		t.Fatalf("write isolated git config: %v", err)
	}
	isoTokenFile := filepath.Join(t.TempDir(), "isolated.token")
	if err := os.WriteFile(isoTokenFile, []byte("ghp_e2e_isolated_tok\n"), 0o600); err != nil {
		t.Fatalf("write isolated token file: %v", err)
	}
	// P1-01: Use a real writer command that creates a brand-new commit during `simplify`
	// so simplify produces a distinct post-stop OID that MUST propagate downstream!
	writerCmd := []string{"git", "--version"}
	simplifyCmd := []string{"git", "-c", "user.name=Symmetry", "-c", "user.email=symmetry@localhost", "commit", "--allow-empty", "-m", "simplify cleanup"}
	deps := automationDeps{
		runner:            hybridRunner,
		githubBaseURL:     githubSrv.URL,
		githubToken:       "gh-tok",
		consentedPaths:    []string{"deliverable.txt"},
		providerKind:      gdd.ProviderGitHub,
		providerScope:     gdd.Scope{Owner: "acme", Repo: "widgets"},
		expectedAuthor:    "symmetry-bot",
		implementCmd:      writerCmd,
		simplifyCmd:       simplifyCmd,
		checkPolicySHA256: policyHex,
		activeBundleRevID: bundleID,
		isolatedConfig: &gdd.IsolatedCredentialConfig{
			EnrolledAutomationInstance: true,
			ControlVerifiedCustody:     false,
			Provider:                   gdd.ProviderGitHub,
			Principal:                  "symmetry-bot",
			RemoteURL:                  "https://github.com/acme/widgets.git",
			GitConfigPath:              isoGitConfig,
			TokenFilePath:              isoTokenFile,
		},
		reviewExec: func(ctx context.Context, runRO gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error) {
			reviewExecCalls++
			// P1-03: Prove review callback executes inside checkout.RunReadOnly (detached GIT_DIR)!
			if _, err := runRO(ctx, binding.Env(), "git", "tag", "must-not-write-tag"); err == nil {
				return nil, fmt.Errorf("expected read-only git mutation to fail")
			}
			if roPath == "" || binding.CheckPolicySHA256 != policyHex || binding.BundleRevisionID != bundleID {
				return nil, fmt.Errorf("missing frozen binding in reviewExec: path=%q binding=%+v", roPath, binding)
			}
			return map[string]any{"verdict": "approved", "passed": true, "verified_head_oid": binding.SubjectOID}, nil
		},
		gateExec: func(ctx context.Context, runRO gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error) {
			gateExecCalls++
			// P1-03: Gate callback MUST also execute through runRO!
			if _, err := runRO(ctx, binding.Env(), "git", "tag", "must-not-write-gate-tag"); err == nil {
				return nil, fmt.Errorf("expected read-only git mutation to fail in gate")
			}
			return map[string]any{"outcome": "passed", "passed": true, "verified_head_oid": binding.SubjectOID}, nil
		},
	}

	// P1-01: Unconfigured implementCmd MUST fail closed (NO fake `true`/`cmd.exe /c exit 0` stop-probe)!
	noWriterDeps := deps
	noWriterDeps.implementCmd = nil
	if n, err := pollAndExecuteGddStages(context.Background(), rt, noWriterDeps, 5); err == nil || n != 0 {
		t.Fatalf("nil implementCmd MUST fail closed without fake stop-probe; got n=%d err=%v", n, err)
	}
	if noLaunchClaims != 1 || writerClaimed {
		t.Fatalf("failed unconfigured writer attempt did not settle via NoLaunchStop: noLaunch=%d claimed=%v", noLaunchClaims, writerClaimed)
	}

	// P1-01: First verify unconfigured reviewExec FAILS CLOSED (never synthesizes approval)!
	// Drive implement -> simplify first so we hit review with nil reviewExec.
	for range 2 {
		n, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5)
		if err != nil || n != 1 {
			t.Fatalf("writer stage failed: n=%d err=%v settled=%v", n, err, settledStages)
		}
	}
	if releasedClaims != 2 {
		t.Fatalf("expected writer claims released after implement & simplify, got %d", releasedClaims)
	}
	unconfiguredDeps := deps
	unconfiguredDeps.reviewExec = nil
	if n, err := pollAndExecuteGddStages(context.Background(), rt, unconfiguredDeps, 5); err == nil || n != 0 {
		t.Fatalf("nil reviewExec MUST fail closed; got n=%d err=%v", n, err)
	}
	// P1-01: Mismatched local check_policy_sha256 MUST fail closed before running review!
	wrongPolicyDeps := deps
	wrongPolicyDeps.checkPolicySHA256 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if n, err := pollAndExecuteGddStages(context.Background(), rt, wrongPolicyDeps, 5); err == nil || n != 0 {
		t.Fatalf("mismatched check_policy_sha256 MUST fail closed; got n=%d err=%v", n, err)
	}

	// Now drive review -> gates -> publish with real executors!
	// First drive `review`:
	if n, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5); err != nil || n != 1 {
		t.Fatalf("review stage failed: n=%d err=%v", n, err)
	}
	// P1-01: At `gates`, inject a negative gate verdict (`passed: false`) and assert
	// Control receives a durable `failed` intent receipt (NOT dropped on error)!
	failingGateDeps := deps
	failingGateDeps.gateExec = func(_ context.Context, _ gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
		return map[string]any{
			"passed":              false,
			"outcome":             "failed",
			"verified_head_oid":   binding.SubjectOID,
			"check_policy_sha256": binding.CheckPolicySHA256,
			"bundle_revision_id":  binding.BundleRevisionID,
		}, fmt.Errorf("gate command returned passed=false")
	}
	if n, err := pollAndExecuteGddStages(context.Background(), rt, failingGateDeps, 5); err == nil || n != 0 {
		t.Fatalf("expected failing gate to fail stage; got n=%d err=%v", n, err)
	}
	if len(failedIntents) != 1 || failedIntents[0]["stage"] != "gates" || failedIntents[0]["state"] != gdd.StateFailed {
		t.Fatalf("expected durable failed gate intent receipt, got %+v", failedIntents)
	}

	// Now drive `gates` (passing) -> `publish`!
	for range 2 {
		n, err := pollAndExecuteGddStages(context.Background(), rt, deps, 5)
		if err != nil || n != 1 {
			t.Fatalf("stage execution failed: n=%d err=%v settled=%v", n, err, settledStages)
		}
	}
	if strings.Join(settledStages, ",") != "implement,simplify,review,gates,publish" {
		t.Fatalf("settledStages = %v, want [implement simplify review gates publish]", settledStages)
	}
	// P1-01: Prove simplify produced a NEW commit OID distinct from implement, and that
	// exact post-simplify OID propagated to review, gates, and publish!
	if implSubject == "" || simplifySubject == "" || implSubject == simplifySubject {
		t.Fatalf("expected simplify to produce a distinct post-stop commit OID: impl=%q simplify=%q", implSubject, simplifySubject)
	}
	for _, downstream := range []string{"review", "gates", "publish"} {
		if stageSubjects[downstream] != simplifySubject {
			t.Fatalf("stage %s received OID %q, want post-simplify OID %q", downstream, stageSubjects[downstream], simplifySubject)
		}
	}
	if reviewExecCalls != 1 || gateExecCalls != 1 {
		t.Fatalf("expected real reviewExec=1 gateExec=1, got %d/%d", reviewExecCalls, gateExecCalls)
	}
	if settledRuns != 9 { // 5 succeeded + 4 failed attempts (no writer cmd, nil reviewExec, wrong policy, negative gate)
		t.Fatalf("expected 9 settled runs, got %d", settledRuns)
	}
	if persistedDest == nil || persistedDest.TargetBranch == nil || *persistedDest.TargetBranch != customBase {
		t.Fatalf("expected custom base_branch %q propagated to publish destination, got %+v", customBase, persistedDest)
	}
	if hybridRunner.pushCalls != 1 {
		t.Fatalf("pushCalls = %d, want 1", hybridRunner.pushCalls)
	}

	// P1-05 crash recovery: simulate crash-in-`dispatch_admitted` (before Control receipt!)
	// AND `potentially_issued` with NULL remote_receipt on Control!
	// Daemon reconstructs destination + ExpectedAuthor from persisted Destination/SQLite journal
	// and reconciles readback-only WITHOUT issuing a second push!
	for idx, stateName := range []string{"dispatch_admitted", "potentially_issued"} {
		crashState = stateName
		rec, err := pollAndReconcileGddIntents(context.Background(), rt, deps, 5)
		if err != nil || rec != 1 || reconciledCnt != idx+1 {
			t.Fatalf("crash recovery (%s) reconcile failed: rec=%d reconciledCnt=%d err=%v", stateName, rec, reconciledCnt, err)
		}
	}
	if hybridRunner.pushCalls != 1 {
		t.Fatalf("crash recovery must NEVER push again; pushCalls = %d", hybridRunner.pushCalls)
	}
}

func TestBuildConfiguredGateExecFailsClosedOnPassedFalseWithoutOutcome(t *testing.T) {
	execFn := buildConfiguredGateExec([]string{"gate-cli"})
	var seenEnv []string
	runRO := func(_ context.Context, extraEnv []string, _ string, _ ...string) ([]byte, error) {
		seenEnv = extraEnv
		return []byte(`{"passed": false}`), nil
	}
	binding := gddStageBinding{
		SubjectOID:        "0123456789abcdef0123456789abcdef01234567",
		CheckPolicySHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CheckPolicyPath:   "/etc/symmetry/policy.json",
		BundleRevisionID:  "0193ad10-0000-7000-8000-0000000000b1",
	}
	rec, err := execFn(context.Background(), runRO, "/tmp/ro", binding)
	if err == nil {
		t.Fatalf("expected error for gate JSON with passed:false, got rec=%+v", rec)
	}
	if rec["outcome"] != "failed" || rec["passed"] != false {
		t.Fatalf("expected outcome=failed passed=false, got %+v", rec)
	}
	if !strings.Contains(strings.Join(seenEnv, "\n"), "SYMMETRY_FROZEN_CHECK_POLICY_PATH=/etc/symmetry/policy.json") {
		t.Fatalf("expected frozen policy path passed to gate executor env, got %v", seenEnv)
	}
}

func TestPollAndPostPrReviewsAlternatesPreferAtLimitOne(t *testing.T) {
	var seenPrefers []string
	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/pr-reviews/pending" {
			seenPrefers = append(seenPrefers, r.URL.Query().Get("prefer"))
			_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
			return
		}
		http.NotFound(w, r)
	}))
	defer controlSrv.Close()

	statePath := filepath.Join(t.TempDir(), "state.db")
	client, err := control.New(controlSrv.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	deps := automationDeps{runner: &fakeCmdRunner{}, githubToken: "ghp_tok"}
	// R3-P1-01: Open and close a FRESH runtime on EVERY invocation (exact one-shot
	// `symmetryd gdd post-reviews --limit 1` process boundary) to prove SQLite persistence
	// alternates `fresh` / `readback` fairly across separate process runs!
	for range 4 {
		store, err := state.Open(statePath)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		rt := &daemonRuntime{
			client: client,
			store:  store,
			enrollment: &state.Enrollment{
				InstanceID:   "0193ad10-0000-7000-8000-0000000000cc",
				ControlURL:   controlSrv.URL,
				InstanceKind: "automation",
				ExpiresAt:    time.Now().Add(time.Hour),
			},
			token: "sym_inst_testtoken000000000000000000000000",
		}
		if _, err := pollAndPostPrReviews(context.Background(), rt, deps, 1); err != nil {
			_ = store.Close()
			t.Fatalf("poll: %v", err)
		}
		_ = store.Close()
	}
	if strings.Join(seenPrefers, ",") != "fresh,readback,fresh,readback" {
		t.Fatalf("expected alternating prefer at limit=1, got %v", seenPrefers)
	}
}

type hybridGitRunner struct {
	pushCalls int
}

func (h *hybridGitRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return h.RunWithEnv(ctx, dir, nil, nil, name, args...)
}

func (h *hybridGitRunner) RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	if name == "git" && strings.Contains(strings.Join(args, " "), " push ") {
		h.pushCalls++
		return nil, nil
	}
	return (gdd.ExecRunner{}).RunWithEnv(ctx, dir, env, stdin, name, args...)
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// G-CWD (Goal 0047a/D7): Control refuses unbound writer admission and does not list an
// unbound writer stage, so a writer stage without a worktree path is not product reachable.
// A stale or hand-built request must still fail closed before the writer process runs,
// instead of executing the writer command in the daemon's own working directory.
func TestUnboundGddWriterStageNeverRunsInDaemonCWD(t *testing.T) {
	bundleID := "0193ad10-0000-7000-8000-0000000000aa"
	sr := control.PendingGddStageRequest{
		ExecutionRequestID: "0193ad10-0000-7000-8000-0000000000ab",
		TaskID:             "0193ad10-0000-7000-8000-0000000000ac",
		Kind:               "gdd_stage",
		Stage:              "implement",
		AccessMode:         "writer",
		ModeGeneration:     1,
		ContractRev:        1,
		BundleRevisionID:   &bundleID,
		SeedPayload:        map[string]any{},
	}
	deps := automationDeps{
		runner:       &fakeCmdRunner{},
		implementCmd: []string{"git", "--version"},
	}

	err, disposition, actionKey, mech, pid := runAdmittedGddStage(
		context.Background(),
		&daemonRuntime{},
		deps,
		sr,
		&control.AdmittedRun{RunID: "0193ad10-0000-7000-8000-0000000000ad"},
	)
	if err == nil || !strings.Contains(err.Error(), "has no bound worktree path") {
		t.Fatalf("G-CWD: unbound writer stage must fail closed before the writer process; got %v", err)
	}
	if disposition != gddStageFailed || actionKey != "" || mech != "" || pid != 0 {
		t.Fatalf(
			"G-CWD: refusal must not start a writer process tree: disposition=%v actionKey=%q mech=%q pid=%d",
			disposition, actionKey, mech, pid,
		)
	}
}
