package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

// Distinguishes a failed abort write from an unknown native owner: only exact missing/closed
// readback proves the abort; every other outcome retains workspace and reconciliation state.
func (daemon *daemon) resolveCancelledNativeStartAbortFailure(key state.RunKey, sessionKey state.GoalSessionKey, cause error) error {
	observed, readErr := daemon.loadGoalSession(sessionKey)
	if state.IsNotFound(readErr) || (readErr == nil && goalSessionClosed(observed)) {
		return nil
	}
	retentionErr := daemon.retainUnknownGoalLaunchWorkspaceChecked(key)
	uncertainErr := daemon.markGoalSessionUncertain(sessionKey, boundedGoalSessionUncertainReason("cancelled native Goal launch abort outcome is unproven: "+errorText(cause)))
	resolved, resolveErr := daemon.loadGoalSession(sessionKey)
	if state.IsNotFound(resolveErr) || (resolveErr == nil && goalSessionClosed(resolved)) {
		return nil
	}
	if resolveErr == nil && resolved.NeedsReconciliation() {
		resolveErr = errors.New("Goal session remains unresolved after cancelled-start abort failure")
	}
	if readErr != nil && !state.IsNotFound(readErr) {
		readErr = fmt.Errorf("read Goal session after cancelled-start abort failure: %w", readErr)
	} else {
		readErr = nil
	}
	if resolveErr != nil && !state.IsNotFound(resolveErr) {
		resolveErr = fmt.Errorf("read Goal session after cancelled-start uncertainty persistence: %w", resolveErr)
	}
	return errors.Join(cause, retentionErr, readErr, uncertainErr, resolveErr)
}

// Resolves a failed pre-native write by exact readback: only a missing or closed journal proves
// no native owner remains; every ambiguous outcome retains the workspace for recovery.
func (daemon *daemon) compensatePreNativeGoalLaunchFailure(key state.RunKey, sessionKey state.GoalSessionKey, cause error) error {
	observed, readErr := daemon.store.LoadGoalSession(sessionKey)
	if state.IsNotFound(readErr) || (readErr == nil && goalSessionClosed(observed)) {
		return taskResultFailure(protocol.TaskResultReasonProcessFailure, cause)
	}
	if readErr != nil {
		daemon.retainUnknownGoalLaunchWorkspace(key)
		return taskResultFailure(protocol.TaskResultReasonUnknownOutcome, errors.Join(cause, fmt.Errorf("read Goal session after pre-native failure: %w", readErr)))
	}

	abortErr := daemon.abortGoalSessionLaunchBeforeNativeStart(sessionKey)
	if abortErr == nil {
		return taskResultFailure(protocol.TaskResultReasonProcessFailure, cause)
	}
	resolved, resolveErr := daemon.store.LoadGoalSession(sessionKey)
	if state.IsNotFound(resolveErr) || (resolveErr == nil && goalSessionClosed(resolved)) {
		return taskResultFailure(protocol.TaskResultReasonProcessFailure, cause)
	}
	if resolveErr == nil {
		uncertainErr := daemon.markGoalSessionUncertain(sessionKey, "pre-native Goal session compensation is unproven")
		if uncertainErr == nil {
			resolved, resolvedErr := daemon.store.LoadGoalSession(sessionKey)
			if state.IsNotFound(resolvedErr) || (resolvedErr == nil && goalSessionClosed(resolved)) {
				return taskResultFailure(protocol.TaskResultReasonProcessFailure, cause)
			}
			if resolvedErr != nil {
				resolveErr = resolvedErr
			} else {
				resolveErr = errors.New("Goal session remains unresolved after uncertainty compensation")
			}
		} else {
			resolveErr = uncertainErr
		}
	}
	daemon.retainUnknownGoalLaunchWorkspace(key)
	return taskResultFailure(protocol.TaskResultReasonUnknownOutcome, errors.Join(cause, fmt.Errorf("abort pre-native Goal session: %w", abortErr), fmt.Errorf("read Goal session after compensation: %w", resolveErr)))
}

// Releases a retained resume turn when the daemon rejected Adapter.Start locally: the
// predecessor stop certificate proves that no new native turn was running.
func (daemon *daemon) settleCancelledResumeBeforeNativeStart(ctx context.Context, key state.RunKey, sessionKey state.GoalSessionKey) error {
	if _, err := daemon.store.MarkGoalSessionResumeNativeStopped(sessionKey); err != nil {
		return err
	}
	daemon.mu.Lock()
	active := daemon.running[key]
	commandID := ""
	if active != nil {
		commandID = active.cancelCommandID
	}
	daemon.mu.Unlock()
	if commandID == "" {
		return nil
	}
	if !daemon.queueCancellationReceipt(ctx, key, commandID) {
		return errors.New("queue cancelled terminal after retained resume pre-start rejection")
	}
	return nil
}

