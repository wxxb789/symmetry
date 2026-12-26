package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

func testTerminalRequestPath(r *http.Request) (runID, transitionID string, ok bool) {
	const prefix = "/api/v2/runs/"
	if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[1] != "terminal" || parts[0] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[0], parts[2], true
}

func testIsTerminalPUT(r *http.Request) bool {
	_, _, ok := testTerminalRequestPath(r)
	return ok
}

// serveTestTerminalReceipt answers a terminal PUT with an accepted receipt whose
// state matches the transition body. Pass an already-read body when the handler
// consumed r.Body before its switch.
func serveTestTerminalReceipt(w http.ResponseWriter, r *http.Request, body []byte) bool {
	runID, transitionID, ok := testTerminalRequestPath(r)
	if !ok {
		return false
	}
	var transition gen.TerminalTransition
	var err error
	if len(body) > 0 {
		err = json.Unmarshal(body, &transition)
	} else {
		err = json.NewDecoder(r.Body).Decode(&transition)
	}
	if err != nil || transition.TransitionId != transitionID {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "schema_invalid"})
		return true
	}
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(control.TerminalReceipt{
		RunID:        runID,
		TransitionID: transitionID,
		State:        transition.State,
		Outcome:      "accepted",
	})
	return true
}

type terminalCaptureServer struct {
	runID                string
	taskID               string
	workroomID           string
	ctrlWT               string
	localWT              string
	seedJSON             string
	seedSHA              string
	dropFirstTerminalACK bool
	stalePublish         bool
	silentPublish        bool
	terminalDelay        time.Duration

	mu              sync.Mutex
	turns           int
	publishes       int
	heldDrafts      int
	terminalCalls   int
	progressCalls   int
	renewedAfterEnd bool
	unexpected      []string
	terminalIDs     []string
	terminalStates  []string
	terminalBodies  [][]byte
	terminalAuths   []string
	terminalKeys    []string
	storedReceipt   *control.TerminalReceipt
}

func (s *terminalCaptureServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("content-type", "application/json")

	if runID, transitionID, ok := testTerminalRequestPath(r); ok && runID == s.runID {
		var transition gen.TerminalTransition
		if err := json.Unmarshal(body, &transition); err != nil || transition.TransitionId != transitionID {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "schema_invalid"})
			return
		}
		s.mu.Lock()
		s.terminalCalls++
		call := s.terminalCalls
		s.terminalIDs = append(s.terminalIDs, transitionID)
		s.terminalStates = append(s.terminalStates, transition.State)
		s.terminalBodies = append(s.terminalBodies, append([]byte(nil), body...))
		s.terminalAuths = append(s.terminalAuths, r.Header.Get("Authorization"))
		s.terminalKeys = append(s.terminalKeys, r.Header.Get("Idempotency-Key"))
		delay := s.terminalDelay
		if s.dropFirstTerminalACK && call == 1 {
			s.storedReceipt = &control.TerminalReceipt{
				RunID:        runID,
				TransitionID: transitionID,
				State:        transition.State,
				Replayed:     true,
				Outcome:      "replayed",
			}
			s.mu.Unlock()
			// Control accepted the transition, but the ACK is lost/unreadable.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run_id":`))
			return
		}
		receipt := control.TerminalReceipt{
			RunID:        runID,
			TransitionID: transitionID,
			State:        transition.State,
			Outcome:      "accepted",
		}
		if s.storedReceipt != nil {
			receipt = *s.storedReceipt
		}
		s.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		_ = json.NewEncoder(w).Encode(receipt)
		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/progress":
		s.mu.Lock()
		s.progressCalls++
		afterEnd := s.terminalCalls > 0
		if afterEnd {
			s.renewedAfterEnd = true
		}
		s.mu.Unlock()
		if afterEnd {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "terminal_already_settled", "retry": "after_refresh"})
			return
		}
		var req control.RunProgressRequest
		_ = json.Unmarshal(body, &req)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"run_id":            s.runID,
			"observed_room_seq": req.ObservedRoomSeq,
			"lease_expires_at":  time.Now().UTC().Add(300 * time.Millisecond).Format(time.RFC3339Nano),
		})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/turns":
		var req control.StartTurnRequest
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.turns++
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
			RunID:             s.runID,
			TurnID:            req.TurnID,
			ObservedRoomSeq:   1,
			RoomSeq:           1,
			StateVersion:      1,
			RedactionVersion:  0,
			CanonicalSeedJSON: s.seedJSON,
			SeedSHA256:        s.seedSHA,
		})
	case r.Method == http.MethodPut && r.URL.Path == "/api/v2/tasks/"+s.taskID+"/diff":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"task_id": s.taskID,
			"diff": map[string]any{
				"branch":        "main",
				"head":          "0123456789012345678901234567890123456789",
				"dirty":         false,
				"changed_paths": 0,
			},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/room-messages":
		s.mu.Lock()
		s.publishes++
		stale := s.stalePublish
		silent := s.silentPublish
		s.mu.Unlock()
		if stale {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "stale_room_seq", "retry": "after_refresh"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"silent":   silent,
			"seq":      2,
			"event":    nil,
			"wakeups":  []any{},
			"room_seq": 2,
		})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/room-held-drafts":
		s.mu.Lock()
		s.heldDrafts++
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"seq": 2, "state": "reconciling"})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema_version":    "symmetry.v2.worktree_ack",
			"instance_id":       testInstanceID,
			"worktree_id":       s.ctrlWT,
			"local_worktree_id": s.localWT,
			"state":             "unclaimed",
			"lock_version":      2,
			"outcome":           "released",
		})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/instances/"+testInstanceID+"/worktrees/"):
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema_version":    "symmetry.v2.worktree_ack",
			"instance_id":       testInstanceID,
			"worktree_id":       s.ctrlWT,
			"local_worktree_id": s.localWT,
			"state":             "unclaimed",
			"lock_version":      1,
			"outcome":           "updated",
		})
	default:
		s.mu.Lock()
		s.unexpected = append(s.unexpected, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "not_found"})
	}
}

