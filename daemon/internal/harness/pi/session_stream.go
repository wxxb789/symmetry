package pi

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

func (session *nativeSession) call(ctx context.Context, request Request) (Response, error) {
	if ctx == nil {
		return Response{}, errors.New("pi request context must not be nil")
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return Response{}, fmt.Errorf("encode pi request: %w", err)
	}
	encoded = append(encoded, '\n')
	response := make(chan Response, 1)
	session.mutex.Lock()
	if err := session.usableLocked(); err != nil {
		session.mutex.Unlock()
		return Response{}, err
	}
	if err := session.validator.Register(request); err != nil {
		session.mutex.Unlock()
		session.fail(err)
		return Response{}, err
	}
	session.pending[request.ID] = response
	process := session.process
	session.mutex.Unlock()
	if process == nil {
		err := errors.New("pi native process is unavailable")
		session.expireRequest(request.ID, err)
		return Response{}, err
	}
	if err := process.WriteInputContext(ctx, encoded); err != nil {
		session.expireRequest(request.ID, err)
		return Response{}, err
	}
	select {
	case value := <-response:
		return value, nil
	default:
	}
	select {
	case value := <-response:
		return value, nil
	case <-session.resultDone:
		// A response record deletes its waiter before sending it. Check the
		// buffered acknowledgement again so an already-delivered ACK wins when
		// process completion becomes ready at the same time.
		select {
		case value := <-response:
			return value, nil
		default:
		}
		session.mutex.Lock()
		delete(session.pending, request.ID)
		err := session.completedRequestErrorLocked()
		session.mutex.Unlock()
		return Response{}, err
	case <-ctx.Done():
		select {
		case value := <-response:
			return value, nil
		default:
		}
		if session.beforeRequestExpiry != nil {
			session.beforeRequestExpiry()
		}
		if !session.expireRequest(request.ID, ctx.Err()) {
			select {
			case value := <-response:
				return value, nil
			default:
			}
			session.mutex.Lock()
			err := session.sessionErrorLocked()
			session.mutex.Unlock()
			return Response{}, err
		}
		return Response{}, ctx.Err()
	case <-session.context.Done():
		select {
		case value := <-response:
			return value, nil
		default:
		}
		session.mutex.Lock()
		select {
		case value := <-response:
			session.mutex.Unlock()
			return value, nil
		default:
		}
		err := session.sessionErrorLocked()
		session.mutex.Unlock()
		return Response{}, err
	}
}

func (session *nativeSession) expireRequest(id string, cause error) bool {
	session.mutex.Lock()
	if _, exists := session.pending[id]; !exists {
		session.mutex.Unlock()
		return false
	}
	delete(session.pending, id)
	err := session.validator.Expire(id)
	if err == nil {
		err = cause
	}
	session.mutex.Unlock()
	session.fail(err)
	return true
}

func (session *nativeSession) requestIDLocked(prefix string) string {
	session.nextRequestID++
	return fmt.Sprintf("symmetry-%s-%d", prefix, session.nextRequestID)
}