// acknowledgeExpiredNativeStartCancellation preserves a cancellation command
// accepted before the lease watchdog won the native-start race.
func (daemon *daemon) acknowledgeExpiredNativeStartCancellation(ctx context.Context, key state.RunKey) error {
	daemon.mu.Lock()
	active := daemon.running[key]
	commandID := ""
	if active != nil {
		commandID = active.cancelCommandID
	}
	daemon.mu.Unlock()
	return daemon.acknowledgeExpiredNativeStartCancellationCommand(ctx, key, commandID)
}

// Closes a session returned while cancellation owned the start-publication race: a failed
// close is retried independently, while this owner still captures usage and the terminal outcome.
func (daemon *daemon) settleCancelledNativeStart(ctx context.Context, key state.RunKey, sessionKey state.GoalSessionKey, localHandleID string, session harness.Session, discardAttach bool, abortFresh bool) (bool, error) {
	daemon.eventReceiptMu.Lock()
	daemon.mu.Lock()
	active := daemon.running[key]
	if active == nil || active.nativeSession != session || !active.cancelled || active.cancelCommandID == "" || active.stale || active.nativeStartLeaseExpired || active.terminal || active.terminalizing != 0 {
		daemon.mu.Unlock()
		daemon.eventReceiptMu.Unlock()
		return false, nil
	}
	commandID := active.cancelCommandID
	if active.nativeStartTerminalObserved {
		renewCancel := active.settleCancelledStartWithObservedTerminal(commandID)
		daemon.mu.Unlock()
		daemon.eventReceiptMu.Unlock()
		if renewCancel != nil {
			renewCancel()
		}
		daemon.waitForNativeRun(daemon.failedStartFinalizationContext(), key, active, session)
		return true, nil
	}
	ownerClaim := active.claimSettlementOwner(false)
	renewCancel := active.endNativeStartPublicationWithRenewal()
	daemon.mu.Unlock()
	daemon.eventReceiptMu.Unlock()
	if renewCancel != nil {
		renewCancel()
	}
	if session == nil {
		defer daemon.releaseNativeTerminalOwner(key, active, ownerClaim)
	}
	var discardErr error
	var closeErr error
	if discardAttach {
		if err := daemon.discardUnreadyGoalSessionAttachDelivery(key, localHandleID); err != nil {
			discardErr = fmt.Errorf("discard unready native Goal session attach: %w", err)
		}
	}
	if session == nil {
		if !abortFresh {
			return true, errors.Join(discardErr, errors.New("cancelled native Goal start has no session compensation"))
		}
		if err := daemon.abortGoalSessionLaunchBeforeNativeStart(sessionKey); err != nil {
			abortErr := fmt.Errorf("abort cancelled native Goal launch: %w", err)
			if resolveErr := daemon.resolveCancelledNativeStartAbortFailure(key, sessionKey, abortErr); resolveErr != nil {
				return true, errors.Join(discardErr, resolveErr)
			}
		}
	} else {
		closeErr = daemon.abandonGoalSession(sessionKey, session, true, errors.New("native Goal start was cancelled after publication"))
	}
	if daemon.finishAttachedStart(key) {
		daemon.signalOutbox()
	}
	if session != nil {
		finalContext, cancel := context.WithTimeout(daemon.failedStartFinalizationContext(), controlRequestLimit)
		finalResult, finalWaitErr := session.Wait(finalContext)
		cancel()
		terminalErr := errors.Join(finalWaitErr, closeErr)
		terminalDiagnosticErr := terminalErr
		if terminalErr != nil {
			terminalDiagnosticErr = errors.Join(discardErr, terminalErr)
		}
		daemon.mu.Lock()
		if daemon.running[key] == active {
			active.recordNativeCancelObserved(commandID, false, false)
			active.recordNativeCancelTerminateErr(terminalDiagnosticErr)
		}
		daemon.mu.Unlock()
		var usageResult *harness.TaskResult
		if finalWaitErr == nil {
			usageResult = &finalResult
		}
		usage, shouldQueue, usageErr := daemon.prepareNativeGoalUsage(key, usageResult)
		var usageCopy *protocol.Usage
		if usageErr == nil && shouldQueue {
			daemon.rememberNativeFinalUsage(key, active, usage)
			usageCopy = &usage
		}
		if usageErr == nil {
			usageErr = daemon.queueNativeGoalUsageSettlement(key, active, ownerClaim, finalResult, finalWaitErr, closeErr, usageCopy)
		}
		if usageErr != nil {
			daemon.deferNativeUsageRetry(key, active, ownerClaim, finalResult, finalWaitErr, closeErr, usageCopy, !shouldQueue, usageErr)
			daemon.finishDeferredCommand(commandKey{run: key, id: commandID}, false)
			if terminalErr == nil {
				return true, discardErr
			}
			return true, nil
		}
		if terminalErr != nil || nativeProcessOutputFailure(finalResult.Process) != nil {
			daemon.completeNativeRunAfterUsageOwned(context.WithoutCancel(ctx), key, active, ownerClaim, finalResult, finalWaitErr, closeErr, false)
			latest, loadErr := daemon.store.LoadJournal(key)
			acknowledged := loadErr == nil && hasPendingCommandAcknowledgement(latest, commandID)
			daemon.finishDeferredCommand(commandKey{run: key, id: commandID}, acknowledged)
			return true, nil
		}
	}
	settlementContext := context.WithoutCancel(ctx)
	if !daemon.queueCancellationReceipt(settlementContext, key, commandID) {
		return true, errors.Join(discardErr, errors.New("queue cancelled terminal after native Goal start"))
	}
	daemon.finishDeferredCommand(commandKey{run: key, id: commandID}, true)
	daemon.releaseNativeTerminalOwner(key, active, ownerClaim)
	return true, discardErr
}