func (s *terminalCaptureServer) snapshot() (turns, publishes, heldDrafts int, ids, states []string, bodies [][]byte, auths, keys, unexpected []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids = append([]string(nil), s.terminalIDs...)
	states = append([]string(nil), s.terminalStates...)
	for _, body := range s.terminalBodies {
		bodies = append(bodies, append([]byte(nil), body...))
	}
	auths = append([]string(nil), s.terminalAuths...)
	keys = append([]string(nil), s.terminalKeys...)
	unexpected = append([]string(nil), s.unexpected...)
	return s.turns, s.publishes, s.heldDrafts, ids, states, bodies, auths, keys, unexpected
}

func (s *terminalCaptureServer) progressAudit() (calls int, renewedAfterEnd bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progressCalls, s.renewedAfterEnd
}

func terminalTestSeed() (string, string, map[string]any) {
	payload := map[string]any{
		"redaction_version":        0,
		"seed_room_seq":            1,
		"seeded_target_session_id": "sess-terminal",
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return string(raw), hex.EncodeToString(sum[:]), payload
}

func newTerminalTestAdmitted(
	runID, workroomID, taskID, ctrlWT, localWT, claimID, runToken, seedJSON, seedSHA string,
	seedPayload map[string]any,
) *control.AdmittedRun {
	return &control.AdmittedRun{
		RunID:              runID,
		WorkroomID:         workroomID,
		TaskID:             taskID,
		WorktreeID:         ctrlWT,
		LocalWorktreeID:    localWT,
		TargetAgentProfile: "codex",
		AccessMode:         "writer",
		Generation:         1,
		ClaimID:            claimID,
		RuntimeEpoch:       0,
		OwnerSessionID:     "sess-terminal-" + runID,
		LaunchID:           "launch-" + runID,
		ReceiptID:          "rcpt-" + runID,
		RunToken:           runToken,
		SeedRoomSeq:        1,
		SeedSHA256:         seedSHA,
		RedactionVersion:   0,
		SeedPayload:        seedPayload,
		CanonicalSeedJSON:  seedJSON,
	}
}

func saveTerminalTestEnrollment(
	t *testing.T,
	ctx context.Context,
	store *state.Store,
	controlURL, instanceToken string,
) secrets.Store {
	t.Helper()
	secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatalf("secret store: %v", err)
	}
	ref := secrets.Ref(controlURL, testInstanceID)
	if err := secretStore.Set(ctx, ref, instanceToken); err != nil {
		t.Fatalf("set terminal test secret: %v", err)
	}
	digest := sha256.Sum256([]byte(instanceToken))
	if err := store.SaveEnrollment(ctx, state.Enrollment{
		InstanceID:   testInstanceID,
		SecretRef:    ref,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		ControlURL:   controlURL,
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("save terminal test enrollment: %v", err)
	}
	return secretStore
}

func TestInteractiveEndSurvivesDroppedACKAndRestartReplaysExactStoredResult(t *testing.T) {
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
	wrapper := writeTestCodexWrapper(t, exe)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

	const (
		runID     = "0193ad40-0000-7000-8000-000000000001"
		taskID    = "0193ad40-0000-7000-8000-000000000002"
		roomID    = "0193ad40-0000-7000-8000-000000000003"
		ctrlWT    = "0193ad40-0000-7000-8000-000000000004"
		claimID   = "0193ad40-0000-7000-8000-000000000005"
		instToken = "sym_inst_terminal_0048a_token_123456"
		runToken  = "sym_run_terminal_0048a_token_123456"
	)
	seedJSON, seedSHA, seedPayload := terminalTestSeed()
	capture := &terminalCaptureServer{
		runID:                runID,
		taskID:               taskID,
		workroomID:           roomID,
		ctrlWT:               ctrlWT,
		localWT:              id.WorktreeID,
		seedJSON:             seedJSON,
		seedSHA:              seedSHA,
		dropFirstTerminalACK: true,
	}
	srv := httptest.NewServer(http.HandlerFunc(capture.serveHTTP))
	defer srv.Close()

	rt := newTestRuntime(t, srv, instToken)
	secretStore := saveTerminalTestEnrollment(t, ctx, rt.store, srv.URL, instToken)
	admitted := newTerminalTestAdmitted(runID, roomID, taskID, ctrlWT, id.WorktreeID, claimID, runToken, seedJSON, seedSHA, seedPayload)
	sink := newWorkroomTimelineSink(io.Discard)

	_, execErr := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", "launch-terminal-ack", []string{wrapper}, sink, nil, io.Discard)
	if execErr == nil {
		t.Fatal("expected dropped terminal ACK to surface as an error")
	}

	turns, publishes, _, ids, states, bodies, auths, keys, unexpected := capture.snapshot()
	if len(unexpected) != 0 {
		t.Fatalf("unexpected control requests: %v", unexpected)
	}
	if turns != 1 || publishes != 1 {
		t.Fatalf("turns=%d publishes=%d, want 1/1", turns, publishes)
	}
	if len(ids) != 1 || len(states) != 1 || states[0] != "succeeded" {
		t.Fatalf("terminal submits = ids %v states %v, want one succeeded transition", ids, states)
	}
	if !strings.HasPrefix(ids[0], "end-") {
		t.Fatalf("terminal transition id %q lacks end- prefix", ids[0])
	}
	if auths[0] != "Bearer "+runToken || keys[0] != ids[0] {
		t.Fatalf("terminal auth/idempotency = (%q, %q), want run token and transition id", auths[0], keys[0])
	}

	items, err := rt.store.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatalf("pending outbox: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("pending outbox items = %d, want 1 terminal row", len(items))
	}
	if wantKind := replay.TerminalKind(runID, ids[0]); items[0].Kind != wantKind {
		t.Fatalf("outbox kind = %q, want %q", items[0].Kind, wantKind)
	}
	if !bytes.Equal(items[0].Payload, bodies[0]) {
		t.Fatalf("journaled payload differs from first send:\n journal=%s\n sent=%s", items[0].Payload, bodies[0])
	}

	statePath := rt.store.Path()
	if err := rt.store.Close(); err != nil {
		t.Fatalf("close store before restart: %v", err)
	}
	reopened, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("reopen store after restart: %v", err)
	}
	defer reopened.Close()

	restartedClient, err := control.New(srv.URL)
	if err != nil {
		t.Fatalf("restarted control client: %v", err)
	}
	runner := &replay.Runner{Store: reopened, Secrets: secretStore, Client: restartedClient}
	result, err := runner.Run(ctx)
	if err != nil {
		t.Fatalf("replay after restart: %v", err)
	}
	if result.Acknowledged != 1 || result.Pending != 0 {
		t.Fatalf("replay result = %+v, want acknowledged=1 pending=0", result)
	}

	turns, publishes, _, ids, states, bodies, auths, keys, unexpected = capture.snapshot()
	if len(unexpected) != 0 {
		t.Fatalf("unexpected control requests after replay: %v", unexpected)
	}
	if turns != 1 || publishes != 1 {
		t.Fatalf("restart replay re-ran work: turns=%d publishes=%d", turns, publishes)
	}
	if len(ids) != 2 || states[1] != "succeeded" || ids[1] != ids[0] {
		t.Fatalf("replay terminal = ids %v states %v, want exact original transition", ids, states)
	}
	if !bytes.Equal(bodies[1], bodies[0]) {
		t.Fatalf("replay sent different body bytes:\n first=%s\n replay=%s", bodies[0], bodies[1])
	}
	if auths[1] != "Bearer "+instToken || keys[1] != ids[0] {
		t.Fatalf("replay auth/idempotency = (%q, %q), want instance token and stored transition id", auths[1], keys[1])
	}

	remaining, err := reopened.PendingOutbox(ctx, 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("outbox after replay = %d items, err=%v", len(remaining), err)
	}

	secondRunner := &replay.Runner{Store: reopened, Secrets: secretStore, Client: restartedClient}
	second, err := secondRunner.Run(ctx)
	if err != nil || second.Acknowledged != 0 || second.Pending != 0 {
		t.Fatalf("second replay = %+v err=%v, want empty", second, err)
	}
	_, _, _, idsAgain, _, _, _, _, _ := capture.snapshot()
	if len(idsAgain) != 2 {
		t.Fatalf("second replay issued another terminal call: %v", idsAgain)
	}
}

