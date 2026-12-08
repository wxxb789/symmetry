package omo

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

func (session *nativeSession) closeOnce(ctx context.Context) error {
	session.mutex.Lock()
	active := session.turnStarted && !session.turnFinal && session.failure == nil
	session.mutex.Unlock()
	if active {
		bounded, cancel := context.WithTimeout(ctx, 6*time.Second)
		_, _ = session.Control(bounded, harness.ControlRequest{CommandID: "symmetry-close", Kind: harness.ControlCancel})
		cancel()
	}
	session.mutex.Lock()
	session.closing = true
	session.normalClose = session.turnFinal && session.failure == nil && session.turnErr == nil && session.context.Err() == nil
	normalClose := session.normalClose
	process := session.process
	session.mutex.Unlock()
	defer session.cancel()
	if process == nil {
		return nil
	}
	drained := false
	var inputErr error
	if input, ok := process.(interface{ CloseInput() error }); normalClose && ok {
		// Offer classic RPC stdin EOF and keep the event lifetime alive while
		// Runner waits for the child, both pipe EOFs and consumer persistence.
		// Terminate itself stops delivery, so it is only a fallback until drain.
		inputErr = input.CloseInput()
		if inputErr != nil {
			inputErr = fmt.Errorf("close OmO native input: %w", inputErr)
			session.fail(inputErr)
		} else {
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-session.processDone:
				drained = true
			case <-timer.C:
			case <-ctx.Done():
			}
			timer.Stop()
		}
	}
	if !drained {
		// A failed, blocked or legacy session still releases backpressure
		// before the same Runner owner performs bounded containment cleanup.
		session.cancel()
	}
	// After a natural drain this only joins/retries the existing containment
	// finalizer; it never replaces the Runner's process or receipt owner.
	if err := process.Terminate(ctx, 5*time.Second); err != nil {
		return errors.Join(inputErr, err)
	}
	select {
	case <-session.processDone:
		return inputErr
	case <-ctx.Done():
		return errors.Join(inputErr, ctx.Err())
	}
}

func (session *nativeSession) call(ctx context.Context, request Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	session.mutex.Lock()
	if err := ctx.Err(); err != nil {
		session.mutex.Unlock()
		return Response{}, err
	}
	if err := session.usableLocked(); err != nil {
		session.mutex.Unlock()
		return Response{}, err
	}
	session.nextID++
	request.ID = fmt.Sprintf("symmetry-rpc-%d", session.nextID)
	if err := session.validator.Register(request); err != nil {
		session.mutex.Unlock()
		session.fail(err)
		return Response{}, err
	}
	response := make(chan Response, 1)
	session.pending[request.ID] = response
	process := session.process
	session.mutex.Unlock()
	encoded, err := json.Marshal(request)
	if err != nil {
		session.fail(err)
		return Response{}, err
	}
	if err := process.WriteInputContext(ctx, append(encoded, '\n')); err != nil {
		// Runner closes an interrupted write transport permanently. The effect
		// can be read after retained recovery, never sent under a fresh identity.
		cause := errors.Join(ErrUnknownOutcome, err)
		session.fail(cause)
		return Response{}, cause
	}
	select {
	case value := <-response:
		return value, nil
	default:
	}
	select {
	case value := <-response:
		return value, nil
	case <-ctx.Done():
		session.mutex.Lock()
		// Publishing the response and removing its waiter are atomic with this
		// decision, so an ACK cannot disappear into the timeout race.
		select {
		case value := <-response:
			session.mutex.Unlock()
			return value, nil
		default:
		}
		delete(session.pending, request.ID)
		expireErr := session.validator.Expire(request.ID)
		session.mutex.Unlock()
		if request.Type == CommandProtocol || request.Type == CommandGetState {
			session.fail(expireErr)
		}
		return Response{}, errors.Join(ErrUnknownOutcome, ctx.Err())
	case <-session.context.Done():
		session.mutex.Lock()
		select {
		case value := <-response:
			session.mutex.Unlock()
			return value, nil
		default:
		}
		delete(session.pending, request.ID)
		err := session.failure
		if err == nil {
			err = session.context.Err()
		}
		session.mutex.Unlock()
		return Response{}, err
	case <-session.processDone:
		select {
		case value := <-response:
			return value, nil
		default:
		}
		session.mutex.Lock()
		delete(session.pending, request.ID)
		err := session.finalErr
		session.mutex.Unlock()
		if err == nil {
			err = errors.New("OmO process stopped before a correlated response")
		}
		return Response{}, err
	}
}

