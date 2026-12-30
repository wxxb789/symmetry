package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// releaseWriter sends only the exact journaled proof, never an unverified stop.
func (e *Engine) releaseWriter(ctx context.Context, worktreeID, runID, claimID string) error {
	receipt, err := e.Store.WorktreeReleaseFor(ctx, worktreeID, runID)
	if err != nil {
		return err
	}
	if receipt == nil || claimID == "" || receipt.ClaimID != claimID {
		return fmt.Errorf("%w: worktree %s run %s claim %s", state.ErrWorktreeReleaseNotProven, worktreeID, runID, claimID)
	}
	purgeErr := e.purgeStoppedRunEnv(receipt)
	if err := e.sendWorktreeRelease(ctx, receipt); err != nil {
		return errors.Join(purgeErr, err)
	}
	if purgeErr != nil {
		return purgeErr
	}
	return e.Store.AcknowledgeWriterStop(ctx, *receipt)
}

func (e *Engine) purgeStoppedRunEnv(receipt *state.WorktreeRelease) error {
	if err := e.PurgeRunEnv(receipt.OwnerRunID, receipt.LaunchID); err != nil {
		return fmt.Errorf("purge stopped run-env for run %s: %w", receipt.OwnerRunID, err)
	}
	return nil
}

func stopProof(receipt *state.WorktreeRelease) gen.StopProof {
	return gen.StopProof{RunId: receipt.OwnerRunID, ClaimId: receipt.ClaimID, OsMechanism: receipt.OSMechanism, WaitStopped: true}
}

func (e *Engine) sendWorktreeRelease(ctx context.Context, receipt *state.WorktreeRelease) error {
	if !receipt.AcknowledgedAt.IsZero() {
		return nil
	}
	if receipt.ClaimID == "" || receipt.OSMechanism == "" || receipt.Pid <= 0 {
		return state.ErrWorktreeReleaseNotProven
	}
	if lock, found, err := e.Store.WorktreeLockFor(ctx, receipt.WorktreeID); err != nil {
		return err
	} else if found && lock.OwnerRunID == receipt.OwnerRunID && lock.ClaimID != receipt.ClaimID {
		return state.ErrWorktreeLockOwner
	}
	body, err := json.Marshal(gen.WorktreeRelease{
		SchemaVersion: "symmetry.v2.worktree_release", LocalWorktreeId: receipt.WorktreeID, StopProof: stopProof(receipt),
	})
	if err != nil {
		return err
	}
	if _, err := e.Control.ReleaseWorktree(ctx, e.Token, e.InstanceID, receipt.WorktreeID, body); err != nil {
		return fmt.Errorf("worktree release for run %s (journaled): %w", receipt.OwnerRunID, classifyStopRejection(err))
	}
	return nil
}

func classifyStopRejection(err error) error {
	var rejection *control.APIError
	if !errors.As(err, &rejection) || rejection.BodyReadErr != nil || rejection.AmbiguousResponse || rejection.Refreshable() ||
		rejection.Status < 400 || rejection.Status >= 500 {
		return err
	}
	disposition, known := gen.ErrorRetry[gen.ErrorCode(rejection.Code)]
	if requiredStatus := occupancyErrorStatus(gen.ErrorCode(rejection.Code)); !known || (requiredStatus != 0 && rejection.Status != requiredStatus) {
		return fmt.Errorf("unclassified stop response (retain ownership): %w", err)
	}
	if rejection.Code == string(gen.ErrorSwitchInProgress) {
		return fmt.Errorf("stop must be settled by the active switch: %w", err)
	}
	return fmt.Errorf("stop refused (retry=%s; retain ownership): %w", disposition, err)
}

// worktreeReleasePerReceiptTimeout bounds each individual remote release
// request during replay so a single stalled receipt can never consume the
// entire batch/heartbeat budget and starve later receipts.
var worktreeReleasePerReceiptTimeout = 2 * time.Second

