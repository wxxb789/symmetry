package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

func prelaunchTransitionID(runID string) string {
	return "prelaunch-" + sha256Hex([]byte(runID))[:32]
}

// settleNeverLaunched journals End before the separate no-launch proof. The
// latter must remain durable even if the End response is lost; recovery will
// retry the same End first. A launch barrier forbids this transition unless the
// live owner passes childless: its supervisor confirmed that no process existed
// but lowering the barrier failed.
func (e *Engine) settleNeverLaunched(ctx context.Context, admitted *control.AdmittedRun, childless bool) error {
	var a state.AdmissionJournal
	record := e.Store.RecordNoLaunchStop
	if admitted.AccessMode == "writer" {
		var err error
		var found bool
		a, found, err = e.Store.PendingAdmission(ctx, admitted.ClaimID)
		if err != nil {
			return err
		}
		if !found && childless {
			if a, found, err = e.launchingAdmission(ctx, admitted.ClaimID); err != nil {
				return err
			}
			record = e.Store.RecordFailedLaunchStop
		}
		if !found || a.RunID != admitted.RunID || a.WorktreeID != admitted.LocalWorktreeID {
			return state.ErrWorktreeLockOwner
		}
	}
	message, err := terminalMessage(admitted, prelaunchTransitionID(admitted.RunID), "failed")
	if err != nil {
		return err
	}
	endEntry, err := e.journalTerminal(ctx, message)
	if err != nil {
		return err
	}
	endErr := e.sendTerminal(ctx, admitted.RunID, endEntry)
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
		a.NoLaunchBody, err = e.Scrub(raw)
		if err != nil {
			return errors.Join(endErr, err)
		}
		// If delivery consumed the timeout the local stop must still persist.
		journalCtx, cancel := supervise.Detached(ctx)
		defer cancel()
		if err := record(journalCtx, a.WorktreeID, a.RunID, a.ClaimID, a.NoLaunchBody); err != nil {
			return errors.Join(endErr, err)
		}
	}
	if endErr != nil && !outbox.IsTerminalGraceExpired(endErr) {
		return endErr
	}
	if _, err := e.Control.StopUnlaunchedWorktree(ctx, e.Token, e.InstanceID, a.WorktreeID, a.NoLaunchBody); err != nil {
		return fmt.Errorf("no-launch stop for run %s (journaled): %w", a.RunID, classifyStopRejection(err))
	}
	return e.Store.AckNoLaunchStop(ctx, a)
}

// Replay admitted attempts only while they have no launch barrier. The OS
// guard prevents recovery from cancelling a live command between reservation,
// admission and process launch. Crash before the initial Admit ACK requires
// replay of the verbatim request; crash after binding needs only instance auth.
func (e *Engine) recoverWriterAdmissions(ctx context.Context, out io.Writer) (int, error) {
	// Launching rows have no Stop Fact, so recovery only reports them.
	strandedErr := e.reportStrandedWriters(ctx, out)
	pending, err := e.Store.PendingAdmissions(ctx)
	if err != nil {
		return 0, errors.Join(strandedErr, err)
	}
	var settled int
	failures := []error{strandedErr}
	for _, candidate := range pending {
		if ctx.Err() != nil {
			return settled, errors.Join(append(failures, ctx.Err())...)
		}
		guard, err := e.admissionGuard(candidate.Selection)
		if errors.Is(err, oslock.ErrHeld) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		didSettle, err := e.recoverWriterAdmission(ctx, candidate.ClaimID)
		_ = guard.Release()
		if err != nil {
			failures = append(failures, err)
		} else if didSettle {
			settled++
		}
	}
	return settled, errors.Join(failures...)
}

func (e *Engine) recoverWriterAdmission(ctx context.Context, claimID string) (bool, error) {
	a, found, err := e.Store.PendingAdmission(ctx, claimID)
	if err != nil || !found {
		return false, err
	}
	var admitted *control.AdmittedRun
	if a.RunID == "" {
		admitted, err = e.deliverAdmission(ctx, a)
		if err != nil {
			return false, err
		}
	} else {
		admitted = &control.AdmittedRun{RunID: a.RunID, ClaimID: a.ClaimID, LocalWorktreeID: a.WorktreeID, AccessMode: "writer"}
	}
	return admitted.AccessMode == "writer", e.settleNeverLaunched(ctx, admitted, false)
}