func (session *nativeSession) handleOutput(_ context.Context, event execution.Event) error {
	session.outputMutex.Lock()
	defer session.outputMutex.Unlock()
	session.mutex.Lock()
	if !session.ready {
		if len(session.preReady) >= 64 || session.preReadyBytes+len(event.Data) > 1<<20 {
			session.mutex.Unlock()
			err := errors.New("OmO pre-ready output exceeds bound")
			session.fail(err)
			return err
		}
		event.Data = append([]byte(nil), event.Data...)
		session.preReady = append(session.preReady, event)
		session.preReadyBytes += len(event.Data)
		session.mutex.Unlock()
		return nil
	}
	session.mutex.Unlock()
	return session.handleOutputLocked(event)
}

func (session *nativeSession) handleOutputLocked(event execution.Event) error {
	if event.Stream == execution.Stderr {
		err := session.emit(harness.Event{Kind: harness.EventDiagnostic, Stream: string(event.Stream), At: event.At, Diagnostic: true, Code: "native_stderr", Message: "OmO emitted a native diagnostic"})
		if err != nil {
			session.fail(err)
		}
		return err
	}
	if event.Stream != execution.Stdout {
		return nil
	}
	records, decodeErr := session.decoder.Feed(event.Data)
	for _, record := range records {
		if record.DecodeError != nil {
			session.fail(record.DecodeError)
			return record.DecodeError
		}
		// Only metadata crosses the event boundary. Never forward raw native
		// state, model, argv, environment, paths, UI text or usage payloads.
		if err := session.emit(harness.Event{Kind: harness.EventNativeFrame, Stream: string(event.Stream), Sequence: record.Sequence, At: event.At}); err != nil {
			session.fail(err)
			return err
		}
		session.mutex.Lock()
		err := session.validator.Observe(record)
		if err == nil && record.Response != nil {
			if waiter := session.pending[record.Response.ID]; waiter != nil {
				waiter <- *record.Response
				delete(session.pending, record.Response.ID)
			}
		}
		session.mutex.Unlock()
		if err != nil {
			session.fail(err)
			return err
		}
		if record.Type != "response" {
			switch record.Type {
			case "agent_start", "agent_end", "agent_settled", "agent_idle", "turn_start", "turn_end", "message_start", "message_update", "message_end", "tool_execution_start", "tool_execution_update", "tool_execution_end":
			default:
				if err := session.emit(harness.Event{Kind: harness.EventDiagnostic, Sequence: record.Sequence, At: event.At, Diagnostic: true, Code: "native_notification", Message: "OmO emitted a non-terminal native notification"}); err != nil {
					session.fail(err)
					return err
				}
			}
		}
		session.tryFinalize()
		session.mutex.Lock()
		failure := session.failure
		session.mutex.Unlock()
		if failure != nil {
			return failure
		}
	}
	if decodeErr != nil {
		session.fail(decodeErr)
	}
	return decodeErr
}

func (session *nativeSession) tryFinalize() {
	session.mutex.Lock()
	if !session.turnStarted || session.turnFinal || session.completing || session.failure != nil || session.cancelInFlight {
		session.mutex.Unlock()
		return
	}
	final, err := session.validator.Finish()
	cancelled := session.cancelApplied && session.validator.idle && session.validator.promptAccepted
	state, stateOK := session.validator.SessionState()
	session.mutex.Unlock()
	if cancelled {
		reason := protocol.TaskResultReasonCancelled
		session.completeTurn(harness.TaskResult{Kind: harness.ResultCancelled, Summary: "OmO cancellation drained to agent_idle", Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, nil, false)
		return
	}
	if err != nil {
		if !temporaryCompletion(err) {
			reason := protocol.TaskResultReasonMissingResult
			session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: "OmO settled without matching final output", Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, err, true)
		}
		return
	}
	semantic, err := DecodeAssistantTaskResult(final)
	if err != nil {
		reason := protocol.TaskResultReasonMissingResult
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: "OmO final output does not satisfy TaskResult", Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, err, true)
		return
	}
	if !stateOK {
		session.fail(ErrProtocol)
		return
	}
	if err := validateSessionHeader(state.SessionFile, state.SessionID, session.workspace); err != nil {
		session.fail(err)
		return
	}
	kind := harness.ResultSucceeded
	if semantic.Kind == protocol.TaskResultFailed {
		kind = harness.ResultFailed
	}
	session.completeTurn(harness.TaskResult{Kind: kind, Summary: semantic.Summary, Semantic: &semantic, Reason: semantic.Reason, Usage: harness.Usage{State: harness.UsageUnknown}}, nil, true)
}

