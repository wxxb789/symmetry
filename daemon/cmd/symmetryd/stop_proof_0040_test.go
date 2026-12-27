package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

const occupancyClaim = "0193ad20-0000-7000-8000-000000000767"

func TestStopProofDiffFailureDoesNotSuppressStopAndOldAckPreservesSuccessor(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var worktreeID string
	var diffCalls, stopCalls int
	var firstStop []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/diff"):
			diffCalls++
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"control_unavailable"}`)
		case strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			stopCalls++
			body, ok := occupancyReadBody(t, w, r, "worktree-release")
			if !ok {
				return
			}
			var request gen.WorktreeRelease
			_ = json.Unmarshal(body, &request)
			if !request.StopProof.WaitStopped || request.StopProof.RunId != occupancyRun || request.StopProof.ClaimId != occupancyClaim || request.LocalWorktreeId != worktreeID {
				t.Errorf("wrong release proof: %+v", request)
			}
			if stopCalls == 1 {
				firstStop = body
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"error":"stop_proof_mismatch"}`)
				return
			}
			if !bytes.Equal(body, firstStop) {
				t.Errorf("Stop replay changed proof: got %s want %s", body, firstStop)
			}
			_ = json.NewEncoder(w).Encode(occupancyStopAck(worktreeID))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	rt := newTestRuntime(t, srv, occupancyInst)
	id := registerTestWriter(t, ctx, rt.store, repo)
	worktreeID = id.WorktreeID
	admitted := occupancyAdmission(control.AdmitRequest{ClaimID: occupancyClaim, LocalWorktreeID: worktreeID}, "sym_run_stop_proof")
	prepareAdmittedWriter(t, rt, &admitted, repo)
	if err := rt.store.SetWriterLaunch(ctx, worktreeID, occupancyRun, occupancyClaim, true); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	process, err := supervise.Run(ctx, supervise.Plan{Command: supervise.Command{Path: exe, Args: []string{"-test.run=^TestWriterOccupancyGDDChild$"}, Dir: repo}})
	if err != nil || !process.Proof.Proven {
		t.Fatalf("test child stop proof = %+v, %v", process.Proof, err)
	}
	_, evidenceErr, stopErr := releaseWriterWithProof(ctx, rt, process.Proof, id, &admitted)
	var protocolErr *control.APIError
	if evidenceErr == nil || !errors.As(stopErr, &protocolErr) || protocolErr.Code != "stop_proof_mismatch" || diffCalls != 1 || stopCalls != 1 {
		t.Fatalf("failed Diff suppressed Stop or 409 was accepted: diff=%v (%d), stop=%v (%d)", evidenceErr, diffCalls, stopErr, stopCalls)
	}
	lock, found, err := rt.store.WorktreeLockFor(ctx, worktreeID)
	if err != nil || !found || lock.LaunchState != state.LaunchStateStopped || lock.ClaimID != occupancyClaim {
		t.Fatalf("loss/refusal cleared writer lock: found=%v lock=%+v err=%v", found, lock, err)
	}
	if _, err := releaseWriter(ctx, rt, worktreeID, occupancyRun, testInstanceID); !errors.Is(err, state.ErrWorktreeReleaseNotProven) || stopCalls != 1 {
		t.Fatalf("wrong claim attempted to release a different proof: calls=%d err=%v", stopCalls, err)
	}
	old, err := releaseWriter(ctx, rt, worktreeID, occupancyRun, occupancyClaim)
	if err != nil || stopCalls != 2 {
		t.Fatalf("release ACK not applied: err=%v calls=%d", err, stopCalls)
	}
	successor := admitted
	successor.RunID, successor.ClaimID = testRunID, testInstanceID
	prepareAdmittedWriter(t, rt, &successor, repo)
	if err := rt.store.AcknowledgeWriterStop(ctx, *old); err != nil {
		t.Fatal(err)
	}
	lock, found, err = rt.store.WorktreeLockFor(ctx, worktreeID)
	if err != nil || !found || lock.ClaimID != successor.ClaimID || lock.OwnerRunID != successor.RunID {
		t.Fatalf("old Stop ACK released successor: found=%v lock=%+v err=%v", found, lock, err)
	}
}