func (daemon *daemon) publishNativeCloseRetrySuccess(key state.RunKey, expected *runningRun, session harness.Session) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active != expected || active.nativeSession != session {
		return
	}
	active.publishCloseRetrySuccess()
}

func (daemon *daemon) publishNativeCloseRetryAfterEvidence(key state.RunKey, active *runningRun, session harness.Session, goalSession state.GoalSessionKey, reason string, markUncertain bool) error {
	retentionErr := daemon.retainUnknownGoalLaunchWorkspaceChecked(key)
	var uncertaintyErr error
	if markUncertain {
		_, uncertaintyErr = daemon.store.MarkGoalSessionUncertain(goalSession, boundedGoalSessionUncertainReason(reason))
	}
	// Publish retry only after all recovery evidence has been attempted. A
	// concurrent final waiter then observes the actual close/accounting flags.
	daemon.requireNativeSessionCloseRetry(key, session)
	return errors.Join(retentionErr, uncertaintyErr)
}

// retainUnknownGoalLaunchWorkspace prevents cleanup from deleting a worktree
// that an unconfirmed native transport may still be modifying.
func (daemon *daemon) retainUnknownGoalLaunchWorkspace(key state.RunKey) {
	if err := daemon.retainUnknownGoalLaunchWorkspaceChecked(key); err != nil && daemon.log != nil {
		daemon.log.Error("retain_unknown_goal_workspace_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
	}
}

func (daemon *daemon) retainUnknownGoalLaunchWorkspaceChecked(key state.RunKey) error {
	daemon.rememberWorkspaceRetention(key)
	if _, err := daemon.store.RetainWorkspace(key); err != nil {
		return fmt.Errorf("persist workspace retention: %w", err)
	}
	return nil
}

func (daemon *daemon) queueNativeEvent(key state.RunKey, event harness.Event) error {
	at := event.At
	if at.IsZero() {
		at = daemon.now()
	}
	if event.Kind == harness.EventUsageObserved {
		if observation, ok := parseNativeUsageSnapshot(event.Payload); ok {
			observation.ObservedAt = at.UTC()
			journal, observationErr := daemon.store.RecordNativeUsageObservation(key, observation)
			if observationErr != nil {
				observed, loadErr := daemon.store.LoadJournal(key)
				if loadErr != nil || observed.NativeUsageObservation == nil || !observed.NativeUsageObservation.Covers(observation) {
					return errors.Join(observationErr, loadErr)
				}
				journal = observed
			}
			daemon.mu.Lock()
			if active := daemon.running[key]; active != nil && active.goalSession != nil {
				retained := journal.NativeUsageObservation
				if retained != nil {
					retainedCopy := *retained
					active.goalUsageObservation = &retainedCopy
					usage := usageFromNativeObservation(retainedCopy)
					active.goalUsage = &usage
					active.goalUsageAt = retainedCopy.ObservedAt.UTC()
					active.goalCachedInputTokens = retainedCopy.CachedInputTokens
				}
				active.goalUsageHasCached = true
			}
			daemon.mu.Unlock()
		}
	}
	payload := event.Payload
	if len(payload) == 0 || !json.Valid(payload) {
		encoded, err := json.Marshal(map[string]any{
			"native_kind": string(event.Kind), "code": event.Code, "message": event.Message,
			"data": string(event.Data), "diagnostic": event.Diagnostic,
		})
		if err != nil {
			return err
		}
		payload = encoded
	}
	var (
		cloneRun    *linuxCloneRun
		cloneResult *protocol.TaskResult
	)
	if event.Kind == harness.EventTaskResult {
		daemon.mu.Lock()
		if active := daemon.running[key]; active != nil {
			cloneRun = active.linuxClone
		}
		daemon.mu.Unlock()
		if cloneRun != nil {
			result, err := protocol.ParseTaskResult(payload)
			if err != nil {
				return fmt.Errorf("parse Linux clone TaskResult before durable event delivery: %w", err)
			}
			cloneRun.mu.Lock()
			duplicate := cloneRun.taskResult != nil
			cloneRun.mu.Unlock()
			if duplicate {
				return errors.New("Linux clone native session emitted more than one TaskResult")
			}
			cloneResult = &result
		}
	}
	if err := daemon.queueEvent(key, string(event.Kind), payload, at); err != nil {
		return err
	}
	if cloneResult != nil {
		daemon.mu.Lock()
		active := daemon.running[key]
		stillOwned := active != nil && active.linuxClone == cloneRun
		daemon.mu.Unlock()
		if !stillOwned {
			return errors.New("Linux clone run owner changed while persisting its TaskResult")
		}
		cloneRun.mu.Lock()
		defer cloneRun.mu.Unlock()
		if cloneRun.taskResult != nil {
			return errors.New("Linux clone native session emitted more than one persisted TaskResult")
		}
		copy := *cloneResult
		cloneRun.taskResult = &copy
	}
	return nil
}

func nativeTurnTerminalObserved(err error) bool {
	return err == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded))
}

