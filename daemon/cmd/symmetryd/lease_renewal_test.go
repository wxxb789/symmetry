package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// Goal 0048b: a blocked supervised GDD stage must keep its lease renewed from the
// supervising goroutine while the heartbeat loop keeps sending heartbeats. This
// also proves automation runs off the heartbeat goroutine.
func TestLeaseRenewalAndHeartbeatContinueDuringBlockedGddStage(t *testing.T) {
	const (
		roomID    = "0193ad10-0000-7000-8000-0000000048a1"
		taskID    = "0193ad10-0000-7000-8000-0000000048a2"
		bundleID  = "0193ad10-0000-7000-8000-0000000048b1"
		requestID = "0193ad10-0000-7000-8000-0000000048c1"
		intentID  = "0193ad10-0000-7000-8000-0000000048d1"
		runID     = "0193ad10-0000-7000-8000-0000000048e1"

		actionKey = "gdd:stage:implement:lease0048b"
		policyHex = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		runToken  = "sym_run_tok000000000000000000000000000"

		seedRoomSeq = 7
	)
	leaseTTL := 2 * time.Second

	repoDir := t.TempDir()
	runGitCmd(t, repoDir, "init", "-b", "main")
	runGitCmd(t, repoDir, "config", "user.name", "Test")
	runGitCmd(t, repoDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "README.md")
	runGitCmd(t, repoDir, "commit", "-m", "init")
	headOut, err := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("read HEAD: %v", err)
	}
	headOID := strings.TrimSpace(string(headOut))

	// Heartbeat's harness discovery probes installed CLIs; keep PATH limited to git
	// while still allowing captureWriterOutputOID's `git status/rev-parse`.
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git: %v", err)
	}
	t.Setenv("PATH", filepath.Dir(gitPath))

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "stage-started")
	finishedMarker := filepath.Join(t.TempDir(), "stage-finished")
	finishStage := filepath.Join(t.TempDir(), "stage-release-gate")
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "blocked_stage")
	t.Setenv("SYMMETRY_STAGE_STARTED_FILE", marker)
	t.Setenv("SYMMETRY_STAGE_FINISHED_FILE", finishedMarker)
	t.Setenv("SYMMETRY_STAGE_RELEASE_GATE", finishStage)
	implementJSON, err := json.Marshal([]string{exe, "-test.run=^TestWorkroomHelperProcess$"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYMMETRY_GDD_IMPLEMENT_CMD", string(implementJSON))
	t.Setenv("SYMMETRY_GDD_CONSENTED_PATHS", "")

	validator, err := contracts.NewValidator()
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	var (
		claimID                                               string
		mu                                                    sync.Mutex
		pendingServed                                         bool
		admitCalls, renewCalls, heartbeatCalls, terminalCalls int
		releaseCalls                                          int
		renewRequests                                         []control.RunProgressRequest
		renewReceipts                                         []time.Time
		heartbeatTimes                                        []time.Time
		releaseDone                                           = make(chan struct{})
		releaseOnce                                           sync.Once
		finishOnce                                            sync.Once
		stageReturned                                         = make(chan struct{})
		stageReturnedOnce                                     sync.Once
		subjectOID                                            string
		commands                                              = make(chan []byte)
		forceDrop                                             = make(chan struct{})
	)
	defer close(forceDrop)
	previousDroppedAck := testDroppedFirstCommandAck.Swap(false)
	defer testDroppedFirstCommandAck.Store(previousDroppedAck)
	unblockStageOnProgress := func() {
		raw, err := os.ReadFile(marker)
		if err != nil {
			return
		}
		start, err := time.Parse(time.RFC3339Nano, string(raw))
		if err != nil {
			return
		}
		now := time.Now().Add(time.Nanosecond)
		if countInRange(renewReceipts, start, now) >= 2 && countInRange(heartbeatTimes, start, now) >= 2 {
			finishOnce.Do(func() {
				if err := os.WriteFile(finishStage, nil, 0o600); err != nil {
					t.Errorf("release stage after observing progress: %v", err)
				}
			})
		}
	}

	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	physical, err := worktreeid.Resolve(context.Background(), repoDir)
	if err != nil {
		t.Fatal(err)
	}
	localWtID := physical.WorktreeID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/socket/websocket":
			handleTestPhoenixWS(w, r, roomID, commands, forceDrop, func(testCommandAck) {}, func() {})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/stage-requests/pending":
			mu.Lock()
			serve := !pendingServed
			pendingServed = true
			mu.Unlock()
			if !serve {
				writeJSON(w, map[string]any{"requests": []any{}})
				return
			}
			writeJSON(w, map[string]any{
				"requests": []map[string]any{{
					"execution_request_id": requestID,
					"workroom_id":          roomID,
					"task_id":              taskID,
					"kind":                 "gdd_stage",
					"stage":                "implement",
					"access_mode":          "writer",
					"mode_generation":      2,
					"contract_rev":         1,
					"check_policy_sha256":  policyHex,
					"bundle_revision_id":   bundleID,
					"local_worktree_id":    localWtID,
					"seed_payload":         map[string]any{"base_branch": "main", "provider": "github", "repository": "acme/widgets"},
				}},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+roomID+"/admit":
			var req control.AdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			admitCalls++
			claimID = req.ClaimID
			mu.Unlock()
			writeJSON(w, map[string]any{
				"run_id":               runID,
				"execution_request_id": req.RequestID,
				"workroom_id":          roomID,
				"task_id":              taskID,
				"local_worktree_id":    localWtID,
				"target_agent_profile": "gdd",
				"access_mode":          "writer",
				"kind":                 "gdd_stage",

				"claim_id": req.ClaimID,

				"run_token":        runToken,
				"lease_expires_at": time.Now().UTC().Add(leaseTTL).Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z"),
				"seed_room_seq":    seedRoomSeq,

				"redaction_version":   0,
				"seed_sha256":         "",
				"canonical_seed_json": "{}",
				"seed_payload":        map[string]any{},
				"observed_room_seq":   0,
				"epoch_id":            0,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+runID+"/progress":
			raw, _ := io.ReadAll(r.Body)
			var doc map[string]any
			_ = json.Unmarshal(raw, &doc)
			if vErr := validator.Validate("run-progress-request", doc); vErr != nil {
				t.Errorf("run-progress-request rejected: %v\n%s", vErr, raw)
				http.Error(w, `{"error":"schema_invalid"}`, http.StatusBadRequest)
				return
			}
			var req control.RunProgressRequest
			_ = json.Unmarshal(raw, &req)
			if req.ClaimID != claimID || req.ObservedRoomSeq != seedRoomSeq {
				t.Errorf("unexpected Renew request: %+v", req)
			}
			mu.Lock()
			renewCalls++
			renewRequests = append(renewRequests, req)
			renewReceipts = append(renewReceipts, time.Now())
			unblockStageOnProgress()
			mu.Unlock()
			writeJSON(w, map[string]any{
				"run_id":            runID,
				"observed_room_seq": req.ObservedRoomSeq,
				"lease_expires_at":  time.Now().UTC().Add(leaseTTL).Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z"),
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/runs/"+runID+"/freeze-subject":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			oid, _ := body["subject_commit_oid"].(string)
			mu.Lock()
			subjectOID = oid
			mu.Unlock()
			writeJSON(w, map[string]any{"run_id": runID, "subject_commit_oid": oid})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents":
			mu.Lock()
			oid := subjectOID
			mu.Unlock()
			writeJSON(w, map[string]any{
				"id":                  intentID,
				"schema_version":      "symmetry.v2.gdd_stage_intent",
				"task_id":             taskID,
				"mode_generation":     2,
				"stage":               "implement",
				"subject_commit_oid":  oid,
				"contract_rev":        1,
				"check_policy_sha256": policyHex,
				"bundle_revision_id":  bundleID,
				"action_key":          actionKey,
				"state":               "pending",
				"outcome":             "created",
				"remote_receipt":      nil,
				"destination":         nil,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/gdd/intents/"+intentID+"/admit":
			mu.Lock()
			oid := subjectOID
			mu.Unlock()
			writeJSON(w, map[string]any{
				"id":                                  intentID,
				"schema_version":                      "symmetry.v2.gdd_stage_intent",
				"task_id":                             taskID,
				"mode_generation":                     2,
				"stage":                               "implement",
				"subject_commit_oid":                  oid,
				"contract_rev":                        1,
				"check_policy_sha256":                 policyHex,
				"bundle_revision_id":                  bundleID,
				"action_key":                          actionKey,
				"destination":                         nil,
				"state":                               "dispatch_admitted",
				"admission_disposition":               "fresh",
				"remote_receipt":                      nil,
				"isolated_vcs_custody_verified":       false,
				"isolated_vcs_provider":               "github",
				"isolated_vcs_principal":              "symmetry-bot",
				"isolated_vcs_credential_fingerprint": "",
			})

		case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/effects/"+actionKey:
			var receipt map[string]any
			_ = json.NewDecoder(r.Body).Decode(&receipt)
			writeJSON(w, map[string]any{"kind": "external_effect", "id": actionKey, "replayed": false, "outcome": "accepted"})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/runs/"+runID+"/terminal/"):
			raw, _ := io.ReadAll(r.Body)
			var doc any
			_ = json.Unmarshal(raw, &doc)
			if vErr := validator.Validate("terminal-transition", doc); vErr != nil {
				t.Errorf("terminal-transition rejected: %v\n%s", vErr, raw)
			}
			parts := strings.Split(r.URL.Path, "/")
			transitionID := parts[len(parts)-1]
			mu.Lock()
			terminalCalls++
			mu.Unlock()
			writeJSON(w, map[string]any{
				"run_id":        runID,
				"transition_id": transitionID,
				"state":         "succeeded",
				"replayed":      false,
				"outcome":       "accepted",
			})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			mu.Lock()
			releaseCalls++
			mu.Unlock()
			writeJSON(w, map[string]any{
				"schema_version":    "symmetry.v2.worktree_ack",
				"instance_id":       testInstanceID,
				"local_worktree_id": localWtID,
				"owner_run_id":      nil,

				"state":        "unclaimed",
				"lock_version": 2,
				"outcome":      "released",
			})
			releaseOnce.Do(func() { close(releaseDone) })

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/instances/"+testInstanceID+"/heartbeat":
			mu.Lock()
			heartbeatCalls++
			heartbeatTimes = append(heartbeatTimes, time.Now())
			unblockStageOnProgress()
			mu.Unlock()
			writeJSON(w, map[string]any{
				"schema_version":       "symmetry.v2.worktree_heartbeat_ack",
				"instance_id":          testInstanceID,
				"accepted_at":          time.Now().UTC().Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z"),
				"registered_worktrees": 0,
				"bundle":               nil,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/intents/pending":
			mu.Lock()
			settled := terminalCalls > 0
			mu.Unlock()
			if settled {
				stageReturnedOnce.Do(func() { close(stageReturned) })
			}
			writeJSON(w, map[string]any{"intents": []any{}})

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rt := newTestRuntime(t, server, "sym_instance_token_lease_renewal_1234567890")
	registerTestWriter(t, context.Background(), rt.store, repoDir)
	if err := rt.store.MarkWorktreesReported(context.Background(), []string{localWtID}, time.Now()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	loopErr := make(chan error, 1)
	go func() {
		loopErr <- runSyncLoop(ctx, rt, 200*time.Millisecond, nil)
	}()

	waitFile := func(path string, timeout time.Duration, label string) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", label)
	}

	waitFile(marker, 10*time.Second, "blocked stage child to start")
	select {
	case <-releaseDone:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for blocked stage to release writer claim")
	}

	// Heartbeat can replay a journaled Stop before automation sends End. The
	// next automation poll comes after terminal delivery and the Renew shutdown.
	select {
	case <-stageReturned:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for automation poll cycle to return after stage settlement")
	}

	readTimestamp := func(path string) time.Time {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("parse %s timestamp %q: %v", path, raw, err)
		}
		return parsed
	}
	startedAt := readTimestamp(marker)
	finishedAt := readTimestamp(finishedMarker)
	if !finishedAt.After(startedAt) {
		t.Fatalf("stage timestamps: started=%s finished=%s", startedAt, finishedAt)
	}

	mu.Lock()
	renewsWhileBlocked := countInRange(renewReceipts, startedAt, finishedAt)
	heartbeatsWhileBlocked := countInRange(heartbeatTimes, startedAt, finishedAt)
	settledRenews := renewCalls
	settledTerminals := terminalCalls
	settledReleases := releaseCalls
	mu.Unlock()
	if renewsWhileBlocked < 2 || heartbeatsWhileBlocked < 2 {
		t.Fatalf("while stage child was blocked: renews=%d heartbeats=%d, want both >= 2", renewsWhileBlocked, heartbeatsWhileBlocked)
	}
	if settledTerminals < 1 || settledReleases < 1 {
		t.Fatalf("terminal=%d release=%d after stage settlement", settledTerminals, settledReleases)
	}

	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	afterStopRenews := renewCalls
	mu.Unlock()
	if afterStopRenews != settledRenews {
		t.Fatalf("Renew continued after stage settlement: before=%d after=%d", settledRenews, afterStopRenews)
	}

	cancel()
	select {
	case err := <-loopErr:
		if err != nil {
			t.Fatalf("runSyncLoop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runSyncLoop did not stop")
	}

	mu.Lock()
	defer mu.Unlock()
	if subjectOID != headOID {
		t.Fatalf("frozen subject = %q, want HEAD %q", subjectOID, headOID)
	}
	for _, req := range renewRequests {
		if req.ClaimID != claimID || req.ObservedRoomSeq != seedRoomSeq {
			t.Fatalf("renew request = %+v", req)
		}
	}
	if len(renewReceipts) < 2 {
		t.Fatalf("renew receipts = %d, want >= 2", len(renewReceipts))
	}
}

func countInRange(times []time.Time, start, finish time.Time) int {
	count := 0
	for _, at := range times {
		if at.After(start) && at.Before(finish) {
			count++
		}
	}
	return count
}

// Goal 0048b: Renew retries transient failures and stops on definitive lease or
// terminal rejection without waiting for ctx cancellation.
func TestStartLeaseRenewalRetriesTransientAndStopsOnLeaseError(t *testing.T) {
	admitted := &control.AdmittedRun{
		RunID:    "0193ad10-0000-7000-8000-0000000049a1",
		RunToken: "sym_run_tok000000000000000000000000000",
		ClaimID:  "0193ad10-0000-7000-8000-0000000049a2",

		SeedRoomSeq: 3,
	}

	var (
		mu    sync.Mutex
		calls int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/runs/"+admitted.RunID+"/progress" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		if call == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "control_unavailable", "retry": "backoff"})
			return
		}
		if call == 2 {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "lease_expired", "retry": "after_refresh"})
			return
		}
		var req control.RunProgressRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"run_id":            admitted.RunID,
			"observed_room_seq": req.ObservedRoomSeq,
			"lease_expires_at":  time.Now().UTC().Add(600 * time.Second).Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z"),
		})
	}))
	defer server.Close()

	rt := newTestRuntime(t, server, "sym_instance_token_renew_errors_1234567890")
	admitted.LeaseExpiresAt = time.Now().UTC().Add(900 * time.Millisecond).Format(time.RFC3339Nano)
	handle := startLeaseRenewal(context.Background(), rt, admitted)
	defer func() { _ = handle.Stop() }()

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	total := calls
	mu.Unlock()
	if total != 2 {
		t.Fatalf("renew calls = %d, want transient retry then stop on lease_expired", total)
	}
	if stopErr := handle.Stop(); stopErr == nil || !strings.Contains(stopErr.Error(), "lease_expired") {
		t.Fatalf("Stop error = %v, want surfaced lease_expired rejection", stopErr)
	}
}

func TestLeaseRenewalWaitCapsRetryBackoffNearDeadline(t *testing.T) {
	remaining := 900 * time.Millisecond
	interval := remaining / leaseRenewalDenominator
	for attempt := 1; attempt <= 5; attempt++ {
		if got := leaseRenewalWait(attempt, remaining); got != interval {
			t.Fatalf("leaseRenewalWait(%d, %s) = %s, want capped interval %s", attempt, remaining, got, interval)
		}
	}

	first := leaseRenewalWait(1, 30*time.Second)
	if first < leaseRetryMinDelay || first > leaseRetryMinDelay+leaseRetryMinDelay/4 {
		t.Fatalf("far-deadline first retry wait = %s, want backoff in [1s, 1.25s]", first)
	}
}

func TestStartLeaseRenewalLogsAndSurfacesFatalError(t *testing.T) {
	admitted := &control.AdmittedRun{
		RunID:    "0193ad10-0000-7000-8000-0000000049b1",
		RunToken: "sym_run_tok000000000000000000000000000",
		ClaimID:  "0193ad10-0000-7000-8000-0000000049b2",

		LeaseExpiresAt: time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339Nano),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "lease_expired", "retry": "after_refresh"})
	}))
	defer server.Close()

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	rt := newTestRuntime(t, server, "sym_instance_token_renew_surface_1234567890")
	handle := startLeaseRenewal(context.Background(), rt, admitted)

	var surfaced error
	select {
	case surfaced = <-handle.Failures():
	case <-time.After(6 * time.Second):
		t.Fatal("timed out waiting for renewal failure signal")
	}
	if surfaced == nil || !strings.Contains(surfaced.Error(), "lease_expired") {
		t.Fatalf("failure channel = %v, want lease_expired rejection", surfaced)
	}
	if stopErr := handle.Stop(); stopErr == nil || stopErr.Error() != surfaced.Error() {
		t.Fatalf("Stop error = %v, want same surfaced error %v", stopErr, surfaced)
	}
	logged := logs.String()
	if !strings.Contains(logged, "lease renewal") || !strings.Contains(logged, admitted.RunID) || !strings.Contains(logged, "lease_expired") {
		t.Fatalf("renewal exit log = %q, want run id and surfaced error", logged)
	}
}

