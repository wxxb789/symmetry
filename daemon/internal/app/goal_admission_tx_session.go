package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

func (tx *goalAdmissionTx) prepareGoalSessionForLaunch(ctx context.Context) (bool, error) {
	if tx.admission.SessionMode == protocol.SessionModeResume {
		if err := tx.prepareRetainedGoalSessionForLaunch(ctx); err != nil {
			return false, err
		}
	} else {
		if settled, err := tx.prepareFreshGoalSessionForLaunch(ctx); err != nil || settled {
			return settled, err
		}
	}
	if tx.workspacePersisted != nil {
		tx.workspacePersisted(tx.prepared)
	}
	if err := tx.queueGoalSessionAttach(ctx); err != nil {
		return false, err
	}
	if cancelled, err := tx.abortFreshLaunchIfCancelled(); cancelled {
		return true, err
	}
	return false, nil
}

func (tx *goalAdmissionTx) abortFreshLaunchIfCancelled() (bool, error) {
	if tx.resume != nil || !tx.daemon.isCancelled(tx.key) {
		return false, nil
	}
	var discardErr error
	if tx.attachQueued {
		discardErr = tx.daemon.discardUnreadyGoalSessionAttachDelivery(tx.key, tx.localHandleID)
	}
	abortErr := tx.daemon.abortGoalSessionLaunchBeforeNativeStart(tx.sessionKey)
	if err := errors.Join(discardErr, abortErr); err != nil {
		tx.daemon.retainUnknownGoalLaunchWorkspace(tx.key)
		return true, taskResultFailure(protocol.TaskResultReasonUnknownOutcome, fmt.Errorf("compensate cancelled native Goal launch: %w", err))
	}
	return true, nil
}

func (tx *goalAdmissionTx) prepareRetainedGoalSessionForLaunch(ctx context.Context) error {
	resumed, err := tx.recoverRetainedGoalSession(ctx)
	if err != nil {
		return err
	}
	if err := tx.markRetainedWorkspaceRecovery(ctx); err != nil {
		return err
	}
	if err := tx.queueRetainedSessionAttach(ctx); err != nil {
		return err
	}
	return tx.rebindRetainedGoalSession(ctx, resumed)
}

func (tx *goalAdmissionTx) recoverRetainedGoalSession(ctx context.Context) (resumedGoalSession, error) {
	resumed, resumeErr := tx.daemon.recoverNativeGoalSessionForResume(ctx, tx.key, tx.claim, tx.admission, tx.linuxV2Required)
	if resumeErr != nil {
		return resumedGoalSession{}, taskResultFailure(protocol.TaskResultReasonResumeRejected, resumeErr)
	}
	if resumed.reuse != nil {
		if !tx.linuxV2Required {
			return resumedGoalSession{}, taskResultFailure(protocol.TaskResultReasonResumeRejected, errors.New("Linux clone reuse returned for a non-Linux-v2 admission"))
		}
		if err := tx.daemon.bindLinuxCloneReuse(ctx, tx.key, tx.linuxV2Fence, *resumed.reuse); err != nil {
			return resumedGoalSession{}, taskResultFailure(protocol.TaskResultReasonResumeRejected, fmt.Errorf("bind retained Linux clone reuse: %w", err))
		}
		tx.linuxCloneReuse = resumed.reuse
		if tx.linuxCloneReuse != nil {
			tx.reuseCompensation.armed = true
		}
	}
	tx.prepared = resumed.prepared
	tx.fingerprint = resumed.fingerprint
	tx.localHandleID = resumed.journal.LocalHandleID
	tx.sessionKey = resumed.journal.Key()
	resume := resumed.resume
	tx.resume = &resume
	return resumed, nil
}

func (tx *goalAdmissionTx) markRetainedWorkspaceRecovery(ctx context.Context) error {
	// The new Run refers to the retained workspace but never owns its
	// deletion. Persist that fact before consuming the predecessor receipt.
	if _, err := tx.daemon.store.MarkWorkspaceRecoveryRequired(tx.key); err != nil {
		return taskResultFailure(protocol.TaskResultReasonResumeRejected, fmt.Errorf("mark retained workspace recovery required: %w", err))
	}
	if !tx.daemon.persistWorkspacePath(ctx, tx.key, tx.prepared.Path) {
		return taskResultFailure(protocol.TaskResultReasonResumeRejected, errors.New("persist retained workspace path"))
	}
	if err := tx.daemon.retainUnknownGoalLaunchWorkspaceChecked(tx.key); err != nil {
		return taskResultFailure(protocol.TaskResultReasonResumeRejected, err)
	}
	return nil
}