func (session *nativeSession) completeTurn(result harness.TaskResult, turnErr error, normalTerminal bool) {
	session.mutex.Lock()
	if session.turnFinal || session.completing || (normalTerminal && (session.cancelInFlight || session.cancelApplied)) {
		session.mutex.Unlock()
		return
	}
	session.completing = true
	sequence := session.lastSequence
	session.mutex.Unlock()
	var sinkErr error
	if result.Semantic != nil {
		encoded, err := json.Marshal(result.Semantic)
		if err == nil {
			sinkErr = session.emit(harness.Event{Kind: harness.EventTaskResult, Sequence: sequence, Payload: encoded})
		} else {
			sinkErr = err
		}
	}
	if sinkErr != nil {
		reason := protocol.TaskResultReasonUnknownOutcome
		result = harness.TaskResult{Kind: harness.ResultFailed, Summary: "OmO result could not be persisted", Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}
		turnErr = sinkErr
	}
	session.mutex.Lock()
	if sinkErr != nil && session.failure == nil {
		session.failure = sinkErr
	}
	session.turnFinal, session.completing = true, false
	session.turnResult, session.turnErr = result, turnErr
	session.turnOnce.Do(func() { close(session.turnDone) })
	session.mutex.Unlock()
	if sinkErr != nil {
		session.cancel()
	}
}

func (session *nativeSession) emit(event harness.Event) error {
	session.emitMutex.Lock()
	defer session.emitMutex.Unlock()
	if err := harness.DeliverEvent(session.context, session.sink, event); err != nil {
		return fmt.Errorf("persist OmO native event: %w", err)
	}
	session.mutex.Lock()
	session.eventCount++
	if event.Sequence > session.lastSequence {
		session.lastSequence = event.Sequence
	}
	session.mutex.Unlock()
	return nil
}

func (session *nativeSession) usableLocked() error {
	if session.failure != nil {
		return session.failure
	}
	if session.closing || session.processFinished {
		return errors.New("OmO process is closed")
	}
	if session.context.Err() != nil {
		return session.context.Err()
	}
	if session.process == nil {
		return errors.New("OmO process is unavailable")
	}
	return nil
}

func (session *nativeSession) fail(err error) {
	if err == nil {
		return
	}
	session.mutex.Lock()
	if session.failure == nil {
		session.failure = err
	}
	started := session.turnStarted
	session.mutex.Unlock()
	if started {
		reason := protocol.TaskResultReasonUnknownOutcome
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: "OmO native outcome is unverified", Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, err, false)
	}
	session.cancel()
}

func (session *nativeSession) watchProcess() {
	processResult := session.process.Wait()
	session.outputMutex.Lock()
	decodeErr := session.decoder.Close()
	session.outputMutex.Unlock()
	if decodeErr != nil {
		session.fail(decodeErr)
	}
	session.mutex.Lock()
	completing := session.completing
	session.mutex.Unlock()
	if completing {
		<-session.turnDone
	}
	session.mutex.Lock()
	turnFinal := session.turnFinal
	normalClose := session.normalClose
	failure := session.failure
	session.mutex.Unlock()
	if !turnFinal {
		reason := protocol.TaskResultReasonMissingResult
		if !processResult.Success() {
			reason = protocol.TaskResultReasonProcessFailure
		}
		err := errors.New("OmO process ended before a persisted terminal result")
		if failure != nil {
			err = failure
		}
		session.completeTurn(harness.TaskResult{Kind: harness.ResultFailed, Summary: "OmO process ended without a complete result", Reason: &reason, Usage: harness.Usage{State: harness.UsageUnknown}}, err, false)
	}
	session.mutex.Lock()
	final, finalErr := session.turnResult, session.turnErr
	final.Process = processResult
	final.EventCount, final.LastSequence = session.eventCount, session.lastSequence
	expectedStop := normalClose && processResult.Terminated && processResult.SinkError == nil && processResult.OutputError == nil && !processResult.OutputTruncated && processResult.TerminationError == nil && processResult.ContainmentError == nil
	if !processResult.Success() && !expectedStop {
		reason := protocol.TaskResultReasonProcessFailure
		final.Kind, final.Semantic, final.Reason, final.Summary = harness.ResultFailed, nil, &reason, "OmO process or containment failed"
		finalErr = errors.Join(finalErr, processResult.WaitError, processResult.SinkError, processResult.OutputError, processResult.TerminationError, processResult.ContainmentError)
		if finalErr == nil {
			finalErr = errors.New(final.Summary)
		}
	}
	if session.failure != nil {
		reason := protocol.TaskResultReasonUnknownOutcome
		final.Kind, final.Semantic, final.Reason, final.Summary = harness.ResultFailed, nil, &reason, "OmO native lifecycle failed"
		finalErr = errors.Join(finalErr, session.failure)
	}
	session.final, session.finalErr, session.processFinished = final, finalErr, true
	close(session.processDone)
	session.mutex.Unlock()
	session.cancel()
}