// ReplayReleases drains every proven stop Control has not acknowledged, then
// settles admitted writer attempts that never launched. A zero remoteBudget
// leaves the remote pass bounded only by ctx; out, when set, receives one line
// per released stop.
//
// Pass 1 runs strictly locally under ctx (independent of any remote batch
// timeout) across ALL pending receipts: any receipt that still matches (or has
// no conflicting) local lock incarnation has its launch-scoped run-env
// directory purged up front BEFORE any blocking network release request is
// issued, so a slow/stalled/failing release on receipt A can never block local
// cleanup for receipt B.
//
// Pass 2 delivers remote worktree release requests to Control with an
// independent per-receipt timeout (and optional outer remoteBudget) and rotates
// failed receipts via MarkWorktreeReleaseAttempted so a repeatedly stalled head
// receipt never starves later receipts within the same tick or across ticks.
func (e *Engine) ReplayReleases(ctx context.Context, out io.Writer, remoteBudget time.Duration) (int, error) {
	var failures []error
	if pendingEvidence, evErr := e.Store.PendingEvidenceWorktreeReleases(ctx); evErr != nil {
		failures = append(failures, evErr)
	} else {
		evidenceCtx := ctx
		if remoteBudget > 0 {
			var cancel context.CancelFunc
			evidenceCtx, cancel = context.WithTimeout(ctx, remoteBudget)
			defer cancel()
		}
		for i := range pendingEvidence {
			if evidenceCtx.Err() != nil {
				break
			}
			itemCtx, cancel := context.WithTimeout(evidenceCtx, worktreeReleasePerReceiptTimeout)
			_, rErr := e.reconcileEvidence(itemCtx, &pendingEvidence[i])
			cancel()
			if rErr != nil {
				failures = append(failures, rErr)
			}
		}
	}

	pending, err := e.Store.PendingWorktreeReleases(ctx)
	if err != nil {
		return 0, errors.Join(append(failures, err)...)
	}

	type eligibleReceipt struct {
		receipt  state.WorktreeRelease
		purgeErr error
	}
	eligible := make([]eligibleReceipt, 0, len(pending))

	// Pass 1: verify lock incarnation and purge ALL eligible stopped run-env
	// directories locally before making any network calls.
	for _, receipt := range pending {
		if lock, found, err := e.Store.WorktreeLockFor(ctx, receipt.WorktreeID); err != nil {
			failures = append(failures, err)
			continue
		} else if found && lock.OwnerRunID == receipt.OwnerRunID && receipt.ClaimID != lock.ClaimID {
			continue
		}
		purgeErr := e.purgeStoppedRunEnv(&receipt)
		if purgeErr != nil {
			failures = append(failures, purgeErr)
		}
		eligible = append(eligible, eligibleReceipt{receipt: receipt, purgeErr: purgeErr})
	}

	// Pass 2: deliver remote release notifications to Control.
	var batchDeadline time.Time
	if remoteBudget > 0 {
		batchDeadline = time.Now().Add(remoteBudget)
	}
	perReceiptCap := worktreeReleasePerReceiptTimeout
	released := 0
	attempted := 0
	for _, item := range eligible {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		current := item.receipt
		reqTimeout := perReceiptCap
		if !batchDeadline.IsZero() {
			remaining := time.Until(batchDeadline)
			if remaining <= 0 {
				failures = append(failures, context.DeadlineExceeded)
				break
			}
			// Never clip a subsequent receipt to less than a full per-receipt
			// timeout: stop before attempting it so its last_attempt_at stays
			// older than failed receipts in this batch and it runs FIRST with a
			// full per-receipt timeout on the next heartbeat.
			if attempted > 0 && perReceiptCap > 0 && remaining < perReceiptCap {
				failures = append(failures, context.DeadlineExceeded)
				break
			}
			if reqTimeout <= 0 || remaining < reqTimeout {
				reqTimeout = remaining
			}
		}
		attempted++
		reqCtx := ctx
		var cancelReq context.CancelFunc
		if reqTimeout > 0 {
			reqCtx, cancelReq = context.WithTimeout(ctx, reqTimeout)
		}
		sendErr := e.sendWorktreeRelease(reqCtx, &current)
		if cancelReq != nil {
			cancelReq()
		}
		if sendErr != nil {
			_ = e.Store.MarkWorktreeReleaseAttempted(ctx, current.WorktreeID, current.OwnerRunID, current.LaunchID, current.ReceiptID, time.Now().UTC())
			failures = append(failures, sendErr)
			continue
		}
		if item.purgeErr != nil {
			_ = e.Store.MarkWorktreeReleaseAttempted(ctx, current.WorktreeID, current.OwnerRunID, current.LaunchID, current.ReceiptID, time.Now().UTC())
			continue
		}
		if err := e.Store.AcknowledgeWriterStop(ctx, current); err != nil {
			failures = append(failures, err)
			continue
		}
		released++
		if out != nil {
			if _, err := fmt.Fprintf(out, "released %s run %s\n", current.WorktreeID, current.OwnerRunID); err != nil {
				return released, err
			}
		}
	}
	recoveryCtx := ctx
	if !batchDeadline.IsZero() {
		var cancel context.CancelFunc
		recoveryCtx, cancel = context.WithDeadline(ctx, batchDeadline)
		defer cancel()
	}
	settled, recoveryErr := e.recoverWriterAdmissions(recoveryCtx)
	return released + settled, errors.Join(append(failures, recoveryErr)...)
}

