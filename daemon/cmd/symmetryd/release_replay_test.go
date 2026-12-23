package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/cutover"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	_ "modernc.org/sqlite"
)

var (
	runSlowA  = "0193ad10-0000-7000-8000-0000000000a1"
	runFastB  = "0193ad10-0000-7000-8000-0000000000b2"
	runStallA = "0193ad10-0000-7000-8000-0000000000c1"
	runStallB = "0193ad10-0000-7000-8000-0000000000c2"
	runFastC  = "0193ad10-0000-7000-8000-0000000000c3"
	runTailC  = "0193ad10-0000-7000-8000-0000000000c4"

	wtSlowA  = strings.Repeat("a", 64)
	wtFastB  = strings.Repeat("b", 64)
	wtStallA = strings.Repeat("c", 64)
	wtStallB = strings.Repeat("d", 64)
	wtFastC  = strings.Repeat("e", 64)
	wtTailC  = strings.Repeat("f", 64)
)

// P2-R7-1 (round 9): With 2 pending receipts where receipt A's remote release
// is stalled/failing, replayWorktreeReleases MUST purge receipt B's local
// run-env directory BEFORE/despite receipt A's network call, and runSyncLoop
// MUST invoke replay only once per tick (inside heartbeatOnce).
func TestReplayWorktreeReleasesPurgesAllLocalRunEnvsBeforeSlowRemoteRelease(t *testing.T) {
	stallReleaseA := make(chan struct{})
	releaseAStarted := make(chan struct{}, 1)
	heartbeatDone := make(chan struct{}, 1)
	var releaseCalls int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/release"):
			atomic.AddInt32(&releaseCalls, 1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["owner_run_id"] == runSlowA {
				select {
				case releaseAStarted <- struct{}{}:
				default:
				}
				select {
				case <-stallReleaseA:
				case <-r.Context().Done():
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_release_failed"})
				return
			}
			ack := worktreeAck()
			ack["state"] = "unclaimed"
			ack["owner_run_id"] = nil
			ack["owner_session_id"] = nil
			_ = json.NewEncoder(w).Encode(ack)
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":       "symmetry.v2.worktree_heartbeat_ack",
				"instance_id":          testInstanceID,
				"accepted_at":          utcNow().Format(time.RFC3339),
				"registered_worktrees": 0,
				"bundle":               nil,
			})
			select {
			case heartbeatDone <- struct{}{}:
			default:
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dataDir := t.TempDir()
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)
	rt := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx, cancelTest := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelTest()

	staleDirA := filepath.Join(dataDir, "run-env", rt.enrollment.Scope(), runSlowA, "instance_local", "launch-A", "pi")
	staleDirB := filepath.Join(dataDir, "run-env", rt.enrollment.Scope(), runFastB, "instance_local", "launch-B", "pi")
	for _, dir := range []string{staleDirA, staleDirB} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"token":"stale"}`), 0o600); err != nil {
			t.Fatalf("write %s: %v", dir, err)
		}
	}

	for _, rec := range []state.WorktreeRelease{
		{
			WorktreeID:     wtSlowA,
			OwnerRunID:     runSlowA,
			OwnerSessionID: "sess-A",
			LaunchID:       "launch-A",
			ReceiptID:      "receipt-A",
			ClaimID:        testInstanceID,
			Generation:     1,
			RuntimeEpoch:   2,
			OSMechanism:    "windows_job_object",
			Pid:            101,
			ProvenAt:       utcNow(),
		},
		{
			WorktreeID:     wtFastB,
			OwnerRunID:     runFastB,
			OwnerSessionID: "sess-B",
			LaunchID:       "launch-B",
			ReceiptID:      "receipt-B",
			ClaimID:        testInstanceID,
			Generation:     1,
			RuntimeEpoch:   2,
			OSMechanism:    "windows_job_object",
			Pid:            102,
			ProvenAt:       utcNow().Add(time.Second),
		},
	} {
		if err := rt.store.RecordWorktreeRelease(ctx, rec); err != nil {
			t.Fatalf("record receipt %s: %v", rec.ReceiptID, err)
		}
	}

	done := make(chan error, 1)
	go func() {
		_, err := replayWorktreeReleases(ctx, rt, nil)
		done <- err
	}()

	// Wait until receipt A's remote request is in-flight and stalled, bounded by
	// the test context and early replay exit so a failure never hangs the test.
	select {
	case <-releaseAStarted:
	case err := <-done:
		t.Fatalf("replayWorktreeReleases returned before receipt A request arrived: err=%v", err)
	case <-ctx.Done():
		close(stallReleaseA)
		t.Fatalf("timed out waiting for receipt A request: %v", ctx.Err())
	}

	// Receipt B's local run-env MUST ALREADY be purged BEFORE receipt A's
	// slow network request finishes!
	if _, err := os.Stat(filepath.Dir(staleDirA)); !os.IsNotExist(err) {
		close(stallReleaseA)
		t.Fatalf("receipt A local run-env was not purged before network call: err=%v", err)
	}
	if _, err := os.Stat(filepath.Dir(staleDirB)); !os.IsNotExist(err) {
		close(stallReleaseA)
		t.Fatalf("receipt B local run-env was blocked behind receipt A slow network release: err=%v", err)
	}

	// Let receipt A fail with 500; receipt B should still settle on Control.
	close(stallReleaseA)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected replayWorktreeReleases to report receipt A's 500 failure")
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for replayWorktreeReleases to finish: %v", ctx.Err())
	}
	pending, err := rt.store.PendingWorktreeReleases(ctx)
	if err != nil {
		t.Fatalf("PendingWorktreeReleases: %v", err)
	}
	if len(pending) != 1 || pending[0].OwnerRunID != runSlowA {
		t.Fatalf("expected only run-slow-A still pending, got %+v", pending)
	}

	// Verify runSyncLoop invokes replay only ONCE per tick (inside heartbeatOnce).
	beforeCalls := atomic.LoadInt32(&releaseCalls)
	loopCtx, cancelLoop := context.WithTimeout(ctx, 5*time.Second)
	defer cancelLoop()
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- runSyncLoop(loopCtx, rt, time.Hour, nil)
	}()
	select {
	case <-heartbeatDone:
		cancelLoop()
	case err := <-loopDone:
		t.Fatalf("runSyncLoop exited before first heartbeat arrived: err=%v", err)
	case <-loopCtx.Done():
		t.Fatalf("timed out waiting for first heartbeat in runSyncLoop: %v", loopCtx.Err())
	}
	select {
	case err := <-loopDone:
		if err != nil {
			t.Fatalf("runSyncLoop: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for runSyncLoop to stop: %v", ctx.Err())
	}
	delta := atomic.LoadInt32(&releaseCalls) - beforeCalls
	if delta != 1 {
		t.Fatalf("expected exactly 1 release replay attempt on one periodic tick, got %d", delta)
	}
}

// P2-R7-1 (round 10): When receipt A's release handler stalls past the
// per-receipt timeout (and even when a single heartbeat batch budget is tight),
// receipt B MUST NOT starve permanently: per-receipt timeout bounding lets
// receipt B execute with a fresh timeout within the budget, AND fair rotation
// via last_attempt_at guarantees receipt B runs first on the next heartbeat
// even if receipt A exhausted the entire batch budget on tick 1.
func TestHeartbeatReplayDoesNotStarveLaterReceiptWhenHeadStallsPastTimeout(t *testing.T) {
	origPerReceipt := worktreeReleasePerReceiptTimeout
	origBatchBudget := heartbeatReleaseReplayBudget
	worktreeReleasePerReceiptTimeout = 80 * time.Millisecond
	heartbeatReleaseReplayBudget = 250 * time.Millisecond
	t.Cleanup(func() {
		worktreeReleasePerReceiptTimeout = origPerReceipt
		heartbeatReleaseReplayBudget = origBatchBudget
	})

	var slowCalls int32
	var fastCalls int32
	var orderMu sync.Mutex
	var firstCallOrder []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/release"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			runID, _ := body["owner_run_id"].(string)
			orderMu.Lock()
			firstCallOrder = append(firstCallOrder, runID)
			orderMu.Unlock()
			if runID == runStallA {
				atomic.AddInt32(&slowCalls, 1)
				// Stall until the per-receipt context cancels.
				<-r.Context().Done()
				return
			}
			atomic.AddInt32(&fastCalls, 1)
			ack := worktreeAck()
			ack["state"] = "unclaimed"
			ack["owner_run_id"] = nil
			ack["owner_session_id"] = nil
			_ = json.NewEncoder(w).Encode(ack)
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":       "symmetry.v2.worktree_heartbeat_ack",
				"instance_id":          testInstanceID,
				"accepted_at":          utcNow().Format(time.RFC3339),
				"registered_worktrees": 0,
				"bundle":               nil,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dataDir := t.TempDir()
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)
	rt := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	now := utcNow()
	for _, rec := range []state.WorktreeRelease{
		{
			WorktreeID:     wtStallA,
			OwnerRunID:     runStallA,
			OwnerSessionID: "sess-A",
			LaunchID:       "launch-A",
			ReceiptID:      "receipt-A",
			ClaimID:        testInstanceID,
			Generation:     1,
			RuntimeEpoch:   2,
			OSMechanism:    "windows_job_object",
			Pid:            201,
			ProvenAt:       now,
		},
		{
			WorktreeID:     wtFastB,
			OwnerRunID:     runFastB,
			OwnerSessionID: "sess-B",
			LaunchID:       "launch-B",
			ReceiptID:      "receipt-B",
			ClaimID:        testInstanceID,
			Generation:     1,
			RuntimeEpoch:   2,
			OSMechanism:    "windows_job_object",
			Pid:            202,
			ProvenAt:       now.Add(time.Second),
		},
	} {
		if err := rt.store.RecordWorktreeRelease(ctx, rec); err != nil {
			t.Fatalf("record receipt %s: %v", rec.ReceiptID, err)
		}
	}

	// Heartbeat 1: receipt A stalls past per-receipt timeout (80ms), while
	// receipt B still gets a fresh per-receipt timeout inside the 250ms batch
	// budget and settles cleanly!
	if _, _, err := heartbeatOnce(ctx, rt); err != nil {
		t.Fatalf("heartbeatOnce 1: %v", err)
	}
	if got := atomic.LoadInt32(&slowCalls); got != 1 {
		t.Fatalf("expected 1 attempt on stalled receipt A, got %d", got)
	}
	if got := atomic.LoadInt32(&fastCalls); got != 1 {
		t.Fatalf("expected fast receipt B to run and settle on heartbeat 1 despite stalled receipt A, got %d", got)
	}
	pending, err := rt.store.PendingWorktreeReleases(ctx)
	if err != nil {
		t.Fatalf("PendingWorktreeReleases: %v", err)
	}
	if len(pending) != 1 || pending[0].OwnerRunID != runStallA {
		t.Fatalf("expected only stalled receipt A still pending, got %+v", pending)
	}

	// Now verify fair cross-tick rotation when a single stalled head receipt
	// consumes the ENTIRE batch budget (perReceipt == batchBudget): receipt C
	// added after receipt A MUST run FIRST on the next heartbeat because
	// receipt A's last_attempt_at was recorded when it timed out!
	worktreeReleasePerReceiptTimeout = 80 * time.Millisecond
	heartbeatReleaseReplayBudget = 80 * time.Millisecond
	if err := rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
		WorktreeID:     wtFastC,
		OwnerRunID:     runFastC,
		OwnerSessionID: "sess-C",
		LaunchID:       "launch-C",
		ReceiptID:      "receipt-C",
		ClaimID:        testInstanceID,
		Generation:     1,
		RuntimeEpoch:   2,
		OSMechanism:    "windows_job_object",
		Pid:            203,
		ProvenAt:       now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("record receipt C: %v", err)
	}

	if _, _, err := heartbeatOnce(ctx, rt); err != nil {
		t.Fatalf("heartbeatOnce 2: %v", err)
	}
	pending, err = rt.store.PendingWorktreeReleases(ctx)
	if err != nil {
		t.Fatalf("PendingWorktreeReleases after rotation: %v", err)
	}
	if len(pending) != 1 || pending[0].OwnerRunID != runStallA {
		orderMu.Lock()
		order := append([]string(nil), firstCallOrder...)
		orderMu.Unlock()
		t.Fatalf("expected fair rotation to settle receipt C ahead of stalled receipt A, got pending=%+v order=%v", pending, order)
	}
}

// P2-R7-1 (round 11): With 2 persistently stalled receipts (A, B) and a 3rd
// receipt (C) that needs ~1.5x the remaining batch budget (still well within
// the per-receipt timeout), heartbeat 1 MUST stop before issuing a clipped
// attempt for C so C keeps its older last_attempt_at and settles FIRST with a
// full per-receipt timeout on heartbeat 2.
func TestHeartbeatReplayDoesNotClipTailReceiptIntoStarvation(t *testing.T) {
	origPerReceipt := worktreeReleasePerReceiptTimeout
	origBatchBudget := heartbeatReleaseReplayBudget
	worktreeReleasePerReceiptTimeout = 240 * time.Millisecond
	heartbeatReleaseReplayBudget = 580 * time.Millisecond
	defer func() {
		worktreeReleasePerReceiptTimeout = origPerReceipt
		heartbeatReleaseReplayBudget = origBatchBudget
	}()

	var (
		orderMu sync.Mutex
		calls   []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/release"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			runID, _ := body["owner_run_id"].(string)
			orderMu.Lock()
			calls = append(calls, runID)
			orderMu.Unlock()

			switch runID {
			case runStallA, runStallB:
				<-r.Context().Done()
				return
			case runTailC:
				// Needs 150ms: fits comfortably inside the 240ms per-receipt
				// cap, but exceeds the ~100ms remaining after A and B each
				// consume 240ms of the 580ms batch budget.
				timer := time.NewTimer(150 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
					ack := worktreeAck()
					ack["state"] = "unclaimed"
					ack["owner_run_id"] = nil
					ack["owner_session_id"] = nil
					_ = json.NewEncoder(w).Encode(ack)
				case <-r.Context().Done():
					return
				}
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":       "symmetry.v2.worktree_heartbeat_ack",
				"instance_id":          testInstanceID,
				"accepted_at":          utcNow().Format(time.RFC3339),
				"registered_worktrees": 0,
				"bundle":               nil,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dataDir := t.TempDir()
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)
	rt := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	now := utcNow()
	for i, spec := range []struct {
		wt, run, sess, launch, receipt string
		pid                            int
	}{
		{wtStallA, runStallA, "sess-A", "launch-A", "receipt-A", 301},
		{wtStallB, runStallB, "sess-B", "launch-B", "receipt-B", 302},
		{wtTailC, runTailC, "sess-C", "launch-C", "receipt-C", 303},
	} {
		if err := rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
			WorktreeID:     spec.wt,
			OwnerRunID:     spec.run,
			OwnerSessionID: spec.sess,
			LaunchID:       spec.launch,
			ReceiptID:      spec.receipt,
			ClaimID:        testInstanceID,
			Generation:     1,
			RuntimeEpoch:   2,
			OSMechanism:    "windows_job_object",
			Pid:            spec.pid,
			ProvenAt:       now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("record receipt %s: %v", spec.receipt, err)
		}
	}

	// Heartbeat 1: A and B each consume their full 240ms per-receipt cap and
	// time out; remaining batch budget (~100ms) is less than the 240ms cap, so
	// C MUST NOT be attempted or have its last_attempt_at bumped.
	if _, _, err := heartbeatOnce(ctx, rt); err != nil {
		t.Fatalf("heartbeatOnce 1: %v", err)
	}
	orderMu.Lock()
	hb1Calls := append([]string(nil), calls...)
	orderMu.Unlock()
	if len(hb1Calls) != 2 || hb1Calls[0] != runStallA || hb1Calls[1] != runStallB {
		t.Fatalf("heartbeat 1 should stop before clipped tail receipt C; got calls=%v", hb1Calls)
	}

	// Heartbeat 2: C still has its older (empty) last_attempt_at so it runs
	// FIRST with a full 240ms per-receipt timeout and settles cleanly.
	if _, _, err := heartbeatOnce(ctx, rt); err != nil {
		t.Fatalf("heartbeatOnce 2: %v", err)
	}
	pending, err := rt.store.PendingWorktreeReleases(ctx)
	if err != nil {
		t.Fatalf("PendingWorktreeReleases after heartbeat 2: %v", err)
	}
	if len(pending) != 2 || pending[0].OwnerRunID == runTailC || pending[1].OwnerRunID == runTailC {
		orderMu.Lock()
		allCalls := append([]string(nil), calls...)
		orderMu.Unlock()
		t.Fatalf("expected tail receipt C to settle on heartbeat 2; pending=%+v calls=%v", pending, allCalls)
	}
}

// Verifies live switch and recovery replay paths for Defect 1:
//   - Rejected stop-proof leaves the local pending release unacknowledged and cutover attestation reports the blocker.
//   - Live switch acknowledges the matching local release only after Control accepts stop proof; cutover attestation passes cleanly.
//   - Lost ACK / recovery replay acknowledges the matching local release after replayed switch acceptance (and leaves it pending on rejection),
//     and a successor writer can subsequently acquire and release cleanly.
func TestSwitchStopProofAndRecoveryAcknowledgeLocalReleaseOnlyAfterControlAcceptance(t *testing.T) {
	ctx := context.Background()
	const (
		switchID      = "0193ad20-0000-7000-8000-000000000210"
		taskID        = "0193ad20-0000-7000-8000-000000000220"
		workroomID    = "0193ad20-0000-7000-8000-000000000230"
		ctrlWT        = "0193ad20-0000-7000-8000-000000000240"
		fromRunID     = "0193ad20-0000-7000-8000-000000000250"
		succRunID     = "0193ad20-0000-7000-8000-000000000251"
		claimID       = "0193ad20-0000-7000-8000-000000000280"
		succClaimID   = "0193ad20-0000-7000-8000-000000000281"
		wakeReqID     = "0193ad20-0000-7000-8000-000000000260"
		drainID       = "0193ad20-0000-7000-8000-000000000290"
		instanceToken = "sym_inst_switch_ack_test_token_12345"
		launchA       = "launch-switch-a"
		receiptA      = "rcpt-switch-a"
		sessA         = "sess-switch-a"
		launchB       = "launch-switch-b"
		receiptB      = "rcpt-switch-b"
		sessB         = "sess-switch-b"
	)

	t.Run("live_switch_reject_keeps_pending_then_accept_clears_and_attests", func(t *testing.T) {
		repo := initWorkroomTestRepo(t)
		id, err := worktreeid.Resolve(ctx, repo)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}

		var (
			mu            sync.Mutex
			rejectStop    = true
			stopProofHits int
			releaseHits   int
		)
		wsCmdCh := make(chan []byte, 1)
		wsDropCh := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/socket/websocket" {
				handleTestPhoenixWS(w, r, workroomID, wsCmdCh, wsDropCh, func(testCommandAck) {}, func() {})
				return
			}
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("content-type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v2/switches/"+switchID:
				_ = json.NewEncoder(w).Encode(control.SwitchHandoff{
					SwitchID:        switchID,
					TaskID:          taskID,
					WorkroomID:      workroomID,
					WorktreeID:      ctrlWT,
					LocalWorktreeID: id.WorktreeID,
					FromRunID:       fromRunID,
					FromFence: map[string]any{
						"claim_id": claimID, "generation": 1, "runtime_epoch": 0,
						"launch_id": launchA, "receipt_id": receiptA, "owner_session_id": sessA,
					},
					ToAgentProfile: "codex", SourceSessionID: sessA,
					Plan: []string{"- [in_progress] step 1"}, TailTurns: []string{"[seq 1 message] turn"}, State: "pending",
				})
			case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/stop-proof/"+switchID:
				stopProofHits++
				if rejectStop {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "ownership_lost"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"kind": "stop_proof", "id": switchID, "replayed": false, "outcome": "accepted",
				})
			case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/switch-completion/"+switchID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"switch_id": switchID, "state": "completed", "wake_request_id": wakeReqID, "replayed": false,
					"fidelity": map[string]any{
						"converted": false, "installed": false, "loaded": false, "resumed": nil,
						"seeded_target_session_id": "seed-1",
						"losses": map[string]any{
							"encrypted_thinking_stripped": 0, "role_flattened": 0, "aborted_partial_tool": 0,
							"truncated_tool_output": 0, "fallback_constructed_context": 1,
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v2/instances/"+testInstanceID+"/worktree-claims":
				ack := worktreeAck()
				ack["state"] = "writer"
				ack["outcome"] = "updated"
				ack["owner_run_id"] = succRunID
				ack["owner_session_id"] = sessB
				_ = json.NewEncoder(w).Encode(ack)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v2/instances/"+testInstanceID+"/worktree-claims/release":
				releaseHits++
				ack := worktreeAck()
				ack["state"] = "unclaimed"
				ack["outcome"] = "released"
				ack["owner_run_id"] = nil
				ack["owner_session_id"] = nil
				_ = json.NewEncoder(w).Encode(ack)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		dataDir := t.TempDir()
		statePath := filepath.Join(dataDir, "state.db")
		t.Setenv("SYMMETRY_CONTROL_URL", srv.URL)
		t.Setenv("SYMMETRY_STATE_DB", statePath)
		t.Setenv("SYMMETRY_DATA_DIR", dataDir)
		t.Setenv("SYMMETRY_COLLECT_CONFIG", "")
		t.Setenv("SYMMETRY_COLLECT_ROOTS", "")
		useHeadlessSecretStore(t)

		store, err := state.Open(statePath)
		if err != nil {
			t.Fatal(err)
		}
		secretRef := secrets.Ref(srv.URL, testInstanceID)
		dig := sha256.Sum256([]byte(instanceToken))
		if err := secrets.Default().Set(ctx, secretRef, instanceToken); err != nil {
			t.Fatalf("set secret: %v", err)
		}
		t.Cleanup(func() { _ = secrets.Default().Delete(context.Background(), secretRef) })
		if err := store.SaveEnrollment(ctx, state.Enrollment{
			InstanceID: testInstanceID, SecretRef: secretRef, TokenSHA256: dig[:],
			ExpiresAt: time.Now().UTC().Add(time.Hour), ControlURL: srv.URL,
			InstanceKind: "member", EnrolledAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("save enrollment: %v", err)
		}
		if err := store.AcquireWorktreeLock(ctx, state.WorktreeLock{
			WorktreeID: id.WorktreeID, OwnerRunID: fromRunID, OwnerSessionID: sessA,
			LaunchID: launchA, ReceiptID: receiptA, ClaimID: claimID,
			Generation: 1, RuntimeEpoch: 0, LaunchState: state.LaunchStateStarted, State: "writer",
		}); err != nil {
			t.Fatalf("acquire worktree lock: %v", err)
		}
		if err := store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
			WorktreeID: id.WorktreeID, OwnerRunID: fromRunID, OwnerSessionID: sessA,
			LaunchID: launchA, ReceiptID: receiptA, ClaimID: claimID,
			Generation: 1, RuntimeEpoch: 0, OSMechanism: "windows_job_object", Pid: 1234,
			ProvenAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("record worktree release: %v", err)
		}
		_ = store.Close()

		// 1. Rejected stop-proof MUST NOT acknowledge local release; cutover attest reports the blocker.
		if err := runWorkroomSwitch(ctx, []string{
			"--switch", switchID, "--worktree", ctrlWT, "--path", repo,
			"--from-run", fromRunID, "--claim", claimID, "--generation", "1",
			"--target", "codex", "--state", statePath,
		}, io.Discard); err == nil {
			t.Fatal("expected rejected stop-proof switch to return error")
		}
		attFail, err := cutover.Attest(ctx, cutover.AttestOptions{StatePath: statePath, DrainID: drainID, ExpectedControlURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if attFail.Passed || attFail.Counts.UnacknowledgedReleases != 1 || attFail.Counts.UnacknowledgedOutbox == 0 {
			t.Fatalf("expected failed cutover attestation with pending release & outbox after rejected proof, got %+v", attFail)
		}

		// 2. Once Control accepts stop-proof + completion on live switch retry, local release is durably acknowledged.
		mu.Lock()
		rejectStop = false
		mu.Unlock()
		var swOut bytes.Buffer
		if err := runWorkroomSwitch(ctx, []string{
			"--switch", switchID, "--worktree", ctrlWT, "--path", repo,
			"--from-run", fromRunID, "--claim", claimID, "--generation", "1",
			"--target", "codex", "--state", statePath,
		}, &swOut); err != nil {
			t.Fatalf("live switch after acceptance failed: %v", err)
		}

		attPass, err := cutover.Attest(ctx, cutover.AttestOptions{StatePath: statePath, DrainID: drainID, ExpectedControlURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if !attPass.Passed || attPass.Counts.UnacknowledgedReleases != 0 || attPass.Counts.LocalWorktreeLocks != 0 || attPass.Counts.UnacknowledgedOutbox != 0 {
			t.Fatalf("expected clean cutover attestation after live switch, got %+v", attPass)
		}

		// 3. Successor writer acquires and releases cleanly on the same worktree.
		rt, err := openRuntimeAt(ctx, statePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := claimWriterWithOptions(ctx, rt, id.WorktreeID, succRunID, sessB, claimWriterOptions{
			LaunchID: launchB, ReceiptID: receiptB, ClaimID: succClaimID, Generation: 1, RuntimeEpoch: 0, HasEpoch: true,
		}); err != nil {
			rt.close()
			t.Fatalf("successor claimWriterWithOptions: %v", err)
		}
		if err := rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
			WorktreeID: id.WorktreeID, OwnerRunID: succRunID, OwnerSessionID: sessB,
			LaunchID: launchB, ReceiptID: receiptB, ClaimID: succClaimID,
			Generation: 1, RuntimeEpoch: 0, OSMechanism: "windows_job_object", Pid: 2345, ProvenAt: utcNow(),
		}); err != nil {
			rt.close()
			t.Fatalf("successor RecordWorktreeRelease: %v", err)
		}
		if _, err := releaseWriter(ctx, rt, id.WorktreeID, succRunID, sessB); err != nil {
			rt.close()
			t.Fatalf("successor releaseWriter: %v", err)
		}
		rt.close()

		attAfterSucc, err := cutover.Attest(ctx, cutover.AttestOptions{StatePath: statePath, DrainID: drainID, ExpectedControlURL: srv.URL})
		if err != nil || !attAfterSucc.Passed || attAfterSucc.Counts.UnacknowledgedReleases != 0 {
			t.Fatalf("expected clean attestation after successor acquire/release, got att=%+v err=%v", attAfterSucc, err)
		}
	})

	t.Run("recover_replays_stop_proof_and_completion_and_acks_local_release", func(t *testing.T) {
		repo := initWorkroomTestRepo(t)
		id, err := worktreeid.Resolve(ctx, repo)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}

		var (
			mu              sync.Mutex
			failFirstReplay = true
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/stop-proof/"+switchID:
				if failFirstReplay {
					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "transient_error"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"kind": "stop_proof", "id": switchID, "replayed": true, "outcome": "replayed",
				})
			case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/switch-completion/"+switchID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"switch_id": switchID, "state": "completed", "wake_request_id": wakeReqID, "replayed": true,
					"fidelity": map[string]any{
						"converted": false, "installed": false, "loaded": false, "resumed": nil,
						"seeded_target_session_id": "seed-1",
						"losses": map[string]any{
							"encrypted_thinking_stripped": 0, "role_flattened": 0, "aborted_partial_tool": 0,
							"truncated_tool_output": 0, "fallback_constructed_context": 1,
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v2/instances/"+testInstanceID+"/worktree-claims/release":
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "worktree_claim_conflict"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		dataDir := t.TempDir()
		statePath := filepath.Join(dataDir, "state.db")
		t.Setenv("SYMMETRY_CONTROL_URL", srv.URL)
		t.Setenv("SYMMETRY_STATE_DB", statePath)
		t.Setenv("SYMMETRY_DATA_DIR", dataDir)
		t.Setenv("SYMMETRY_COLLECT_CONFIG", "")
		t.Setenv("SYMMETRY_COLLECT_ROOTS", "")
		useHeadlessSecretStore(t)

		store, err := state.Open(statePath)
		if err != nil {
			t.Fatal(err)
		}
		secretRef := secrets.Ref(srv.URL, testInstanceID)
		dig := sha256.Sum256([]byte(instanceToken))
		if err := secrets.Default().Set(ctx, secretRef, instanceToken); err != nil {
			t.Fatalf("set secret: %v", err)
		}
		t.Cleanup(func() { _ = secrets.Default().Delete(context.Background(), secretRef) })
		if err := store.SaveEnrollment(ctx, state.Enrollment{
			InstanceID: testInstanceID, SecretRef: secretRef, TokenSHA256: dig[:],
			ExpiresAt: time.Now().UTC().Add(time.Hour), ControlURL: srv.URL,
			InstanceKind: "member", EnrolledAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("save enrollment: %v", err)
		}
		if err := store.AcquireWorktreeLock(ctx, state.WorktreeLock{
			WorktreeID: id.WorktreeID, OwnerRunID: fromRunID, OwnerSessionID: sessA,
			LaunchID: launchA, ReceiptID: receiptA, ClaimID: claimID,
			Generation: 1, RuntimeEpoch: 0, LaunchState: state.LaunchStateStarted, State: "writer",
		}); err != nil {
			t.Fatalf("acquire worktree lock: %v", err)
		}
		if err := store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
			WorktreeID: id.WorktreeID, OwnerRunID: fromRunID, OwnerSessionID: sessA,
			LaunchID: launchA, ReceiptID: receiptA, ClaimID: claimID,
			Generation: 1, RuntimeEpoch: 0, OSMechanism: "windows_job_object", Pid: 1234, ProvenAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("record worktree release: %v", err)
		}
		if err := store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
			SwitchID: switchID, StagingDir: t.TempDir(), TargetKind: "codex",
			LocalWorktreeID: id.WorktreeID, ControlWorktreeID: ctrlWT, FromRunID: fromRunID,
			ClaimID: claimID, Generation: 1, RuntimeEpoch: 0, State: "installed",
		}); err != nil {
			t.Fatalf("record switch seed attempt: %v", err)
		}
		stopProofObj := map[string]any{
			"wait_stopped": true, "os_mechanism": "windows_job_object",
			"launch_id": launchA, "receipt_id": receiptA,
			"owner_session_id": sessA, "claim_id": claimID, "generation": 1, "runtime_epoch": 0,
		}
		stopBody, _ := json.Marshal(map[string]any{
			"schema_version": "symmetry.v2.switch_receipt",
			"switch_id":      switchID, "worktree_id": ctrlWT, "from_run_id": fromRunID,
			"stop_proof": stopProofObj,
			"fidelity":   map[string]any{"converted": false, "installed": false, "loaded": false, "losses": []string{}},
		})
		compBody, _ := json.Marshal(map[string]any{
			"schema_version": "symmetry.v2.switch_completion",
			"switch_id":      switchID, "worktree_id": ctrlWT, "from_run_id": fromRunID,
			"outcome": "completed", "stop_proof": stopProofObj,
			"fidelity": map[string]any{
				"converted": false, "installed": false, "loaded": false, "resumed": nil,
				"seeded_target_session_id": "seed-1",
				"losses": map[string]any{
					"encrypted_thinking_stripped": 0, "role_flattened": 0, "aborted_partial_tool": 0,
					"truncated_tool_output": 0, "fallback_constructed_context": 1,
				},
			},
		})
		store.SetOutboxScrubber(func(raw []byte) ([]byte, error) { return raw, nil })
		if err := store.EnqueueOutbox(ctx, "stop_proof:"+switchID, "stop_proof:"+switchID, stopBody); err != nil {
			t.Fatal(err)
		}
		if err := store.EnqueueOutbox(ctx, "switch_completion:"+switchID, "switch_completion:"+switchID, compBody); err != nil {
			t.Fatal(err)
		}
		_ = store.Close()

		// First recover fails transiently on stop-proof -> local release MUST remain pending.
		var out1, err1 bytes.Buffer
		if rErr := run([]string{"recover", "--state", statePath, "--control", srv.URL}, &out1, &err1); rErr == nil {
			t.Fatal("expected first recover to fail while stop-proof returns 500")
		}
		attPending, err := cutover.Attest(ctx, cutover.AttestOptions{StatePath: statePath, DrainID: drainID, ExpectedControlURL: srv.URL})
		if err != nil || attPending.Passed || attPending.Counts.UnacknowledgedReleases != 1 {
			t.Fatalf("expected failed attestation with pending release after failed replay, got att=%+v err=%v", attPending, err)
		}

		// Second recover succeeds on replayed stop-proof + completion -> local release is acknowledged before replayWorktreeReleases runs!
		mu.Lock()
		failFirstReplay = false
		mu.Unlock()
		var out2, err2 bytes.Buffer
		if rErr := run([]string{"recover", "--state", statePath, "--control", srv.URL}, &out2, &err2); rErr != nil {
			t.Fatalf("second recover failed: %v\nstdout=%s\nstderr=%s", rErr, out2.String(), err2.String())
		}
		attClean, err := cutover.Attest(ctx, cutover.AttestOptions{StatePath: statePath, DrainID: drainID, ExpectedControlURL: srv.URL})
		if err != nil || !attClean.Passed || attClean.Counts.UnacknowledgedReleases != 0 || attClean.Counts.LocalWorktreeLocks != 0 || attClean.Counts.UnacknowledgedOutbox != 0 {
			t.Fatalf("expected clean cutover attestation after recovery replay, got att=%+v err=%v", attClean, err)
		}
	})

	t.Run("recover_unscoped_enrollment_fails_closed_without_deleting_pending_rows", func(t *testing.T) {
		repo := initWorkroomTestRepo(t)
		id, err := worktreeid.Resolve(ctx, repo)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			switch {
			case r.Method == http.MethodPut && r.URL.Path == "/api/v2/receipts/stop-proof/"+switchID:
				_ = json.NewEncoder(w).Encode(map[string]any{"kind": "stop_proof", "id": switchID, "replayed": true, "outcome": "replayed"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		dataDir := t.TempDir()
		statePath := filepath.Join(dataDir, "state.db")
		t.Setenv("SYMMETRY_CONTROL_URL", srv.URL)
		t.Setenv("SYMMETRY_STATE_DB", statePath)
		t.Setenv("SYMMETRY_DATA_DIR", dataDir)
		t.Setenv("SYMMETRY_COLLECT_CONFIG", "")
		t.Setenv("SYMMETRY_COLLECT_ROOTS", "")
		useHeadlessSecretStore(t)

		store, err := state.Open(statePath)
		if err != nil {
			t.Fatal(err)
		}
		secretRef := secrets.Ref(srv.URL, testInstanceID)
		dig := sha256.Sum256([]byte(instanceToken))
		if err := secrets.Default().Set(ctx, secretRef, instanceToken); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = secrets.Default().Delete(context.Background(), secretRef) })
		if err := store.SaveEnrollment(ctx, state.Enrollment{
			InstanceID: testInstanceID, SecretRef: secretRef, TokenSHA256: dig[:],
			ExpiresAt: time.Now().UTC().Add(time.Hour), ControlURL: srv.URL,
			InstanceKind: "member", EnrolledAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.AcquireWorktreeLock(ctx, state.WorktreeLock{
			WorktreeID: id.WorktreeID, OwnerRunID: fromRunID, OwnerSessionID: sessA,
			LaunchID: launchA, ReceiptID: receiptA, ClaimID: claimID,
			Generation: 1, RuntimeEpoch: 0, LaunchState: state.LaunchStateStarted, State: "writer",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
			WorktreeID: id.WorktreeID, OwnerRunID: fromRunID, OwnerSessionID: sessA,
			LaunchID: launchA, ReceiptID: receiptA, ClaimID: claimID,
			Generation: 1, RuntimeEpoch: 0, OSMechanism: "windows_job_object", Pid: 1234, ProvenAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
			SwitchID: switchID, StagingDir: t.TempDir(), TargetKind: "codex",
			LocalWorktreeID: id.WorktreeID, ControlWorktreeID: ctrlWT, FromRunID: fromRunID,
			ClaimID: claimID, Generation: 1, RuntimeEpoch: 0, State: "installed",
		}); err != nil {
			t.Fatal(err)
		}
		stopBody, _ := json.Marshal(map[string]any{
			"schema_version": "symmetry.v2.switch_receipt",
			"switch_id":      switchID, "worktree_id": ctrlWT, "from_run_id": fromRunID,
			"stop_proof": map[string]any{
				"wait_stopped": true, "os_mechanism": "windows_job_object",
				"launch_id": launchA, "receipt_id": receiptA,
				"owner_session_id": sessA, "claim_id": claimID, "generation": 1, "runtime_epoch": 0,
			},
			"fidelity": map[string]any{"converted": false, "installed": false, "loaded": false, "losses": []string{}},
		})
		store.SetOutboxScrubber(func(raw []byte) ([]byte, error) { return raw, nil })
		if err := store.EnqueueOutbox(ctx, "stop_proof:"+switchID, "stop_proof:"+switchID, stopBody); err != nil {
			t.Fatal(err)
		}
		_ = store.Close()

		// Simulate an unscoped legacy enrollment row (scope = '').
		rawDB, err := sql.Open("sqlite", sqlitecfg.DSN(statePath))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, `UPDATE enrollment SET scope = '' WHERE id = 1`); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		_ = rawDB.Close()

		var out, errOut bytes.Buffer
		if rErr := run([]string{"recover", "--state", statePath, "--control", srv.URL}, &out, &errOut); rErr == nil {
			t.Fatal("expected recover to fail closed on unscoped enrollment")
		}
		att, err := cutover.Attest(ctx, cutover.AttestOptions{StatePath: statePath, DrainID: drainID, ExpectedControlURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if att.Passed || att.Counts.UnacknowledgedReleases != 1 || att.Counts.LocalWorktreeLocks != 1 {
			t.Fatalf("expected unscoped recover to preserve pending release & lock rows, got att=%+v", att)
		}
	})
}