func (session *nativeSession) handleProcessOutput(ctx context.Context, event execution.Event) error {
	session.outputMutex.Lock()
	defer session.outputMutex.Unlock()
	session.mutex.Lock()
	if !session.processReady {
		if len(session.preReadyEvents) >= maxPreReadyEvents || session.preReadyBytes+len(event.Data) > maxPreReadyBytes {
			session.mutex.Unlock()
			err := errors.New("pi process output arrived before process readiness")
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

func (session *nativeSession) handleProcessOutputLocked(ctx context.Context, event execution.Event) error {
	if event.Stream == execution.Stderr {
		err := session.emit(harness.Event{Kind: harness.EventDiagnostic, Stream: string(event.Stream), Sequence: event.Sequence, At: event.At, Diagnostic: true, Code: "native_stderr", Message: "pi emitted stderr"})
		if err != nil {
			session.fail(err)
		}
		return err
	}
	if event.Stream != execution.Stdout {
		return nil
	}
	records, err := session.decoder.Feed(event.Data)
	for _, record := range records {
		session.noteSequence(record.Sequence)
		if handleErr := session.handleRecord(ctx, event, record); handleErr != nil && err == nil {
			err = handleErr
		}
	}
	if err != nil {
		session.fail(err)
	}
	return err
}

func (session *nativeSession) handleRecord(ctx context.Context, processEvent execution.Event, record Record) error {
	if record.DecodeError != nil {
		emitErr := session.emit(harness.Event{Kind: harness.EventDiagnostic, Stream: string(processEvent.Stream), Sequence: record.Sequence, At: processEvent.At, Diagnostic: true, Code: "invalid_native_record", Message: record.DecodeError.Error()})
		if emitErr != nil {
			return errors.Join(record.DecodeError, emitErr)
		}
		return record.DecodeError
	}
	if err := session.emit(harness.Event{Kind: harness.EventNativeFrame, Stream: string(processEvent.Stream), Sequence: record.Sequence, At: processEvent.At}); err != nil {
		return err
	}
	session.mutex.Lock()
	err := session.validator.Observe(record)
	var waiter chan Response
	if err == nil && record.Response != nil {
		if record.Response.Command == CommandAbort && record.Response.Success {
			// Record cancellation at the correlated native acknowledgement, before
			// waking the Control caller. A process exit can otherwise race that
			// goroutine and be incorrectly reported as a process failure.
			session.cancelInFlight = false
			session.cancelApplied = true
		}
		waiter = session.pending[record.Response.ID]
		delete(session.pending, record.Response.ID)
	}
	if err != nil {
		session.mutex.Unlock()
		return err
	}
	if waiter != nil {
		if session.beforeResponsePublish != nil {
			session.beforeResponsePublish()
		}
		waiter <- *record.Response
	}
	session.mutex.Unlock()
	// MessageUpdate deltas are journaled as native frames only; never assembled into a TaskResult.
	session.tryFinalizeTurn()
	return nil
}

func (session *nativeSession) tryFinalizeTurn() {
	session.mutex.Lock()
	if !session.turnStarted || session.turnFinal || session.failure != nil {
		session.mutex.Unlock()
		return
	}
	completion, err := session.validator.Finish()
	cancelApplied := session.cancelApplied
	cancelInFlight := session.cancelInFlight
	settled := session.validator.Settled()
	session.mutex.Unlock()
	if settled && cancelInFlight {
		return
	}
	if err != nil {
		if isTemporaryFinishError(err) {
			return
		}
		if settled && cancelApplied && !errors.Is(err, ErrMissingSessionState) {
			session.completeTurn(harness.TaskResult{Kind: harness.ResultCancelled, Summary: "pi abort was accepted and the native agent settled", Usage: harness.Usage{State: harness.UsageUnknown}}, nil, false)
			return
		}
		if settled {
			reason := protocol.TaskResultReasonMissingResult
			session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: err.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, err, false)
		}
		return
	}
	if cancelApplied {
		session.completeTurn(harness.TaskResult{Kind: harness.ResultCancelled, Summary: "pi abort was accepted and the native agent settled", Usage: harness.Usage{State: harness.UsageUnknown}}, nil, false)
		return
	}
	semantic, err := DecodeAssistantTaskResult(completion.FinalAssistant)
	if err != nil {
		reason := protocol.TaskResultReasonMissingResult
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: err.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, err, false)
		return
	}
	resultKind := harness.ResultSucceeded
	if semantic.Kind == protocol.TaskResultFailed {
		resultKind = harness.ResultFailed
	}
	result := harness.TaskResult{Kind: resultKind, Summary: semantic.Summary, Semantic: &semantic, Reason: semantic.Reason, Usage: harness.Usage{State: harness.UsageUnknown}}
	session.completeTurn(result, nil, true)
}

func (session *nativeSession) finishCancelAttempt() {
	session.mutex.Lock()
	session.cancelInFlight = false
	session.mutex.Unlock()
	session.tryFinalizeTurn()
}

func isTemporaryFinishError(err error) bool {
	return errors.Is(err, ErrNotSettled) || errors.Is(err, ErrPromptNotAccepted) || errors.Is(err, ErrPendingResponse)
}

func (session *nativeSession) completeTurn(result harness.TaskResult, turnErr error, emitTaskResult bool) {
	session.mutex.Lock()
	if session.turnFinal {
		session.mutex.Unlock()
		return
	}
	session.turnFinal = true
	sequence := session.lastSequence
	session.mutex.Unlock()
	if emitTaskResult {
		if err := session.emit(harness.Event{Kind: harness.EventTaskResult, Sequence: sequence, Payload: mustMarshalTaskResult(result.Semantic)}); err != nil {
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

func (session *nativeSession) noteSequence(sequence uint64) {
	session.mutex.Lock()
	if sequence > session.lastSequence {
		session.lastSequence = sequence
	}
	session.mutex.Unlock()
}

func mustMarshalTaskResult(result *protocol.TaskResult) json.RawMessage {
	if result == nil {
		return nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	return encoded
}

func (session *nativeSession) emit(event harness.Event) error {
	session.emitMutex.Lock()
	defer session.emitMutex.Unlock()
	if err := harness.DeliverEvent(session.context, session.sink, event); err != nil {
		return fmt.Errorf("persist pi native event: %w", err)
	}
	session.mutex.Lock()
	session.eventCount++
	if event.Sequence > session.lastSequence {
		session.lastSequence = event.Sequence
	}
	session.mutex.Unlock()
	return nil
}

func (session *nativeSession) fail(cause error) {
	if cause == nil {
		return
	}
	session.mutex.Lock()
	if session.failure != nil {
		session.mutex.Unlock()
		return
	}
	session.failure = cause
	started := session.turnStarted
	session.mutex.Unlock()
	if started {
		reason := protocol.TaskResultReasonUnknownOutcome
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: cause.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, cause, false)
	}
	session.cancel()
}

func (session *nativeSession) usableLocked() error {
	if session.failure != nil {
		return session.failure
	}
	if session.result != nil {
		return session.completedRequestErrorLocked()
	}
	if session.closing {
		return errNativeSessionClosed
	}
	if session.context.Err() != nil {
		return session.sessionErrorLocked()
	}
	if session.process == nil {
		return errors.New("pi native process is unavailable")
	}
	return nil
}

func (session *nativeSession) completedRequestErrorLocked() error {
	if session.failure != nil {
		return session.failure
	}
	if session.turnErr != nil {
		return session.turnErr
	}
	if session.result != nil {
		if session.result.Process.ContainmentError != nil {
			return session.result.Process.ContainmentError
		}
		if session.result.Process.TerminationError != nil {
			return session.result.Process.TerminationError
		}
		if session.result.Process.WaitError != nil {
			return session.result.Process.WaitError
		}
		if session.result.Summary != "" {
			return errors.New(session.result.Summary)
		}
	}
	return errors.New("pi process completed before the native response")
}

func (session *nativeSession) sessionErrorLocked() error {
	if session.failure != nil {
		return session.failure
	}
	if err := session.context.Err(); err != nil {
		return err
	}
	return errNativeSessionClosed
}

func (session *nativeSession) watchProcess() {
	defer session.watchOnce.Do(func() { close(session.watchDone) })
	session.mutex.Lock()
	process := session.process
	session.mutex.Unlock()
	if process == nil {
		session.fail(errNativeProcessNil)
		session.completeFinal(harness.TaskResult{Kind: harness.ResultFailed, Summary: errNativeProcessNil.Error(), Usage: harness.Usage{State: harness.UsageUnknown}})
		return
	}
	processResult := process.Wait()
	session.outputMutex.Lock()
	trailing, closeErr := session.decoder.Close()
	for _, record := range trailing {
		if err := session.handleRecord(context.Background(), execution.Event{Stream: execution.Stdout, Sequence: record.Sequence, At: time.Now().UTC()}, record); err != nil {
			session.fail(err)
		}
	}
	session.outputMutex.Unlock()
	if closeErr != nil {
		session.fail(closeErr)
	}
	session.mutex.Lock()
	session.processResult = &processResult
	turnFinal := session.turnFinal
	session.mutex.Unlock()
	if turnFinal {
		<-session.turnDone
	}
	session.mutex.Lock()
	turnFinal = session.turnFinal
	turnResult := harness.CloneTaskResultPointer(session.turnResult)
	turnErr := session.turnErr
	failure := session.failure
	normalClose := session.closeNormalCandidate
	cancelApplied := session.cancelApplied
	session.mutex.Unlock()
	if !turnFinal {
		if cancelApplied {
			turnResult = &harness.TaskResult{Kind: harness.ResultCancelled, Summary: "pi abort was accepted before the native process stopped", Usage: harness.Usage{State: harness.UsageUnknown}}
			turnErr = nil
		} else {
			reason := protocol.TaskResultReasonMissingResult
			if !processResult.Success() {
				reason = protocol.TaskResultReasonProcessFailure
			}
			cause := failure
			if cause == nil {
				cause = errors.New("pi process ended before a settled structured task result")
			}
			turnResult = &harness.TaskResult{Kind: harness.ResultFailed, Summary: cause.Error(), Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}
			turnErr = cause
		}
		session.completeTurn(*turnResult, turnErr, false)
	}
	if turnResult == nil {
		turnResult = &harness.TaskResult{Kind: harness.ResultFailed, Summary: "pi turn result is unavailable", Usage: harness.Usage{State: harness.UsageUnknown}}
	}
	final := harness.CloneTaskResult(*turnResult)
	final.Process = processResult
	if !processResult.Success() && !expectedNormalClose(processResult, normalClose) && !expectedCancelledExit(processResult, cancelApplied, final) {
		reason := protocol.TaskResultReasonProcessFailure
		final.Kind = harness.ResultFailed
		final.Reason = &reason
		final.Semantic = nil
		final.Summary = "pi process failed after native turn: " + summarizeProcessFailure(processResult)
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
}

func expectedNormalClose(result execution.Result, candidate bool) bool {
	return candidate && result.Terminated && result.SinkError == nil && result.OutputError == nil &&
		result.TerminationError == nil && result.ContainmentError == nil
}

func expectedCancelledExit(result execution.Result, cancelApplied bool, final harness.TaskResult) bool {
	return cancelApplied && final.Kind == harness.ResultCancelled && result.Terminated &&
		result.SinkError == nil && result.OutputError == nil &&
		result.TerminationError == nil && result.ContainmentError == nil
}

func (session *nativeSession) completeFinal(result harness.TaskResult) {
	session.resultOnce.Do(func() {
		stored := harness.CloneTaskResult(result)
		session.mutex.Lock()
		session.result = &stored
		session.mutex.Unlock()
		close(session.resultDone)
	})
}

func summarizeProcessFailure(result execution.Result) string {
	if result.WaitError != nil {
		return result.WaitError.Error()
	}
	if result.SinkError != nil {
		return result.SinkError.Error()
	}
	if result.OutputError != nil {
		return result.OutputError.Error()
	}
	if result.TerminationError != nil {
		return result.TerminationError.Error()
	}
	if result.ContainmentError != nil {
		return result.ContainmentError.Error()
	}
	if result.OutputTruncated {
		return "process output was truncated"
	}
	return fmt.Sprintf("process exited with code %d", result.ExitCode)
}
