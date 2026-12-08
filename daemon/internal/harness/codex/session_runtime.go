package codex

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

func (session *nativeSession) watchProcess() {
	defer session.watchOnce.Do(func() {
		if session.watchDone != nil {
			close(session.watchDone)
		}
	})
	session.mutex.Lock()
	process := session.process
	session.mutex.Unlock()
	if process == nil {
		session.outputMutex.Lock()
		_ = session.failProcessOutputBeforeReady(execution.Event{
			Stream:   execution.Stdout,
			Sequence: atomic.AddUint64(&session.lastSeq, 1),
			At:       time.Now().UTC(),
		}, errProcessOutputBeforeReady)
		session.outputMutex.Unlock()
		session.cancel()
		return
	}
	result := process.Wait()
	session.mutex.Lock()
	processResult := result
	session.processResult = &processResult
	startError := session.startError
	session.mutex.Unlock()
	if startError != nil {
		reason := protocol.TaskResultReasonUnknownOutcome
		failure := harness.TaskResult{
			Kind:         harness.ResultFailed,
			Summary:      startError.Error(),
			Reason:       &reason,
			Process:      result,
			Usage:        harness.Usage{State: harness.UsageUnknown},
			EventCount:   atomic.LoadUint64(&session.eventCount),
			LastSequence: atomic.LoadUint64(&session.lastSeq),
		}
		session.mutex.Lock()
		if session.result == nil {
			session.completeLocked(failure)
		} else {
			stored := harness.CloneTaskResult(*session.result)
			stored.Kind = failure.Kind
			stored.Summary = failure.Summary
			stored.Reason = failure.Reason
			stored.Process = result
			session.result = &stored
		}
		session.mutex.Unlock()
		session.cancel()
		return
	}
	session.outputMutex.Lock()
	frames, closeErr := session.framer.Close()
	for _, frame := range frames {
		if err := session.handleFrame(context.Background(), frame); err != nil {
			break
		}
	}
	if closeErr != nil {
		_ = session.failFraming(execution.Event{
			Stream:   execution.Stdout,
			Sequence: atomic.AddUint64(&session.lastSeq, 1),
			At:       time.Now().UTC(),
		}, closeErr)
	}
	session.outputMutex.Unlock()
	if session.preparePendingTurnReplayAfterProcessExit() {
		_ = session.drainPendingTurnNotifications(context.Background())
	}
	session.failDeferredCancelOnProcessExit()
	session.mutex.Lock()
	replayDone := session.turnReplayDone
	replaying := session.turnReplaying
	session.mutex.Unlock()
	if replaying && replayDone != nil {
		if err := session.waitForTurnReplay(context.Background(), replayDone); err != nil {
			_ = session.failFraming(execution.Event{
				Stream:   execution.Stdout,
				Sequence: atomic.AddUint64(&session.lastSeq, 1),
				At:       time.Now().UTC(),
			}, err)
		}
	}
	session.mutex.Lock()
	if session.result != nil {
		session.mutex.Unlock()
		session.cancel()
		return
	}
	if session.terminalResult != nil {
		terminal := session.finalizeTerminalResultLocked(*session.terminalResult)
		session.terminalResult = nil
		session.completeLocked(terminal)
		session.mutex.Unlock()
		session.cancel()
		return
	}
	resultKind, summary := harness.ResultFailed, "Codex app-server exited without a structured task result (missing_result)"
	reason := protocol.TaskResultReasonMissingResult
	if result.Terminated {
		resultKind, summary = harness.ResultCancelled, "Codex app-server process was terminated"
	}
	session.mutex.Unlock()
	session.complete(harness.TaskResult{
		Kind:         resultKind,
		Summary:      summary,
		Reason:       &reason,
		Process:      result,
		Usage:        harness.Usage{State: harness.UsageUnknown},
		EventCount:   atomic.LoadUint64(&session.eventCount),
		LastSequence: atomic.LoadUint64(&session.lastSeq),
	})
	session.cancel()
}

func (session *nativeSession) handleProcessOutput(ctx context.Context, event execution.Event) error {
	if session == nil {
		return errors.New("codex native session is nil")
	}
	session.outputMutex.Lock()
	defer session.outputMutex.Unlock()
	return session.handleProcessOutputLocked(ctx, event)
}

