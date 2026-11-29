package app

import (
	"context"
	"errors"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func (daemon *daemon) flushRun(ctx context.Context, journal state.RunJournal) (err error) {
	defer func() {
		if err == nil {
			return
		}
		var failure *outboxFailure
		if !errors.As(err, &failure) {
			err = &outboxFailure{journal: journal, err: err}
		}
	}()

	key := journal.Key()
	if journal.NativeUsageRecoveryRequired {
		if daemon.liveNativeUsageSettlementOwns(key) {
			return nil
		}
		updated, usage, recoveryErr := daemon.recoverNativeUsageDelivery(journal)
		if recoveryErr != nil {
			return recoveryErr
		}
		journal = updated
		updated, recoveryErr = daemon.queueNativeUsageRecoveryTerminal(ctx, journal, nil)
		if recoveryErr != nil {
			return recoveryErr
		}
		journal = updated
		updated, recoveryErr = daemon.store.ClearNativeUsageRecoveryRequired(key, usage)
		if recoveryErr != nil {
			return recoveryErr
		}
		journal = updated
	}
	if journal.LocalState == "stale" {
		// A stale run sends no ordinary lifecycle traffic, but immutable Goal receipts and
		// acknowledgements still need final delivery or retirement — cleanup can erase them.
		updated, _, err := daemon.flushGoalDeliveries(ctx, journal)
		if err != nil {
			return err
		}
		journal = updated
		for len(journal.PendingCommandAcknowledgements) > 0 {
			acknowledgement := journal.PendingCommandAcknowledgements[0]
			updated, err = daemon.deliverAcknowledgement(ctx, journal, acknowledgement)
			journal = updated
			if err != nil {
				return err
			}
		}
		if hasPendingStaleOutbox(journal) {
			return nil
		}
		return daemon.scheduleCleanup(ctx, journal)
	}
	if journal.LocalState == "cleanup_pending" {
		updated, _, err := daemon.flushGoalDeliveries(ctx, journal)
		if err != nil {
			return err
		}
		if updated.HasPendingGoalDeliveries() {
			return nil
		}
		return daemon.scheduleCleanup(ctx, updated)
	}
	if daemon.isStarting(key) {
		// A nil return here defers rather than succeeds: the outbox retries on
		// its wake signal and 1s interval; journal readers must wait for !isStarting.
		return nil
	}
	if journal.LocalState == "terminal_pending" && journal.TerminalVerdict != "" && journal.TerminalVerdict != state.TerminalVerdictAccepted {
		updated, err := daemon.store.ResolveTerminalForCleanup(key, journal.TerminalVerdict, daemon.now())
		if err != nil {
			return err
		}
		if !updated.HasProcessDetails() {
			return daemon.flushRun(ctx, updated)
		}
		daemon.releaseSlotOnce(key)
		journal = updated
	}
	updated, _, err := daemon.flushGoalDeliveries(ctx, journal)
	journal = updated
	if err != nil {
		return err
	}
	predecessorsUnavailable := false
	updated, err = daemon.deliverEventsBeforeAppliedInputAcknowledgement(ctx, journal)
	journal = updated
	if err != nil {
		if journal.LocalState != "terminal_pending" || !terminalPredecessorUnavailable(err) {
			return err
		}
		updated, retireErr := daemon.retireOrdinaryTerminalOutbox(journal)
		if retireErr != nil {
			return retireErr
		}
		journal = updated
		predecessorsUnavailable = true
	}
	for len(journal.PendingTransitions) > 0 {
		nextTransition := journal.PendingTransitions[0]
		if isTerminalTransition(nextTransition.State) {
			if !predecessorsUnavailable {
				updated, delivered, err := daemon.deliverAppliedInputAcknowledgement(ctx, journal)
				journal = updated
				if err != nil {
					return err
				}
				updated, err = daemon.deliverPendingEvents(ctx, journal)
				journal = updated
				if err != nil {
					if !terminalPredecessorUnavailable(err) {
						return err
					}
					updated, retireErr := daemon.retireOrdinaryTerminalOutbox(journal)
					if retireErr != nil {
						return retireErr
					}
					journal = updated
					predecessorsUnavailable = true
				}
				if delivered {
					continue
				}
				if len(journal.PendingEvents) > 0 {
					continue
				}
			}
		} else {
			delivered, err := daemon.deliverAppliedInputAcknowledgementAndEvents(ctx, &journal)
			if err != nil {
				return err
			}
			if delivered {
				continue
			}
		}
		if isTerminalTransition(journal.PendingTransitions[0].State) {
			// A validator can atomically append evidence and a terminal while earlier transitions
			// are being delivered: drain the evidence prerequisite before terminal delivery.
			updated, loadErr := daemon.store.LoadJournal(key)
			if loadErr != nil {
				return loadErr
			}
			journal = updated
			updated, _, flushErr := daemon.flushGoalDeliveries(ctx, journal)
			if flushErr != nil {
				return flushErr
			}
			journal = updated
			if len(journal.PendingTransitions) == 0 {
				continue
			}
		}
		updated, err := daemon.store.MarkTransitionAttempted(key, journal.PendingTransitions[0].TransitionID)
		if err != nil {
			return err
		}
		journal = updated
		transition := journal.PendingTransitions[0]
		wasTerminal := journal.LocalState == "terminal_pending"
		requestContext, cancel := daemon.controlContext(ctx)
		err = daemon.control.Transition(requestContext, journal.RunID, transition)
		cancel()
		current, loadErr := daemon.store.LoadJournal(key)
		if loadErr != nil {
			return loadErr
		}
		journal = current
		if !current.HasPendingTransition(transition.TransitionID) {
			return errOutboxChanged
		}
		if err != nil {
			if !wasTerminal && journal.LocalState == "terminal_pending" && !isTerminalTransition(transition.State) {
				return errOutboxChanged
			}
			if isTerminalTransition(transition.State) {
				return daemon.handleTerminalDeliveryError(journal, err)
			}
			if journal.LocalState == "terminal_pending" && terminalPredecessorUnavailable(err) {
				updated, retireErr := daemon.retireOrdinaryTerminalOutbox(journal)
				if retireErr != nil {
					return retireErr
				}
				journal = updated
				predecessorsUnavailable = true
				continue
			}
			return daemon.handleOrdinaryDeliveryError(ctx, journal, err, "transition ownership lost")
		}
		if journal.LocalState == "terminal_pending" && isTerminalTransition(transition.State) {
			updated, err := daemon.resolveTerminal(journal, state.TerminalVerdictAccepted)
			if err != nil {
				return err
			}
			journal = updated
		}
		updated, err = daemon.store.MarkTransitionsDelivered(key, []string{transition.TransitionID})
		if err != nil {
			return err
		}
		journal = updated
	}
	if _, err := daemon.deliverAppliedInputAcknowledgementAndEvents(ctx, &journal); err != nil {
		return err
	}
	for len(journal.PendingCommandAcknowledgements) > 0 {
		acknowledgement := journal.PendingCommandAcknowledgements[0]
		updated, err := daemon.deliverAcknowledgement(ctx, journal, acknowledgement)
		journal = updated
		if err != nil {
			return err
		}
	}
	// The retained-session stop receipt stays blocked until Control has acknowledged the terminal
	// transition: releasing the session earlier would let a subsequent Run overlap a terminal one.
	updated, _, err = daemon.flushGoalDeliveries(ctx, journal)
	journal = updated
	if err != nil {
		return err
	}
	if journal.LocalState == "terminal_pending" && journal.TerminalVerdict == state.TerminalVerdictAccepted && len(journal.PendingEvents) == 0 && len(journal.PendingTransitions) == 0 && len(journal.PendingCommandAcknowledgements) == 0 && !journal.HasPendingGoalDeliveries() {
		if journal.HasProcessDetails() || daemon.cleanupBlocked(key) {
			daemon.releaseSlotOnce(key)
			return nil
		}
		updated, err := daemon.enterCleanupPending(journal)
		if err != nil {
			return err
		}
		return daemon.scheduleCleanup(ctx, updated)
	}
	return nil
}

func (daemon *daemon) deliverEventsBeforeAppliedInputAcknowledgement(ctx context.Context, journal state.RunJournal) (state.RunJournal, error) {
	intent := journal.InputCommandIntent
	if intent == nil || intent.Outcome != "applied" || intent.AcknowledgementDelivered {
		return daemon.deliverPendingEvents(ctx, journal)
	}
	events := make([]protocol.RunEvent, 0, len(journal.PendingEvents))
	for _, event := range journal.PendingEvents {
		if event.Sequence <= intent.EventSequenceBarrier {
			events = append(events, event)
		}
	}
	return daemon.deliverEvents(ctx, journal, events)
}

func (daemon *daemon) deliverPendingEvents(ctx context.Context, journal state.RunJournal) (state.RunJournal, error) {
	if len(journal.PendingEvents) == 0 && journal.DroppedOutputChunks > 0 {
		return daemon.queueOutputTruncatedMarker(journal)
	}
	return daemon.deliverEvents(ctx, journal, journal.PendingEvents)
}

func (daemon *daemon) deliverEvents(ctx context.Context, journal state.RunJournal, events []protocol.RunEvent) (state.RunJournal, error) {
	if len(events) == 0 {
		if journal.DroppedOutputChunks > 0 {
			return daemon.queueOutputTruncatedMarker(journal)
		}
		return journal, nil
	}
	key := journal.Key()
	wasTerminal := journal.LocalState == "terminal_pending"
	requestContext, cancel := daemon.controlContext(ctx)
	err := daemon.control.AppendEvents(requestContext, journal.RunID, protocol.AppendEventsRequest{Fence: journal.Fence(), Events: events})
	cancel()
	if err != nil {
		current, loadErr := daemon.store.LoadJournal(key)
		if loadErr != nil {
			return journal, loadErr
		}
		journal = current
		if !wasTerminal && journal.LocalState == "terminal_pending" {
			return journal, errOutboxChanged
		}
		return journal, daemon.handleOrdinaryDeliveryError(ctx, journal, err, "event ownership lost")
	}
	ids := make([]string, len(events))
	for index, event := range events {
		ids[index] = event.EventID
	}
	daemon.eventReceiptMu.Lock()
	updated, appended, err := daemon.store.MarkEventsDeliveredAndQueueOutputTruncatedMarker(key, ids, daemon.now(), daemon.options.newID)
	daemon.eventReceiptMu.Unlock()
	if err != nil {
		return journal, err
	}
	if appended {
		daemon.signalOutboxFor(key)
	}
	return updated, nil
}

func (daemon *daemon) queueOutputTruncatedMarker(journal state.RunJournal) (state.RunJournal, error) {
	updated, appended, err := daemon.store.QueueOutputTruncatedMarker(journal.Key(), daemon.now(), daemon.options.newID)
	if err != nil {
		return journal, err
	}
	if appended {
		daemon.signalOutboxFor(journal.Key())
	}
	return updated, nil
}

func (daemon *daemon) deliverAppliedInputAcknowledgement(ctx context.Context, journal state.RunJournal) (state.RunJournal, bool, error) {
	intent := journal.InputCommandIntent
	if intent == nil || intent.Outcome != "applied" || intent.AcknowledgementDelivered || journal.HasPendingTransition(intent.RunningTransitionID) {
		return daemon.deliverAppliedControlAcknowledgement(ctx, journal)
	}
	for _, acknowledgement := range journal.PendingCommandAcknowledgements {
		if acknowledgement.AckID == intent.AckID {
			updated, err := daemon.deliverAcknowledgement(ctx, journal, acknowledgement)
			return updated, true, err
		}
	}
	return journal, false, errors.New("applied input acknowledgement is not pending")
}

func (daemon *daemon) deliverAppliedInputAcknowledgementAndEvents(ctx context.Context, journal *state.RunJournal) (bool, error) {
	updated, delivered, err := daemon.deliverAppliedInputAcknowledgement(ctx, *journal)
	*journal = updated
	if err != nil || !delivered {
		return delivered, err
	}
	updated, err = daemon.deliverPendingEvents(ctx, *journal)
	*journal = updated
	return delivered, err
}

func (daemon *daemon) deliverAcknowledgement(ctx context.Context, journal state.RunJournal, acknowledgement protocol.CommandAcknowledgement) (state.RunJournal, error) {
	key := journal.Key()
	wasTerminal := journal.LocalState == "terminal_pending"
	requestContext, cancel := daemon.controlContext(ctx)
	err := daemon.control.AcknowledgeCommand(requestContext, acknowledgement.CommandID, acknowledgement)
	cancel()
	current, loadErr := daemon.store.LoadJournal(key)
	if loadErr != nil {
		return journal, loadErr
	}
	journal = current
	if !hasPendingAcknowledgement(journal, acknowledgement.AckID) {
		return journal, errOutboxChanged
	}
	if err != nil {
		if !wasTerminal && journal.LocalState == "terminal_pending" {
			return journal, errOutboxChanged
		}
		if journal.LocalState == "stale" && (control.IsOwnershipLost(err) || control.IsTerminalGraceExpired(err) || invalidatedSupervisoryAcknowledgement(journal, acknowledgement, err)) {
			updated, markErr := daemon.markCommandAcknowledgementDelivered(key, acknowledgement)
			if markErr != nil {
				return journal, markErr
			}
			return updated, nil
		}
		if updated, retired, retireErr := daemon.retireAcceptedTerminalAcknowledgement(journal, acknowledgement, err); retired || retireErr != nil {
			if retireErr != nil {
				return journal, retireErr
			}
			return updated, nil
		}
		return journal, daemon.handleAcknowledgementDeliveryError(ctx, journal, err)
	}
	if journal.LocalState == "terminal_pending" {
		daemon.releaseSlotOnce(key)
	}
	updated, err := daemon.markCommandAcknowledgementDelivered(key, acknowledgement)
	if err != nil {
		return journal, err
	}
	return updated, nil
}
