package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

func (session *candidateSession) handleProcessOutput(ctx context.Context, event execution.Event) error {
	session.outputMutex.Lock()
	defer session.outputMutex.Unlock()
	session.mutex.Lock()
	if session.failure != nil {
		err := session.failure
		session.mutex.Unlock()
		return err
	}
	if session.closing {
		// Process.Terminate stops runner output delivery after this fence is up.
		// While an accepted stop owns the active turn, returning nil avoids letting
		// the runner record a synthetic SinkError and reclassify cancellation as failed.
		acceptedStop := session.cancelRequested && !session.turnFinal
		session.mutex.Unlock()
		if acceptedStop {
			return nil
		}
		return errCandidateSessionClosed
	}
	if !session.processReady {
		if len(session.preReadyEvents) >= maxPreReadyEvents || session.preReadyBytes+len(event.Data) > maxPreReadyBytes {
			session.mutex.Unlock()
			err := errors.New("Claude Code native adapter output arrived before process readiness")
			session.fail(err)
			return err
		}
		copyEvent := execution.Event{Stream: event.Stream, Sequence: event.Sequence, At: event.At, Data: append([]byte(nil), event.Data...)}
		session.preReadyEvents = append(session.preReadyEvents, copyEvent)
		session.preReadyBytes += len(copyEvent.Data)
		session.mutex.Unlock()
		return nil
	}
	session.mutex.Unlock()
	return session.handleProcessOutputLocked(ctx, event)
}

func (session *candidateSession) handleProcessOutputLocked(ctx context.Context, event execution.Event) error {
	if event.Stream == execution.Stderr {
		if err := session.emit(harness.Event{Kind: harness.EventDiagnostic, Stream: string(event.Stream), Sequence: event.Sequence, At: event.At, Diagnostic: true, Code: "native_stderr", Message: "Claude emitted stderr"}); err != nil {
			session.fail(err)
			return err
		}
		return nil
	}
	if event.Stream != execution.Stdout {
		return nil
	}
	records, feedErr := session.decoder.Feed(event.Data)
	var firstErr error
	for _, record := range records {
		if err := session.handleRecord(ctx, event, record); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if feedErr != nil && firstErr == nil {
		firstErr = feedErr
	}
	if firstErr != nil {
		session.fail(firstErr)
	}
	return firstErr
}

func (session *candidateSession) handleRecord(_ context.Context, processEvent execution.Event, record Event) error {
	if record.DecodeError != nil {
		emitErr := session.emit(harness.Event{Kind: harness.EventDiagnostic, Stream: string(processEvent.Stream), Sequence: record.Sequence, At: processEvent.At, Payload: append(json.RawMessage(nil), record.Raw...), Diagnostic: true, Code: "invalid_native_record", Message: record.DecodeError.Error()})
		return errors.Join(record.DecodeError, emitErr)
	}
	if err := session.emit(harness.Event{Kind: harness.EventNativeFrame, Stream: string(processEvent.Stream), Sequence: record.Sequence, At: processEvent.At, Payload: append(json.RawMessage(nil), record.Raw...)}); err != nil {
		return err
	}

	session.mutex.Lock()
	// Cancellation and terminal observation share this mutex; whichever wins first
	// owns the turn. Skip both interpretation and stateful validator.Observe on a
	// superseded result record so its error cannot leak onto a later record.
	supersededByCancel := record.Type == EventResult && session.turnStarted && session.cancelRequested
	var observeErr error
	if !supersededByCancel {
		observeErr = session.validator.Observe(record)
	}
	var terminal *Terminal
	if observeErr == nil && !supersededByCancel && record.Type == EventSystem && record.Subtype == "init" {
		if record.SessionID == session.expectedSessionID {
			session.identityObserved = true
		}
	}
	if observeErr == nil && !supersededByCancel && record.Type == EventResult {
		if !session.turnStarted {
			observeErr = errCandidateResultBeforeTurn
		} else if !session.identityObserved {
			observeErr = errCandidateMissingInit
		} else {
			observed, finishErr := session.validator.Finish()
			if finishErr != nil {
				observeErr = finishErr
			} else {
				copyOfTerminal := observed
				terminal = &copyOfTerminal
				session.terminal = &copyOfTerminal
			}
		}
	}
	missingStructuredOutput := false
	if observeErr != nil && !supersededByCancel && record.Type == EventResult && session.terminal == nil && session.terminalFailure == nil {
		session.terminalFailure = observeErr
		missingStructuredOutput = session.turnStarted && errors.Is(observeErr, ErrMissingStructuredOutput)
	}
	session.lastSequence = max(session.lastSequence, record.Sequence)
	session.mutex.Unlock()
	if missingStructuredOutput {
		reason := protocol.TaskResultReasonMissingResult
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: errCandidateNoSemanticResult.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, errors.Join(errCandidateNoSemanticResult, observeErr), false)
		return nil
	}
	if supersededByCancel {
		return nil
	}
	if observeErr != nil {
		return observeErr
	}
	if terminal != nil {
		session.completeRecordTerminal(*terminal)
	}
	return nil
}

