package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func prelaunchTransitionID(runID string) string {
	return "prelaunch-" + sha256Hex([]byte(runID))[:32]
}

// failUnlaunchedRun journals End before the separate no-launch proof. The
// latter must remain durable even if the End response is lost; recovery will
// retry the same End first. A launch barrier forbids this transition.
func failUnlaunchedRun(ctx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
	defer cancel()
	return settleNeverLaunched(ctx, rt, admitted)
}

func settleNeverLaunched(ctx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun) error {
	var a state.AdmissionJournal
	if admitted.AccessMode == "writer" {
		var err error
		var found bool
		a, found, err = rt.store.PendingAdmission(ctx, admitted.ClaimID)
		if err != nil {
			return err
		}
		if !found || a.RunID != admitted.RunID || a.WorktreeID != admitted.LocalWorktreeID {
			return state.ErrWorktreeLockOwner
		}
	}
	transitionID := prelaunchTransitionID(admitted.RunID)
	endBody, outboxID, err := journalInteractiveTerminal(ctx, rt, admitted, transitionID, "failed")
	if err != nil {
		return err
	}
	endErr := deliverInteractiveTerminal(ctx, rt, admitted, transitionID, outboxID, endBody)
	if admitted.AccessMode != "writer" {
		return endErr
	}
	if len(a.NoLaunchBody) == 0 {
		raw, err := json.Marshal(gen.NoLaunchStop{
			SchemaVersion: "symmetry.v2.no_launch_stop", LocalWorktreeId: a.WorktreeID,
			RunId: a.RunID, ClaimId: a.ClaimID,
		})
		if err != nil {
			return errors.Join(endErr, err)
		}
		a.NoLaunchBody, err = rt.scrubStructured(raw)
		if err != nil {
			return errors.Join(endErr, err)
		}
		// If delivery consumed the timeout the local stop must still persist.
		journalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
		defer cancel()
		if err := rt.store.RecordNoLaunchStop(journalCtx, a.WorktreeID, a.RunID, a.ClaimID, a.NoLaunchBody); err != nil {
			return errors.Join(endErr, err)
		}
	}
	if endErr != nil && !replay.IsTerminalGraceExpired(endErr) {
		return endErr
	}
	if _, err := rt.client.StopUnlaunchedWorktree(ctx, rt.token, rt.instanceID(), a.WorktreeID, a.NoLaunchBody); err != nil {
		return fmt.Errorf("no-launch stop for run %s (journaled): %w", a.RunID, classifyStopRejection(err))
	}
	return rt.store.AckNoLaunchStop(ctx, a)
}

// Replay admitted attempts only while they have no launch barrier. The OS
// guard prevents recovery from cancelling a live command between reservation,
// admission and process launch. Crash before the initial Admit ACK requires
// replay of the verbatim request; crash after binding needs only instance auth.
func recoverWriterAdmissions(ctx context.Context, rt *daemonRuntime) (int, error) {
	pending, err := rt.store.PendingAdmissions(ctx)
	if err != nil {
		return 0, err
	}
	var settled int
	var failures []error
	for _, candidate := range pending {
		if ctx.Err() != nil {
			return settled, errors.Join(append(failures, ctx.Err())...)
		}
		guard, err := admissionGuard(rt, candidate.Selection)
		if errors.Is(err, oslock.ErrHeld) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		didSettle, err := recoverWriterAdmission(ctx, rt, candidate.ClaimID)
		_ = guard.Release()
		if err != nil {
			failures = append(failures, err)
		} else if didSettle {
			settled++
		}
	}
	return settled, errors.Join(failures...)
}

func recoverWriterAdmission(ctx context.Context, rt *daemonRuntime, claimID string) (bool, error) {
	a, found, err := rt.store.PendingAdmission(ctx, claimID)
	if err != nil || !found {
		return false, err
	}
	var admitted *control.AdmittedRun
	if a.RunID == "" {
		admitted, err = deliverAdmission(ctx, rt, a)
		if err != nil {
			return false, err
		}
	} else {
		admitted = &control.AdmittedRun{RunID: a.RunID, ClaimID: a.ClaimID, LocalWorktreeID: a.WorktreeID, AccessMode: "writer"}
	}
	return admitted.AccessMode == "writer", settleNeverLaunched(ctx, rt, admitted)
}
