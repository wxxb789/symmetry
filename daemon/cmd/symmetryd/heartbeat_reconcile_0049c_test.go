package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type testHeartbeatBody struct {
	Worktrees []struct {
		LocalWorktreeID string `json:"local_worktree_id"`
		Claim           struct {
			State      string  `json:"state"`
			OwnerRunID *string `json:"owner_run_id"`
		} `json:"claim"`
	} `json:"worktrees"`
}

func heartbeatAckForTest(worktreeID, ownerRunID, reason string) map[string]any {
	reconcile := []map[string]any{
		{
			"local_worktree_id":          worktreeID,
			"reason":                     reason,
			"authoritative_owner_run_id": nil,
			"reported_owner_run_id":      ownerRunID,
		},
	}
	return map[string]any{
		"schema_version":       "symmetry.v2.worktree_heartbeat_ack",
		"instance_id":          testInstanceID,
		"accepted_at":          time.Now().UTC().Format("2006-01-02T15:04:05.000000Z"),
		"registered_worktrees": 1,
		"bundle":               nil,
		"reconcile":            reconcile,
	}
}

func assertHeartbeatWriterReport(t *testing.T, body []byte, worktreeID, ownerRunID string) {
	t.Helper()
	var hb testHeartbeatBody
	if err := json.Unmarshal(body, &hb); err != nil {
		t.Fatalf("decode heartbeat body: %v", err)
	}
	for _, wt := range hb.Worktrees {
		if wt.LocalWorktreeID != worktreeID {
			continue
		}
		if wt.Claim.State != "writer" || wt.Claim.OwnerRunID == nil || *wt.Claim.OwnerRunID != ownerRunID {
			t.Fatalf("heartbeat reported claim = %+v, want writer %s", wt.Claim, ownerRunID)
		}
		return
	}
	t.Fatalf("heartbeat omitted worktree %s: %+v", worktreeID, hb.Worktrees)
}