func (tx *goalAdmissionTx) queueRetainedSessionAttach(_ context.Context) error {
	// Persist the unready target attachment before consuming the available certificate: a
	// failed write keeps the predecessor available, and unready-delivery recovery the rest.
	if _, err := tx.daemon.store.QueueGoalSessionAttach(tx.key, state.GoalSessionAttachDelivery{
		GoalID: tx.admission.GoalID, LocalHandleID: tx.localHandleID, BindingID: tx.bindingID,
		ServerIssuedBinding: false,
		HarnessKind:         string(tx.daemon.harnessCapabilities.Kind), HarnessVersion: tx.daemon.harnessCapabilities.NativeVersion,
		AdapterVersion: tx.daemon.harnessCapabilities.ImplementationVersion, WorkspaceFingerprint: tx.fingerprint,
		Workspace: tx.daemon.config.Runtime.Workspace, RepositoryResourceID: &tx.admission.Subject.ResourceID,
	}); err != nil {
		return taskResultFailure(protocol.TaskResultReasonResumeRejected, fmt.Errorf("queue retained native session attach intent: %w", err))
	}
	tx.attachQueued = true
	return nil
}

func (tx *goalAdmissionTx) rebindRetainedGoalSession(_ context.Context, resumed resumedGoalSession) error {
	rebound, rebindErr := tx.daemon.store.RebindGoalSessionForResume(tx.sessionKey, state.GoalSessionResumeRebind{
		RunID: tx.key.RunID, Generation: tx.key.Generation, TaskID: tx.claim.TaskID, AdmissionID: tx.admission.AdmissionID, BindingID: tx.bindingID,
		ExactStopCertificate: *resumed.journal.StopCertificate,
		Compatibility: state.GoalSessionCompatibility{
			MachineID: tx.daemon.machineID, RuntimeID: tx.daemon.runtimeID, RuntimeEpoch: tx.daemon.runtimeEpoch,
			HarnessKind: string(tx.daemon.harnessCapabilities.Kind), HarnessVersion: tx.daemon.harnessCapabilities.NativeVersion,
			AdapterVersion: tx.daemon.harnessCapabilities.ImplementationVersion, AdapterProtocolVersion: tx.daemon.harnessCapabilities.ProtocolVersion,
			WorkspaceFingerprint: tx.fingerprint, RepositoryResourceID: tx.admission.Subject.ResourceID,
		},
	})
	if rebindErr != nil {
		observed, observeErr := tx.daemon.store.LoadGoalSession(tx.sessionKey)
		if observeErr == nil && observed.SessionMode == state.GoalSessionModeResume && observed.RunID == tx.key.RunID &&
			observed.Generation == tx.key.Generation && observed.BindingID == tx.bindingID && observed.LocalHandleID == tx.localHandleID {
			tx.daemon.retainUnknownGoalLaunchWorkspace(tx.key)
			return taskResultFailure(protocol.TaskResultReasonUnknownOutcome, fmt.Errorf("resume rebind outcome is unknown: %w", rebindErr))
		}
		if observeErr == nil && observed.SessionState == state.GoalSessionStateAvailable && observed.StopCertificate != nil &&
			observed.RunID == resumed.journal.RunID && observed.Generation == resumed.journal.Generation && observed.BindingID == resumed.journal.BindingID {
			if discardErr := tx.daemon.discardUnreadyGoalSessionAttachDelivery(tx.key, tx.localHandleID); discardErr != nil {
				return taskResultFailure(protocol.TaskResultReasonUnknownOutcome, errors.Join(rebindErr, discardErr))
			}
			return taskResultFailure(protocol.TaskResultReasonResumeRejected, fmt.Errorf("consume retained native session: %w", rebindErr))
		}
		tx.daemon.retainUnknownGoalLaunchWorkspace(tx.key)
		if observeErr != nil {
			return taskResultFailure(protocol.TaskResultReasonUnknownOutcome, errors.Join(rebindErr, fmt.Errorf("read retained native session after rebind error: %w", observeErr)))
		}
		return taskResultFailure(protocol.TaskResultReasonUnknownOutcome, fmt.Errorf("resume rebind outcome is ambiguous: %w", rebindErr))
	}
	tx.sessionKey = rebound.Key()
	return nil
}

