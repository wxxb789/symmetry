package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// P2-R7-1 (round 9): With 2 pending receipts where receipt A's remote release
// is stalled/failing, replayWorktreeReleases MUST purge receipt B's local
// run-env directory BEFORE/despite receipt A's network call, and runSyncLoop
// MUST invoke replay only once per tick (inside heartbeatOnce).
func TestReplayWorktreeReleasesPurgesAllLocalRunEnvsBeforeSlowRemoteRelease(t *testing.T) {
	stallReleaseA := make(chan struct{})
	releaseAStarted := make(chan struct{}, 1)
	var releaseCalls int32
	var heartbeatCalls int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/release"):
			atomic.AddInt32(&releaseCalls, 1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["owner_run_id"] == "run-slow-A" {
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
			atomic.AddInt32(&heartbeatCalls, 1)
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
	ctx := context.Background()

	staleDirA := filepath.Join(dataDir, "run-env", rt.enrollment.Scope(), "run-slow-A", "instance_local", "launch-A", "pi")
	staleDirB := filepath.Join(dataDir, "run-env", rt.enrollment.Scope(), "run-fast-B", "instance_local", "launch-B", "pi")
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
			WorktreeID:     "wt-slow-A",
			OwnerRunID:     "run-slow-A",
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
			WorktreeID:     "wt-fast-B",
			OwnerRunID:     "run-fast-B",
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

	// Wait until receipt A's remote request is in-flight and stalled.
	<-releaseAStarted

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
	if err := <-done; err == nil {
		t.Fatal("expected replayWorktreeReleases to report receipt A's 500 failure")
	}
	pending, err := rt.store.PendingWorktreeReleases(ctx)
	if err != nil {
		t.Fatalf("PendingWorktreeReleases: %v", err)
	}
	if len(pending) != 1 || pending[0].OwnerRunID != "run-slow-A" {
		t.Fatalf("expected only run-slow-A still pending, got %+v", pending)
	}

	// Verify runSyncLoop invokes replay only ONCE per tick (inside heartbeatOnce).
	beforeCalls := atomic.LoadInt32(&releaseCalls)
	loopCtx, cancel := context.WithCancel(ctx)
	go func() {
		for atomic.LoadInt32(&heartbeatCalls) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if err := runSyncLoop(loopCtx, rt, time.Hour, nil); err != nil {
		t.Fatalf("runSyncLoop: %v", err)
	}
	delta := atomic.LoadInt32(&releaseCalls) - beforeCalls
	if delta != 1 {
		t.Fatalf("expected exactly 1 release replay attempt on one periodic tick, got %d", delta)
	}
}