func TestInteractiveEndStateFollowsOutcomeAndHeldOrSilentSettlement(t *testing.T) {
	cases := []struct {
		name         string
		helperMode   string
		stalePublish bool
		silent       bool
		wantErr      bool
		wantState    string
		wantHeld     int
	}{
		{name: "failed_process", helperMode: "fail_nonzero_silent", wantState: "failed"},
		{name: "held_reply", helperMode: "consume_seed", stalePublish: true, wantState: "succeeded", wantHeld: 1},
		{name: "silent_reply", helperMode: "consume_seed", silent: true, wantState: "succeeded"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			wrapper := writeTestCodexWrapper(t, exe)
			t.Setenv("SYMMETRY_TEST_HELPER_MODE", tc.helperMode)
			t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

			const (
				runID     = "0193ad41-0000-7000-8000-000000000001"
				taskID    = "0193ad41-0000-7000-8000-000000000002"
				roomID    = "0193ad41-0000-7000-8000-000000000003"
				ctrlWT    = "0193ad41-0000-7000-8000-000000000004"
				claimID   = "0193ad41-0000-7000-8000-000000000005"
				instToken = "sym_inst_terminal_0048a_state_token_123456"
				runToken  = "sym_run_terminal_0048a_state_token_123456"
			)
			seedJSON, seedSHA, seedPayload := terminalTestSeed()
			capture := &terminalCaptureServer{
				runID:         runID,
				taskID:        taskID,
				workroomID:    roomID,
				ctrlWT:        ctrlWT,
				localWT:       id.WorktreeID,
				seedJSON:      seedJSON,
				seedSHA:       seedSHA,
				stalePublish:  tc.stalePublish,
				silentPublish: tc.silent,
			}
			srv := httptest.NewServer(http.HandlerFunc(capture.serveHTTP))
			defer srv.Close()

			rt := newTestRuntime(t, srv, instToken)
			admitted := newTerminalTestAdmitted(runID, roomID, taskID, ctrlWT, id.WorktreeID, claimID, runToken, seedJSON, seedSHA, seedPayload)
			sink := newWorkroomTimelineSink(io.Discard)
			_, execErr := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", "launch-terminal-state", []string{wrapper}, sink, nil, io.Discard)
			if (execErr != nil) != tc.wantErr {
				t.Fatalf("executeAdmittedTurn error = %v, wantErr=%v", execErr, tc.wantErr)
			}

			turns, publishes, heldDrafts, ids, states, _, _, _, unexpected := capture.snapshot()
			if len(unexpected) != 0 {
				t.Fatalf("unexpected control requests: %v", unexpected)
			}
			if turns != 1 || publishes != 1 || heldDrafts != tc.wantHeld {
				t.Fatalf("turns=%d publishes=%d held=%d, want 1/1/%d", turns, publishes, heldDrafts, tc.wantHeld)
			}
			if len(ids) != 1 || len(states) != 1 || states[0] != tc.wantState {
				t.Fatalf("terminal = ids %v states %v, want one %s transition", ids, states, tc.wantState)
			}
			items, err := rt.store.PendingOutbox(ctx, 10)
			if err != nil || len(items) != 0 {
				t.Fatalf("outbox after accepted End = %d items err=%v, want empty", len(items), err)
			}
		})
	}
}