func (tx *goalAdmissionTx) prepareFreshGoalSessionForLaunch(ctx context.Context) (bool, error) {
	if tx.linuxV2Required {
		if err := tx.daemon.checkLinuxV2NativeAdmission(ctx, tx.key, tx.linuxV2Fence); err != nil {
			return false, fmt.Errorf("Linux v2 owner changed before clone effects: %w", err)
		}
	}
	if _, err := tx.daemon.store.MarkWorkspaceRecoveryRequired(tx.key); err != nil {
		return false, fmt.Errorf("mark workspace recovery required: %w", err)
	}
	if tx.linuxV2Required {
		if settled, err := tx.prepareLinuxCloneWorkspace(ctx); err != nil || settled {
			return settled, err
		}
	} else {
		if settled, err := tx.prepareGoalSubjectWorkspace(ctx); err != nil || settled {
			return settled, err
		}
	}
	if err := tx.recordGoalSessionLaunchIntent(); err != nil {
		return false, err
	}
	if cancelled, err := tx.abortFreshLaunchIfCancelled(); cancelled {
		return true, err
	}
	if _, err := tx.daemon.store.MarkGoalSessionLaunchStarted(tx.sessionKey, tx.daemon.now()); err != nil {
		return false, fmt.Errorf("mark Goal session launch: %w", tx.daemon.compensatePreNativeGoalLaunchFailure(tx.key, tx.sessionKey, err))
	}
	if cancelled, err := tx.abortFreshLaunchIfCancelled(); cancelled {
		return true, err
	}
	return false, nil
}

func (tx *goalAdmissionTx) prepareLinuxCloneWorkspace(ctx context.Context) (bool, error) {
	linuxClone, fingerprint, err := tx.daemon.prepareLinuxV2CloneRun(ctx, tx.key, tx.linuxV2Fence, tx.admission)
	tx.linuxClone = linuxClone
	tx.fingerprint = fingerprint
	if tx.linuxClone != nil {
		tx.cloneCompensation.armed = true
	}
	if err != nil {
		return false, err
	}
	tx.prepared = tx.linuxClone.prepared
	if err := tx.daemon.installLinuxCloneRun(tx.key, tx.linuxClone); err != nil {
		return false, err
	}
	if tx.workspacePersisted != nil {
		tx.workspacePersisted(tx.prepared)
		tx.workspacePersisted = nil
	}
	if tx.daemon.isCancelled(tx.key) {
		return true, nil
	}
	return false, nil
}

func (tx *goalAdmissionTx) prepareGoalSubjectWorkspace(ctx context.Context) (bool, error) {
	subjectWorkspace, ok := tx.daemon.workspace.(goalSubjectWorkspace)
	if !ok {
		return false, errors.New("workspace service does not support immutable Goal subjects")
	}
	preparedSubject, err := subjectWorkspace.PrepareSubject(ctx, tx.daemon.config.Runtime.Workspace, workspace.RunRef{RunID: tx.key.RunID, Generation: tx.key.Generation}, tx.admission.Subject)
	if err != nil {
		return false, fmt.Errorf("prepare admitted Subject workspace: %w", err)
	}
	tx.prepared = preparedSubject.Prepared
	if preparedSubject.Subject != tx.admission.Subject {
		return false, errors.New("prepared Goal workspace does not match the admitted Subject")
	}
	if !tx.daemon.persistWorkspacePath(ctx, tx.key, tx.prepared.Path) {
		return false, errors.New("persist workspace path")
	}
	if tx.workspacePersisted != nil {
		tx.workspacePersisted(tx.prepared)
		tx.workspacePersisted = nil
	}
	if tx.daemon.isCancelled(tx.key) {
		return true, nil
	}
	tx.fingerprint, err = workspaceFingerprint(ctx, tx.prepared)
	if err != nil {
		return false, fmt.Errorf("fingerprint workspace: %w", err)
	}
	if tx.daemon.isCancelled(tx.key) {
		return true, nil
	}
	return false, nil
}

