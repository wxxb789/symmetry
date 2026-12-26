package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// Goal 0048b carry-forward: automation runs releaseWriter off the heartbeat
// goroutine, so the same proven stop receipt can be released concurrently by
// releaseWriter and replayWorktreeReleases. Both deliveries must settle
// idempotently against one local receipt/lock without a duplicate or lost ACK.
func TestConcurrentWorktreeReleaseWriterAndReplayAreIdempotent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	repo := initWorkroomTestRepo(t)
	id, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatalf("resolve repo: %v", err)
	}
	t.Setenv("SYMMETRY_DATA_DIR", t.TempDir())

	const (
		runID     = "0193ad10-0000-7000-8000-0000000048d1"
		session   = "sess-release-race"
		launchID  = "launch-release-race"
		receiptID = "rcpt-release-race"
		claimID   = "0193ad10-0000-7000-8000-0000000048d2"
	)
	releaseStarted := make(chan struct{}, 2)
	releaseBoth := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseBoth) }) }
	defer unblock()

	var (
		mu     sync.Mutex
		calls  int
		bodies [][]byte
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/worktree-claims/release") {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		bodies = append(bodies, append([]byte(nil), body...))
		mu.Unlock()
		releaseStarted <- struct{}{}
		<-releaseBoth
		ack := worktreeAck()
		ack["local_worktree_id"] = id.WorktreeID
		ack["owner_run_id"] = nil
		ack["owner_session_id"] = nil
		ack["state"] = "unclaimed"
		ack["outcome"] = "released"
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(ack)
	}))
	defer server.Close()

	rt := newTestRuntime(t, server, "sym_instance_token_release_race_1234567890")
	if err := rt.store.AcquireWorktreeLock(ctx, state.WorktreeLock{
		WorktreeID: id.WorktreeID, OwnerRunID: runID, OwnerSessionID: session,
		LaunchID: launchID, ReceiptID: receiptID, ClaimID: claimID,
		Generation: 1, RuntimeEpoch: 0, LaunchState: state.LaunchStateStarted, State: "writer",
	}); err != nil {
		t.Fatalf("acquire worktree lock: %v", err)
	}
	if err := rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
		WorktreeID: id.WorktreeID, OwnerRunID: runID, OwnerSessionID: session,
		LaunchID: launchID, ReceiptID: receiptID, ClaimID: claimID,
		Generation: 1, RuntimeEpoch: 0, OSMechanism: "windows_job_object", Pid: 1234, ProvenAt: utcNow(),
	}); err != nil {
		t.Fatalf("record worktree release: %v", err)
	}

	var (
		wg          sync.WaitGroup
		releaseErr  error
		replayCount int
		replayErr   error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, releaseErr = releaseWriter(ctx, rt, id.WorktreeID, runID, session)
	}()
	select {
	case <-releaseStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("releaseWriter did not reach Control")
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		replayCount, replayErr = replayWorktreeReleases(ctx, rt, nil)
	}()
	select {
	case <-releaseStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("replayWorktreeReleases did not reach Control concurrently")
	}
	unblock()
	wg.Wait()

	if releaseErr != nil {
		t.Fatalf("releaseWriter: %v", releaseErr)
	}
	if replayErr != nil {
		t.Fatalf("replayWorktreeReleases: %v", replayErr)
	}
	if replayCount != 1 {
		t.Fatalf("replay released count = %d, want 1", replayCount)
	}
	mu.Lock()
	gotCalls := calls
	firstBody, secondBody := bodies[0], bodies[1]
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("release HTTP calls = %d, want 2 concurrent idempotent deliveries", gotCalls)
	}
	if !bytes.Equal(firstBody, secondBody) {
		t.Fatalf("concurrent release bodies differ:\nfirst=%s\nsecond=%s", firstBody, secondBody)
	}
	pending, err := rt.store.PendingWorktreeReleases(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending releases = %d err=%v, want empty", len(pending), err)
	}
	stored, err := rt.store.WorktreeReleaseFor(ctx, id.WorktreeID, runID)
	if err != nil || stored == nil || stored.AcknowledgedAt.IsZero() {
		t.Fatalf("stored release = %+v err=%v, want acknowledged receipt", stored, err)
	}
	if _, found, err := rt.store.WorktreeLockFor(ctx, id.WorktreeID); err != nil || found {
		t.Fatalf("local worktree lock still present (found=%v err=%v)", found, err)
	}
}
