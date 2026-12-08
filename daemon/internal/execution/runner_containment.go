package execution

import (
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
)

var errContainmentAuthorityUncertain = errors.New("containment authority persistence is uncertain")

func (process *Process) failContainment(err error) error {
	process.setContainmentError(errors.Join(process.containmentFinalizationBaseError(), err))
	return err
}

func (process *Process) failContainmentWith(recorded, returned error) error {
	process.setContainmentError(errors.Join(process.containmentFinalizationBaseError(), recorded))
	return returned
}

// Fails closed when the callback or the frozen authority is missing: proceeding
// would drop the receipt/release fence this retry preserves.
func (process *Process) persistUncertainAuthority() error {
	if (process.persistProcessWithAuthority == nil && process.persistAuthority == nil) || process.containmentAuthority == nil {
		return process.failContainment(errors.New("containment authority persistence callback is unavailable"))
	}
	authorityCopy := process.containmentAuthority.Clone()
	callbackAuthority := authorityCopy.Clone()
	var persistErr error
	if process.persistProcessWithAuthority != nil {
		persistErr = process.persistProcessWithAuthority(process.PID, process.Identity, &callbackAuthority)
	} else {
		persistErr = process.persistAuthority(process.PID, process.Identity, &callbackAuthority)
	}
	if persistErr != nil {
		return process.failContainmentWith(fmt.Errorf("retry process containment authority persistence: %w", persistErr), persistErr)
	}
	process.containmentAuthorityUncertain = false
	return nil
}

func (process *Process) persistReceiptOrAbort(receipt authority.StopReceipt) error {
	if process.containmentReceiptSaved {
		return nil
	}
	if process.persistStopReceipt == nil {
		if process.containmentAuthorityUncertain {
			return process.failContainment(errContainmentAuthorityUncertain)
		}
		if process.containmentAuthority != nil || process.stopReceiptRequired {
			return process.failContainment(errors.New("durable containment stop receipt callback is missing"))
		}
		aborter, ok := process.containment.(platform.ContainmentStopReceiptAborter)
		if !ok {
			return process.failContainment(errors.New("pre-authority containment abort capability is missing"))
		}
		if err := aborter.AbortContainment(); err != nil {
			return process.failContainment(err)
		}
		process.containmentReceiptSaved = true
		return nil
	}
	if err := process.persistStopReceipt(process.PID, process.Identity, receipt); err != nil {
		return process.failContainmentWith(fmt.Errorf("persist containment stop receipt: %w", err), err)
	}
	process.containmentReceiptSaved = true
	return nil
}

func (process *Process) closeOwnerOnce(persistUnproven bool) error {
	closeRetryable := false
	if retryer, ok := process.containment.(platform.ContainmentCloseRetryer); ok {
		closeRetryable = retryer.ContainmentCloseRetryable()
	}
	if process.containmentCloseAttempted && !closeRetryable {
		return nil
	}
	process.containmentCloseAttempted = true
	err := process.containment.Close()
	if err == nil {
		return nil
	}
	if persistUnproven {
		// ContainmentUnproven is a durable descendant-observation marker: an owner
		// without the explicit observer capability must keep its authority for recovery.
		_, supportsUnprovenObserver := process.containment.(containmentUnprovenCallbackSetter)
		responseLost := errors.Is(err, platform.ErrLinuxSupervisorResponseLost)
		if supportsUnprovenObserver && !responseLost && process.persistContainmentUnproven != nil && !process.containmentUnprovenPersisted {
			persist := process.containmentUnprovenCallback
			if persist == nil {
				persist = func() error {
					return process.persistContainmentUnproven(process.PID, process.Identity)
				}
			}
			if persistErr := persist(); persistErr == nil {
				process.containmentUnprovenPersisted = true
			} else {
				err = errors.Join(err, fmt.Errorf("persist containment uncertainty: %w", persistErr))
			}
		}
	}
	retryableAfterFailure := false
	if retryer, ok := process.containment.(platform.ContainmentCloseRetryer); ok {
		retryableAfterFailure = retryer.ContainmentCloseRetryable()
	}
	if !retryableAfterFailure {
		process.containmentStableError = errors.Join(process.containmentStableError, err)
	}
	process.setContainmentError(errors.Join(process.containmentInitialError, err))
	return err
}