func (session *candidateSession) completeRecordTerminal(terminal Terminal) {
	reason := protocol.TaskResultReasonMissingResult
	semantic, err := protocol.ParseTaskResult(terminal.Result.StructuredOutput)
	if err != nil {
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: errCandidateNoSemanticResult.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, fmt.Errorf("parse Claude TaskResult: %w", err), false)
		return
	}
	resultKind := harness.ResultSucceeded
	if semantic.Kind == protocol.TaskResultFailed {
		resultKind = harness.ResultFailed
	}
	session.completeTurn(harness.TaskResult{Kind: resultKind, Summary: semantic.Summary, Semantic: &semantic, Reason: semantic.Reason, Usage: harness.Usage{State: harness.UsageUnknown}}, nil, true)
}

func (session *candidateSession) completeTurn(result harness.TaskResult, turnErr error, emitTaskResult bool) {
	session.mutex.Lock()
	if session.turnFinal {
		session.mutex.Unlock()
		return
	}
	session.turnFinal = true
	sequence := session.lastSequence
	session.mutex.Unlock()
	if emitTaskResult {
		if err := session.emit(harness.Event{Kind: harness.EventTaskResult, Sequence: sequence, Payload: marshalTaskResult(result.Semantic)}); err != nil {
			turnErr = err
			reason := protocol.TaskResultReasonUnknownOutcome
			result = harness.TaskResult{Kind: harness.ResultFailed, Summary: err.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}
			session.fail(err)
		}
	}
	session.mutex.Lock()
	stored := harness.CloneTaskResult(result)
	session.turnResult = &stored
	session.turnErr = turnErr
	session.mutex.Unlock()
	session.turnOnce.Do(func() { close(session.turnDone) })
}

func (session *candidateSession) fail(cause error) {
	if cause == nil {
		return
	}
	session.mutex.Lock()
	if session.failure == nil {
		session.failure = cause
	}
	started := session.turnStarted
	final := session.turnFinal
	writeCancel := session.turnWriteCancel
	if final {
		session.turnErr = cause
		if session.turnResult != nil {
			reason := protocol.TaskResultReasonUnknownOutcome
			session.turnResult.Kind = harness.ResultFailed
			session.turnResult.Reason = &reason
			session.turnResult.Semantic = nil
			session.turnResult.Summary = cause.Error()
		}
	}
	session.mutex.Unlock()
	if writeCancel != nil {
		writeCancel()
	}
	if started && !final {
		reason := protocol.TaskResultReasonUnknownOutcome
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: cause.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, cause, false)
	}
	session.cancel()
}

