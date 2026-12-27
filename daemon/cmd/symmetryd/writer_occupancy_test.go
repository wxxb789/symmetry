package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

const (
	occupancyRoom = "0193ad20-0000-7000-8000-000000000761"
	occupancyReq  = "0193ad20-0000-7000-8000-000000000762"
	occupancyRun  = "0193ad20-0000-7000-8000-000000000763"
	occupancyTask = "0193ad20-0000-7000-8000-000000000764"
	occupancyWT   = "0193ad20-0000-7000-8000-000000000765"
	occupancyInst = "sym_inst_writer_admission_2_2_test"
)

func registerTestWriter(t *testing.T, ctx context.Context, store *state.Store, repo string) worktreeid.Identity {
	t.Helper()
	identity, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterWorktree(ctx, state.Worktree{
		WorktreeID: identity.WorktreeID, Toplevel: identity.Toplevel, GitDir: identity.GitDir,
		ToplevelFSID: identity.ToplevelFSID, GitDirFSID: identity.GitDirFSID,
		GitCommonDirFSID: identity.CommonDirFSID, DisplayPath: "not/the/physical/worktree",
	}); err != nil {
		t.Fatal(err)
	}
	return identity
}

// Tests focused on execution rather than HTTP Admit start with the same durable
// state the successful admission adapter would have committed.
func prepareAdmittedWriter(t *testing.T, rt *daemonRuntime, admitted *control.AdmittedRun, repo string) {
	t.Helper()
	if admitted.AccessMode != "writer" {
		return
	}
	ctx := context.Background()
	id := registerTestWriter(t, ctx, rt.store, repo)
	if id.WorktreeID != admitted.LocalWorktreeID {
		t.Fatalf("test writer maps to %s, not receipt %s", id.WorktreeID, admitted.LocalWorktreeID)
	}
	req := control.AdmitRequest{ClaimID: admitted.ClaimID, LocalWorktreeID: id.WorktreeID, RequestID: admitted.ExecutionRequestID}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	a, err := rt.store.ReserveAdmission(ctx, state.AdmissionJournal{
		ClaimID: admitted.ClaimID, WorktreeID: id.WorktreeID, WorkroomID: admitted.WorkroomID,
		Selection: admitted.ClaimID, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.store.BindAdmission(ctx, a, admitted.RunID, true, nil); err != nil {
		t.Fatal(err)
	}
}

func occupancyReadBody(t *testing.T, w http.ResponseWriter, r *http.Request, schema string) ([]byte, bool) {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err == nil {
		validator, vErr := contracts.Shared()
		if vErr != nil {
			err = vErr
		} else {
			_, err = contracts.Decode(validator, schema, body)
		}
	}
	if err != nil || r.Header.Get("X-Symmetry-Protocol-Version") != "2.2.0" {
		t.Errorf("%s request (%s): schema error=%v body=%s", r.URL.Path, r.Header.Get("X-Symmetry-Protocol-Version"), err, body)
		w.WriteHeader(http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

func occupancyAdmission(req control.AdmitRequest, token string) control.AdmittedRun {
	const seed = `{"redaction_version":0,"seed_room_seq":0}`
	return control.AdmittedRun{
		RunID: occupancyRun, ExecutionRequestID: occupancyReq, WorkroomID: occupancyRoom,
		TaskID: occupancyTask, WorktreeID: occupancyWT, LocalWorktreeID: req.LocalWorktreeID,
		TargetAgentProfile: "codex", AccessMode: "writer", Kind: "chat_turn", ClaimID: req.ClaimID,
		RunToken: token, LeaseExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
		SeedSHA256: sha256Hex([]byte(seed)), CanonicalSeedJSON: seed, SeedPayload: map[string]any{},
	}
}

func occupancyStopAck(worktreeID string) map[string]any {
	return map[string]any{
		"schema_version": "symmetry.v2.worktree_ack", "instance_id": testInstanceID,
		"worktree_id": occupancyWT, "local_worktree_id": worktreeID,
		"owner_run_id": nil, "state": "unclaimed", "lock_version": 2, "outcome": "released",
	}
}

func assertAdmissionReserved(t *testing.T, store *state.Store, worktreeID string, body []byte, req control.AdmitRequest) {
	t.Helper()
	parsed, err := uuid.Parse(req.ClaimID)
	if err != nil || parsed.Version() != 7 || req.LocalWorktreeID != worktreeID {
		t.Errorf("wrong Admit claim/worktree: %+v", req)
	}
	journal, found, err := store.PendingAdmission(context.Background(), req.ClaimID)
	if err != nil || !found || !bytes.Equal(body, journal.Body) {
		t.Errorf("exact Admit body not persisted before Control call: found=%v err=%v", found, err)
	}
	lock, found, err := store.WorktreeLockFor(context.Background(), worktreeID)
	if err != nil || !found || lock.ClaimID != req.ClaimID || lock.OwnerRunID != "" {
		t.Errorf("Admit preceded reservation: lock=%+v found=%v err=%v", lock, found, err)
	}
}

func TestWriterOccupancyReserveBeforeAdmitAndReplayAfterRestart(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var rt *daemonRuntime
	var worktreeID string
	var calls int
	var first []byte
	var claimed control.AdmitRequest
	var refuse bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := occupancyReadBody(t, w, r, "workroom-admit-request")
		if !ok {
			return
		}
		calls++
		var req control.AdmitRequest
		_ = json.Unmarshal(body, &req)
		assertAdmissionReserved(t, rt.store, worktreeID, body, req)
		w.Header().Set("content-type", "application/json")
		if refuse {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"binding_mismatch"}`)
			return
		}
		if first == nil {
			first, claimed = body, req
			// Commit the request but drop the response before the daemon can bind.
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"run_id":`)
			return
		}
		if !bytes.Equal(body, first) || req != claimed {
			t.Errorf("admission replay changed body: %s != %s", body, first)
		}
		_ = json.NewEncoder(w).Encode(occupancyAdmission(req, "sym_run_rotated_after_restart"))
	}))
	t.Cleanup(srv.Close)
	rt = newTestRuntime(t, srv, occupancyInst)
	rt.client.SetScrubber(func([]byte) ([]byte, error) { return nil, errors.New("refuse rescrubbing an already journaled Admit") })
	worktreeID = registerTestWriter(t, ctx, rt.store, repo).WorktreeID
	req := control.AdmitRequest{RequestID: occupancyReq, LocalWorktreeID: worktreeID}
	if _, _, err := admitWorkroom(ctx, rt, occupancyRoom, req); err == nil {
		t.Fatal("lost Admit acknowledgement unexpectedly succeeded")
	}
	busyReq := req
	busyReq.TargetAgentProfile = "other"
	if _, _, err := admitWorkroom(ctx, rt, occupancyRoom, busyReq); !errors.Is(err, agentswitch.ErrWorktreeBusy) || calls != 1 {
		t.Fatalf("busy physical worktree called Control: calls=%d err=%v", calls, err)
	}
	pending, err := rt.store.PendingAdmissions(ctx)
	if err != nil || len(pending) != 1 || pending[0].ClaimID != claimed.ClaimID {
		t.Fatalf("busy selection left a second journal: %+v, %v", pending, err)
	}
	path := rt.store.Path()
	if err := rt.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rt.store = reopened
	t.Cleanup(func() { _ = rt.store.Close() })
	admitted, guard, err := admitWorkroom(ctx, rt, occupancyRoom, req)
	if err != nil {
		t.Fatal(err)
	}
	defer guard()
	lock, found, err := rt.store.WorktreeLockFor(ctx, worktreeID)
	if err != nil || !found || lock.ClaimID != claimed.ClaimID || lock.OwnerRunID != occupancyRun ||
		admitted.RunID != occupancyRun || admitted.RunToken != "sym_run_rotated_after_restart" || calls != 2 {
		t.Fatalf("restart replay duplicated or failed to bind: run=%+v lock=%+v calls=%d err=%v", admitted, lock, calls, err)
	}
	otherRepo := initWorkroomTestRepo(t)
	secondID := registerTestWriter(t, ctx, rt.store, otherRepo).WorktreeID
	worktreeID, refuse = secondID, true
	_, _, err = admitWorkroom(ctx, rt, occupancyRoom, control.AdmitRequest{LocalWorktreeID: secondID})
	var apiErr *control.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "binding_mismatch" {
		t.Fatalf("definitive refusal: %v", err)
	}
	if _, found, err := rt.store.WorktreeLockFor(ctx, secondID); err != nil || found {
		t.Fatalf("definitively refused claim still occupying worktree: found=%v err=%v", found, err)
	}
	beforeMalformed := calls
	badReq := control.AdmitRequest{RequestID: strings.Repeat("x", 129), LocalWorktreeID: secondID}
	if _, _, err := admitWorkroom(ctx, rt, occupancyRoom, badReq); !control.IsRequestValidationFailure(err) || calls != beforeMalformed {
		t.Fatalf("malformed local request was not rejected before sending: calls=%d err=%v", calls, err)
	}
	if _, found, err := rt.store.WorktreeLockFor(ctx, secondID); err != nil || found {
		t.Fatalf("malformed local request stranded a reservation: found=%v err=%v", found, err)
	}
	stillHeld, found, err := rt.store.WorktreeLockFor(ctx, req.LocalWorktreeID)
	if err != nil || !found || stillHeld.ClaimID != lock.ClaimID || stillHeld.OwnerRunID != lock.OwnerRunID {
		t.Fatalf("refusal affected another Run's lock: found=%v lock=%+v err=%v", found, stillHeld, err)
	}
}