func (session *nativeSession) handleProcessOutputLocked(ctx context.Context, event execution.Event) error {
	if event.Stream == execution.Stderr {
		if !session.isProcessReady() {
			return session.queuePreReadyOutput(ctx, event)
		}
		return session.emit(harness.Event{Kind: harness.EventDiagnostic, Stream: string(event.Stream), Sequence: event.Sequence, At: event.At, Diagnostic: true, Code: "native_stderr", Message: "Codex app-server emitted stderr"})
	}
	if !session.isProcessReady() {
		return session.queuePreReadyOutput(ctx, event)
	}
	frames, err := session.framer.Feed(event.Data)
	if err != nil {
		return session.failFraming(event, err)
	}
	for _, frame := range frames {
		if frameErr := session.handleFrame(ctx, frame); frameErr != nil {
			return frameErr
		}
	}
	return nil
}

func (session *nativeSession) launchWatcher() {
	session.mutex.Lock()
	if session.watchStarted {
		session.mutex.Unlock()
		return
	}
	session.watchStarted = true
	session.mutex.Unlock()
	go session.watchProcess()
}

// retainStartFailure binds the process owner before exposing a failed start.
// Cleanup remains session-owned, while all later output is rejected without
// interpreting or acknowledging a partially started native transport.
func (session *nativeSession) retainStartFailure(process nativeProcess, cause error) {
	if session == nil || cause == nil {
		return
	}
	session.outputMutex.Lock()
	session.retainStartFailureLocked(process, cause)
	session.outputMutex.Unlock()
	session.cancel()
	session.launchWatcher()
}

// retainStartFailureLocked is called while outputMutex is held, preventing a
// concurrent reader from processing another frame before failure is visible.
func (session *nativeSession) retainStartFailureLocked(process nativeProcess, cause error) {
	session.mutex.Lock()
	if process != nil {
		session.process = process
	}
	session.processReady = false
	session.startFailed = true
	if session.startError == nil {
		session.startError = cause
	}
	session.preReadyEvents = nil
	session.preReadyBytes = 0
	session.mutex.Unlock()
}

func (session *nativeSession) isProcessReady() bool {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.processReady
}

func (session *nativeSession) queuePreReadyOutput(ctx context.Context, event execution.Event) error {
	session.mutex.Lock()
	if session.startFailed {
		err := session.sessionErrorLocked()
		if err == nil {
			err = session.outputFailure
		}
		session.mutex.Unlock()
		return err
	}
	if session.processReady {
		session.mutex.Unlock()
		return session.handleProcessOutputLocked(ctx, event)
	}
	if len(session.preReadyEvents) >= maxPreReadyEvents || session.preReadyBytes+len(event.Data) > maxPreReadyBytes {
		session.mutex.Unlock()
		return session.failProcessOutputBeforeReady(event, errProcessOutputBeforeReady)
	}
	queued := execution.Event{
		Stream:   event.Stream,
		Sequence: event.Sequence,
		At:       event.At,
		Data:     append([]byte(nil), event.Data...),
	}
	session.preReadyEvents = append(session.preReadyEvents, queued)
	session.preReadyBytes += len(queued.Data)
	session.mutex.Unlock()
	return nil
}

func (session *nativeSession) resetRuntimeBuffersLocked() {
	session.terminalSeen = true
	session.rpc.reset()
	session.cancelTracker.reset()
	session.pendingTurnEvents = nil
	session.pendingTurnBytes = 0
	session.turnReplaying = false
	session.replayOwnedByWatcher = false
	closeReplayBarrierLocked(session)
}

func (session *nativeSession) failProcessOutputBeforeReady(event execution.Event, cause error) error {
	if cause == nil {
		cause = errProcessOutputBeforeReady
	}
	session.mutex.Lock()
	if session.outputFailure != nil {
		cause = session.outputFailure
	} else {
		session.outputFailure = cause
	}
	session.startFailed = true
	session.preReadyEvents = nil
	session.preReadyBytes = 0
	session.resetRuntimeBuffersLocked()
	reason := protocol.TaskResultReasonUnknownOutcome
	session.completeLocked(harness.TaskResult{
		Kind:         harness.ResultFailed,
		Summary:      cause.Error(),
		Reason:       &reason,
		Process:      session.partialProcessResultLocked(),
		Usage:        harness.Usage{State: harness.UsageUnknown},
		EventCount:   atomic.LoadUint64(&session.eventCount),
		LastSequence: event.Sequence,
	})
	session.mutex.Unlock()
	session.cancel()
	return cause
}