func TestNoLaunchStopReplayUsesInstanceTokenAfterRestart(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var worktreeID string
	var stopCalls, terminalCalls int
	var runEnd, noLaunchBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/terminal/"):
			terminalCalls++
			body, ok := occupancyReadBody(t, w, r, "terminal-transition")
			if !ok {
				return
			}
			if terminalCalls == 1 {
				runEnd = body
			} else if !bytes.Equal(runEnd, body) || r.Header.Get("Authorization") != "Bearer "+occupancyInst {
				t.Errorf("recovery End requires exact bytes and the instance token: %s", body)
			}
			transition := prelaunchTransitionID(occupancyRun)
			if r.Header.Get("Idempotency-Key") != transition {
				t.Errorf("terminal transition is not the fenced prelaunch transition")
			}
			_ = json.NewEncoder(w).Encode(control.TerminalReceipt{RunID: occupancyRun, TransitionID: transition, State: "failed", Outcome: "accepted"})
		case strings.HasSuffix(r.URL.Path, "/worktree-claims/no-launch-stop"):
			stopCalls++
			body, ok := occupancyReadBody(t, w, r, "no-launch-stop")
			if !ok {
				return
			}
			var req gen.NoLaunchStop
			_ = json.Unmarshal(body, &req)
			if r.Header.Get("Authorization") != "Bearer "+occupancyInst || terminalCalls != stopCalls || req.RunId != occupancyRun || req.ClaimId != occupancyClaim || req.LocalWorktreeId != worktreeID {
				t.Errorf("invalid NoLaunchStop authorization or order: req=%+v ends=%d stops=%d", req, terminalCalls, stopCalls)
			}
			if stopCalls == 1 {
				noLaunchBody = body
				_, _ = io.WriteString(w, `{"schema_version":`)
				return
			}
			if !bytes.Equal(noLaunchBody, body) {
				t.Error("NoLaunchStop replay changed its journaled body")
			}
			_ = json.NewEncoder(w).Encode(occupancyStopAck(worktreeID))
		default:
			t.Errorf("unexpected request (including OS release): %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	rt := newTestRuntime(t, srv, occupancyInst)
	worktreeID = registerTestWriter(t, ctx, rt.store, repo).WorktreeID
	admitted := occupancyAdmission(control.AdmitRequest{ClaimID: occupancyClaim, LocalWorktreeID: worktreeID}, "sym_run_ephemeral_discarded_after_restart")
	prepareAdmittedWriter(t, rt, &admitted, repo)
	if err := failUnlaunchedRun(ctx, rt, &admitted); err == nil || stopCalls != 1 {
		t.Fatalf("lost NoLaunchStop ACK: calls=%d err=%v", stopCalls, err)
	}
	pending, found, err := rt.store.PendingAdmission(ctx, occupancyClaim)
	if err != nil || !found || !bytes.Equal(pending.NoLaunchBody, noLaunchBody) {
		t.Fatalf("missing exact pending NoLaunchStop: found=%v err=%v row=%+v", found, err, pending)
	}
	if osStop, err := rt.store.WorktreeReleaseFor(ctx, worktreeID, occupancyRun); err != nil || osStop != nil {
		t.Fatalf("NoLaunchStop recorded OS evidence: %+v %v", osStop, err)
	}
	lock, found, err := rt.store.WorktreeLockFor(ctx, worktreeID)
	if err != nil || !found || lock.ClaimID != occupancyClaim || lock.LaunchState != state.LaunchStateStopped {
		t.Fatalf("unacknowledged NoLaunchStop lost lock: %+v %v", lock, err)
	}
	path := rt.store.Path()
	if err := rt.store.Close(); err != nil {
		t.Fatal(err)
	}
	rt.store, err = state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rt.store.SetOutboxScrubber(rt.scrubStructured)
	t.Cleanup(func() { _ = rt.store.Close() })
	if settled, err := recoverWriterAdmissions(ctx, rt); err != nil || settled != 1 || stopCalls != 2 {
		t.Fatalf("NoLaunchStop replay: settled=%d stopCalls=%d err=%v", settled, stopCalls, err)
	}
	successor := admitted
	successor.RunID, successor.ClaimID = testRunID, testInstanceID
	prepareAdmittedWriter(t, rt, &successor, repo)
	if err := rt.store.AckNoLaunchStop(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if lock, found, err := rt.store.WorktreeLockFor(ctx, worktreeID); err != nil || !found || lock.ClaimID != successor.ClaimID {
		t.Fatalf("old NoLaunchStop ACK released successor: %+v %v", lock, err)
	}
	if err := rt.store.SetWriterLaunch(ctx, worktreeID, successor.RunID, successor.ClaimID, true); err != nil {
		t.Fatal(err)
	}
	if err := failUnlaunchedRun(ctx, rt, &successor); !errors.Is(err, state.ErrWorktreeLockOwner) || terminalCalls != 2 || stopCalls != 2 {
		t.Fatalf("started Run reached NoLaunchStop transition: ends=%d stops=%d err=%v", terminalCalls, stopCalls, err)
	}
}

func TestStopProofRejectsRetiredOrMissingFields(t *testing.T) {
	validator, err := contracts.Shared()
	if err != nil {
		t.Fatal(err)
	}
	valid := map[string]any{"run_id": occupancyRun, "claim_id": occupancyClaim, "os_mechanism": "linux_process_group", "wait_stopped": true}
	if err := validator.Validate("stop-proof", valid); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"run_id", "claim_id", "os_mechanism", "wait_stopped", "launch_id", "receipt_id", "owner_session_id", "generation", "runtime_epoch"} {
		t.Run(key, func(t *testing.T) {
			proof := make(map[string]any, len(valid))
			for name, value := range valid {
				proof[name] = value
			}
			if _, required := proof[key]; required {
				delete(proof, key)
			} else {
				proof[key] = "retired"
			}
			if err := validator.Validate("stop-proof", proof); err == nil {
				t.Fatalf("validator accepted invalid proof: %v", proof)
			}
		})
	}
}

func TestStopProofReleaseRefusalsKeepDistinctDispositions(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var status int
	var code string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := occupancyReadBody(t, w, r, "worktree-release"); !ok {
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": code})
	}))
	t.Cleanup(srv.Close)
	rt := newTestRuntime(t, srv, occupancyInst)
	id := registerTestWriter(t, ctx, rt.store, repo)
	admitted := occupancyAdmission(control.AdmitRequest{ClaimID: occupancyClaim, LocalWorktreeID: id.WorktreeID}, "sym_run_stop_refused")
	prepareAdmittedWriter(t, rt, &admitted, repo)
	if err := rt.store.SetWriterLaunch(ctx, id.WorktreeID, occupancyRun, occupancyClaim, true); err != nil {
		t.Fatal(err)
	}
	if err := rt.store.RecordWriterStop(ctx, state.WorktreeRelease{
		WorktreeID: id.WorktreeID, OwnerRunID: occupancyRun, ClaimID: occupancyClaim, OSMechanism: "linux_process_group", Pid: 1,
	}); err != nil {
		t.Fatal(err)
	}
	for _, refusal := range []struct {
		status int
		code   string
		action string
	}{
		{409, "stop_proof_mismatch", "retry=reconcile"},
		{404, "worktree_claim_not_found", "retry=never"},
		{403, "worktree_claim_not_owned", "retry=never"},
		{409, "switch_in_progress", "settled by the active switch"},
		{409, "idempotency_conflict", "retry=reconcile"},
		{422, "unproven_stop", "retry=reconcile"},
		{409, "unproven_stop", "unclassified stop response"},
		{409, "unknown_error", "unclassified stop response"},
	} {
		t.Run(refusal.code+"/"+http.StatusText(refusal.status), func(t *testing.T) {
			status, code = refusal.status, refusal.code
			_, err := releaseWriter(ctx, rt, id.WorktreeID, occupancyRun, occupancyClaim)
			var apiErr *control.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != status || apiErr.Code != code || !strings.Contains(err.Error(), refusal.action) {
				t.Fatalf("refusal %d %s must retain its typed disposition; got %v", status, code, err)
			}
			lock, found, err := rt.store.WorktreeLockFor(ctx, id.WorktreeID)
			if err != nil || !found || lock.ClaimID != occupancyClaim || lock.LaunchState != state.LaunchStateStopped {
				t.Fatalf("refusal cleared stopped lock: %+v %v", lock, err)
			}
		})
	}
}