func TestInteractiveEndStopsLeaseRenewalBeforeTerminalBoundary(t *testing.T) {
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
	wrapper := writeTestCodexWrapper(t, exe)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

	const (
		runID     = "0193ad41-0000-7000-8000-000000000011"
		taskID    = "0193ad41-0000-7000-8000-000000000012"
		roomID    = "0193ad41-0000-7000-8000-000000000013"
		ctrlWT    = "0193ad41-0000-7000-8000-000000000014"
		claimID   = "0193ad41-0000-7000-8000-000000000015"
		instToken = "sym_inst_terminal_0048a_renewal_token_123456"
		runToken  = "sym_run_terminal_0048a_renewal_token_123456"
	)
	seedJSON, seedSHA, seedPayload := terminalTestSeed()
	capture := &terminalCaptureServer{
		runID:         runID,
		taskID:        taskID,
		workroomID:    roomID,
		ctrlWT:        ctrlWT,
		localWT:       id.WorktreeID,
		seedJSON:      seedJSON,
		seedSHA:       seedSHA,
		terminalDelay: 250 * time.Millisecond,
	}
	srv := httptest.NewServer(http.HandlerFunc(capture.serveHTTP))
	defer srv.Close()

	rt := newTestRuntime(t, srv, instToken)
	admitted := newTerminalTestAdmitted(runID, roomID, taskID, ctrlWT, id.WorktreeID, claimID, runToken, seedJSON, seedSHA, seedPayload)
	admitted.LeaseExpiresAt = time.Now().UTC().Add(150 * time.Millisecond).Format(time.RFC3339Nano)
	sink := newWorkroomTimelineSink(io.Discard)
	_, execErr := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", "launch-terminal-renewal", []string{wrapper}, sink, nil, io.Discard)
	if execErr != nil {
		t.Fatalf("executeAdmittedTurn error = %v, want nil after accepted End", execErr)
	}
	if _, renewedAfterEnd := capture.progressAudit(); renewedAfterEnd {
		t.Fatal("lease Renew was sent after the terminal boundary")
	}
	_, _, _, ids, states, _, _, _, unexpected := capture.snapshot()
	if len(unexpected) != 0 {
		t.Fatalf("unexpected control requests: %v", unexpected)
	}
	if len(ids) != 1 || len(states) != 1 || states[0] != "succeeded" {
		t.Fatalf("terminal = ids %v states %v, want one succeeded transition", ids, states)
	}
}

