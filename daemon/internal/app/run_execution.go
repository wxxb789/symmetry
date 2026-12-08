package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

func (daemon *daemon) startAssigned(ctx context.Context, key state.RunKey, assignment protocol.Assignment) {
	prepared := workspace.Prepared{}
	preparedOK := false
	workspacePersisted := false
	handoff := false
	defer func() {
		if handoff {
			return
		}
		if preparedOK && !workspacePersisted {
			return
		}
		if daemon.finishStarting(key, true) {
			daemon.signalOutbox()
			return
		}
		stale := daemon.isStale(key)
		if daemon.isTerminal(key) {
			return
		}
		if stale {
			journal, err := daemon.persistStaleAndEnqueueCleanup(key)
			if err != nil {
				if daemon.log != nil {
					daemon.log.Warn("persist_startup_stale_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
				}
				return
			}
			_ = daemon.scheduleCleanup(context.Background(), journal)
			return
		}
		if preparedOK {
			if journal, err := daemon.persistStaleAndEnqueueCleanup(key); err == nil {
				_ = daemon.scheduleCleanup(context.Background(), journal)
				return
			} else if daemon.log != nil {
				daemon.log.Warn("persist_prepared_startup_stale_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
			}
			return
		}
		daemon.releaseRun(key)
	}()

	journal, err := daemon.store.LoadJournal(key)
	if err == nil {
		if journal.RuntimeID != daemon.runtimeID || journal.ClaimedRuntimeEpoch != daemon.runtimeEpoch || journal.LocalState != "claiming" {
			return
		}
	} else if state.IsNotFound(err) {
		claimID, idErr := daemon.options.newID()
		if idErr != nil {
			daemon.log.Error("generate_claim_id_failed", "error", idErr)
			return
		}
		intent := state.ClaimIntent{Key: key, RuntimeKey: daemon.config.Runtime.RuntimeKey, RuntimeID: daemon.runtimeID, RuntimeEpoch: daemon.runtimeEpoch, ClaimID: claimID, LocalState: "claiming", Work: assignment.Work, WorkspaceBindingKey: daemon.config.Runtime.Workspace}
		journal, err = daemon.store.SaveClaimIntent(intent)
		if err != nil {
			daemon.log.Warn("save_claim_intent_failed", "run_id", assignment.RunID, "error", err)
			return
		}
	} else {
		daemon.log.Warn("load_claim_intent_failed", "run_id", assignment.RunID, "error", err)
		return
	}
	claimStarted := daemon.localNow()
	claim, err := daemon.claimWithRetryUntil(ctx, assignment.RunID, protocol.ClaimRequest{RuntimeID: daemon.runtimeID, RuntimeEpoch: daemon.runtimeEpoch, Generation: assignment.Generation, ClaimID: journal.ClaimID}, assignment.AssignmentExpiresAt, waitForRetry)
	if err != nil {
		if control.IsOwnershipLost(err) {
			daemon.stopRecoveredJournal(journal, "claim ownership lost")
		}
		daemon.log.Warn("claim_failed", "run_id", assignment.RunID, "error", err)
		return
	}
	claim.RequestStartedAt = claimStarted
	localLeaseDeadline := leaseDeadlineAt(claim, claimStarted)
	if linuxNativeRuntimeRequiresGoalAdmission(daemon.config.Runtime.HarnessKind) {
		localLeaseDeadline = daemon.claimLocalLeaseDeadline(claim, claimStarted)
	}
	daemon.setLocalLeaseDeadline(key, localLeaseDeadline)
	journal, err = daemon.store.SaveClaimGrant(key, claim)
	if err != nil {
		daemon.log.Error("save_claim_grant_failed", "run_id", assignment.RunID, "error", err)
		return
	}
	admission, admissionPresent, admissionErr := parseAdmissionInput(claim.Work.Input)
	var legacyLaunchErr error
	if !admissionPresent && daemon.config.Runtime.HarnessKind == config.RuntimeHarnessOpenCode {
		legacyLaunchErr = daemon.harnessCapabilities.Require(harness.CapabilityStart, harness.CapabilityEvents, harness.CapabilityCancel)
	}
	goalAdmissionRequired := linuxNativeRuntimeRequiresGoalAdmission(daemon.config.Runtime.HarnessKind) || daemon.config.Runtime.HarnessKind == config.RuntimeHarnessOMP || daemon.config.Runtime.HarnessKind == config.RuntimeHarnessOmO
	daemon.mu.Lock()
	active := daemon.running[key]
	cancelCommandID := ""
	operatorCancelled := active != nil && active.cancelCommandID != ""
	stale := active == nil
	contextCancelled := ctx.Err() != nil
	if active != nil {
		active.attachClaim()
		cancelCommandID = active.cancelCommandID
		stale = active.stale
	}
	if !operatorCancelled && !stale && !contextCancelled && !admissionPresent && !goalAdmissionRequired && legacyLaunchErr == nil {
		err = daemon.markRunning(key)
	}
	daemon.mu.Unlock()
	if operatorCancelled {
		receipt := daemon.queueCancellationReceipt(ctx, key, cancelCommandID)
		daemon.finishDeferredCommand(commandKey{run: key, id: cancelCommandID}, receipt)
		return
	}
	if stale || contextCancelled {
		return
	}
	if admissionPresent {
		if admissionErr != nil {
			daemon.queueFailure(ctx, key, "invalid_admission", admissionErr)
			return
		}
		if err := daemon.startGoalAdmission(ctx, key, claim, admission, func(value workspace.Prepared) {
			prepared = value
			preparedOK = true
			workspacePersisted = true
		}); err != nil {
			if daemon.isStale(key) {
				return
			}
			daemon.queueFailure(ctx, key, "goal_admission", err)
			return
		}
		handoff = true
		if daemon.finishAttachedStart(key) {
			daemon.signalOutbox()
		}
		daemon.waitForRunWithContext(ctx, key)
		return
	}
	if daemon.config.Runtime.HarnessKind == config.RuntimeHarnessOMP || daemon.config.Runtime.HarnessKind == config.RuntimeHarnessOmO {
		daemon.queueFailure(ctx, key, "goal_admission_required", taskResultFailure(protocol.TaskResultReasonUnsupportedVersion, errors.New("OMP/OmO runtime requires a symmetry.admission.v1 Goal admission")))
		return
	}
	if linuxNativeRuntimeRequiresGoalAdmission(daemon.config.Runtime.HarnessKind) {
		daemon.queueFailure(ctx, key, "linux_v2_required", errors.New("Linux native Pi/OpenCode runtime requires an exact symmetry.admission.v1 RunKey/fence"))
		return
	}
	if legacyLaunchErr != nil {
		daemon.queueFailure(ctx, key, "harness_capability", legacyLaunchErr)
		return
	}
	if err != nil {
		daemon.log.Error("queue_running_failed", "run_id", assignment.RunID, "error", err)
		daemon.queueFailure(ctx, key, "queue_running", err)
		return
	}
	if leaseErr := daemon.validateClaimLeaseForStart(claim, claimStarted, "process"); leaseErr != nil {
		daemon.queueFailure(ctx, key, "initial_lease_deadline", leaseErr)
		return
	}
	daemon.signalOutboxFor(key)
	if _, err := daemon.store.MarkWorkspaceRecoveryRequired(key); err != nil {
		daemon.log.Error("mark_workspace_recovery_required_failed", "run_id", assignment.RunID, "error", err)
		daemon.queueFailure(ctx, key, "mark_workspace_recovery_required", err)
		return
	}
	prepared, err = daemon.workspace.Prepare(ctx, daemon.config.Runtime.Workspace, workspace.RunRef{RunID: key.RunID, Generation: key.Generation})
	if err != nil {
		if !daemon.isCancelled(key) {
			daemon.queueFailure(ctx, key, "prepare_workspace", err)
		}
		return
	}
	preparedOK = true
	if !daemon.persistWorkspacePath(ctx, key, prepared.Path) {
		return
	}
	workspacePersisted = true
	if daemon.isCancelled(key) {
		return
	}
	profile := daemon.config.AgentProfiles[daemon.config.Runtime.AgentProfile]
	environment, err := execution.BuildEnvironment(profile.EnvAllowlist...)
	if err != nil {
		if !daemon.isCancelled(key) {
			daemon.queueFailure(ctx, key, "build_environment", err)
		}
		return
	}
	input, err := initialInput(profile, claim.Work, claim.ProviderAccess, daemon.config.ControlPlaneURL)
	if err != nil {
		if !daemon.isCancelled(key) {
			daemon.queueFailure(ctx, key, "encode_input", err)
		}
		return
	}
	providerToken := ""
	if claim.ProviderAccess != nil {
		providerToken = claim.ProviderAccess.Token
	}
	output := newAgentOutput(profile.EventFormat, providerToken)
	executionContext, stopExecution := context.WithCancelCause(ctx)
	defer stopExecution(nil)
	output.executionContext = executionContext
	sink := execution.SinkFunc(func(_ context.Context, event execution.Event) error {
		err := output.handle(daemon, key, event)
		if errors.Is(err, errRequiredDecisionPacket) {
			// A contract-invalid required wait cannot be resumed; cancel only
			// this process context so it settles as a failed execution.
			stopExecution(err)
		}
		return err
	})
	initialLeaseDeadlineAt := leaseDeadlineAt(claim, claimStarted)
	initialLeaseDeadline := remainingLeaseDeadlineAt(initialLeaseDeadlineAt, daemon.localNow())
	if leaseErr := daemon.validateClaimLeaseForStart(claim, claimStarted, "process"); leaseErr != nil {
		if !daemon.isCancelled(key) {
			daemon.queueFailure(ctx, key, "initial_lease_deadline", leaseErr)
		}
		return
	}
	invocation := execution.Invocation{
		Program:                profile.Command,
		Args:                   profile.Args,
		Dir:                    prepared.Path,
		Env:                    environment,
		InitialInput:           input,
		CloseInputAfterInitial: !profile.Interactive,
		InitialLeaseDeadline:   initialLeaseDeadline,
		InitialLeaseDeadlineAt: initialLeaseDeadlineAt,
		InitialLeaseSequence:   1,
		Recorder: daemon.processRecorder(key, func(pid int, identity string) error {
			return daemon.persistProcessMarker(key, pid, identity, daemon.now())
		}),
	}
	invocation.MirrorRecorderMembers()
	process, err := daemon.start(executionContext, invocation, sink)
	if isNilProcess(process) {
		process = nil
		if err == nil {
			err = errStartProcessNil
		}
	}
	if err != nil {
		if cause := context.Cause(executionContext); errors.Is(cause, errRequiredDecisionPacket) {
			err = cause
		}
		if process != nil {
			daemon.mu.Lock()
			active = daemon.running[key]
			if active != nil {
				active.process = process
				active.prepared = prepared
				active.output = output
				active.stopExecution = stopExecution
			}
			daemon.mu.Unlock()
			if active == nil {
				daemon.terminateProcessBounded(process, 0)
				return
			}
			if _, _, detailsErr := processDetails(process); detailsErr != nil {
				err = errors.Join(err, fmt.Errorf("read process identity after start failure: %w", detailsErr))
			}
			// Runner owns launch persistence; do not write a marker-only record
			// after an atomic process/authority write fails.
			daemon.mu.Lock()
			if active := daemon.running[key]; active != nil && active.process == process {
				active.startFailure = err
			}
			daemon.mu.Unlock()
			daemon.finishAttachedStart(key)
			handoff = true
			if !daemon.isCancelled(key) {
				daemon.queueFailure(ctx, key, "start_agent", err)
			}
			// Runner owns physical command wait after exposing Process; watch
			// asynchronously so daemon shutdown is not blocked by an unknown wait.
			daemon.failedStartWatchWG.Add(1)
			finalizationContext := daemon.failedStartFinalizationContext()
			go func() {
				defer daemon.failedStartWatchWG.Done()
				daemon.watchFailedStartProcess(ctx, finalizationContext, key, process)
			}()
			return
		}
		if !daemon.isCancelled(key) {
			daemon.queueFailure(ctx, key, "start_agent", err)
		}
		return
	}
	daemon.mu.Lock()
	active = daemon.running[key]
	if active == nil {
		daemon.mu.Unlock()
		daemon.terminateProcessBounded(process, 0)
		return
	}
	active.process = process
	active.prepared = prepared
	active.output = output
	active.stopExecution = stopExecution
	if initialLeaseDeadline > 0 {
		active.leaseSequence = 1
	}
	daemon.mu.Unlock()

	pid, identity, detailsErr := processDetails(process)
	if detailsErr != nil {
		daemon.abortAttachedProcessStart(ctx, key, process, "read_process_identity", detailsErr, &handoff)
		return
	}
	alreadyRecorded, readErr := daemon.processDetailsAlreadyRecorded(key, pid, identity)
	if readErr != nil {
		err = readErr
	} else if !alreadyRecorded {
		_, err = daemon.store.SetProcessDetails(key, pid, identity, daemon.options.clock())
	}
	if err != nil {
		daemon.abortAttachedProcessStart(ctx, key, process, "record_process", err, &handoff)
		return
	}
	if daemon.isCancelled(key) || ctx.Err() != nil {
		_ = process.Terminate(context.Background(), 0)
	}
	if daemon.finishAttachedStart(key) {
		daemon.signalOutbox()
	}
	handoff = true
	daemon.waitForRunWithContext(ctx, key)
}

func (daemon *daemon) abortAttachedProcessStart(ctx context.Context, key state.RunKey, process Process, stage string, cause error, handoff *bool) {
	if !daemon.isCancelled(key) {
		daemon.queueFailure(ctx, key, stage, cause)
	}
	_ = process.Terminate(context.Background(), 0)
	if daemon.finishAttachedStart(key) {
		daemon.signalOutbox()
	}
	*handoff = true
	daemon.waitForRunWithContext(ctx, key)
}

func (daemon *daemon) markRunning(key state.RunKey) error {
	encoded, err := json.Marshal(map[string]any{})
	if err != nil {
		return err
	}
	id, err := daemon.options.newID()
	if err != nil {
		return err
	}
	transition := protocol.StateTransitionRequest{TransitionID: id, State: "running", Payload: encoded}
	_, err = daemon.store.QueueRunningTransition(key, transition)
	return err
}

// persistStaleAndEnqueueCleanup owns the lease-loss durability boundary: a
// failed journal write is resolved only by reading back the exact stale state.
func (daemon *daemon) persistStaleAndEnqueueCleanup(key state.RunKey) (state.RunJournal, error) {
	journal, err := daemon.store.SetLocalState(key, "stale")
	if err == nil {
		daemon.enqueueCleanup(key)
		return journal, nil
	}
	readback, readErr := daemon.store.LoadJournal(key)
	if readErr == nil && readback.LocalState == "stale" {
		daemon.enqueueCleanup(key)
		return readback, nil
	}
	if readErr != nil {
		return state.RunJournal{}, errors.Join(err, fmt.Errorf("read back stale state: %w", readErr))
	}
	return state.RunJournal{}, err
}

func (daemon *daemon) releaseRun(key state.RunKey) {
	daemon.commandReceiptMu.Lock()
	defer daemon.commandReceiptMu.Unlock()
	daemon.mu.Lock()
	active := daemon.running[key]
	delete(daemon.running, key)
	daemon.commands.dropRun(key)
	releaseSlot := active != nil && active.slotHeld
	renewCancel := context.CancelFunc(nil)
	terminalCancel := context.CancelFunc(nil)
	if active != nil {
		renewCancel, terminalCancel = active.retireRun()
	}
	daemon.mu.Unlock()
	if active != nil && active.cancel != nil {
		active.cancel()
	}
	if renewCancel != nil {
		renewCancel()
	}
	if terminalCancel != nil {
		terminalCancel()
	}
	if releaseSlot {
		<-daemon.slots
	}
}

func (daemon *daemon) clearCompletedCommandReceipts(key state.RunKey) {
	daemon.commandReceiptMu.Lock()
	defer daemon.commandReceiptMu.Unlock()
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	daemon.commands.dropRun(key)
}

func (daemon *daemon) releaseSlotOnce(key state.RunKey) {
	daemon.mu.Lock()
	active := daemon.running[key]
	releaseSlot := active != nil && active.slotHeld
	terminalCancel := context.CancelFunc(nil)
	if active != nil {
		terminalCancel = active.releaseSlotOnce()
	}
	daemon.mu.Unlock()
	if terminalCancel != nil {
		terminalCancel()
	}
	if releaseSlot {
		<-daemon.slots
	}
}

func (daemon *daemon) scheduleTerminalSlotRelease(key state.RunKey, pendingAt time.Time) {
	daemon.mu.Lock()
	active := daemon.running[key]
	background := daemon.background
	if active == nil || !active.slotHeld || background == nil || daemon.backgroundStop {
		daemon.mu.Unlock()
		return
	}
	previousCancel := active.terminalCancel
	timerContext, cancel := context.WithCancel(background)
	active.reserveTerminalSlotRelease(cancel)
	daemon.terminalReleaseWG.Add(1)
	daemon.mu.Unlock()
	if previousCancel != nil {
		previousCancel()
	}
	go func() {
		defer daemon.terminalReleaseWG.Done()
		deadline := pendingAt.Add(terminalGrace)
		delay := deadline.Sub(daemon.now())
		if delay > 0 {
			timer := daemon.timer(delay)
			select {
			case <-timerContext.Done():
				timer.Stop()
				return
			case <-timer.Chan():
			}
		}
		if timerContext.Err() != nil {
			return
		}
		daemon.releaseTerminalSlotAt(key, pendingAt)
	}()
}

func (daemon *daemon) releaseTerminalSlotAt(key state.RunKey, pendingAt time.Time) {
	journal, err := daemon.store.LoadJournal(key)
	if err != nil || journal.LocalState != "terminal_pending" || journal.TerminalVerdict != "" || !journal.TerminalPendingAt.Equal(pendingAt) {
		return
	}
	if daemon.now().Before(pendingAt.Add(terminalGrace)) {
		return
	}
	daemon.releaseSlotOnce(key)
}

func (daemon *daemon) beginTerminal(key state.RunKey) func(bool) {
	daemon.mu.Lock()
	active := daemon.running[key]
	if active == nil {
		daemon.mu.Unlock()
		return func(bool) {}
	}
	renewCancel := active.reserveTerminal()
	daemon.mu.Unlock()
	if renewCancel != nil {
		renewCancel()
	}
	return func(entered bool) {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		active := daemon.running[key]
		if active == nil {
			return
		}
		active.releaseTerminalReservation()
		if entered {
			active.publishTerminal()
		}
	}
}

func (daemon *daemon) isCancelled(key state.RunKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	return active != nil && active.cancelled
}

func (daemon *daemon) isStale(key state.RunKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	return active != nil && active.stale
}

func (daemon *daemon) isTerminal(key state.RunKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	return active != nil && (active.terminal || active.terminalizing > 0)
}

func (daemon *daemon) waitForRun(key state.RunKey) {
	daemon.waitForRunWithContext(context.Background(), key)
}

func (daemon *daemon) waitForRunWithContext(ctx context.Context, key state.RunKey) {
	daemon.waitForRunResultWithContext(ctx, key, nil)
}

func (daemon *daemon) waitForRunResultWithContext(ctx context.Context, key state.RunKey, observedResult *execution.Result) {
	daemon.mu.Lock()
	active := daemon.running[key]
	process := Process(nil)
	nativeSession := harness.Session(nil)
	output := (*agentOutput)(nil)
	if active != nil {
		process = active.process
		nativeSession = active.nativeSession
		output = active.output
	}
	daemon.mu.Unlock()
	if active == nil {
		return
	}
	if nativeSession != nil {
		daemon.waitForNativeRun(ctx, key, active, nativeSession)
		return
	}
	if process == nil {
		return
	}
	processPID, processIdentity, _ := processDetails(process)
	var result execution.Result
	if observedResult == nil {
		result = process.Wait()
	} else {
		result = *observedResult
	}
	if !daemon.ownsRunningProcess(key, active, process) {
		return
	}
	processStopped := result.ContainmentError == nil && result.TerminationError == nil
	active.inputMu.Lock()
	if output != nil {
		// Cancellation may stop delivery before Runner stores its sink error;
		// the cancellation cause was set first and survives that race.
		if output.executionContext != nil {
			if cause := context.Cause(output.executionContext); errors.Is(cause, errRequiredDecisionPacket) || errors.Is(cause, errInputWriteTimeout) {
				result.SinkError = cause
			}
		}
		if err := output.flush(daemon, key, daemon.now()); err != nil && result.SinkError == nil {
			result.SinkError = err
		}
	}
	daemon.mu.Lock()
	if daemon.running[key] != active || active.process != process {
		daemon.mu.Unlock()
		active.inputMu.Unlock()
		return
	}
	cancelled := active.cancelled
	stale := active.stale
	terminal := active.terminal
	startFailure := active.startFailure
	daemon.mu.Unlock()
	// Record exit before terminal delivery so receipt/finalization faults do
	// not block cleanup behind a slow or cancelled Control transition.
	if !daemon.recordGenericProcessExit(key, active, process, processPID, processIdentity, processStopped) {
		active.inputMu.Unlock()
		return
	}
	if stale {
		active.inputMu.Unlock()
		if daemon.settleStaleCancellation(ctx, key) {
			daemon.releaseSlotOnce(key)
			daemon.enqueueCleanup(key)
			return
		}
		_, err := daemon.store.SetLocalState(key, "stale")
		daemon.releaseSlotOnce(key)
		daemon.enqueueCleanup(key)
		if err != nil && daemon.log != nil {
			daemon.log.Warn("persist_stale_process_exit_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
		}
		return
	}
	if !cancelled && !terminal {
		if startFailure != nil {
			result.WaitError = errors.Join(startFailure, result.WaitError)
		}
		if err := daemon.supervisedExitFailure(key); err != nil && result.WaitError == nil {
			result.WaitError = err
		}
		if result.Success() {
			if err := daemon.queueTerminalTransitionWithRetry(ctx, key, "completed", map[string]any{"exit_code": result.ExitCode}); err != nil {
				daemon.log.Error("queue_completed_transition_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
			}
		} else {
			cause := result.WaitError
			if result.SinkError != nil {
				cause = result.SinkError
			}
			if err := daemon.queueTerminalTransitionWithRetry(ctx, key, "failed", map[string]any{
				"exit_code": result.ExitCode,
				"reason":    string(canonicalTaskResultReason(cause, nil, protocol.TaskResultReasonProcessFailure)),
				"summary":   "agent process exited unsuccessfully",
				"error":     durableErrorText(cause),
			}); err != nil {
				daemon.log.Error("queue_failed_transition_failed", "run_id", key.RunID, "generation", key.Generation, "stage", "process_exit", "error", err)
			}
		}
	}
	active.inputMu.Unlock()
	daemon.enqueueCleanup(key)
	daemon.releaseCleanupAfterProcessExit(key)
}

func (daemon *daemon) ownsRunningProcess(key state.RunKey, expected *runningRun, process Process) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	return daemon.running[key] == expected && expected.process == process
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (daemon *daemon) releaseTerminalReservation(key state.RunKey) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if active := daemon.running[key]; active != nil && active.terminalizing > 0 {
		active.releaseTerminalReservation()
	}
}

// reloadCancellationBeforeSideEffect is the last local authority check before a
// cancel touches a native session, process, or execution context. Store I/O
// runs outside daemon.mu and rechecks in-memory reservations afterward.
func (daemon *daemon) reloadCancellationBeforeSideEffect(key state.RunKey, ownTerminalReservation bool) (state.RunJournal, bool) {
	journ, err := daemon.store.LoadJournal(key)
	if err != nil {
		return state.RunJournal{}, false
	}
	daemon.mu.Lock()
	active := daemon.running[key]
	terminalizing := 0
	terminal := false
	if active != nil {
		terminalizing = active.terminalizing
		terminal = active.terminal
	}
	daemon.mu.Unlock()
	allowedTerminalizing := 0
	if ownTerminalReservation {
		allowedTerminalizing = 1
	}
	if terminal || terminalizing > allowedTerminalizing || durableTerminalPresent(journ) {
		return journ, false
	}
	return journ, true
}

func (daemon *daemon) clearCancellationReservation(key state.RunKey, commandID string) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active == nil || active.cancelCommandID != commandID || active.terminal {
		return
	}
	active.clearCancel()
}

func (daemon *daemon) rejectCancellationIfTerminalDurable(ctx context.Context, key state.RunKey, commandID string, journal state.RunJournal) bool {
	if !durableTerminalPresent(journal) || state.CommandAcknowledgementRetired(journal) {
		return false
	}
	return daemon.replayOrRejectCancellationAcknowledgement(ctx, key, commandID, journal)
}

func (daemon *daemon) replayOrRejectCancellationAcknowledgement(ctx context.Context, key state.RunKey, commandID string, journal state.RunJournal) bool {
	if commandID == "" || state.CommandAcknowledgementRetired(journal) {
		return false
	}
	if hasPendingCommandAcknowledgement(journal, commandID) {
		daemon.signalOutboxFor(key)
		return true
	}
	return daemon.queueCommandAcknowledgementWithContext(ctx, key, commandID, "rejected")
}

func (daemon *daemon) reloadRecoveredStopBeforeSideEffect(expected state.RunJournal) (state.RunJournal, bool) {
	key := expected.Key()
	journal, err := daemon.store.LoadJournal(key)
	if err != nil {
		return state.RunJournal{}, false
	}
	if journal.Key() != key || journal.Fence() != expected.Fence() {
		return journal, false
	}
	daemon.mu.Lock()
	active := daemon.running[key]
	blocked := active != nil && (active.terminal || active.terminalizing > 0)
	daemon.mu.Unlock()
	if blocked || durableTerminalPresent(journal) {
		return journal, false
	}
	return journal, true
}

func (daemon *daemon) queueCancellationReceipt(ctx context.Context, key state.RunKey, commandID string) bool {
	if err := daemon.queueCancelledTerminalAndAcknowledgementWithContext(ctx, key, commandID); err != nil {
		if errors.Is(err, errAuthoritativeTerminal) {
			journal, loadErr := daemon.store.LoadJournal(key)
			if loadErr == nil && state.CommandAcknowledgementRetired(journal) {
				return false
			}
			if loadErr == nil {
				return daemon.replayOrRejectCancellationAcknowledgement(ctx, key, commandID, journal)
			}
			return daemon.queueCommandAcknowledgementWithContext(ctx, key, commandID, "rejected")
		}
		if daemon.log != nil {
			daemon.log.Error("queue_cancelled_transition_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
		}
		return false
	}
	return true
}

func (daemon *daemon) isStarting(key state.RunKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	return active != nil && active.starting
}

func (daemon *daemon) finishStarting(key state.RunKey, cleanupReady bool) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active == nil {
		return false
	}
	return active.finishStarting(cleanupReady)
}

func (daemon *daemon) finishAttachedStart(key state.RunKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active == nil {
		return false
	}
	// Cancellation accepted during native publication replays only after the
	// start owner settles the returned session.
	return active.finishAttachedStart()
}

func (daemon *daemon) persistWorkspacePath(runContext context.Context, key state.RunKey, path string) bool {
	rootContext := daemon.rootContext(runContext)
	for {
		if _, err := daemon.store.SetWorkspacePath(key, path); err == nil {
			return true
		} else {
			daemon.log.Warn("record_workspace_failed", "run_id", key.RunID, "generation", key.Generation, "error", err)
		}
		timer := daemon.timer(minimumInterval)
		select {
		case <-rootContext.Done():
			timer.Stop()
			return false
		case <-timer.Chan():
		}
	}
}

func (daemon *daemon) hasRun(key state.RunKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	_, exists := daemon.running[key]
	return exists
}