func (tx *goalAdmissionTx) recordGoalSessionLaunchIntent() error {
	localHandleID, err := state.NewGoalSessionLocalHandleID()
	if err != nil {
		return fmt.Errorf("generate local native session handle: %w", err)
	}
	launchIntentID, err := state.NewGoalSessionLocalHandleID()
	if err != nil {
		return fmt.Errorf("generate native launch intent: %w", err)
	}
	tx.localHandleID = localHandleID
	tx.sessionKey = state.GoalSessionKey{GoalID: tx.admission.GoalID, LocalHandleID: localHandleID}
	intent := state.GoalSessionLaunchIntent{
		LaunchIntentID: launchIntentID, GoalID: tx.admission.GoalID, GoalRevision: tx.admission.GoalRevision,
		WorkItemID: admissionWorkItemIDValue(tx.admission.WorkItemID), TaskID: tx.claim.TaskID, RunID: tx.key.RunID, Generation: tx.key.Generation,
		AdmissionID: tx.admission.AdmissionID, HandoffSourceRunID: admissionHandoffSourceRunID(tx.admission.HandoffSourceRunID), LocalHandleID: localHandleID,
		BindingID: tx.bindingID, MachineID: tx.daemon.machineID, RuntimeID: tx.daemon.runtimeID, RuntimeEpoch: tx.daemon.runtimeEpoch,
		HarnessKind: string(tx.daemon.harnessCapabilities.Kind), HarnessVersion: tx.daemon.harnessCapabilities.NativeVersion,
		AdapterVersion: tx.daemon.harnessCapabilities.ImplementationVersion, AdapterProtocolVersion: tx.daemon.harnessCapabilities.ProtocolVersion,
		WorkspaceFingerprint: tx.fingerprint, WorkspacePath: tx.prepared.Path, RepositoryResourceID: tx.admission.Subject.ResourceID, SessionMode: string(tx.admission.SessionMode),
	}
	if _, err := tx.daemon.store.SaveGoalSessionLaunchIntent(intent); err != nil {
		return fmt.Errorf("save Goal session launch intent: %w", tx.daemon.compensatePreNativeGoalLaunchFailure(tx.key, tx.sessionKey, err))
	}
	return nil
}

func (tx *goalAdmissionTx) queueGoalSessionAttach(_ context.Context) error {
	if tx.attachQueued {
		return nil
	}
	if _, err := tx.daemon.store.QueueGoalSessionAttach(tx.key, state.GoalSessionAttachDelivery{
		GoalID: tx.admission.GoalID, LocalHandleID: tx.localHandleID, BindingID: tx.bindingID,
		ServerIssuedBinding: tx.admission.SessionMode != protocol.SessionModeResume,
		HarnessKind:         string(tx.daemon.harnessCapabilities.Kind), HarnessVersion: tx.daemon.harnessCapabilities.NativeVersion,
		AdapterVersion: tx.daemon.harnessCapabilities.ImplementationVersion, WorkspaceFingerprint: tx.fingerprint,
		// Control owns a logical workspace key. The absolute local worktree path
		// remains in the daemon journal and must not become control-plane identity.
		Workspace: tx.daemon.config.Runtime.Workspace, RepositoryResourceID: &tx.admission.Subject.ResourceID,
	}); err != nil {
		if tx.admission.SessionMode != protocol.SessionModeResume {
			if abortErr := tx.daemon.abortGoalSessionLaunchBeforeNativeStart(tx.sessionKey); abortErr != nil {
				return fmt.Errorf("queue native Goal session attach intent: %w", errors.Join(err, fmt.Errorf("abort native Goal session launch intent: %w", abortErr)))
			}
		}
		return fmt.Errorf("queue native Goal session attach intent: %w", err)
	}
	tx.attachQueued = true
	return nil
}
