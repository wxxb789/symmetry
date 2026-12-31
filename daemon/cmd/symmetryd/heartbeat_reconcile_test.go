package main

import (
	"context"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// newStoppedWriter is a writer lock with a journaled stop that Control has not
// acknowledged, as a crash between Stop Proof and release leaves it.
func newStoppedWriter(t testing.TB) *writerFixture {
	t.Helper()
	f := newRunFixture(t, "writer")
	ctx := context.Background()
	admission := statetest.AdmitWriter(t, f.rt.store, state.AdmissionJournal{WorktreeID: f.localID}, f.spec.runID)
	if err := f.rt.store.SetWriterLaunch(ctx, f.localID, f.spec.runID, admission.ClaimID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.store.RecordWriterStop(ctx, state.WorktreeRelease{
		WorktreeID: f.localID, OwnerRunID: f.spec.runID, ClaimID: admission.ClaimID,
		OSMechanism: "windows_job_object", Pid: 42, WorktreePath: f.repo.Dir,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.store.MarkWorktreesReported(ctx, []string{f.localID}, utcNow()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *writerFixture) failRelease(status int) {
	refusal := controltest.Reply{Status: status}
	if status < 500 {
		refusal = controltest.Error(status, gen.ErrorOwnershipLost)
	}
	f.Handle("POST", "/api/v2/instances/"+f.instance+"/worktree-claims/release", "worktree-release",
		controltest.Script(refusal))
}

func (f *writerFixture) pendingReleases(t testing.TB) int {
	t.Helper()
	pending, err := f.rt.store.PendingWorktreeReleases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(pending)
}

func TestRefusedReleaseDoesNotFailTheHeartbeatAndSettlesOnALaterTick(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"conflict": 409, "server error": 500} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStoppedWriter(t)
			f.serveHeartbeat()
			f.failRelease(status)
			ctx := testContext(t)
			if _, _, err := heartbeatOnce(ctx, f.rt); err != nil {
				t.Fatal(err)
			}
			if f.pendingReleases(t) != 1 || len(f.locks(t)) != 1 {
				t.Fatalf("refused release was settled: pending=%d locks=%+v", f.pendingReleases(t), f.locks(t))
			}
			f.serveWorktreeClaims(f.spec.runID)
			if _, _, err := heartbeatOnce(ctx, f.rt); err != nil {
				t.Fatal(err)
			}
			if f.pendingReleases(t) != 0 || len(f.locks(t)) != 0 {
				t.Fatalf("later tick did not settle: pending=%d locks=%+v", f.pendingReleases(t), f.locks(t))
			}
		})
	}
}

func TestReconcileEntryReplaysTheSameStopProofAfterTheHeartbeat(t *testing.T) {
	t.Parallel()
	f := newStoppedWriter(t)
	f.serveHeartbeat(map[string]any{"local_worktree_id": f.localID, "reason": "owner_mismatch"})
	released := f.worktreeAck(f.localID, "unclaimed", "released")
	f.Handle("POST", "/api/v2/instances/"+f.instance+"/worktree-claims/release", "worktree-release",
		controltest.Script(controltest.Reply{Status: 500}, controltest.JSON(200, released)))

	if _, _, err := heartbeatOnce(testContext(t), f.rt); err != nil {
		t.Fatal(err)
	}
	var order []string
	var releases [][]byte
	for _, call := range f.Calls() {
		switch {
		case strings.HasSuffix(call.Path, "/heartbeat"):
			order = append(order, "heartbeat")
			if !strings.Contains(string(call.Body), `"owner_run_id":"`+f.spec.runID+`"`) {
				t.Errorf("heartbeat does not report the unacknowledged writer claim: %s", call.Body)
			}
		case strings.HasSuffix(call.Path, "/release"):
			order = append(order, "release")
			releases = append(releases, call.Body)
		}
	}
	if strings.Join(order, ",") != "release,heartbeat,release" || string(releases[0]) != string(releases[1]) {
		t.Fatalf("order = %v, replays = %s", order, releases)
	}
	if f.pendingReleases(t) != 0 || len(f.locks(t)) != 0 {
		t.Fatalf("acknowledged release left pending=%d locks=%+v", f.pendingReleases(t), f.locks(t))
	}
}

func TestReconcileNeverReleasesAStartedWriterWithoutStopProof(t *testing.T) {
	t.Parallel()
	f := newRunFixture(t, "writer")
	ctx := testContext(t)
	admission := statetest.AdmitWriter(t, f.rt.store, state.AdmissionJournal{WorktreeID: f.localID}, f.spec.runID)
	if err := f.rt.store.SetWriterLaunch(ctx, f.localID, f.spec.runID, admission.ClaimID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.store.MarkWorktreesReported(ctx, []string{f.localID}, utcNow()); err != nil {
		t.Fatal(err)
	}
	f.serveHeartbeat(map[string]any{"local_worktree_id": f.localID, "reason": "owner_mismatch"})
	ack, _, err := heartbeatOnce(ctx, f.rt)
	if err != nil || len(ack.Reconcile) != 1 {
		t.Fatalf("ack = %+v, %v", ack, err)
	}
	if stops := len(f.Calls("/worktree-claims/")); stops != 0 || len(f.locks(t)) != 1 {
		t.Fatalf("unproven writer released: stops=%d locks=%+v", stops, f.locks(t))
	}
}