func TestHeartbeatReconcile0049cLostStopAckReplaysExactProofAfterRestart(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var (
		mu            sync.Mutex
		events        []string
		releaseBodies [][]byte
		rt            *daemonRuntime
		worktreeID    string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			body, ok := occupancyReadBody(t, w, r, "worktree-release")
			if !ok {
				return
			}
			var req gen.WorktreeRelease
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("decode release: %v", err)
				return
			}
			if req.LocalWorktreeId != worktreeID || req.StopProof.RunId != occupancyRun ||
				req.StopProof.ClaimId != occupancyClaim || req.StopProof.OsMechanism != "linux_process_group" ||
				!req.StopProof.WaitStopped {
				t.Errorf("release proof changed: %+v", req)
			}
			mu.Lock()
			releaseBodies = append(releaseBodies, append([]byte(nil), body...))
			call := len(releaseBodies)
			events = append(events, fmt.Sprintf("release-%d", call))
			mu.Unlock()
			if call == 1 {
				// Control committed the stop on an earlier attempt; this transient
				// failure leaves the daemon's local stopped lock and journal intact.
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":"control_unavailable"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(occupancyStopAck(worktreeID))
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			body, ok := occupancyReadBody(t, w, r, "worktree-heartbeat")
			if !ok {
				return
			}
			assertHeartbeatWriterReport(t, body, worktreeID, occupancyRun)
			mu.Lock()
			events = append(events, "heartbeat")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(heartbeatAckForTest(worktreeID, occupancyRun, "daemon_claimed_control_unoccupied"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	rt = newTestRuntime(t, srv, occupancyInst)
	id := registerTestWriter(t, ctx, rt.store, repo)
	worktreeID = id.WorktreeID
	if err := rt.store.MarkWorktreesReported(ctx, []string{worktreeID}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	admitted := occupancyAdmission(control.AdmitRequest{ClaimID: occupancyClaim, LocalWorktreeID: worktreeID}, "sym_run_heartbeat_ack")
	prepareAdmittedWriter(t, rt, &admitted, repo)
	if err := rt.store.SetWriterLaunch(ctx, worktreeID, occupancyRun, occupancyClaim, true); err != nil {
		t.Fatal(err)
	}
	if err := rt.store.RecordWriterStop(ctx, state.WorktreeRelease{
		WorktreeID: worktreeID, OwnerRunID: occupancyRun, ClaimID: occupancyClaim,
		OSMechanism: "linux_process_group", Pid: 42, ProvenAt: time.Now().UTC(),
		TaskID: occupancyTask, WorktreePath: repo,
	}); err != nil {
		t.Fatal(err)
	}

	// Restart with the stopped local lock and unacknowledged exact journal.
	statePath := rt.store.Path()
	if err := rt.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	rt.store = reopened
	rt.store.SetOutboxScrubber(rt.scrubStructured)
	t.Cleanup(func() { _ = rt.store.Close() })

	lock, found, err := rt.store.WorktreeLockFor(ctx, worktreeID)
	if err != nil || !found || lock.OwnerRunID != occupancyRun || lock.ClaimID != occupancyClaim || lock.LaunchState != state.LaunchStateStopped {
		t.Fatalf("lost-ACK restart lost stopped lock: found=%v lock=%+v err=%v", found, lock, err)
	}

	ack, _, err := heartbeatOnce(ctx, rt)
	if err != nil {
		t.Fatalf("heartbeatOnce: %v", err)
	}
	if len(ack.Reconcile) != 1 {
		t.Fatalf("reconcile count = %d, want 1: %+v", len(ack.Reconcile), ack.Reconcile)
	}
	entry := ack.Reconcile[0]
	if entry.LocalWorktreeID != worktreeID || entry.Reason != "daemon_claimed_control_unoccupied" ||
		entry.ReportedOwnerRunID == nil || *entry.ReportedOwnerRunID != occupancyRun || entry.AuthoritativeOwnerRunID != nil {
		t.Fatalf("unexpected reconcile entry: %+v", entry)
	}

	mu.Lock()
	gotEvents := strings.Join(events, ",")
	if len(releaseBodies) != 2 || !bytes.Equal(releaseBodies[0], releaseBodies[1]) {
		mu.Unlock()
		t.Fatalf("stop proof was not replayed exactly: bodies=%d", len(releaseBodies))
	}
	mu.Unlock()
	if gotEvents != "release-1,heartbeat,release-2" {
		t.Fatalf("heartbeat cleared state before reconcile replay: events=%s", gotEvents)
	}

	if _, found, err := rt.store.WorktreeLockFor(ctx, worktreeID); err != nil || found {
		t.Fatalf("exact Stop ACK did not clear the stopped lock: found=%v err=%v", found, err)
	}
	if pending, err := rt.store.PendingWorktreeReleases(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("exact Stop ACK left pending release: %+v err=%v", pending, err)
	}
}

func TestHeartbeatReconcile0049cStartedLockWithoutOSProofNeverSendsStopOrNoLaunchStop(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	var (
		mu             sync.Mutex
		heartbeatCalls int
		stopCalls      int
		noLaunchCalls  int
		rt             *daemonRuntime
		worktreeID     string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			body, ok := occupancyReadBody(t, w, r, "worktree-heartbeat")
			if !ok {
				return
			}
			assertHeartbeatWriterReport(t, body, worktreeID, occupancyRun)
			mu.Lock()
			heartbeatCalls++
			mu.Unlock()
			// Reconcile asks the daemon to replay journals; there is no OS proof
			// for a started lock, so no Stop or NoLaunchStop may be emitted.
			_ = json.NewEncoder(w).Encode(heartbeatAckForTest(worktreeID, occupancyRun, "daemon_claimed_control_unoccupied"))
		case strings.HasSuffix(r.URL.Path, "/worktree-claims/release"):
			mu.Lock()
			stopCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/worktree-claims/no-launch-stop"):
			mu.Lock()
			noLaunchCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	rt = newTestRuntime(t, srv, occupancyInst)
	id := registerTestWriter(t, ctx, rt.store, repo)
	worktreeID = id.WorktreeID
	if err := rt.store.MarkWorktreesReported(ctx, []string{worktreeID}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	admitted := occupancyAdmission(control.AdmitRequest{ClaimID: occupancyClaim, LocalWorktreeID: worktreeID}, "sym_run_started_only")
	prepareAdmittedWriter(t, rt, &admitted, repo)
	if err := rt.store.SetWriterLaunch(ctx, worktreeID, occupancyRun, occupancyClaim, true); err != nil {
		t.Fatal(err)
	}

	// Restart without any durable OS stop proof; the local started lock is all
	// that remains after an abrupt process death.
	statePath := rt.store.Path()
	if err := rt.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	rt.store = reopened
	rt.store.SetOutboxScrubber(rt.scrubStructured)
	t.Cleanup(func() { _ = rt.store.Close() })

	ack, _, err := heartbeatOnce(ctx, rt)
	if err != nil {
		t.Fatalf("heartbeatOnce: %v", err)
	}
	if len(ack.Reconcile) != 1 {
		t.Fatalf("expected reconcile request, got %+v", ack.Reconcile)
	}
	if settled, err := recoverWriterAdmissions(ctx, rt); err != nil || settled != 0 {
		t.Fatalf("started lock was settled without OS proof: settled=%d err=%v", settled, err)
	}
	if _, err := replayWorktreeReleases(ctx, rt, nil); err != nil {
		t.Fatalf("release replay: %v", err)
	}

	mu.Lock()
	got := fmt.Sprintf("heartbeats=%d stops=%d no_launch=%d", heartbeatCalls, stopCalls, noLaunchCalls)
	mu.Unlock()
	if got != "heartbeats=1 stops=0 no_launch=0" {
		t.Fatalf("started lock without proof emitted a stop or no-launch transition: %s", got)
	}
	lock, found, err := rt.store.WorktreeLockFor(ctx, worktreeID)
	if err != nil || !found || lock.OwnerRunID != occupancyRun || lock.ClaimID != occupancyClaim || lock.LaunchState != state.LaunchStateStarted {
		t.Fatalf("started lock was not retained: found=%v lock=%+v err=%v", found, lock, err)
	}
	if release, err := rt.store.WorktreeReleaseFor(ctx, worktreeID, occupancyRun); err != nil || release != nil {
		t.Fatalf("restart synthesized durable stop proof: release=%+v err=%v", release, err)
	}
	if pending, err := rt.store.PendingAdmissions(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("started lock became a pending admission replay: %+v err=%v", pending, err)
	}
}