func (session *nativeSession) failFraming(event execution.Event, cause error) error {
	if cause == nil {
		return nil
	}
	session.mutex.Lock()
	session.resetRuntimeBuffersLocked()
	reason := protocol.TaskResultReasonUnknownOutcome
	failure := harness.TaskResult{
		Kind:         harness.ResultFailed,
		Summary:      "Codex app-server framing failed: " + cause.Error(),
		Reason:       &reason,
		Process:      session.partialProcessResultLocked(),
		Usage:        harness.Usage{State: harness.UsageUnknown},
		EventCount:   atomic.LoadUint64(&session.eventCount),
		LastSequence: event.Sequence,
	}
	session.terminalResult = nil
	if session.result == nil {
		session.completeLocked(failure)
	} else if session.result.Kind == harness.ResultSucceeded {
		stored := harness.CloneTaskResult(failure)
		session.result = &stored
	}
	session.mutex.Unlock()
	session.cancel()
	return cause
}

func (session *nativeSession) ensureUsable(requireTurn bool) error {
	if session == nil {
		return errors.New("codex native session has not started")
	}
	if session.context.Err() != nil {
		return session.sessionError()
	}
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.process == nil {
		return errors.New("codex native session has not started")
	}
	if session.closed {
		return errNativeSessionClosed
	}
	if session.sinkErr != nil {
		return session.sinkErr
	}
	if requireTurn && (!session.staged.OpenedLocked() || !session.turnStarted || session.threadID == "" || session.turnID == "") {
		return errors.New("codex native turn has not started")
	}
	return nil
}

func (session *nativeSession) matches(threadID, turnID string) bool {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.turnStarted && threadID == session.threadID && turnID == session.turnID
}

func (session *nativeSession) matchesThread(threadID string) bool {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.staged.OpenedLocked() && threadID != "" && threadID == session.threadID
}

func (session *nativeSession) hasTerminalResult() bool {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.terminalSeen
}

func (session *nativeSession) markTerminalSeen() bool {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.terminalSeen {
		return false
	}
	session.terminalSeen = true
	return true
}

func (session *nativeSession) emit(event harness.Event) error {
	session.emitMutex.Lock()
	defer session.emitMutex.Unlock()
	return session.emitLocked(event)
}

func (session *nativeSession) emitLocked(event harness.Event) error {
	if err := harness.DeliverEvent(session.context, session.sink, event); err != nil {
		session.mutex.Lock()
		if session.sinkErr == nil {
			session.sinkErr = fmt.Errorf("persist Codex native event: %w", err)
		}
		sinkErr := session.sinkErr
		result := harness.TaskResult{
			Kind:         harness.ResultFailed,
			Summary:      sinkErr.Error(),
			Process:      session.partialProcessResultLocked(),
			Usage:        harness.Usage{State: harness.UsageUnknown},
			EventCount:   atomic.LoadUint64(&session.eventCount),
			LastSequence: event.Sequence,
		}
		session.completeLocked(result)
		session.mutex.Unlock()
		session.cancel()
		return sinkErr
	}
	atomic.AddUint64(&session.eventCount, 1)
	if event.Sequence > atomic.LoadUint64(&session.lastSeq) {
		atomic.StoreUint64(&session.lastSeq, event.Sequence)
	}
	return nil
}

func (session *nativeSession) diagnostic(frame Frame, code, message string) error {
	return session.emit(harness.Event{Kind: harness.EventDiagnostic, Sequence: frame.Sequence, Diagnostic: true, Code: code, Message: message})
}

func (session *nativeSession) complete(result harness.TaskResult) {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	session.completeLocked(result)
}