func TestStartLeaseRenewalSurfacesDeadlineExit(t *testing.T) {
	admitted := &control.AdmittedRun{
		RunID:    "0193ad10-0000-7000-8000-0000000049c1",
		RunToken: "sym_run_tok000000000000000000000000000",
		ClaimID:  "0193ad10-0000-7000-8000-0000000049c2",

		LeaseExpiresAt: time.Now().UTC().Add(-(leaseClockSkewAllowance + time.Second)).Format(time.RFC3339Nano),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Renew request after lease deadline: %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer server.Close()

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	rt := newTestRuntime(t, server, "sym_instance_token_renew_deadline_1234567890")
	handle := startLeaseRenewal(context.Background(), rt, admitted)
	select {
	case err := <-handle.Failures():
		if err == nil || !strings.Contains(err.Error(), "deadline passed") {
			t.Fatalf("failure channel = %v, want deadline exit error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for deadline exit failure")
	}
	if stopErr := handle.Stop(); stopErr == nil || !strings.Contains(stopErr.Error(), "deadline passed") {
		t.Fatalf("Stop error = %v, want deadline exit error", stopErr)
	}
	if logged := logs.String(); !strings.Contains(logged, "deadline passed") || !strings.Contains(logged, admitted.RunID) {
		t.Fatalf("deadline exit log = %q, want run id and deadline error", logged)
	}
}

func TestStopLeaseRenewalClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		stop bool
	}{
		{"lease_expired", &control.ProtocolError{Status: http.StatusConflict, Code: "lease_expired"}, true},
		{"terminal_already_settled", &control.ProtocolError{Status: http.StatusConflict, Code: "terminal_already_settled"}, true},
		{"unauthorized", &control.ProtocolError{Status: http.StatusUnauthorized, Code: "credential_invalid"}, true},
		{"server_error", &control.ProtocolError{Status: http.StatusInternalServerError}, false},
		{"throttled", &control.ProtocolError{Status: http.StatusTooManyRequests}, false},
		{"transport", &control.ProtocolError{Cause: errors.New("connection reset")}, false},
		{"ambiguous_2xx", &control.ProtocolError{Status: http.StatusOK, AmbiguousResponse: true, Cause: errors.New("bad json")}, false},
		{"non_protocol", errors.New("receipt mismatch"), true},
	}
	for _, tc := range cases {
		if got := stopLeaseRenewal(tc.err); got != tc.stop {
			t.Errorf("%s: stopLeaseRenewal = %v, want %v", tc.name, got, tc.stop)
		}
	}
}

func TestLeaseRetryDelayBacksOffAndDeadlineAllowance(t *testing.T) {
	first := leaseRetryDelay(1)
	if first < time.Second || first > 1250*time.Millisecond {
		t.Fatalf("first retry delay = %s, want >= 1s with bounded jitter", first)
	}
	third := leaseRetryDelay(3)
	if third <= first {
		t.Fatalf("third retry delay = %s, want greater than first %s", third, first)
	}
	deadline := time.Now()
	if leaseDeadlinePassed(deadline.Add(leaseClockSkewAllowance), deadline) {
		t.Fatal("lease deadline must allow the clock-skew grace")
	}
	if !leaseDeadlinePassed(deadline.Add(leaseClockSkewAllowance).Add(time.Nanosecond), deadline) {
		t.Fatal("lease deadline must pass just beyond the clock-skew grace")
	}
}