func (session *candidateSession) watchProcess() {
	session.watchOnce.Do(func() {
		defer close(session.watchDone)
		session.mutex.Lock()
		process := session.process
		session.mutex.Unlock()
		if process == nil {
			session.fail(errCandidateProcessNil)
			session.completeFinal(harness.TaskResult{Kind: harness.ResultFailed, Summary: errCandidateProcessNil.Error(), Usage: harness.Usage{State: harness.UsageUnknown}})
			return
		}
		processResult := process.Wait()
		session.outputMutex.Lock()
		trailing, closeErr := session.decoder.Close()
		var trailingErr error
		for _, record := range trailing {
			if err := session.handleRecord(context.Background(), execution.Event{Stream: execution.Stdout, Sequence: record.Sequence, At: time.Now().UTC()}, record); err != nil && trailingErr == nil {
				trailingErr = err
			}
		}
		session.outputMutex.Unlock()
		// An accepted, cleanly settled cancellation owns the turn, so a record prefix
		// truncated by the stop itself is shutdown rather than a decode failure.
		if !session.truncatedByCancellation(processResult, closeErr) {
			if trailingErr != nil || closeErr != nil {
				session.fail(errors.Join(trailingErr, closeErr))
			}
		}

		session.mutex.Lock()
		session.processResult = &processResult
		missingInit := !session.identityObserved && session.failure == nil && !session.cancelRequested
		session.mutex.Unlock()
		if missingInit {
			session.fail(errCandidateMissingInit)
		}
		session.mutex.Lock()
		turnStarted := session.turnStarted
		turnFinal := session.turnFinal
		cancelRequested := session.cancelRequested
		failure := session.failure
		normalClose := session.closeNormalCandidate
		turnResult := harness.CloneTaskResultPointer(session.turnResult)
		turnErr := session.turnErr
		session.mutex.Unlock()
		if turnStarted && !turnFinal {
			if cancelRequested {
				turnResult = &harness.TaskResult{Kind: harness.ResultCancelled, Summary: "Claude process was cancelled", Usage: harness.Usage{State: harness.UsageUnknown}}
				turnErr = nil
			} else {
				cause := failure
				if cause == nil {
					cause = errCandidateMissingResult
				}
				reason := protocol.TaskResultReasonMissingResult
				if !processResult.Success() {
					reason = protocol.TaskResultReasonProcessFailure
				}
				turnResult = &harness.TaskResult{Kind: harness.ResultFailed, Summary: cause.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}
				turnErr = cause
			}
			session.completeTurn(*turnResult, turnErr, false)
		}
		if turnResult == nil {
			turnResult = &harness.TaskResult{Kind: harness.ResultFailed, Summary: errCandidateMissingResult.Error(), Usage: harness.Usage{State: harness.UsageUnknown}}
		}
		final := harness.CloneTaskResult(*turnResult)
		final.Process = processResult
		session.mutex.Lock()
		final.EventCount = session.eventCount
		final.LastSequence = session.lastSequence
		session.mutex.Unlock()
		cancelExpected := expectedCleanTermination(processResult, cancelRequested)
		if (!processResult.Success() && !expectedCleanTermination(processResult, normalClose) && !cancelExpected) ||
			(final.Kind == harness.ResultCancelled && !cancelExpected) {
			reason := protocol.TaskResultReasonProcessFailure
			final.Kind = harness.ResultFailed
			final.Reason = &reason
			final.Semantic = nil
			final.Summary = "Claude process failed: " + summarizeProcessFailure(processResult)
		}
		if failure != nil {
			reason := protocol.TaskResultReasonUnknownOutcome
			final.Kind = harness.ResultFailed
			final.Reason = &reason
			final.Semantic = nil
			final.Summary = failure.Error()
		}
		if turnErr != nil && final.Kind == harness.ResultSucceeded {
			reason := protocol.TaskResultReasonUnknownOutcome
			final.Kind = harness.ResultFailed
			final.Reason = &reason
			final.Semantic = nil
			final.Summary = turnErr.Error()
		}
		session.completeFinal(final)
	})
}

func (session *candidateSession) truncatedByCancellation(processResult execution.Result, closeErr error) bool {
	if !errors.Is(closeErr, ErrIncompleteRecord) {
		return false
	}
	session.mutex.Lock()
	requested := session.cancelRequested
	session.mutex.Unlock()
	return expectedCleanTermination(processResult, requested)
}

// expectedCleanTermination allows Process.Terminate's forced-stop exit/WaitError
// while keeping sink, output, termination, and containment errors disqualifying.
func expectedCleanTermination(result execution.Result, authorized bool) bool {
	return authorized && result.Terminated && result.SinkError == nil && result.OutputError == nil && result.TerminationError == nil && result.ContainmentError == nil
}

func summarizeProcessFailure(result execution.Result) string {
	for _, err := range []error{result.WaitError, result.SinkError, result.OutputError, result.TerminationError, result.ContainmentError} {
		if err != nil {
			return err.Error()
		}
	}
	return "process ended without a successful execution result"
}

func (session *candidateSession) completeFinal(result harness.TaskResult) {
	session.resultOnce.Do(func() {
		stored := harness.CloneTaskResult(result)
		session.mutex.Lock()
		session.result = &stored
		session.mutex.Unlock()
		close(session.resultDone)
	})
}

func (session *candidateSession) emit(event harness.Event) error {
	session.emitMutex.Lock()
	defer session.emitMutex.Unlock()
	if err := harness.DeliverEvent(session.context, session.sink, event); err != nil {
		return fmt.Errorf("persist Claude native event: %w", err)
	}
	session.mutex.Lock()
	session.eventCount++
	if event.Sequence > session.lastSequence {
		session.lastSequence = event.Sequence
	}
	session.mutex.Unlock()
	return nil
}

func marshalTaskResult(result *protocol.TaskResult) json.RawMessage {
	if result == nil {
		return nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	return encoded
}
