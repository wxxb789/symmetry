package state

import (
	"errors"
	"time"
)

// MarkGoalSessionLaunchStarted records the point after which a crash may have
// left a native session alive without a persisted native handle.
func (store *Store) MarkGoalSessionLaunchStarted(key GoalSessionKey, at ...time.Time) (GoalSessionJournal, error) {
	when := time.Now().UTC()
	if len(at) > 1 {
		return GoalSessionJournal{}, errors.New("launch start time is invalid")
	}
	if len(at) == 1 {
		when = at[0].UTC()
	}
	if when.IsZero() {
		return GoalSessionJournal{}, errors.New("launch start time is invalid")
	}
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.isClosed() {
			return ErrGoalSessionClosed
		}
		if journal.NeedsReconciliation() {
			return ErrGoalSessionUncertain
		}
		if journal.LaunchState == GoalSessionLaunchStateAttached {
			return errors.New("goal session native handle is already attached")
		}
		journal.LaunchState = GoalSessionLaunchStateLaunching
		journal.SessionState = GoalSessionStateBusy
		journal.LaunchAttempted = true
		journal.LaunchAttemptedAt = when
		journal.RecoveryRequired = true
		journal.UpdatedAt = when
		return nil
	})
}

// AbortGoalSessionLaunchBeforeNativeStart records a known local abort before
// Adapter.Start was invoked. Unavailable once a native handle exists.
func (store *Store) AbortGoalSessionLaunchBeforeNativeStart(key GoalSessionKey) (GoalSessionJournal, error) {
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.isFullyClosed() {
			return nil
		}
		if !journal.isPreNativeBoundaryIntent() &&
			(journal.LaunchState != GoalSessionLaunchStateLaunching || !journal.LaunchAttempted || journal.NativeSessionID != "" || journal.NativeSessionFilename != "") {
			return ErrGoalSessionUncertain
		}
		journal.LaunchState = GoalSessionLaunchStateClosed
		journal.SessionState = GoalSessionStateClosed
		journal.RecoveryRequired = false
		journal.UncertainReason = ""
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// PersistGoalSessionHandle durably binds local_handle_id to the native
// identity. The optional compatibility argument is checked before the write.
func (store *Store) PersistGoalSessionHandle(key GoalSessionKey, handle GoalSessionHandle, expected ...GoalSessionCompatibility) (GoalSessionJournal, error) {
	if err := validateGoalSessionHandle(handle); err != nil {
		return GoalSessionJournal{}, err
	}
	if len(expected) > 1 {
		return GoalSessionJournal{}, errors.New("goal session compatibility is invalid")
	}
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if len(expected) == 1 {
			if err := compareGoalSessionIdentity(*journal, expected[0]); err != nil {
				return err
			}
		}
		if journal.isClosed() {
			return ErrGoalSessionClosed
		}
		if journal.LaunchState == GoalSessionLaunchStateUncertain || (journal.NeedsReconciliation() && journal.LaunchState != GoalSessionLaunchStateLaunching) {
			return ErrGoalSessionUncertain
		}
		if journal.LaunchState == GoalSessionLaunchStateAttached {
			if journal.NativeSessionID == handle.NativeSessionID && journal.NativeSessionFilename == handle.NativeSessionFilename {
				return nil
			}
			return ErrGoalSessionConflict
		}
		now := time.Now().UTC()
		journal.NativeSessionID = handle.NativeSessionID
		journal.NativeSessionFilename = handle.NativeSessionFilename
		journal.LaunchState = GoalSessionLaunchStateAttached
		journal.LaunchAttempted = true
		if journal.LaunchAttemptedAt.IsZero() {
			journal.LaunchAttemptedAt = now
		}
		journal.RecoveryRequired = false
		journal.UncertainReason = ""
		journal.UpdatedAt = now
		return nil
	})
}