// Deliberately treats a native TaskResult, not app-server process exit, as terminal execution
// truth: it settles the bounded Task only, and a Goal outcome still needs acceptance.
func (daemon *daemon) waitForNativeRun(ctx context.Context, key state.RunKey, active *runningRun, session harness.Session) {
	staged, isStaged := session.(harness.StagedSession)
	waitContext := ctx
	stopWaitDeadline := func() {}
	daemon.mu.Lock()
	deadline := active.nativeDeadline
	admission := active.goalAdmission
	if admission != nil {
		admissionCopy := *admission
		admission = &admissionCopy
		// A close retry can clear the live session while this waiter blocks on the final result:
		// retain the admitted context instead of rereading mutable active state.
		active.nativeFinalAdmission = &admissionCopy
	}
	prepared := active.prepared
	daemon.mu.Unlock()
	if !deadline.IsZero() {
		waitContext, stopWaitDeadline = context.WithDeadline(ctx, deadline)
	}
	var result harness.TaskResult
	var waitErr error
	ownerClaim := uint64(0)
	if isStaged {
		// A retained app-server stays alive after turn/completed. WaitTurn is the
		// close permission only; it must never expose an early TaskResult.
		waitErr = staged.WaitTurn(waitContext)
	} else {
		// Non-staged sessions keep the physical Wait behavior.
		result, waitErr = session.Wait(waitContext)
	}
	if nativeTurnTerminalObserved(waitErr) {
		// Both a valid terminal and a terminal validation failure are observations of this turn:
		// reserve before Close so late cancellation or lease expiry cannot replace either.
		if claim, owned := daemon.nativeStartTerminalOwnerClaim(key, active); owned {
			ownerClaim = claim
		} else {
			claim, reserved := daemon.reserveNativeObservedTerminalClaim(key, active)
			if !reserved {
				stopWaitDeadline()
				return
			}
			ownerClaim = claim
		}
	}
	stopWaitDeadline()
	if !isStaged && errors.Is(waitErr, context.DeadlineExceeded) {
		// The session remains live because its process context is not the wait deadline:
		// interrupt before Close's final process stop so an elapsed admission cannot progress.
		interruptContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, interruptErr := session.Control(interruptContext, harness.ControlRequest{Kind: harness.ControlCancel})
		cancel()
		if interruptErr != nil {
			waitErr = errors.Join(waitErr, fmt.Errorf("interrupt native turn at deadline: %w", interruptErr))
		}
	}
	closeErr := daemon.closeNativeGoalSession(key, active, session)
	if isStaged {
		// Close joins the adapter watcher, but retain a bounded final Wait as a
		// second barrier for deferred interrupt classification and process truth.
		finalContext, cancel := context.WithTimeout(daemon.failedStartFinalizationContext(), controlRequestLimit)
		finalResult, finalWaitErr := session.Wait(finalContext)
		cancel()
		if finalWaitErr != nil {
			waitErr = errors.Join(waitErr, fmt.Errorf("wait native final result: %w", finalWaitErr))
		} else {
			result = finalResult
		}
	}
	if ownerClaim == 0 {
		if claim, owned := daemon.nativeStartTerminalOwnerClaim(key, active); owned {
			ownerClaim = claim
		} else {
			claim, reserved := daemon.reserveNativeTerminalClaim(key, active)
			if !reserved {
				return
			}
			ownerClaim = claim
		}
	}

	if waitErr == nil && closeErr == nil {
		if err := daemon.verifyNativeTaskResultSubject(ctx, key, prepared, admission, &result); err != nil {
			waitErr = err
		}
	}
	usage, shouldQueue, usageErr := daemon.prepareNativeGoalUsage(key, &result)
	var usageForSettlement *protocol.Usage
	if shouldQueue {
		daemon.rememberNativeFinalUsage(key, active, usage)
		usageForSettlement = &usage
	}
	if usageErr == nil {
		usageErr = daemon.queueNativeGoalUsageSettlement(key, active, ownerClaim, result, waitErr, closeErr, usageForSettlement)
	}
	if usageErr != nil {
		daemon.deferNativeUsageRetry(key, active, ownerClaim, result, waitErr, closeErr, usageForSettlement, !shouldQueue, usageErr)
		return
	}
	daemon.completeNativeRunAfterUsageOwned(ctx, key, active, ownerClaim, result, waitErr, closeErr, false)
}