func (process *Process) finalizeContainment() error {
	process.containmentFinalized = true
	finalErr := process.containmentFinalizationBaseError()
	process.setContainmentError(finalErr)
	return finalErr
}

func (process *Process) closeContainmentAttempt(expectedCloneFinalization <-chan struct{}) error {
	if process == nil {
		return nil
	}
	if process.backend != nil && process.backend.closeLinuxV2Containment != nil {
		return process.closeLinuxV2ContainmentAttempt(expectedCloneFinalization)
	}
	if process.containment == nil && !process.pendingSupervisorHandoff() {
		return nil
	}
	process.containmentFinalizeMutex.Lock()
	defer process.containmentFinalizeMutex.Unlock()
	if !process.containmentFinalizationStarted {
		process.containmentFinalizationStarted = true
		process.containmentInitialError = process.containmentFailure()
	}
	if process.containmentFinalized {
		return process.containmentFailure()
	}
	if process.pendingSupervisorHandoff() {
		provider, hasReceiptProvider := process.containmentStopReceiptProvider()
		if err := process.closeContainmentOwnerLocked(); err != nil {
			return err
		}
		return process.finalizeSupervisorHandoffLocked(provider, hasReceiptProvider)
	}
	provider, hasReceiptProvider := process.containment.(platform.ContainmentStopReceiptProvider)
	if !hasReceiptProvider && process.stopReceiptRequired {
		return process.failContainment(errors.New("containment stop receipt provider is missing"))
	}
	if !hasReceiptProvider && process.containmentAuthorityUncertain {
		return process.failContainment(errContainmentAuthorityUncertain)
	}

	if err := process.closeOwnerOnce(true); err != nil {
		return err
	}

	if !hasReceiptProvider {
		return process.finalizeContainment()
	}
	receipt, available := provider.ContainmentStopReceipt()
	if available {
		if process.containmentAuthorityUncertain {
			if err := process.persistUncertainAuthority(); err != nil {
				return err
			}
		}
		if err := process.persistReceiptOrAbort(receipt); err != nil {
			return err
		}
		if process.persistStopReceipt == nil && !process.stopReceiptRequired {
			if process.containmentAuthorityUncertain {
				return process.failContainment(errContainmentAuthorityUncertain)
			}
			// AbortContainment already performed the release.
			return process.finalizeContainment()
		}
		if releaser, ok := process.containment.(platform.ContainmentStopReceiptReleaser); ok {
			if err := releaser.ReleaseContainment(); err != nil {
				return process.failContainmentWith(fmt.Errorf("release containment authority: %w", err), err)
			}
		} else {
			return process.failContainment(errors.New("containment stop receipt releaser is missing"))
		}
	} else if process.stopReceiptRequired || process.containmentAuthorityUncertain {
		return process.failContainment(errors.New("containment stop receipt is unavailable"))
	}
	return process.finalizeContainment()
}

