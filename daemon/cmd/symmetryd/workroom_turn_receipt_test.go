package main

import (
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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

type turnControlServer struct {
	runID      string
	taskID     string
	workroomID string
	ctrlWT     string
	localWT    string
	seedJSON   string
	seedSHA    string

	dropStartACKs     int
	dropPublishACKs   int
	dropHoldACKs      int
	stalePublish      bool
	startClosed       bool
	publishReject     bool
	startRefusalCode  string
	startRefusalRetry string

	requirePublishBeforeTerminal bool

	mu              sync.Mutex
	store           *state.Store
	startCalls      int
	startCommits    int
	publishCalls    int
	publishCommits  int
	holdCalls       int
	holdCommits     int
	terminalCalls   int
	unexpected      []string
	violations      []string
	startBodies     [][]byte
	publishBodies   [][]byte
	holdBodies      [][]byte
	startAuths      []string
	publishAuths    []string
	holdAuths       []string
	terminalBodies  [][]byte
	terminalStates  []string
	storedStart     *control.StartTurnReceipt
	storedPublish   *control.RoomMessageAck
	storedHold      map[string]any
	publishSeen     bool
	terminalSettled bool
	eventOrder      []string
}

func (s *turnControlServer) violation(format string, args ...any) {
	s.violations = append(s.violations, fmt.Sprintf(format, args...))
}

func (s *turnControlServer) useStore(store *state.Store) {
	s.mu.Lock()
	s.store = store
	s.mu.Unlock()
}

func (s *turnControlServer) checkTurnJournal(kind string, body []byte, turnID, forbiddenKind string) {
	if s.store == nil {
		return
	}
	items, err := s.store.PendingOutbox(context.Background(), 50)
	if err != nil {
		s.violation("read pending outbox: %v", err)
		return
	}
	found := false
	for _, item := range items {
		if item.Kind == kind && bytes.Equal(item.Payload, body) {
			found = true
		}
		if forbiddenKind != "" && item.Kind == forbiddenKind {
			s.violation("outbox still holds refused row %s", item.Kind)
		}
	}
	if !found {
		s.violation("missing pre-send outbox row %s with exact body", kind)
	}
}

func (s *turnControlServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("content-type", "application/json")
	auth := r.Header.Get("authorization")

	if r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/turns" {
		var req control.StartTurnRequest
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.startCalls++
		s.startBodies = append(s.startBodies, append([]byte(nil), body...))
		s.startAuths = append(s.startAuths, auth)
		s.checkTurnJournal(replay.TurnStartKind(s.runID, req.TurnID), body, req.TurnID, "")
		s.eventOrder = append(s.eventOrder, "start")
		if s.startRefusalCode != "" {
			retry := s.startRefusalRetry
			if retry == "" {
				retry = "never"
			}
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": s.startRefusalCode, "retry": retry})
			return
		}
		if s.startClosed {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "turn_closed", "retry": "never"})
			return
		}
		replayed := false
		if s.storedStart == nil {
			s.startCommits++
			receipt := control.StartTurnReceipt{
				RunID:             s.runID,
				TurnID:            req.TurnID,
				ObservedRoomSeq:   1,
				RoomSeq:           1,
				StateVersion:      1,
				RedactionVersion:  0,
				CanonicalSeedJSON: s.seedJSON,
				SeedSHA256:        s.seedSHA,
			}
			s.storedStart = &receipt
		} else {
			replayed = true
		}
		receipt := *s.storedStart
		receipt.Replayed = replayed
		if s.startCalls <= s.dropStartACKs {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"run_id":`))
			return
		}
		_ = json.NewEncoder(w).Encode(receipt)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/room-messages" {
		var req control.RoomMessageRequest
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.publishCalls++
		s.publishBodies = append(s.publishBodies, append([]byte(nil), body...))
		s.publishAuths = append(s.publishAuths, auth)
		s.checkTurnJournal(replay.TurnPublishKind(s.runID, req.TurnID), body, req.TurnID, "")
		s.eventOrder = append(s.eventOrder, "publish")
		if s.requirePublishBeforeTerminal && s.terminalSettled {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "turn_not_active", "retry": "never"})
			return
		}
		s.publishSeen = true
		if s.stalePublish {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "stale_room_seq", "retry": "after_refresh"})
			return
		}
		if s.publishReject {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "turn_not_active", "retry": "never"})
			return
		}
		if s.storedPublish == nil {
			s.publishCommits++
			ack := control.RoomMessageAck{Silent: false, Seq: 2, RoomSeq: 2}
			s.storedPublish = &ack
		}
		ack := *s.storedPublish
		if s.publishCalls <= s.dropPublishACKs {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"silent":`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"silent":   ack.Silent,
			"seq":      ack.Seq,
			"room_seq": ack.RoomSeq,
			"event":    nil,
			"wakeups":  []any{},
		})
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/room-held-drafts" {
		var req control.HeldDraftRequest
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.holdCalls++
		s.holdBodies = append(s.holdBodies, append([]byte(nil), body...))
		s.holdAuths = append(s.holdAuths, auth)
		s.eventOrder = append(s.eventOrder, "hold")
		forbidden := replay.TurnPublishKind(s.runID, req.TurnID)
		s.checkTurnJournal(replay.TurnHoldKind(s.runID, req.TurnID), body, req.TurnID, forbidden)
		replayed := false
		if s.storedHold == nil {
			s.holdCommits++
			s.storedHold = map[string]any{"seq": 2, "state": "reconciling"}
		} else {
			replayed = true
		}
		if s.holdCalls <= s.dropHoldACKs {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"seq":`))
			return
		}
		payload := map[string]any{"seq": s.storedHold["seq"], "state": s.storedHold["state"]}
		if replayed {
			payload["replayed"] = true
		}
		_ = json.NewEncoder(w).Encode(payload)
		return
	}

	if runID, transitionID, ok := testTerminalRequestPath(r); ok && runID == s.runID {
		var transition gen.TerminalTransition
		if err := json.Unmarshal(body, &transition); err != nil || transition.TransitionId != transitionID {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.terminalCalls++
		s.terminalBodies = append(s.terminalBodies, append([]byte(nil), body...))
		s.terminalStates = append(s.terminalStates, transition.State)
		s.eventOrder = append(s.eventOrder, "terminal")
		if s.requirePublishBeforeTerminal {
			if !s.publishSeen {
				s.violation("terminal settled before pending Publish")
			}
			s.terminalSettled = true
		}
		s.mu.Unlock()
		_ = serveTestTerminalReceipt(w, r, body)
		return
	}

	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/gdd/stage-requests/pending"):
		_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v2/gdd/intents/pending":
		_ = json.NewEncoder(w).Encode(map[string]any{"intents": []any{}})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/runs/"+s.runID+"/progress":
		var req control.RunProgressRequest
		_ = json.Unmarshal(body, &req)
		_ = json.NewEncoder(w).Encode(control.RunProgressReceipt{
			RunID:           s.runID,
			ObservedRoomSeq: req.ObservedRoomSeq,
			LeaseExpiresAt:  time.Now().UTC().Add(300 * time.Second).Format(time.RFC3339Nano),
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

type turnServerAudit struct {
	startCalls, startCommits     int
	publishCalls, publishCommits int
	holdCalls, holdCommits       int
	terminalCalls                int
	terminalStates               []string
	startBodies, publishBodies   [][]byte
	holdBodies                   [][]byte
	startAuths, publishAuths     []string
	holdAuths                    []string
	unexpected, violations       []string
	eventOrder                   []string
}

func (s *turnControlServer) audit() turnServerAudit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return turnServerAudit{
		startCalls: s.startCalls, startCommits: s.startCommits,
		publishCalls: s.publishCalls, publishCommits: s.publishCommits,
		holdCalls: s.holdCalls, holdCommits: s.holdCommits,
		terminalCalls: s.terminalCalls, terminalStates: append([]string(nil), s.terminalStates...),
		startBodies: cloneBytes(s.startBodies), publishBodies: cloneBytes(s.publishBodies),
		holdBodies: cloneBytes(s.holdBodies),
		startAuths: append([]string(nil), s.startAuths...), publishAuths: append([]string(nil), s.publishAuths...),
		holdAuths:  append([]string(nil), s.holdAuths...),
		unexpected: append([]string(nil), s.unexpected...), violations: append([]string(nil), s.violations...),
		eventOrder: append([]string(nil), s.eventOrder...),
	}
}

func cloneBytes(in [][]byte) [][]byte {
	out := make([][]byte, len(in))
	for i := range in {
		out[i] = append([]byte(nil), in[i]...)
	}
	return out
}

func newTurnReceiptServer(t *testing.T, stale bool) (*turnControlServer, *httptest.Server) {
	t.Helper()
	seedJSON, seedSHA, _ := turnTestSeed()
	server := &turnControlServer{
		runID:      "0193ad50-0000-7000-8000-000000000001",
		taskID:     "0193ad50-0000-7000-8000-000000000002",
		workroomID: "0193ad50-0000-7000-8000-000000000003",
		ctrlWT:     "0193ad50-0000-7000-8000-000000000004",
		seedJSON:   seedJSON,
		seedSHA:    seedSHA,
	}
	if stale {
		server.stalePublish = true
	}
	httpServer := httptest.NewServer(http.HandlerFunc(server.serveHTTP))
	t.Cleanup(httpServer.Close)
	return server, httpServer
}

func turnTestSeed() (string, string, map[string]any) {
	payload := map[string]any{
		"redaction_version":        0,
		"seed_room_seq":            1,
		"seeded_target_session_id": "sess-turn-receipt",
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return string(raw), hex.EncodeToString(sum[:]), payload
}

func newTurnTestAdmitted(runID, roomID, taskID, ctrlWT, localWT, claimID, runToken, seedJSON, seedSHA string) *control.AdmittedRun {
	return &control.AdmittedRun{
		RunID:              runID,
		WorkroomID:         roomID,
		TaskID:             taskID,
		WorktreeID:         ctrlWT,
		LocalWorktreeID:    localWT,
		TargetAgentProfile: "codex",
		AccessMode:         "writer",
		Generation:         1,
		ClaimID:            claimID,
		RuntimeEpoch:       0,
		OwnerSessionID:     "sess-turn-" + runID,
		LaunchID:           "launch-" + runID,
		ReceiptID:          "rcpt-" + runID,
		RunToken:           runToken,
		SeedRoomSeq:        1,
		SeedSHA256:         seedSHA,
		RedactionVersion:   0,
		SeedPayload:        map[string]any{"redaction_version": 0, "seed_room_seq": 1, "seeded_target_session_id": "sess-turn-receipt"},
		CanonicalSeedJSON:  seedJSON,
	}
}

func prepareTurnRuntime(t *testing.T, controlServer *turnControlServer, server *httptest.Server, instToken string) (*daemonRuntime, *control.AdmittedRun, string, string) {
	t.Helper()
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	id, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	controlServer.mu.Lock()
	controlServer.localWT = id.WorktreeID
	controlServer.mu.Unlock()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := writeTestCodexWrapper(t, exe)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

	rt := newTestRuntime(t, server, instToken)
	seedJSON, seedSHA, _ := turnTestSeed()
	admitted := newTurnTestAdmitted(
		"0193ad50-0000-7000-8000-000000000001",
		"0193ad50-0000-7000-8000-000000000003",
		"0193ad50-0000-7000-8000-000000000002",
		"0193ad50-0000-7000-8000-000000000004",
		id.WorktreeID,
		"0193ad50-0000-7000-8000-000000000005",
		"sym_run_turn_0049a_token_1234567890",
		seedJSON,
		seedSHA,
	)
	return rt, admitted, repo, wrapper
}

func TestExecuteAdmittedTurnJournalsAndReplaysTurnReceiptsAcrossDroppedACKs(t *testing.T) {
	cases := []struct {
		name   string
		stale  bool
		config func(*turnControlServer)
		check  func(t *testing.T, a turnServerAudit, admitted *control.AdmittedRun, out map[string]any)
	}{
		{
			name:   "start_ack_loss",
			config: func(s *turnControlServer) { s.dropStartACKs = 1 },
			check: func(t *testing.T, a turnServerAudit, admitted *control.AdmittedRun, out map[string]any) {
				if a.startCalls != 2 || a.startCommits != 1 {
					t.Fatalf("start calls/commits = %d/%d, want 2/1", a.startCalls, a.startCommits)
				}
				if !bytes.Equal(a.startBodies[0], a.startBodies[1]) {
					t.Fatalf("start replay body changed:\n first=%s\n replay=%s", a.startBodies[0], a.startBodies[1])
				}
				if a.startAuths[0] != "Bearer "+admitted.RunToken || a.startAuths[1] != "Bearer "+testInstanceIDToken() {
					t.Fatalf("start auths = %v, want run token then instance token", a.startAuths)
				}
				if out["turn_id"] == "" {
					t.Fatalf("turn output missing turn_id: %v", out)
				}
			},
		},
		{
			name:   "publish_ack_loss",
			config: func(s *turnControlServer) { s.dropPublishACKs = 1 },
			check: func(t *testing.T, a turnServerAudit, admitted *control.AdmittedRun, out map[string]any) {
				if a.publishCalls != 2 || a.publishCommits != 1 {
					t.Fatalf("publish calls/commits = %d/%d, want 2/1", a.publishCalls, a.publishCommits)
				}
				if !bytes.Equal(a.publishBodies[0], a.publishBodies[1]) {
					t.Fatalf("publish replay body changed:\n first=%s\n replay=%s", a.publishBodies[0], a.publishBodies[1])
				}
				if a.publishAuths[0] != "Bearer "+admitted.RunToken || a.publishAuths[1] != "Bearer "+testInstanceIDToken() {
					t.Fatalf("publish auths = %v, want run token then instance token", a.publishAuths)
				}
				if out["seq"] != float64(2) || out["room_seq"] != float64(2) {
					t.Fatalf("publish output seq/room_seq = %v/%v, want 2/2", out["seq"], out["room_seq"])
				}
			},
		},
		{
			name:   "hold_ack_loss",
			stale:  true,
			config: func(s *turnControlServer) { s.dropHoldACKs = 1 },
			check: func(t *testing.T, a turnServerAudit, admitted *control.AdmittedRun, out map[string]any) {
				if a.publishCalls != 1 || a.publishCommits != 0 {
					t.Fatalf("stale publish calls/commits = %d/%d, want 1/0", a.publishCalls, a.publishCommits)
				}
				if a.holdCalls != 2 || a.holdCommits != 1 {
					t.Fatalf("hold calls/commits = %d/%d, want 2/1", a.holdCalls, a.holdCommits)
				}
				if !bytes.Equal(a.holdBodies[0], a.holdBodies[1]) {
					t.Fatalf("hold replay body changed:\n first=%s\n replay=%s", a.holdBodies[0], a.holdBodies[1])
				}
				if a.holdAuths[0] != "Bearer "+admitted.RunToken || a.holdAuths[1] != "Bearer "+testInstanceIDToken() {
					t.Fatalf("hold auths = %v, want run token then instance token", a.holdAuths)
				}
				if out["held"] != true {
					t.Fatalf("turn output held = %v, want true", out["held"])
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			server, httpServer := newTurnReceiptServer(t, tc.stale)
			tc.config(server)
			rt, admitted, repo, wrapper := prepareTurnRuntime(t, server, httpServer, testInstanceIDToken())
			server.mu.Lock()
			server.store = rt.store
			server.mu.Unlock()
			_ = saveTerminalTestEnrollment(t, ctx, rt.store, httpServer.URL, testInstanceIDToken())

			sink := newWorkroomTimelineSink(io.Discard)
			var stdout bytes.Buffer
			outcome, err := executeAdmittedTurn(ctx, rt, admitted, repo, "", "", "launch-turn-receipt", []string{wrapper}, sink, nil, &stdout)
			if err != nil {
				t.Fatalf("executeAdmittedTurn: %v", err)
			}
			if strings.TrimSpace(stdout.String()) == "" {
				t.Fatal("executeAdmittedTurn wrote no JSON output")
			}
			var out map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
				t.Fatalf("decode stdout: %v (%s)", err, stdout.String())
			}
			if outcome.TurnID != out["turn_id"] || outcome.ProcessExitErr != nil || outcome.ObservedSessionID == "" {
				t.Fatalf("child outcome = %+v, stdout turn_id=%v", outcome, out["turn_id"])
			}

			audit := server.audit()
			if len(audit.unexpected) != 0 {
				t.Fatalf("unexpected control requests: %v", audit.unexpected)
			}
			if len(audit.violations) != 0 {
				t.Fatalf("journal ordering violations: %v", audit.violations)
			}
			if audit.terminalCalls != 1 || len(audit.terminalStates) != 1 || audit.terminalStates[0] != "succeeded" {
				t.Fatalf("terminal calls/states = %d/%v, want one succeeded", audit.terminalCalls, audit.terminalStates)
			}
			tc.check(t, audit, admitted, out)

			pending, err := rt.store.PendingOutbox(ctx, 20)
			if err != nil || len(pending) != 0 {
				t.Fatalf("outbox after settled turn = %d items, err=%v", len(pending), err)
			}
		})
	}
}

func testInstanceIDToken() string {
	return "sym_inst_turn_0049a_token_1234567890"
}

func TestTurnOutboxReplayRecoversCrashBoundariesAndRetiresClosedStart(t *testing.T) {
	ctx := context.Background()
	runID := "0193ad50-0000-7000-8000-000000000001"
	workroomID := "0193ad50-0000-7000-8000-000000000003"
	claimID := "0193ad50-0000-7000-8000-000000000005"
	runToken := "sym_run_turn_0049a_crash_token_1234567890"
	instToken := testInstanceIDToken()

	t.Run("committed_start_publish_hold_without_ack", func(t *testing.T) {
		server, httpServer := newTurnReceiptServer(t, false)
		server.dropStartACKs = 2
		server.dropPublishACKs = 2
		server.dropHoldACKs = 2
		rt := newTestRuntime(t, httpServer, instToken)
		server.mu.Lock()
		server.store = rt.store
		server.mu.Unlock()
		secretStore := saveTerminalTestEnrollment(t, ctx, rt.store, httpServer.URL, instToken)
		admitted := &control.AdmittedRun{RunID: server.runID, WorkroomID: server.workroomID, RunToken: runToken}

		startReq := control.StartTurnRequest{
			TurnID:           "turn-crash-start",
			SteerMode:        "unsupported",
			SeedRoomSeq:      new(int64(1)),
			RedactionVersion: new(int64(0)),
			RuntimeEpoch:     0,
			ClaimID:          claimID,
			Generation:       1,
		}
		rawStart, _ := json.Marshal(startReq)
		startPayload, err := rt.scrubStructured(rawStart)
		if err != nil {
			t.Fatalf("scrub start: %v", err)
		}
		if _, err := submitTurnStart(ctx, rt, admitted, startReq.TurnID, startPayload); err == nil {
			t.Fatal("dropped Start ACKs should leave the outbox pending and return an error")
		}

		pubReq := control.RoomMessageRequest{
			WorkroomID:   workroomID,
			TurnID:       "turn-crash-publish",
			Body:         "A committed publish",
			ClaimID:      claimID,
			Generation:   1,
			RuntimeEpoch: 0,
		}
		rawPub, _ := json.Marshal(pubReq)
		pubPayload, err := rt.scrubStructured(rawPub)
		if err != nil {
			t.Fatalf("scrub publish: %v", err)
		}
		if _, err := submitTurnPublish(ctx, rt, admitted, pubReq.TurnID, pubPayload); err == nil {
			t.Fatal("dropped Publish ACKs should leave the outbox pending and return an error")
		}

		holdReq := control.HeldDraftRequest{
			WorkroomID:   workroomID,
			TurnID:       "turn-crash-hold",
			Body:         "A committed held draft",
			ClaimID:      claimID,
			Generation:   1,
			RuntimeEpoch: 0,
		}
		rawHold, _ := json.Marshal(holdReq)
		holdPayload, err := rt.scrubStructured(rawHold)
		if err != nil {
			t.Fatalf("scrub hold: %v", err)
		}
		if err := submitTurnHold(ctx, rt, admitted, holdReq.TurnID, holdPayload); err == nil {
			t.Fatal("dropped Hold ACKs should leave the outbox pending and return an error")
		}

		pending, err := rt.store.PendingOutbox(ctx, 20)
		if err != nil || len(pending) != 3 {
			t.Fatalf("pending outbox before crash = %d, err=%v; want 3", len(pending), err)
		}
		statePath := rt.store.Path()
		if err := rt.store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		reopened, err := state.Open(statePath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer reopened.Close()
		server.useStore(reopened)

		client, err := control.New(httpServer.URL)
		if err != nil {
			t.Fatalf("control client: %v", err)
		}
		runner := &replay.Runner{Store: reopened, Secrets: secretStore, Client: client}
		result, err := runner.Run(ctx)
		if err != nil {
			t.Fatalf("replay.Runner: %v", err)
		}
		if result.Acknowledged != 3 || result.Pending != 0 {
			t.Fatalf("replay result = %+v, want acknowledged=3 pending=0", result)
		}
		second, err := (&replay.Runner{Store: reopened, Secrets: secretStore, Client: client}).Run(ctx)
		if err != nil || second.Acknowledged != 0 || second.Pending != 0 {
			t.Fatalf("second replay result = %+v err=%v, want no sends", second, err)
		}

		audit := server.audit()
		if len(audit.unexpected) != 0 || len(audit.violations) != 0 {
			t.Fatalf("unexpected=%v violations=%v", audit.unexpected, audit.violations)
		}
		if audit.startCalls != 3 || audit.startCommits != 1 ||
			audit.publishCalls != 3 || audit.publishCommits != 1 ||
			audit.holdCalls != 3 || audit.holdCommits != 1 {
			t.Fatalf("calls/commits start=%d/%d publish=%d/%d hold=%d/%d, want 3/1 each",
				audit.startCalls, audit.startCommits, audit.publishCalls, audit.publishCommits, audit.holdCalls, audit.holdCommits)
		}
		for _, bodies := range [][][]byte{audit.startBodies, audit.publishBodies, audit.holdBodies} {
			for i := 1; i < len(bodies); i++ {
				if !bytes.Equal(bodies[0], bodies[i]) {
					t.Fatalf("replay changed body bytes:\n first=%s\n replay=%s", bodies[0], bodies[i])
				}
			}
		}
		if audit.startAuths[0] != "Bearer "+runToken || audit.startAuths[1] != "Bearer "+instToken ||
			audit.publishAuths[0] != "Bearer "+runToken || audit.publishAuths[1] != "Bearer "+instToken ||
			audit.holdAuths[0] != "Bearer "+runToken || audit.holdAuths[1] != "Bearer "+instToken {
			t.Fatalf("initial/retry auths start=%v publish=%v hold=%v, want run token then instance token",
				audit.startAuths, audit.publishAuths, audit.holdAuths)
		}
		if audit.startAuths[2] != "Bearer "+instToken || audit.publishAuths[2] != "Bearer "+instToken || audit.holdAuths[2] != "Bearer "+instToken {
			t.Fatalf("recovery auths start=%v publish=%v hold=%v, want instance token",
				audit.startAuths, audit.publishAuths, audit.holdAuths)
		}
	})

	t.Run("crash_before_first_send", func(t *testing.T) {
		server, httpServer := newTurnReceiptServer(t, false)
		rt := newTestRuntime(t, httpServer, instToken)
		server.mu.Lock()
		server.store = rt.store
		server.mu.Unlock()
		secretStore := saveTerminalTestEnrollment(t, ctx, rt.store, httpServer.URL, instToken)

		startReq := control.StartTurnRequest{
			TurnID:           "turn-pre-send",
			SteerMode:        "unsupported",
			RedactionVersion: new(int64(0)),
			RuntimeEpoch:     0,
			ClaimID:          claimID,
			Generation:       1,
		}
		raw, _ := json.Marshal(startReq)
		payload, err := rt.scrubStructured(raw)
		if err != nil {
			t.Fatalf("scrub start: %v", err)
		}
		if err := rt.journalPreScrubbedOutbox(ctx, "turn_start:"+runID+":"+startReq.TurnID, replay.TurnStartKind(runID, startReq.TurnID), payload); err != nil {
			t.Fatalf("journal pre-send row: %v", err)
		}
		if audit := server.audit(); audit.startCalls != 0 {
			t.Fatalf("pre-send journal issued HTTP calls: %d", audit.startCalls)
		}
		statePath := rt.store.Path()
		if err := rt.store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		reopened, err := state.Open(statePath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer reopened.Close()
		server.useStore(reopened)
		client, err := control.New(httpServer.URL)
		if err != nil {
			t.Fatalf("control client: %v", err)
		}
		runner := &replay.Runner{Store: reopened, Secrets: secretStore, Client: client}
		result, err := runner.Run(ctx)
		if err != nil {
			t.Fatalf("replay.Runner: %v", err)
		}
		if result.Acknowledged != 1 || result.Pending != 0 {
			t.Fatalf("replay result = %+v, want acknowledged=1 pending=0", result)
		}
		audit := server.audit()
		if audit.startCalls != 1 || audit.startCommits != 1 {
			t.Fatalf("start calls/commits = %d/%d, want 1/1", audit.startCalls, audit.startCommits)
		}
		if len(audit.startBodies) != 1 || !bytes.Equal(audit.startBodies[0], payload) {
			t.Fatalf("replayed body differs from journal:\n stored=%s\n sent=%v", payload, audit.startBodies)
		}
		if len(audit.violations) != 0 {
			t.Fatalf("journal violations: %v", audit.violations)
		}
	})

	t.Run("missing_journal_sends_nothing", func(t *testing.T) {
		server, httpServer := newTurnReceiptServer(t, false)
		rt := newTestRuntime(t, httpServer, instToken)
		secretStore := saveTerminalTestEnrollment(t, ctx, rt.store, httpServer.URL, instToken)
		statePath := rt.store.Path()
		if err := rt.store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		reopened, err := state.Open(statePath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer reopened.Close()
		server.useStore(reopened)
		client, err := control.New(httpServer.URL)
		if err != nil {
			t.Fatalf("control client: %v", err)
		}
		runner := &replay.Runner{Store: reopened, Secrets: secretStore, Client: client}
		result, err := runner.Run(ctx)
		if err != nil || result.Acknowledged != 0 || result.Pending != 0 {
			t.Fatalf("replay result = %+v err=%v, want empty", result, err)
		}
		audit := server.audit()
		if audit.startCalls+audit.publishCalls+audit.holdCalls != 0 {
			t.Fatalf("missing journal still issued calls: %+v", audit)
		}
	})

	t.Run("missing_stored_result_keeps_publish_pending", func(t *testing.T) {
		server, httpServer := newTurnReceiptServer(t, false)
		server.publishReject = true
		rt := newTestRuntime(t, httpServer, instToken)
		server.mu.Lock()
		server.store = rt.store
		server.mu.Unlock()
		secretStore := saveTerminalTestEnrollment(t, ctx, rt.store, httpServer.URL, instToken)
		req := control.RoomMessageRequest{
			WorkroomID: workroomID, TurnID: "turn-missing-result", Body: "stored result is gone",
			ClaimID: claimID, Generation: 1, RuntimeEpoch: 0,
		}
		raw, _ := json.Marshal(req)
		payload, err := rt.scrubStructured(raw)
		if err != nil {
			t.Fatalf("scrub publish: %v", err)
		}
		if err := rt.journalPreScrubbedOutbox(ctx, "turn_publish:"+runID+":"+req.TurnID, replay.TurnPublishKind(runID, req.TurnID), payload); err != nil {
			t.Fatalf("journal publish row: %v", err)
		}
		statePath := rt.store.Path()
		if err := rt.store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		reopened, err := state.Open(statePath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer reopened.Close()
		server.useStore(reopened)
		client, err := control.New(httpServer.URL)
		if err != nil {
			t.Fatalf("control client: %v", err)
		}
		runner := &replay.Runner{Store: reopened, Secrets: secretStore, Client: client}
		result, err := runner.Run(ctx)
		if err == nil || !strings.Contains(err.Error(), "turn_not_active") {
			t.Fatalf("replay error = %v, want turn_not_active", err)
		}
		if result.Acknowledged != 0 || result.Pending != 1 || result.Deferred != 1 {
			t.Fatalf("replay result = %+v, want acknowledged=0 pending=1 deferred=1", result)
		}
		pending, pendingErr := reopened.PendingOutbox(ctx, 10)
		if pendingErr != nil || len(pending) != 1 {
			t.Fatalf("pending outbox = %d, err=%v; want refused row retained", len(pending), pendingErr)
		}
		audit := server.audit()
		if audit.publishCalls != 1 || len(audit.violations) != 0 {
			t.Fatalf("publish calls=%d violations=%v", audit.publishCalls, audit.violations)
		}
	})

	t.Run("closed_start_row_retires_without_blocking", func(t *testing.T) {
		server, httpServer := newTurnReceiptServer(t, false)
		server.startClosed = true
		rt := newTestRuntime(t, httpServer, instToken)
		server.mu.Lock()
		server.store = rt.store
		server.mu.Unlock()
		secretStore := saveTerminalTestEnrollment(t, ctx, rt.store, httpServer.URL, instToken)
		startReq := control.StartTurnRequest{
			TurnID: "turn-already-closed", SteerMode: "unsupported", RedactionVersion: new(int64(0)),
			RuntimeEpoch: 0, ClaimID: claimID, Generation: 1,
		}
		raw, _ := json.Marshal(startReq)
		payload, err := rt.scrubStructured(raw)
		if err != nil {
			t.Fatalf("scrub start: %v", err)
		}
		if err := rt.journalPreScrubbedOutbox(ctx, "turn_start:"+runID+":"+startReq.TurnID, replay.TurnStartKind(runID, startReq.TurnID), payload); err != nil {
			t.Fatalf("journal start row: %v", err)
		}
		holdReq := control.HeldDraftRequest{
			WorkroomID: workroomID, TurnID: "turn-after-closed", Body: "later row must still drain",
			ClaimID: claimID, Generation: 1, RuntimeEpoch: 0,
		}
		rawHold, _ := json.Marshal(holdReq)
		holdPayload, err := rt.scrubStructured(rawHold)
		if err != nil {
			t.Fatalf("scrub later hold: %v", err)
		}
		if err := rt.journalPreScrubbedOutbox(ctx, "turn_hold:"+runID+":"+holdReq.TurnID, replay.TurnHoldKind(runID, holdReq.TurnID), holdPayload); err != nil {
			t.Fatalf("journal later hold row: %v", err)
		}
		statePath := rt.store.Path()
		if err := rt.store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		reopened, err := state.Open(statePath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer reopened.Close()
		server.useStore(reopened)
		client, err := control.New(httpServer.URL)
		if err != nil {
			t.Fatalf("control client: %v", err)
		}
		runner := &replay.Runner{Store: reopened, Secrets: secretStore, Client: client}
		result, err := runner.Run(ctx)
		if err != nil || result.Acknowledged != 2 || result.Pending != 0 {
			t.Fatalf("replay result = %+v err=%v, want acknowledged=2 pending=0", result, err)
		}
		audit := server.audit()
		if audit.startCalls != 1 || audit.startCommits != 0 {
			t.Fatalf("start calls/commits = %d/%d, want 1/0", audit.startCalls, audit.startCommits)
		}
		if audit.holdCalls != 1 || audit.holdCommits != 1 {
			t.Fatalf("later hold calls/commits = %d/%d, want 1/1", audit.holdCalls, audit.holdCommits)
		}
		if len(audit.holdBodies) != 1 || !bytes.Equal(audit.holdBodies[0], holdPayload) {
			t.Fatalf("later hold body differs from journal:\n stored=%s\n sent=%v", holdPayload, audit.holdBodies)
		}
	})
}