func TestWriterOccupancySwitchTargetAdmissionReservesBeforeAdmit(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var rt *daemonRuntime
	var worktreeID string
	var calls int
	var claimed control.AdmitRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := occupancyReadBody(t, w, r, "workroom-admit-request")
		if !ok {
			return
		}
		calls++
		var req control.AdmitRequest
		_ = json.Unmarshal(body, &req)
		if req.RequestID != occupancyReq || req.TargetAgentProfile != "codex" || req.LocalWorktreeID != worktreeID {
			t.Errorf("switch-target admit request lost its identity: %+v", req)
		}
		assertAdmissionReserved(t, rt.store, worktreeID, body, req)
		claimed = req
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(occupancyAdmission(req, "sym_run_switch_target_token"))
	}))
	t.Cleanup(srv.Close)
	rt = newTestRuntime(t, srv, occupancyInst)
	worktreeID = registerTestWriter(t, ctx, rt.store, repo).WorktreeID

	admitted, releaseAdmission, err := admitSwitchTargetWriter(ctx, rt, occupancyRoom, occupancyReq, "codex", worktreeID)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAdmission()
	if calls != 1 || admitted.RunID != occupancyRun || admitted.ClaimID != claimed.ClaimID || admitted.LocalWorktreeID != worktreeID {
		t.Fatalf("switch-target admission = %+v calls=%d claim=%+v", admitted, calls, claimed)
	}
	lock, found, err := rt.store.WorktreeLockFor(ctx, worktreeID)
	if err != nil || !found || lock.ClaimID != claimed.ClaimID || lock.OwnerRunID != occupancyRun || lock.LaunchState != "reserved" {
		t.Fatalf("switch-target admission did not bind the prior reservation: lock=%+v found=%v err=%v", lock, found, err)
	}
}