func TestNoLaunchStopDoesNotRequireTerminalGrace(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var worktreeID string
	var phases []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if strings.Contains(r.URL.Path, "/terminal/") {
			phases = append(phases, "end_refused")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"terminal_grace_expired"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/no-launch-stop") {
			phases = append(phases, "stop")
			if _, ok := occupancyReadBody(t, w, r, "no-launch-stop"); !ok {
				return
			}
			if got := r.Header.Get("Authorization"); got != "Bearer "+occupancyInst {
				t.Errorf("expired Run's NoLaunchStop did not use the owning instance token")
			}
			_ = json.NewEncoder(w).Encode(occupancyStopAck(worktreeID))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	rt := newTestRuntime(t, srv, occupancyInst)
	worktreeID = registerTestWriter(t, ctx, rt.store, repo).WorktreeID
	admitted := occupancyAdmission(control.AdmitRequest{ClaimID: occupancyClaim, LocalWorktreeID: worktreeID}, "")
	prepareAdmittedWriter(t, rt, &admitted, repo)
	count, err := recoverWriterAdmissions(ctx, rt)
	if count != 1 || err != nil || strings.Join(phases, ",") != "end_refused,stop" {
		t.Fatalf("expiry prevented independent NoLaunchStop: phases=%v settled=%d err=%v", phases, count, err)
	}
	if _, found, err := rt.store.WorktreeLockFor(ctx, worktreeID); found || err != nil {
		t.Fatalf("expired NoLaunchStop did not release the exact lock: found=%v err=%v", found, err)
	}
}