func (process *Process) closeLinuxV2ContainmentAttempt(expectedCloneFinalization <-chan struct{}) error {
	process.containmentFinalizeMutex.Lock()
	defer process.containmentFinalizeMutex.Unlock()
	if expectedCloneFinalization != nil {
		// A concurrent FinalizeContainment call may have consumed the
		// reserved attempt while this goroutine waited for the finalizer lock.
		select {
		case <-expectedCloneFinalization:
			return process.containmentFailure()
		default:
		}
	}
	if process.backend.deferLinuxV2FinalizeUntilOutputDrain && process.backend.recordLinuxV2CloneOutcome != nil {
		process.errorMutex.Lock()
		resultPublished := !process.result.FinishedAt.IsZero()
		exitCode, waitError := process.result.ExitCode, process.result.WaitError
		process.errorMutex.Unlock()
		if resultPublished {
			process.backend.recordLinuxV2CloneOutcome(process.linuxCloneRunOutcome(exitCode, waitError))
		}
	}
	if !process.containmentFinalizationStarted {
		process.containmentFinalizationStarted = true
		process.containmentInitialError = process.containmentFailure()
	}
	if process.containmentFinalized {
		return process.containmentFailure()
	}
	if process.backend.deferLinuxV2FinalizeUntilOutputDrain {
		process.terminationMutex.Lock()
		process.cloneFinalizationStarted = true
		// Terminate may have reserved this open signal before scheduling the
		// finalizer goroutine. Reuse it so every waiter observes that attempt.
		cloneFinalizationDone := process.cloneFinalizationDone
		if cloneFinalizationDone != nil {
			select {
			case <-cloneFinalizationDone:
				cloneFinalizationDone = nil
			default:
			}
		}
		if cloneFinalizationDone == nil {
			cloneFinalizationDone = make(chan struct{})
			process.cloneFinalizationDone = cloneFinalizationDone
		}
		process.terminationMutex.Unlock()
		defer func() {
			process.terminationMutex.Lock()
			close(cloneFinalizationDone)
			process.terminationMutex.Unlock()
		}()
	}
	finalizeErr := process.backend.closeLinuxV2Containment()
	if finalizeErr != nil {
		return process.failContainment(finalizeErr)
	}
	finalErr := process.finalizeContainment()
	process.backend.peerMutex.Lock()
	var closeErr error
	if process.backend.close != nil {
		closeErr = process.backend.close()
	}
	process.backend.duplicateLinuxV2Peer = nil
	process.backend.peerMutex.Unlock()
	if closeErr != nil {
		process.recordTerminationError(fmt.Errorf("close cleared Linux v2 process owner: %w", closeErr))
		return errors.Join(finalErr, closeErr)
	}
	return finalErr
}

func (process *Process) pendingSupervisorHandoff() bool {
	return process != nil && process.containmentHandoff != nil && !process.containmentHandoffCommitted
}

func (process *Process) containmentStopReceiptProvider() (platform.ContainmentStopReceiptProvider, bool) {
	if process == nil || process.containment == nil {
		return nil, false
	}
	provider, ok := process.containment.(platform.ContainmentStopReceiptProvider)
	return provider, ok
}

func (process *Process) closeContainmentOwnerLocked() error {
	if process == nil || process.containment == nil {
		return nil
	}
	return process.closeOwnerOnce(false)
}