// SettleSwitchStop releases the local writer claim proven by a `stop_proof` or
// `switch_completion` body Control durably accepted. It is idempotent.
func (e *Engine) SettleSwitchStop(ctx context.Context, switchID string, body []byte) error {
	var envelope struct {
		StopProof agentswitch.StopProof `json:"stop_proof"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.StopProof.RunId == "" {
		return nil
	}
	attempt, err := e.Store.SwitchSeedAttempt(ctx, switchID)
	if err != nil || attempt == nil || attempt.LocalWorktreeID == "" {
		return err
	}
	// VerifyAndBindEnrollmentScope checks the active scope non-destructively so
	// recover fails closed on empty/mismatched scopes instead of deleting pending rows.
	if err := e.Store.VerifyAndBindEnrollmentScope(ctx, e.EnrollmentScope); err != nil {
		return err
	}
	return e.acknowledgeSwitchStop(ctx, attempt.LocalWorktreeID, envelope.StopProof)
}

// acknowledgeSwitchStop acknowledges the exact local `worktree_releases` row
// (and clears only the matching lock row and stopped run-env dir). A missing or
// mismatching release row is unproven; repeating it is harmless.
func (e *Engine) acknowledgeSwitchStop(ctx context.Context, localWorktreeID string, proof agentswitch.StopProof) error {
	if localWorktreeID == "" || proof.RunId == "" || !proof.WaitStopped {
		return state.ErrWorktreeReleaseNotProven
	}
	release, err := e.Store.WorktreeReleaseFor(ctx, localWorktreeID, proof.RunId)
	if err != nil {
		return err
	}
	if release == nil || release.ClaimID != proof.ClaimId || release.OSMechanism != proof.OsMechanism {
		return state.ErrWorktreeReleaseNotProven
	}
	purgeErr := e.purgeStoppedRunEnv(release)
	return errors.Join(purgeErr, e.Store.AcknowledgeWriterStop(ctx, *release))
}

// ObservedStop returns the wire Stop Proof journaled for exactly this Run and claim.
func (e *Engine) ObservedStop(ctx context.Context, localWorktreeID, runID, claimID string) (gen.StopProof, error) {
	release, err := e.Store.WorktreeReleaseFor(ctx, localWorktreeID, runID)
	if err != nil {
		return gen.StopProof{}, err
	}
	if release == nil || release.OSMechanism == "" || release.Pid <= 0 || release.ClaimID != claimID {
		return gen.StopProof{}, agentswitch.ErrStopUnproven
	}
	return stopProof(release), nil
}