func TestWriterOccupancyLostAdmitAckAfterExpirySettlesNoLaunch(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var rt *daemonRuntime
	var worktreeID string
	var calls, terminalCalls, noLaunchCalls int
	var first, noLaunch []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+occupancyRoom+"/admit":
			body, ok := occupancyReadBody(t, w, r, "workroom-admit-request")
			if !ok {
				return
			}
			calls++
			var req control.AdmitRequest
			_ = json.Unmarshal(body, &req)
			assertAdmissionReserved(t, rt.store, worktreeID, body, req)
			w.Header().Set("content-type", "application/json")
			if first == nil {
				first = body
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"run_id":`)
				return
			}
			if !bytes.Equal(body, first) {
				t.Errorf("expired admission replay changed body: %s != %s", body, first)
			}
			expired := occupancyAdmission(req, "")
			_ = json.NewEncoder(w).Encode(expired)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/runs/"+occupancyRun+"/terminal/"):
			terminalCalls++
			if _, ok := occupancyReadBody(t, w, r, "terminal-transition"); !ok {
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+occupancyInst {
				t.Errorf("recovery End did not use the instance token: %q", r.Header.Get("Authorization"))
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"terminal_already_settled","retry":"never"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/no-launch-stop"):
			noLaunchCalls++
			body, ok := occupancyReadBody(t, w, r, "no-launch-stop")
			if !ok {
				return
			}
			var req gen.NoLaunchStop
			_ = json.Unmarshal(body, &req)
			if req.RunId != occupancyRun || req.LocalWorktreeId != worktreeID || r.Header.Get("Authorization") != "Bearer "+occupancyInst {
				t.Errorf("expired NoLaunchStop lost its identity: %+v", req)
			}
			noLaunch = body
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(occupancyStopAck(worktreeID))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	rt = newTestRuntime(t, srv, occupancyInst)
	worktreeID = registerTestWriter(t, ctx, rt.store, repo).WorktreeID

	if _, _, err := admitWorkroom(ctx, rt, occupancyRoom, control.AdmitRequest{RequestID: occupancyReq, LocalWorktreeID: worktreeID}); err == nil {
		t.Fatal("lost Admit acknowledgement unexpectedly succeeded")
	}
	path := rt.store.Path()
	if err := rt.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rt.store = reopened
	rt.store.SetOutboxScrubber(rt.scrubStructured)
	t.Cleanup(func() { _ = rt.store.Close() })

	settled, err := recoverWriterAdmissions(ctx, rt)
	if err != nil || settled != 1 || calls != 2 || terminalCalls != 1 || noLaunchCalls != 1 || len(noLaunch) == 0 {
		t.Fatalf("expired lost-ACK recovery: settled=%d calls=%d end=%d noLaunch=%d err=%v", settled, calls, terminalCalls, noLaunchCalls, err)
	}
	if _, found, err := rt.store.WorktreeLockFor(ctx, worktreeID); err != nil || found {
		t.Fatalf("expired NoLaunchStop ACK did not release local lock: found=%v err=%v", found, err)
	}
	if pending, err := rt.store.PendingAdmissions(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("expired admission still pending after NoLaunchStop: %+v %v", pending, err)
	}
}

func TestWriterOccupancyLiveExpiredReplaySettlesNoLaunchAndRefuses(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var rt *daemonRuntime
	var worktreeID string
	var calls, noLaunchCalls int
	var first []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/workrooms/"+occupancyRoom+"/admit":
			body, ok := occupancyReadBody(t, w, r, "workroom-admit-request")
			if !ok {
				return
			}
			calls++
			var req control.AdmitRequest
			_ = json.Unmarshal(body, &req)
			assertAdmissionReserved(t, rt.store, worktreeID, body, req)
			w.Header().Set("content-type", "application/json")
			if first == nil {
				first = body
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"run_id":`)
				return
			}
			if !bytes.Equal(body, first) {
				t.Errorf("live expired replay changed body: %s != %s", body, first)
			}
			_ = json.NewEncoder(w).Encode(occupancyAdmission(req, ""))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/runs/"+occupancyRun+"/terminal/"):
			if _, ok := occupancyReadBody(t, w, r, "terminal-transition"); !ok {
				return
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"terminal_already_settled","retry":"never"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/no-launch-stop"):
			noLaunchCalls++
			if _, ok := occupancyReadBody(t, w, r, "no-launch-stop"); !ok {
				return
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(occupancyStopAck(worktreeID))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	rt = newTestRuntime(t, srv, occupancyInst)
	worktreeID = registerTestWriter(t, ctx, rt.store, repo).WorktreeID
	req := control.AdmitRequest{RequestID: occupancyReq, LocalWorktreeID: worktreeID}

	if _, _, err := admitWorkroom(ctx, rt, occupancyRoom, req); err == nil {
		t.Fatal("lost Admit acknowledgement unexpectedly succeeded")
	}
	admitted, _, err := admitWorkroom(ctx, rt, occupancyRoom, req)
	if err == nil || admitted != nil || calls != 2 || noLaunchCalls != 1 {
		t.Fatalf("live expired replay must settle and refuse: admitted=%+v calls=%d noLaunch=%d err=%v", admitted, calls, noLaunchCalls, err)
	}
	if _, found, err := rt.store.WorktreeLockFor(ctx, worktreeID); err != nil || found {
		t.Fatalf("live expired NoLaunchStop did not release local lock: found=%v err=%v", found, err)
	}
	if pending, err := rt.store.PendingAdmissions(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("live expired admission still pending after NoLaunchStop: %+v %v", pending, err)
	}
}

func TestWriterOccupancyGDDUsesRegisteredWorktree(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	wrongDir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYMMETRY_GDD_OCCUPANCY_CHILD", "1")
	var rt *daemonRuntime
	var id worktreeid.Identity
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/admit"):
			body, ok := occupancyReadBody(t, w, r, "workroom-admit-request")
			if !ok {
				return
			}
			sent = append(sent, "admit")
			var req control.AdmitRequest
			_ = json.Unmarshal(body, &req)
			assertAdmissionReserved(t, rt.store, id.WorktreeID, body, req)
			admitted := occupancyAdmission(req, "sym_run_gdd_occupancy_test")
			admitted.Kind = "gdd_stage"
			_ = json.NewEncoder(w).Encode(admitted)
		case strings.Contains(r.URL.Path, "/terminal/"):
			sent = append(sent, "end")
			_, _ = occupancyReadBody(t, w, r, "terminal-transition")
			transition := strings.Split(r.URL.Path, "/terminal/")[1]
			_ = json.NewEncoder(w).Encode(control.TerminalReceipt{RunID: occupancyRun, TransitionID: transition, State: "failed", Outcome: "accepted"})
		case strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			sent = append(sent, "stop")
			_, _ = occupancyReadBody(t, w, r, "worktree-release")
			_ = json.NewEncoder(w).Encode(occupancyStopAck(id.WorktreeID))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	rt = newTestRuntime(t, srv, occupancyInst)
	id = registerTestWriter(t, ctx, rt.store, repo)
	bundle := "0193ad20-0000-7000-8000-000000000766"
	err = executeGddStageRequest(ctx, rt, automationDeps{stageWorkDir: wrongDir,
		implementCmd: []string{exe, "-test.run=^TestWriterOccupancyGDDChild$"},
	}, control.PendingGddStageRequest{WorkroomID: occupancyRoom, ExecutionRequestID: occupancyReq,
		TaskID: occupancyTask, Stage: "implement", AccessMode: "writer", LocalWorktreeID: &id.WorktreeID, BundleRevisionID: &bundle})
	if err == nil || (!strings.HasSuffix(err.Error(), "status 3") && !strings.HasSuffix(err.Error(), "code 3")) || strings.Join(sent, ",") != "admit,end,stop" {
		t.Fatalf("started GDD writer did not reach Stop: events=%v err=%v", sent, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "gdd-actual-workdir")); err != nil {
		t.Fatalf("writer did not run from registry's checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wrongDir, "gdd-actual-workdir")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("writer used non-authoritative workdir: %v", err)
	}
}

func TestWriterOccupancyGDDChild(t *testing.T) {
	if os.Getenv("SYMMETRY_GDD_OCCUPANCY_CHILD") != "1" {
		return
	}
	if err := os.WriteFile("gdd-actual-workdir", []byte("child"), 0o600); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(4)
	}
	os.Exit(3)
}