func (daemon *daemon) completeNativeRunAfterUsage(ctx context.Context, key state.RunKey, active *runningRun, result harness.TaskResult, waitErr, closeErr error, usageRetryCompletion bool) {
	daemon.mu.Lock()
	ownerClaim := uint64(0)
	if daemon.running[key] == active && active != nil {
		ownerClaim = active.nativeTerminalOwnerClaim
	}
	daemon.mu.Unlock()
	daemon.completeNativeRunAfterUsageOwned(ctx, key, active, ownerClaim, result, waitErr, closeErr, usageRetryCompletion)
}

func (daemon *daemon) finalizeNativeRunTerminalQueued(key state.RunKey, active *runningRun, ownerClaim uint64) {
	daemon.mu.Lock()
	if daemon.running[key] == active {
		active.markUsageFinalized()
	}
	daemon.mu.Unlock()
	if err := daemon.clearNativeUsageRecoveryBarrier(key); err != nil && daemon.log != nil {
		daemon.log.Error("clear_native_usage_recovery_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
	}
	daemon.releaseNativeTerminalOwner(key, active, ownerClaim)
}

func (daemon *daemon) completeNativeRunAfterUsageOwned(ctx context.Context, key state.RunKey, active *runningRun, ownerClaim uint64, result harness.TaskResult, waitErr, closeErr error, usageRetryCompletion bool) {
	settlementDone := false
	if usageRetryCompletion {
		defer func() {
			cleanupReady := false
			staleCleanup := false
			retryCurrent := false
			daemon.mu.Lock()
			if daemon.running[key] == active && active.nativeUsageRetryOwnerClaim == ownerClaim && (settlementDone || nativeTerminalOwnedBy(active, ownerClaim)) {
				retryCurrent = true
				active.finishUsageRetryInFlight(settlementDone)
				cleanupReady = settlementDone && !active.cleanupBlocked
				staleCleanup = cleanupReady && active.stale
			}
			daemon.mu.Unlock()
			if !retryCurrent {
				return
			}
			if !settlementDone {
				daemon.signalOutboxFor(key)
			} else if staleCleanup {
				daemon.releaseRun(key)
			} else if cleanupReady {
				daemon.releaseCleanupAfterProcessExit(key)
			}
		}()
	}
	daemon.mu.Lock()
	ownerCurrent := daemon.running[key] == active && active != nil && !active.nativeUsageFinalized && nativeTerminalOwnedBy(active, ownerClaim) &&
		(!usageRetryCompletion || active.nativeUsageRetryOwnerClaim == ownerClaim)
	daemon.mu.Unlock()
	if !ownerCurrent {
		return
	}
	active.inputMu.Lock()
	daemon.mu.Lock()
	if daemon.running[key] != active || active.nativeUsageFinalized || !nativeTerminalOwnedBy(active, ownerClaim) ||
		(usageRetryCompletion && active.nativeUsageRetryOwnerClaim != ownerClaim) {
		daemon.mu.Unlock()
		active.inputMu.Unlock()
		return
	}
	if !usageRetryCompletion && (active.nativeUsageRetryPending || active.nativeUsageRetryInFlight) {
		// A newer accounting retry owns terminal publication. An older completion
		// must not clear its durable recovery barrier or publish stale close state.
		daemon.mu.Unlock()
		active.inputMu.Unlock()
		return
	}
	admission := active.nativeFinalAdmission
	if admission == nil && active.goalAdmission != nil {
		admissionCopy := *active.goalAdmission
		admission = &admissionCopy
	}
	cancelled := active.cancelled
	stale := active.stale
	nativeTerminalOwner := nativeTerminalOwnedBy(active, ownerClaim)
	nativeCancelCommandID := active.nativeCancelCommandID
	nativeCancelTerminalObserved := active.nativeCancelTerminalObserved
	nativeCancelRejected := active.nativeCancelRejected
	nativeCancelTerminateErr := active.nativeCancelTerminateErr
	// Renewal stays closed until releaseRun, even if terminal persistence needs another pass.
	active.clearUsageRetryBeforePublication(usageRetryCompletion)
	daemon.mu.Unlock()
	if stale {
		active.inputMu.Unlock()
		_, err := daemon.persistStaleAndEnqueueCleanup(key)
		if err != nil {
			if daemon.log != nil {
				daemon.log.Warn("persist_native_terminal_stale_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
			}
			return
		}
		daemon.releaseNativeTerminalOwner(key, active, ownerClaim)
		daemon.mu.Lock()
		cleanupBlocked := active.cleanupBlocked
		daemon.mu.Unlock()
		if !cleanupBlocked {
			daemon.releaseRun(key)
		}
		settlementDone = true
		return
	}
	if nativeCancelCommandID != "" && nativeCancelTerminalObserved {
		active.inputMu.Unlock()
		stateName, payload := nativeTerminalPayload(result, admission, waitErr, closeErr)
		outcome := "failed"
		if nativeCancelRejected {
			outcome = "rejected"
		}
		terminalQueued := daemon.queueTerminalTransitionAndAcknowledgementWithContext(ctx, key, stateName, payload, nativeCancelCommandID, outcome) == nil
		if !terminalQueued {
			if latest, loadErr := daemon.store.LoadJournal(key); loadErr == nil && durableTerminalPresent(latest) {
				if nativeCancelRejected {
					terminalQueued = daemon.replayOrRejectCancellationAcknowledgement(ctx, key, nativeCancelCommandID, latest)
				} else {
					terminalQueued = daemon.queueCommandAcknowledgementWithContext(ctx, key, nativeCancelCommandID, "failed")
				}
			}
		}
		if terminalQueued {
			settlementDone = true
			daemon.finalizeNativeRunTerminalQueued(key, active, ownerClaim)
		}
		daemon.releaseCleanupAfterProcessExit(key)
		return
	}
	if nativeCancelCommandID != "" {
		active.inputMu.Unlock()
		terminalQueued := false
		if nativeProcessOutputFailure(result.Process) != nil {
			stateName, payload := nativeTerminalPayload(result, admission, waitErr, closeErr)
			outcome := "applied"
			if nativeCancelTerminateErr != nil {
				outcome = "failed"
			}
			terminalQueued = daemon.queueTerminalTransitionAndAcknowledgementWithContext(ctx, key, stateName, payload, nativeCancelCommandID, outcome) == nil
		} else if nativeCancelTerminateErr != nil {
			payload := map[string]string{
				"stage":   "cancel_native",
				"reason":  string(canonicalTaskResultReason(nativeCancelTerminateErr, nil, protocol.TaskResultReasonUnknownOutcome)),
				"summary": "native cancellation failed after durable stop",
				"error":   durableErrorText(nativeCancelTerminateErr),
			}
			terminalQueued = daemon.queueTerminalTransitionAndAcknowledgementWithContext(ctx, key, "failed", payload, nativeCancelCommandID, "failed") == nil
		} else {
			terminalQueued = daemon.queueCancellationReceipt(ctx, key, nativeCancelCommandID)
		}
		if !terminalQueued {
			if latest, loadErr := daemon.store.LoadJournal(key); loadErr == nil && durableTerminalPresent(latest) {
				terminalQueued = daemon.replayOrRejectCancellationAcknowledgement(ctx, key, nativeCancelCommandID, latest)
			}
		}
		if terminalQueued {
			settlementDone = true
			daemon.finalizeNativeRunTerminalQueued(key, active, ownerClaim)
		}
		daemon.releaseCleanupAfterProcessExit(key)
		return
	}
	terminalQueued := false
	if !cancelled || nativeTerminalOwner {
		stateName, payload := nativeTerminalPayload(result, admission, waitErr, closeErr)
		if err := daemon.queueTerminalTransitionWithRetry(ctx, key, stateName, payload); err != nil && daemon.log != nil {
			daemon.log.Error("queue_native_terminal_transition_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
		} else if err == nil {
			terminalQueued = true
		}
	}
	active.inputMu.Unlock()
	if !terminalQueued {
		// A queue conflict can mean another terminal writer won. Read back the
		// durable terminal before retaining this owner forever.
		if latest, loadErr := daemon.store.LoadJournal(key); loadErr == nil && durableTerminalPresent(latest) {
			terminalQueued = true
		}
	}
	if terminalQueued {
		settlementDone = true
		daemon.finalizeNativeRunTerminalQueued(key, active, ownerClaim)
	}
	daemon.releaseCleanupAfterProcessExit(key)
}

func (daemon *daemon) clearNativeProcessDetailsExact(key state.RunKey, pid int, identity string) error {
	if pid <= 0 || strings.TrimSpace(identity) == "" {
		return errors.New("native process stop proof has no persistent identity")
	}
	if _, err := daemon.clearPersistedProcessDetails(key, pid, identity); err != nil {
		return fmt.Errorf("clear native process record after close: %w", err)
	}
	return nil
}

func closeNativeSessionWithStopProof(session harness.Session) (int, string, error) {
	if isNilHarnessSession(session) {
		return 0, "", errors.New("native session is unavailable")
	}
	var pid int
	var identity string
	if staged, ok := session.(harness.StagedSession); ok {
		pid, identity = staged.ProcessDetails()
	}
	var identityErr error
	if pid <= 0 || strings.TrimSpace(identity) == "" {
		identityErr = errors.New("native session does not expose a persistent process identity")
	}
	ctx, cancel := context.WithTimeout(context.Background(), controlRequestLimit)
	defer cancel()
	if err := session.Close(ctx); err != nil {
		return pid, identity, errors.Join(identityErr, err)
	}
	var physical execution.Result
	var waitErr error
	if stopped, ok := session.(harness.StopProofSession); ok {
		// A sticky turn/protocol failure remains authoritative for the terminal
		// result, but cannot negate a separately joined physical stop barrier.
		physical, waitErr = stopped.WaitStopped(ctx)
	} else {
		var result harness.TaskResult
		result, waitErr = session.Wait(ctx)
		physical = result.Process
	}
	if waitErr != nil {
		return pid, identity, errors.Join(identityErr, fmt.Errorf("wait for native process stop after close: %w", waitErr))
	}
	if physical.ContainmentError != nil {
		return pid, identity, errors.Join(identityErr, fmt.Errorf("native process containment after close: %w", physical.ContainmentError))
	}
	if physical.TerminationError != nil {
		return pid, identity, errors.Join(identityErr, fmt.Errorf("native process termination after close: %w", physical.TerminationError))
	}
	return pid, identity, identityErr
}

// One precedence order for failed terminal payloads: a valid semantic TaskResult records the
// turn's own outcome and outranks physical transport/process failures observed afterwards.
func canonicalTaskResultReason(cause error, result *harness.TaskResult, fallback protocol.TaskResultReason) protocol.TaskResultReason {
	if result != nil && result.Semantic != nil && result.Semantic.Kind == protocol.TaskResultFailed && result.Semantic.Reason != nil && result.Semantic.Validate() == nil {
		return *result.Semantic.Reason
	}
	if reason, ok := taskResultFailureReason(cause); ok {
		return reason
	}
	if result != nil && result.Reason != nil {
		return *result.Reason
	}
	return fallback
}

// A native model only proposes the artifact actually present in its daemon-owned worktree: a
// candidate result may advance from admission Subject A to commit B; other kinds stay bound to A.
func (daemon *daemon) verifyNativeTaskResultSubject(ctx context.Context, key state.RunKey, prepared workspace.Prepared, admission *protocol.Admission, result *harness.TaskResult) error {
	if admission == nil {
		return errors.New("native Goal admission is unavailable")
	}
	if key.RunID == "" || key.Generation <= 0 {
		return errors.New("native Subject verification requires an exact RunKey")
	}
	if prepared.Run.RunID != "" || prepared.Run.Generation != 0 {
		if prepared.Run.RunID != key.RunID || prepared.Run.Generation != key.Generation {
			if admission.SessionMode != protocol.SessionModeResume || admission.RequestedSessionID == nil {
				return errors.New("native Subject workspace belongs to a different RunKey")
			}
			session, err := daemon.store.LoadGoalSessionByControlSessionID(*admission.RequestedSessionID)
			if err != nil {
				return fmt.Errorf("load retained native Subject workspace owner: %w", err)
			}
			// Resume rotates execution authority, never the worktree's original owner.
			if session.SessionMode != state.GoalSessionModeResume || session.HarnessKind != string(daemon.harnessCapabilities.Kind) ||
				(daemon.harnessCapabilities.Kind != harness.KindPi && daemon.harnessCapabilities.Kind != harness.KindOMP && daemon.harnessCapabilities.Kind != harness.KindOmO) ||
				session.ResumeSourceStopCertificate == nil || !session.HasVerifiedControlAttachment() || session.NeedsReconciliation() ||
				session.RunID != key.RunID || session.Generation != key.Generation || session.AdmissionID != admission.AdmissionID ||
				session.GoalID != admission.GoalID || session.GoalRevision != admission.GoalRevision ||
				session.WorkItemID != admissionWorkItemIDValue(admission.WorkItemID) || session.RepositoryResourceID != admission.Subject.ResourceID ||
				session.MachineID != daemon.machineID || session.RuntimeID != daemon.runtimeID || session.RuntimeEpoch != daemon.runtimeEpoch ||
				session.WorkspaceOwnerRunKey.RunID != prepared.Run.RunID || session.WorkspaceOwnerRunKey.Generation != prepared.Run.Generation ||
				session.WorkspacePath != prepared.Path || prepared.BindingKey != daemon.config.Runtime.Workspace {
				return errors.New("native Subject workspace does not match the exact retained resume owner")
			}
			fingerprint, err := workspaceFingerprint(ctx, prepared)
			if err != nil {
				return fmt.Errorf("fingerprint retained native Subject workspace: %w", err)
			}
			if fingerprint != session.WorkspaceFingerprint {
				return errors.New("native Subject workspace fingerprint differs from its retained resume owner")
			}
		}
	}
	if result == nil || result.Semantic == nil {
		return nil
	}
	if err := result.Semantic.Validate(); err != nil {
		return fmt.Errorf("validate native task_result: %w", err)
	}
	if err := protocol.ValidateTaskResultForAdmission(*admission, *result.Semantic); err != nil {
		return fmt.Errorf("native task_result is incompatible with admission: %w", err)
	}
	if journal, err := daemon.store.LoadJournal(key); err != nil {
		return fmt.Errorf("load immutable Subject evidence before terminal validation: %w", err)
	} else if journal.LinuxCloneIntent != nil {
		return verifyLinuxCloneTaskResultSubject(journal, key, admission, *result.Semantic)
	} else if journal.LinuxCloneReuseGrant != nil {
		return verifyLinuxCloneReuseTaskResultSubject(journal, key, admission, *result.Semantic)
	}
	subjectWorkspace, ok := daemon.workspace.(goalSubjectWorkspace)
	if !ok {
		return errors.New("workspace service does not support immutable Goal subjects")
	}
	actual, err := subjectWorkspace.DeriveSubject(ctx, prepared, admission.Subject.ResourceID)
	if err != nil {
		return fmt.Errorf("derive native worktree Subject: %w", err)
	}
	if result.Semantic.Subject != actual {
		return errors.New("native task_result Subject does not match the daemon-derived worktree Subject")
	}
	if result.Semantic.Kind != protocol.TaskResultCandidateCompletion && actual != admission.Subject {
		return errors.New("non-candidate native task_result advanced beyond the admitted Subject")
	}
	return nil
}

func verifyLinuxCloneReuseTaskResultSubject(journal state.RunJournal, key state.RunKey, admission *protocol.Admission, result protocol.TaskResult) error {
	grant := journal.LinuxCloneReuseGrant
	if grant == nil || grant.Validate() != nil || grant.RunID != key.RunID || grant.Generation != key.Generation ||
		grant.Source.Intent.ResourceID != admission.Subject.ResourceID ||
		grant.Source.Intent.BaseCommit != admission.Subject.Commit ||
		grant.Source.Intent.BaseTreeDigest != admission.Subject.TreeDigest {
		return errors.New("Linux clone reuse grant differs from the immutable admitted Subject")
	}
	if result.Kind == protocol.TaskResultCandidateCompletion {
		return errors.New("Linux clone reuse candidate promotion is not implemented")
	}
	if result.Subject != admission.Subject {
		return errors.New("non-candidate Linux clone reuse TaskResult differs from its admitted Subject")
	}
	return nil
}

func verifyLinuxCloneTaskResultSubject(journal state.RunJournal, key state.RunKey, admission *protocol.Admission, result protocol.TaskResult) error {
	intent := journal.LinuxCloneIntent
	if intent == nil || intent.Validate() != nil || intent.RunID != key.RunID || intent.Generation != key.Generation ||
		intent.ResourceID != admission.Subject.ResourceID || intent.BaseCommit != admission.Subject.Commit ||
		intent.BaseTreeDigest != admission.Subject.TreeDigest {
		return errors.New("Linux clone intent differs from the immutable admitted Subject")
	}
	if result.Kind != protocol.TaskResultCandidateCompletion {
		if result.Subject != admission.Subject {
			return errors.New("non-candidate Linux clone TaskResult differs from its admitted Subject")
		}
		return nil
	}
	promotion := journal.LinuxClonePromotionReceipt
	if promotion == nil || promotion.Validate() != nil {
		return errors.New("candidate Linux clone TaskResult lacks an A-validated promotion receipt")
	}
	expectedRef, err := authority.LinuxClonePromotionRef(key.RunID, key.Generation)
	if err != nil {
		return err
	}
	if promotion.Ref != expectedRef || result.Subject.ResourceID != intent.ResourceID ||
		result.Subject.Commit != promotion.Commit || result.Subject.TreeDigest != promotion.TreeDigest {
		return errors.New("candidate Linux clone TaskResult differs from the A-promoted commit/tree Subject")
	}
	return nil
}