func TestInteractiveAbortSendsStoppedEnd(t *testing.T) {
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
	wrapper := writeTestCodexWrapper(t, exe)
	marker := filepath.Join(t.TempDir(), "child-started")
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "run_writer_a")
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())
	t.Setenv("SYMMETRY_A_READY_FILE", marker)

	const (
		runID     = "0193ad42-0000-7000-8000-000000000001"
		taskID    = "0193ad42-0000-7000-8000-000000000002"
		roomID    = "0193ad42-0000-7000-8000-000000000003"
		ctrlWT    = "0193ad42-0000-7000-8000-000000000004"
		claimID   = "0193ad42-0000-7000-8000-000000000005"
		instToken = "sym_inst_terminal_abort_token_123456"
		runToken  = "sym_run_terminal_abort_token_123456"
	)
	seedJSON, seedSHA, seedPayload := terminalTestSeed()
	capture := &terminalCaptureServer{
		runID:      runID,
		taskID:     taskID,
		workroomID: roomID,
		ctrlWT:     ctrlWT,
		localWT:    id.WorktreeID,
		seedJSON:   seedJSON,
		seedSHA:    seedSHA,
	}
	srv := httptest.NewServer(http.HandlerFunc(capture.serveHTTP))
	defer srv.Close()

	rt := newTestRuntime(t, srv, instToken)
	_ = saveTerminalTestEnrollment(t, ctx, rt.store, srv.URL, instToken)
	admitted := newTerminalTestAdmitted(runID, roomID, taskID, ctrlWT, id.WorktreeID, claimID, runToken, seedJSON, seedSHA, seedPayload)
	sink := newWorkroomTimelineSink(io.Discard)
	done := make(chan error, 1)
	go func() {
		_, err := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", "launch-abort", []string{wrapper}, sink, nil, io.Discard)
		done <- err
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, statErr := os.Stat(marker); statErr == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("turn exited before abort: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("child never became ready")
		}
		time.Sleep(15 * time.Millisecond)
	}

	if _, err := sink.DeliverCommand(ctx, workroom.Command{Kind: "abort", RunID: runID}); err != nil {
		t.Fatalf("deliver abort: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("aborted turn: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for aborted turn")
	}

	turns, publishes, _, ids, states, _, _, _, unexpected := capture.snapshot()
	if len(unexpected) != 0 {
		t.Fatalf("unexpected control requests: %v", unexpected)
	}
	if turns != 1 || publishes != 1 {
		t.Fatalf("turns=%d publishes=%d, want 1/1", turns, publishes)
	}
	if len(ids) != 1 || len(states) != 1 || states[0] != "stopped" {
		t.Fatalf("terminal = ids %v states %v, want one stopped transition", ids, states)
	}
	items, err := rt.store.PendingOutbox(ctx, 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("outbox after aborted End = %d items err=%v, want empty", len(items), err)
	}
}