// PersistGoalSessionControlAttachment durably records the public Control
// session identity returned by the attach receipt. Callers must not acknowledge
// the attach outbox item until this mapping is on disk.
func (store *Store) PersistGoalSessionControlAttachment(key GoalSessionKey, controlSessionID, bindingID, attachmentReceiptID string, serverIssuedBinding bool) (GoalSessionJournal, error) {
	if !validGoalSessionUUID(controlSessionID) || !validGoalSessionUUID(bindingID) || !validGoalSessionUUID(attachmentReceiptID) {
		return GoalSessionJournal{}, errors.New("Goal session control attachment is invalid")
	}
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.NeedsReconciliation() {
			return ErrGoalSessionUncertain
		}
		if journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "" {
			return ErrGoalSessionNotAttached
		}
		if journal.BindingID != "" && journal.BindingID != bindingID {
			return ErrGoalSessionConflict
		}
		if journal.BindingID == "" && !serverIssuedBinding {
			return ErrGoalSessionConflict
		}
		if journal.ControlSessionID != "" && journal.ControlSessionID != controlSessionID {
			return ErrGoalSessionConflict
		}
		if journal.ControlAttachmentReceiptID != "" && journal.ControlAttachmentReceiptID != attachmentReceiptID {
			return ErrGoalSessionConflict
		}
		attachment := goalSessionControlAttachment(*journal, controlSessionID, bindingID, attachmentReceiptID)
		if journal.ControlAttachmentLineage != nil {
			lineage := *journal.ControlAttachmentLineage
			if lineage.Original.SessionID != controlSessionID {
				return ErrGoalSessionConflict
			}
			lineage.Current = attachment
			journal.ControlAttachmentLineage = &lineage
		} else {
			journal.ControlAttachmentLineage = &goalSessionControlAttachmentLineage{
				Original: attachment,
				Current:  attachment,
			}
		}
		journal.ControlSessionID = controlSessionID
		journal.ControlAttachmentReceiptID = attachmentReceiptID
		journal.BindingID = bindingID
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// RebindGoalSessionForResume atomically consumes one exact stopped attachment
// and binds the retained native session to a newly admitted resume Run.
// Replaying the same target before another transition is idempotent; any other
// concurrent or stale request fails closed.
func (store *Store) RebindGoalSessionForResume(key GoalSessionKey, rebind GoalSessionResumeRebind) (GoalSessionJournal, error) {
	if err := validateGoalSessionKey(key); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := validateGoalSessionResumeRebind(rebind); err != nil {
		return GoalSessionJournal{}, err
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return GoalSessionJournal{}, err
	}
	journal, err := store.loadGoalSessionPathLocked(store.goalSessionPath(key))
	if err != nil {
		return GoalSessionJournal{}, err
	}
	if journal.resumeTargetConflictsWithConsumedHistory(rebind) {
		return GoalSessionJournal{}, ErrGoalSessionConflict
	}
	if sameGoalSessionResumeTarget(journal, rebind) {
		if err := compareGoalSessionResumeCompatibility(journal, rebind.Compatibility); err != nil {
			return GoalSessionJournal{}, err
		}
		return journal, nil
	}
	if err := validateGoalSessionResumeSource(journal, rebind); err != nil {
		return GoalSessionJournal{}, err
	}

	previousLineage := journal.LineageKey()
	targetLineage := goalSessionLineageKey{GoalID: journal.GoalID, WorkItemID: journal.WorkItemID, TaskID: rebind.TaskID}
	if targetLineage != previousLineage {
		status, err := store.checkGoalSessionLineageLocked(targetLineage)
		if err != nil {
			return GoalSessionJournal{}, err
		}
		if err := status.blockingError(); err != nil {
			return GoalSessionJournal{}, err
		}
	}

	// Mark every affected derived index dirty before publishing the authoritative
	// journal so a crash between writes rebuilds conservatively on next query.
	if err := store.beginGoalSessionLineageMutationLocked(previousLineage); err != nil {
		return GoalSessionJournal{}, err
	}
	if targetLineage != previousLineage {
		if err := store.beginGoalSessionLineageMutationLocked(targetLineage); err != nil {
			return GoalSessionJournal{}, err
		}
	}

	journal.RunID = rebind.RunID
	journal.Generation = rebind.Generation
	journal.TaskID = rebind.TaskID
	journal.AdmissionID = rebind.AdmissionID
	journal.BindingID = rebind.BindingID
	journal.RuntimeEpoch = rebind.Compatibility.RuntimeEpoch
	journal.SessionMode = GoalSessionModeResume
	journal.HandoffSourceRunID = ""
	journal.ControlAttachmentReceiptID = ""
	sourceCertificate := rebind.ExactStopCertificate
	journal.ResumeSourceStopCertificate = &sourceCertificate
	if err := journal.appendConsumedStopCertificate(sourceCertificate); err != nil {
		return GoalSessionJournal{}, err
	}
	journal.ResumeStartPending = true
	journal.ResumeNativeStopKnown = false
	journal.ResumeTerminalReason = ""
	journal.StopCertificate = nil
	journal.SessionState = GoalSessionStateBusy
	journal.LaunchState = GoalSessionLaunchStateAttached
	journal.LaunchAttempted = true
	journal.RecoveryRequired = false
	journal.UncertainReason = ""
	journal.UpdatedAt = time.Now().UTC()
	if err := validateGoalSessionJournal(journal); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := store.saveGoalSessionJournalLocked(journal); err != nil {
		return GoalSessionJournal{}, err
	}
	_ = store.refreshGoalSessionLineageIndexLocked(previousLineage)
	if targetLineage != previousLineage {
		_ = store.refreshGoalSessionLineageIndexLocked(targetLineage)
	}
	return journal, nil
}

// MarkGoalSessionResumeStartAttempted closes the durable pre-start resume
// window immediately before the caller invokes adapter.Start.
func (store *Store) MarkGoalSessionResumeStartAttempted(key GoalSessionKey) (GoalSessionJournal, error) {
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.isClosed() {
			return ErrGoalSessionClosed
		}
		if journal.NeedsReconciliation() {
			return ErrGoalSessionUncertain
		}
		if journal.SessionMode != GoalSessionModeResume || journal.ResumeSourceStopCertificate == nil || journal.StopCertificate != nil || journal.ResumeNativeStopKnown ||
			journal.SessionState != GoalSessionStateBusy || journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "" {
			return ErrGoalSessionConflict
		}
		if !journal.ResumeStartPending {
			return nil
		}
		journal.ResumeStartPending = false
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func validateActiveRetainedResumeForNativeStop(journal GoalSessionJournal) error {
	if journal.isClosed() {
		return ErrGoalSessionClosed
	}
	if journal.NeedsReconciliation() {
		return ErrGoalSessionUncertain
	}
	if journal.SessionMode != GoalSessionModeResume || journal.ResumeSourceStopCertificate == nil || journal.StopCertificate != nil ||
		journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "" ||
		(journal.SessionState != GoalSessionStateBusy && journal.SessionState != GoalSessionStateUnavailable) {
		return ErrGoalSessionConflict
	}
	return nil
}

// MarkGoalSessionResumeNativeStopped persists a known local native stop for a
// rebound retained session without requiring the current Control attachment receipt.
func (store *Store) MarkGoalSessionResumeNativeStopped(key GoalSessionKey) (GoalSessionJournal, error) {
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if err := validateActiveRetainedResumeForNativeStop(*journal); err != nil {
			return err
		}
		if journal.ResumeNativeStopKnown {
			return nil
		}
		journal.SessionState = GoalSessionStateUnavailable
		journal.ResumeStartPending = false
		journal.ResumeNativeStopKnown = true
		journal.ResumeTerminalReason = ""
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// MarkGoalSessionResumeRejected persists a known local pi resume rejection
// before the caller queues the Run terminal transition.
func (store *Store) MarkGoalSessionResumeRejected(key GoalSessionKey) (GoalSessionJournal, error) {
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if err := validateActiveRetainedResumeForNativeStop(*journal); err != nil {
			return err
		}
		if journal.ResumeNativeStopKnown {
			if journal.ResumeTerminalReason == "resume_rejected" {
				return nil
			}
			if journal.ResumeTerminalReason != "" {
				return ErrGoalSessionConflict
			}
			// A generic native-stop witness may precede the typed rejection;
			// the typed rejection safely upgrades that empty marker.
			journal.ResumeTerminalReason = "resume_rejected"
			journal.UpdatedAt = time.Now().UTC()
			return nil
		}
		journal.SessionState = GoalSessionStateUnavailable
		journal.ResumeStartPending = false
		journal.ResumeNativeStopKnown = true
		journal.ResumeTerminalReason = "resume_rejected"
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// MarkGoalSessionStoppedPending records known native termination while
// retaining the native resume identity pending a fenced Control stop receipt.
func (store *Store) MarkGoalSessionStoppedPending(key GoalSessionKey) (GoalSessionJournal, error) {
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.NeedsReconciliation() {
			return ErrGoalSessionUncertain
		}
		if journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "" {
			return ErrGoalSessionNotAttached
		}
		if journal.IsLegacyControlAttachment() || !journal.HasVerifiedControlAttachment() {
			return ErrGoalSessionCompatibilityIncomplete
		}
		if journal.ResumeStartPending {
			return ErrGoalSessionConflict
		}
		if !validGoalSessionUUID(journal.ControlSessionID) || !validGoalSessionUUID(journal.BindingID) {
			return ErrGoalSessionConflict
		}
		if journal.SessionState != GoalSessionStateBusy && journal.SessionState != GoalSessionStateUnavailable {
			return ErrGoalSessionConflict
		}
		journal.SessionState = GoalSessionStateUnavailable
		if journal.SessionMode == GoalSessionModeResume {
			journal.ResumeNativeStopKnown = true
		}
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// MarkGoalSessionAvailable acknowledges the matching Control stop receipt and
// retains the local native handle and workspace for explicit resume.
func (store *Store) MarkGoalSessionAvailable(key GoalSessionKey, certificate GoalSessionStopCertificate) (GoalSessionJournal, error) {
	if !validGoalSessionStopCertificate(certificate) {
		return GoalSessionJournal{}, errors.New("Goal session availability receipt is invalid")
	}
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if consumed, exact := journal.consumedStopCertificate(certificate); consumed {
			if exact {
				// Predecessor receipt was already consumed by a durable rebind;
				// retire its late outbox replay without mutating the current Run.
				return nil
			}
			return ErrGoalSessionConflict
		}
		if journal.NeedsReconciliation() {
			return ErrGoalSessionUncertain
		}
		if journal.IsLegacyControlAttachment() || !journal.HasVerifiedControlAttachment() {
			return ErrGoalSessionCompatibilityIncomplete
		}
		if journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "" ||
			journal.ControlSessionID != certificate.SessionID || journal.BindingID != certificate.BindingID ||
			journal.RunID != certificate.RunID || journal.Generation != certificate.Generation ||
			journal.LocalHandleID != certificate.LocalHandleID {
			return ErrGoalSessionConflict
		}
		if journal.StopCertificate != nil {
			if *journal.StopCertificate == certificate {
				return nil
			}
			return ErrGoalSessionConflict
		}
		if journal.SessionState != GoalSessionStateUnavailable && journal.SessionState != GoalSessionStateAvailable {
			return ErrGoalSessionConflict
		}
		if journal.ResumeSourceStopCertificate != nil && journal.ConsumedStopCertificates == nil {
			if err := journal.appendConsumedStopCertificate(*journal.ResumeSourceStopCertificate); err != nil {
				return err
			}
		}
		journal.SessionState = GoalSessionStateAvailable
		certificateCopy := certificate
		journal.StopCertificate = &certificateCopy
		// Clear predecessor witness once the current Run is released so it
		// cannot block the next valid resume cycle.
		journal.ResumeSourceStopCertificate = nil
		journal.ResumeStartPending = false
		journal.ResumeNativeStopKnown = false
		journal.ResumeTerminalReason = ""
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// AttachGoalSession aliases explicit post-launch handle persistence.
func (store *Store) AttachGoalSession(key GoalSessionKey, handle GoalSessionHandle, expected ...GoalSessionCompatibility) (GoalSessionJournal, error) {
	return store.PersistGoalSessionHandle(key, handle, expected...)
}

// MarkGoalSessionUncertain records an unknown native outcome durably and clears
// any retained native handle so an uncertain session cannot be reused.
func (store *Store) MarkGoalSessionUncertain(key GoalSessionKey, reason string) (GoalSessionJournal, error) {
	if !validRequiredString(reason, GoalSessionUncertainReasonBytes) {
		return GoalSessionJournal{}, errors.New("uncertain launch reason is invalid")
	}
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.isClosed() {
			return ErrGoalSessionClosed
		}
		// Pre-boundary intent has no native launch attempt; close it rather
		// than manufacturing an uncertain external outcome.
		if journal.isPreNativeBoundaryIntent() {
			journal.LaunchState = GoalSessionLaunchStateClosed
			journal.SessionState = GoalSessionStateClosed
			journal.RecoveryRequired = false
			journal.UncertainReason = ""
			journal.UpdatedAt = time.Now().UTC()
			return nil
		}
		now := time.Now().UTC()
		journal.LaunchState = GoalSessionLaunchStateUncertain
		journal.SessionState = GoalSessionStateUnavailable
		journal.LaunchAttempted = true
		if journal.LaunchAttemptedAt.IsZero() {
			journal.LaunchAttemptedAt = now
		}
		journal.clearNativeAttachmentAndResumeState()
		journal.RecoveryRequired = true
		journal.UncertainReason = reason
		journal.UpdatedAt = now
		return nil
	})
}

// ResolveGoalSessionUncertain explicitly records a reconciled native handle
// after strict owner/version/workspace verification.
func (store *Store) ResolveGoalSessionUncertain(key GoalSessionKey, handle GoalSessionHandle, expected GoalSessionCompatibility) (GoalSessionJournal, error) {
	if err := validateGoalSessionHandle(handle); err != nil {
		return GoalSessionJournal{}, err
	}
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if err := compareGoalSessionIdentityStrict(*journal, expected); err != nil {
			return err
		}
		if !journal.NeedsReconciliation() {
			return errors.New("goal session is not awaiting reconciliation")
		}
		now := time.Now().UTC()
		journal.NativeSessionID = handle.NativeSessionID
		journal.NativeSessionFilename = handle.NativeSessionFilename
		journal.LaunchState = GoalSessionLaunchStateAttached
		journal.SessionState = GoalSessionStateBusy
		journal.ResumeStartPending = false
		journal.ResumeNativeStopKnown = false
		journal.ResumeTerminalReason = ""
		journal.RecoveryRequired = false
		journal.UncertainReason = ""
		journal.LaunchAttempted = true
		if journal.LaunchAttemptedAt.IsZero() {
			journal.LaunchAttemptedAt = now
		}
		journal.UpdatedAt = now
		return nil
	})
}

// ResolveGoalSessionUncertainStopped closes an unresolved launch after explicit
// reconciliation proves the native side is stopped or was never created.
func (store *Store) ResolveGoalSessionUncertainStopped(key GoalSessionKey, expected GoalSessionCompatibility) (GoalSessionJournal, error) {
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if err := compareGoalSessionIdentityStrict(*journal, expected); err != nil {
			return err
		}
		if !journal.NeedsReconciliation() {
			if journal.isFullyClosed() {
				return nil
			}
			return errors.New("goal session is not awaiting reconciliation")
		}
		journal.clearNativeAttachmentAndResumeState()
		journal.SessionState = GoalSessionStateClosed
		journal.LaunchState = GoalSessionLaunchStateClosed
		journal.RecoveryRequired = false
		journal.UncertainReason = ""
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// CloseGoalSession records that an attached native process is known stopped,
// clearing the local native handle while retaining launch identity for audit.
func (store *Store) CloseGoalSession(key GoalSessionKey) (GoalSessionJournal, error) {
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.isFullyClosed() {
			return nil
		}
		if journal.NeedsReconciliation() {
			return ErrGoalSessionUncertain
		}
		if journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "" {
			return ErrGoalSessionNotAttached
		}
		journal.clearNativeAttachmentAndResumeState()
		journal.SessionState = GoalSessionStateClosed
		journal.LaunchState = GoalSessionLaunchStateClosed
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// SetGoalSessionState persists the control-facing session state, routing close
// through CloseGoalSession so a closed journal never retains a native handle.
func (store *Store) SetGoalSessionState(key GoalSessionKey, sessionState string) (GoalSessionJournal, error) {
	if !validGoalSessionState(sessionState) {
		return GoalSessionJournal{}, errors.New("goal session state is invalid")
	}
	if sessionState == GoalSessionStateClosed {
		return store.CloseGoalSession(key)
	}
	if sessionState == GoalSessionStateAvailable {
		return GoalSessionJournal{}, errors.New("available Goal session state requires a stop certificate")
	}
	return store.mutateGoalSession(key, func(journal *GoalSessionJournal) error {
		if journal.isClosed() {
			return ErrGoalSessionClosed
		}
		if journal.ResumeStartPending && sessionState != GoalSessionStateBusy {
			return ErrGoalSessionConflict
		}
		journal.SessionState = sessionState
		journal.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// CheckGoalSessionCompatibility verifies the exact local ownership and
// version/workspace binding required for an explicit resume or reconciliation.
func (store *Store) CheckGoalSessionCompatibility(key GoalSessionKey, expected GoalSessionCompatibility) error {
	journal, err := store.LoadGoalSession(key)
	if err != nil {
		return err
	}
	return compareGoalSessionCompatibility(journal, expected)
}