func (process *Process) finalizeSupervisorHandoffLocked(provider platform.ContainmentStopReceiptProvider, hasReceiptProvider bool) error {
	if !process.pendingSupervisorHandoff() {
		return process.containmentFailure()
	}
	handoff := process.containmentHandoff.Clone()
	if process.containmentHandoffCommitUnknown {
		if hasReceiptProvider {
			receipt, available := provider.ContainmentStopReceipt()
			if available {
				if !receipt.ValidForHandoff(handoff) {
					return process.failContainment(errors.New("containment stop receipt does not match pending supervisor handoff"))
				}
				if err := process.recordSupervisorHandoffReceiptLocked(handoff, receipt); err != nil {
					return err
				}
			}
		}
		return process.failContainment(errors.New("supervisor handoff commit outcome is unknown"))
	}
	if process.containmentHandoffPrepareUnknown || process.containmentHandoffBindUnknown {
		return process.failContainment(errors.New("supervisor handoff cleanup outcome is unknown"))
	}
	// An unbound handoff cannot be cleared with a release proof. It requires a
	// platform-specific AbortProof after exact owner/helper/target absence has
	// been established; retaining the record is the only safe fallback here.
	if handoff.SupervisorPID == 0 {
		return process.failContainment(errors.New("unbound supervisor handoff requires an explicit abort proof"))
	}
	if process.clearSupervisorHandoff == nil {
		return process.failContainment(errors.New("supervisor handoff clear callback is missing"))
	}
	if !hasReceiptProvider {
		return process.failContainment(errors.New("pending supervisor handoff stop receipt provider is missing"))
	}
	receipt, available := provider.ContainmentStopReceipt()
	if !available {
		return process.failContainment(errors.New("pending supervisor handoff stop receipt is unavailable"))
	}
	if !receipt.ValidForHandoff(handoff) {
		return process.failContainment(errors.New("containment stop receipt does not match pending supervisor handoff"))
	}
	if err := process.recordSupervisorHandoffReceiptLocked(handoff, receipt); err != nil {
		return err
	}
	handoff = process.containmentHandoff.Clone()
	if !process.containmentHandoffReleased {
		releaser, ok := process.containment.(platform.ContainmentStopReceiptReleaser)
		if !ok {
			return process.failContainment(errors.New("containment stop receipt releaser is missing"))
		}
		if err := releaser.ReleaseContainment(); err != nil {
			return process.failContainmentWith(fmt.Errorf("release pending containment authority: %w", err), err)
		}
		process.containmentHandoffReleased = true
	}
	proof := handoff.ReleaseProof()
	if err := retrySupervisorHandoff(process.clearSupervisorHandoff, handoff, proof); err != nil {
		return process.failContainmentWith(fmt.Errorf("clear supervisor handoff: %w", err), err)
	}
	process.containmentHandoff = nil
	return process.finalizeContainment()
}

func (process *Process) recordSupervisorHandoffReceiptLocked(handoff authority.SupervisorHandoff, receipt authority.StopReceipt) error {
	if process.containmentHandoffReceiptSaved {
		return nil
	}
	if process.recordSupervisorHandoffStopReceipt == nil {
		return process.failContainment(errors.New("supervisor handoff stop receipt callback is missing"))
	}
	if err := retrySupervisorHandoff(process.recordSupervisorHandoffStopReceipt, handoff, receipt); err != nil {
		return process.failContainmentWith(fmt.Errorf("record supervisor handoff stop receipt: %w", err), err)
	}
	withReceipt := handoff.Clone()
	withReceipt.StopReceipt = &receipt
	process.containmentHandoff = &withReceipt
	process.containmentHandoffReceiptSaved = true
	return nil
}

func retrySupervisorHandoff[T any](callback func(authority.SupervisorHandoff, T) error, handoff authority.SupervisorHandoff, value T) error {
	firstErr := callback(handoff.Clone(), value)
	if firstErr == nil {
		return nil
	}
	if retryErr := callback(handoff.Clone(), value); retryErr != nil {
		return errors.Join(firstErr, retryErr)
	}
	return nil
}

func (process *Process) containmentFailure() error {
	process.errorMutex.Lock()
	defer process.errorMutex.Unlock()
	return process.containmentError
}

func (process *Process) recordContainmentTransientError(err error) {
	if process == nil || err == nil {
		return
	}
	process.errorMutex.Lock()
	if process.containmentTransientError == nil {
		process.containmentTransientError = err
	}
	process.errorMutex.Unlock()
}

func (process *Process) containmentFinalizationBaseError() error {
	return errors.Join(process.containmentInitialError, process.containmentStableError)
}

func (process *Process) recordContainmentError(err error) {
	if err == nil {
		return
	}
	process.errorMutex.Lock()
	defer process.errorMutex.Unlock()
	if process.containmentError == nil {
		process.containmentError = err
	}
}

func (process *Process) setContainmentError(err error) {
	process.errorMutex.Lock()
	process.containmentError = err
	if err == nil {
		process.containmentTransientError = nil
	}
	process.errorMutex.Unlock()
}