// Goal 0048a carry-forward: an abort delivered while an untrusted child is still
// in the prelaunch WaitSeedConsumed handshake must settle as `stopped`, not `failed`.
func TestPrelaunchAbortDuringWaitSeedConsumedSendsStopped(t *testing.T) {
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
	marker := filepath.Join(t.TempDir(), "child-started")
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "ignore_seed_sleep")
	t.Setenv("SYMMETRY_CHILD_STARTED_FILE", marker)
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

	const (
		runID     = "0193ad44-0000-7000-8000-000000000001"
		taskID    = "0193ad44-0000-7000-8000-000000000002"
		roomID    = "0193ad44-0000-7000-8000-000000000003"
		ctrlWT    = "0193ad44-0000-7000-8000-000000000004"
		claimID   = "0193ad44-0000-7000-8000-000000000005"
		instToken = "sym_inst_terminal_prelaunch_abort_123456"
		runToken  = "sym_run_terminal_prelaunch_abort_123456"
	)
	seedJSON, seedSHA, seedPayload := terminalTestSeed()
	capture := &terminalCaptureServer{
		runID:      runID,
		taskID:     taskID,
		workroomID: roomID,
		ctrlWT:     ctrlWT,
		localWT:    id.WorktreeID,
		seedJSON:   seedJSON,
		seedSHA:    seedSHA,
	}
	srv := httptest.NewServer(http.HandlerFunc(capture.serveHTTP))
	defer srv.Close()

	rt := newTestRuntime(t, srv, instToken)
	_ = saveTerminalTestEnrollment(t, ctx, rt.store, srv.URL, instToken)
	admitted := newTerminalTestAdmitted(runID, roomID, taskID, ctrlWT, id.WorktreeID, claimID, runToken, seedJSON, seedSHA, seedPayload)
	sink := newWorkroomTimelineSink(io.Discard)
	type turnResult struct {
		outcome turnExecutionOutcome
		err     error
	}
	done := make(chan turnResult, 1)
	go func() {
		outcome, err := executeAdmittedTurn(
			ctx, rt, admitted, repo, "", "", "launch-prelaunch-abort",
			[]string{exe, "-test.run=^TestWorkroomHelperProcess$"}, sink, nil, io.Discard,
		)
		done <- turnResult{outcome: outcome, err: err}
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, statErr := os.Stat(marker); statErr == nil {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("turn exited before child start: %v", result.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("untrusted child never started")
		}
		time.Sleep(15 * time.Millisecond)
	}

	var abortErr error
	for {
		_, abortErr = sink.DeliverCommand(ctx, workroom.Command{
			ID: "0193ad44-0000-7000-8000-000000000006", RunID: runID, CommandSeq: 1, Kind: "abort",
		})
		if abortErr == nil {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("turn exited before abort delivery: %v", result.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("could not deliver abort to live prelaunch consumer: %v", abortErr)
		}
		time.Sleep(10 * time.Millisecond)
	}

	var result turnResult
	select {
	case result = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for aborted prelaunch turn to settle")
	}
	if result.err == nil {
		t.Fatal("expected prelaunch WaitSeedConsumed error after abort")
	}

	turns, publishes, _, ids, states, _, _, _, unexpected := capture.snapshot()
	if len(unexpected) != 0 {
		t.Fatalf("unexpected control requests: %v", unexpected)
	}
	if turns != 1 || publishes != 0 {
		t.Fatalf("turns=%d publishes=%d, want 1/0", turns, publishes)
	}
	wantID := "end-" + sha256Hex([]byte(runID + "|" + result.outcome.TurnID))[:32]
	if len(ids) != 1 || len(states) != 1 || ids[0] != wantID || states[0] != "stopped" {
		t.Fatalf("terminal = ids %v states %v, want one stopped %s", ids, states, wantID)
	}
	if items, outboxErr := rt.store.PendingOutbox(ctx, 10); outboxErr != nil || len(items) != 0 {
		t.Fatalf("outbox after prelaunch abort = %d items err=%v, want empty", len(items), outboxErr)
	}
}

func TestReplayPendingGddTerminalOutboxAcksAlreadySettled(t *testing.T) {
	ctx := context.Background()
	const (
		runID        = "0193ad43-0000-7000-8000-000000000001"
		transitionID = "end-already-settled"
		token        = "sym_inst_replay_terminal_settled_token_123456"
	)
	var (
		mu   sync.Mutex
		hits int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !testIsTerminalPUT(r) {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "terminal_already_settled"})
	}))
	defer srv.Close()

	rt := newTestRuntime(t, srv, token)
	_ = saveTerminalTestEnrollment(t, ctx, rt.store, srv.URL, token)
	payload := []byte(`{"schema_version":"symmetry.v2.terminal_transition","claim_id":"0193ad43-0000-7000-8000-000000000002","generation":1,"runtime_epoch":0,"state":"failed","transition_id":"` + transitionID + `"}`)
	if err := rt.store.EnqueueOutbox(ctx, "run_terminal:"+runID+":"+transitionID, replay.TerminalKind(runID, transitionID), payload); err != nil {
		t.Fatalf("enqueue terminal outbox: %v", err)
	}

	drained, err := replayPendingGddTerminalOutbox(ctx, rt, 10)
	if err != nil || drained != 1 {
		t.Fatalf("replayPendingGddTerminalOutbox = %d, err=%v; want drained=1 err=nil", drained, err)
	}
	mu.Lock()
	gotHits := hits
	mu.Unlock()
	if gotHits != 1 {
		t.Fatalf("terminal hits = %d, want 1", gotHits)
	}
	items, err := rt.store.PendingOutbox(ctx, 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("outbox after already-settled replay = %d items err=%v, want empty", len(items), err)
	}
}