func (session *nativeSession) completeLocked(result harness.TaskResult) {
	if session.result != nil || session.terminalResult != nil {
		return
	}
	if session.processResult != nil {
		result.Process = *session.processResult
	}
	session.resultOnce.Do(func() {
		stored := harness.CloneTaskResult(result)
		session.result = &stored
		close(session.resultDone)
	})
	if !session.turnObserved {
		failure := errNativeTurnNotObserved
		if result.Reason != nil && *result.Reason == protocol.TaskResultReasonMissingResult {
			failure = fmt.Errorf("%w: missing_result", failure)
		}
		if strings.TrimSpace(result.Summary) != "" {
			failure = fmt.Errorf("%w: %s", failure, result.Summary)
		}
		session.signalTurnObservedLocked(failure)
	}
}

func (session *nativeSession) completeTerminal(result harness.TaskResult) {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.result != nil || session.terminalResult != nil {
		return
	}
	stored := harness.CloneTaskResult(result)
	session.terminalResult = &stored
	session.signalTurnObservedLocked(nil)
	if session.processResult != nil {
		session.terminalResult = nil
		session.completeLocked(session.finalizeTerminalResultLocked(stored))
	}
}

func (session *nativeSession) finalizeTerminalResultLocked(result harness.TaskResult) harness.TaskResult {
	final := harness.CloneTaskResult(result)
	if session.processResult != nil {
		final.Process = *session.processResult
		if !session.processResult.Success() && !session.expectedNormalCloseLocked(*session.processResult) && final.Kind == harness.ResultSucceeded {
			reason := protocol.TaskResultReasonProcessFailure
			final.Kind = harness.ResultFailed
			final.Reason = &reason
			final.Summary = "Codex app-server process failed after the terminal turn event: " + summarizeProcessFailure(*session.processResult)
		}
	}
	return final
}

func (session *nativeSession) expectedNormalCloseLocked(result execution.Result) bool {
	// Process.Terminate marks the result as Terminated before sending the soft
	// signal. A forceful fallback can therefore legitimately report a non-zero
	// exit code and WaitError (for example exit code -1 after SIGKILL). Only the
	// explicit termination marker is allowed to account for those two fields;
	// transport, output, containment, and termination failures remain fatal.
	return session.closeNormalCandidate && result.Terminated &&
		result.SinkError == nil && result.OutputError == nil &&
		result.TerminationError == nil && result.ContainmentError == nil
}

func (session *nativeSession) signalTurnObserved(err error) {
	session.mutex.Lock()
	session.signalTurnObservedLocked(err)
	session.mutex.Unlock()
}

func (session *nativeSession) signalTurnObservedLocked(err error) {
	if session.turnObserved {
		return
	}
	session.turnObserved = true
	session.turnWaitErr = err
	if session.turnDone != nil {
		close(session.turnDone)
	}
}

func (session *nativeSession) currentResult() (harness.TaskResult, error) {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.result == nil {
		return harness.TaskResult{}, errors.New("Codex task result is unavailable")
	}
	return harness.CloneTaskResult(*session.result), nil
}

func (session *nativeSession) partialProcessResult() execution.Result {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.partialProcessResultLocked()
}

func (session *nativeSession) partialProcessResultLocked() execution.Result {
	pid, _ := session.processDetailsLocked()
	return execution.Result{PID: pid}
}

func (session *nativeSession) sessionError() error {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.sessionErrorLocked()
}

func (session *nativeSession) sessionErrorLocked() error {
	if session.startError != nil {
		return session.startError
	}
	if session.outputFailure != nil {
		return session.outputFailure
	}
	if session.sinkErr != nil {
		return session.sinkErr
	}
	if session.closed {
		return errNativeSessionClosed
	}
	return context.Canceled
}

func (session *nativeSession) rememberNativeFailureReason(reason *protocol.TaskResultReason) {
	if reason == nil {
		return
	}
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.nativeFailureReason == nil {
		copied := *reason
		session.nativeFailureReason = &copied
	}
}

func (session *nativeSession) failureReasonOr(fallback protocol.TaskResultReason) *protocol.TaskResultReason {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.nativeFailureReason != nil {
		copied := *session.nativeFailureReason
		return &copied
	}
	return &fallback
}

func (session *nativeSession) resultKindForTurn(status string) harness.ResultKind {
	if status != "interrupted" {
		return resultKindForTurn(status)
	}
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.cancelTracker.requested() {
		return harness.ResultCancelled
	}
	return harness.ResultFailed
}
