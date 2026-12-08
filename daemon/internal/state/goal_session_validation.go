package state

import (
	"errors"
	"strings"
)

func normalizeGoalSessionIntent(intent *GoalSessionLaunchIntent) error {
	if intent.LaunchIntentID == "" {
		id, err := NewGoalSessionLocalHandleID()
		if err != nil {
			return err
		}
		intent.LaunchIntentID = id
	}
	if intent.LocalHandleID == "" {
		id, err := NewGoalSessionLocalHandleID()
		if err != nil {
			return err
		}
		intent.LocalHandleID = id
	}
	if intent.SessionMode == "" {
		intent.SessionMode = GoalSessionModeFresh
	}
	if intent.WorkspaceOwnerRunKey == (WorkspaceOwnerRunKey{}) && intent.RunID != "" && intent.Generation > 0 {
		intent.WorkspaceOwnerRunKey = WorkspaceOwnerRunKey{RunID: intent.RunID, Generation: intent.Generation}
	}
	return validateGoalSessionIntent(*intent)
}

func validateGoalSessionKey(key GoalSessionKey) error {
	if !validRequiredString(key.GoalID, 4096) || !validRequiredString(key.LocalHandleID, 4096) {
		return errors.New("goal session key is invalid")
	}
	return nil
}

func validateGoalSessionIntent(intent GoalSessionLaunchIntent) error {
	if err := validateGoalSessionKey(intent.Key()); err != nil || !validRequiredString(intent.LaunchIntentID, 4096) || intent.GoalRevision <= 0 || intent.Generation < 0 || len(intent.WorkItemID) > 4096 || len(intent.TaskID) > 4096 || len(intent.RunID) > 4096 || len(intent.AdmissionID) > 4096 || len(intent.HandoffSourceRunID) > 36 || len(intent.WorkspacePath) > 32768 {
		return errors.New("goal session launch intent is invalid")
	}
	if intent.RunID != "" && intent.Generation <= 0 {
		return errors.New("goal session generation is invalid")
	}
	if len(intent.OwnerID) > 4096 || len(intent.MachineID) > 4096 || len(intent.RuntimeID) > 4096 || len(intent.DaemonInstanceID) > 4096 || (intent.OwnerID == "" && intent.MachineID == "" && intent.RuntimeID == "" && intent.DaemonInstanceID == "") {
		return errors.New("goal session owner is invalid")
	}
	if intent.RuntimeEpoch < 0 || !validRequiredString(intent.HarnessKind, 4096) || !validRequiredString(intent.HarnessVersion, 4096) || !validRequiredString(intent.AdapterVersion, 4096) || intent.AdapterProtocolVersion <= 0 || !validRequiredString(intent.WorkspaceFingerprint, 4096) || !validGoalSessionMode(intent.SessionMode) {
		return errors.New("goal session launch identity is invalid")
	}
	if intent.RepositoryResourceID != "" && !validGoalSessionUUID(intent.RepositoryResourceID) {
		return errors.New("goal session repository resource ID is invalid")
	}
	if intent.WorkspaceOwnerRunKey != (WorkspaceOwnerRunKey{}) && !validWorkspaceOwnerRunKey(intent.WorkspaceOwnerRunKey) {
		return errors.New("goal session workspace owner Run key is invalid")
	}
	if intent.BindingID != "" && !validGoalSessionUUID(intent.BindingID) {
		return errors.New("goal session binding ID is invalid")
	}
	switch intent.SessionMode {
	case GoalSessionModeHandoff:
		if !validGoalSessionUUID(intent.HandoffSourceRunID) {
			return errors.New("goal session handoff source Run ID is invalid")
		}
	case GoalSessionModeFresh, GoalSessionModeResume:
		if intent.HandoffSourceRunID != "" {
			return errors.New("goal session handoff source Run ID is invalid")
		}
	}
	return nil
}

func validateGoalSessionJournal(journal GoalSessionJournal) error {
	if err := validateGoalSessionSchema(journal); err != nil {
		return err
	}
	if err := validateGoalSessionIntent(journal.Intent()); err != nil {
		return err
	}
	if err := validateGoalSessionStates(journal); err != nil {
		return err
	}
	if err := validateGoalSessionLaunchAttempt(journal); err != nil {
		return err
	}
	if err := validateGoalSessionLaunchOutcome(journal); err != nil {
		return err
	}
	if err := validateGoalSessionControlAttachment(journal); err != nil {
		return err
	}
	if err := validateGoalSessionStopReceiptHistory(journal); err != nil {
		return err
	}
	if err := validateGoalSessionResumeState(journal); err != nil {
		return err
	}
	return validateGoalSessionStopReceipt(journal)
}

func validateGoalSessionSchema(journal GoalSessionJournal) error {
	// Wall-clock time can move backwards across restarts or injected recovery
	// timestamps; ordering is intentionally not a journal-integrity invariant.
	if journal.SchemaVersion != goalSessionSchemaVersion || journal.CreatedAt.IsZero() || journal.UpdatedAt.IsZero() {
		return errors.New("goal session journal is invalid")
	}
	return nil
}

func validateGoalSessionStates(journal GoalSessionJournal) error {
	if !validGoalSessionState(journal.SessionState) || !validGoalSessionLaunchState(journal.LaunchState) || len(journal.NativeSessionID) > 65536 || len(journal.NativeSessionFilename) > 32768 || len(journal.UncertainReason) > GoalSessionUncertainReasonBytes || (journal.ControlSessionID != "" && !validGoalSessionUUID(journal.ControlSessionID)) || (journal.ControlAttachmentReceiptID != "" && !validGoalSessionUUID(journal.ControlAttachmentReceiptID)) {
		return errors.New("goal session journal is invalid")
	}
	return nil
}

func validateGoalSessionLaunchAttempt(journal GoalSessionJournal) error {
	if journal.LaunchAttemptedAt.IsZero() != !journal.LaunchAttempted {
		return errors.New("goal session launch attempt metadata is invalid")
	}
	if journal.LaunchState == GoalSessionLaunchStateIntent && journal.LaunchAttempted {
		return errors.New("goal session launch state is invalid")
	}
	if journal.LaunchState == GoalSessionLaunchStateLaunching && !journal.LaunchAttempted {
		return errors.New("goal session launch state is invalid")
	}
	return nil
}

func validateGoalSessionLaunchOutcome(journal GoalSessionJournal) error {
	if journal.LaunchState == GoalSessionLaunchStateAttached && (!journal.LaunchAttempted || journal.NativeSessionID == "") {
		return errors.New("goal session native handle is invalid")
	}
	if journal.LaunchState == GoalSessionLaunchStateUncertain && !journal.NeedsReconciliation() {
		return errors.New("goal session uncertainty is invalid")
	}
	if journal.LaunchState == GoalSessionLaunchStateClosed && journal.SessionState != GoalSessionStateClosed {
		return errors.New("goal session closed state is invalid")
	}
	if journal.RecoveryRequired != journal.NeedsReconciliation() {
		return errors.New("goal session recovery marker is invalid")
	}
	if journal.LaunchState == GoalSessionLaunchStateAttached && journal.UncertainReason != "" {
		return errors.New("goal session uncertainty reason is invalid")
	}
	if journal.LaunchState != GoalSessionLaunchStateAttached && (journal.NativeSessionID != "" || journal.NativeSessionFilename != "") {
		return errors.New("goal session native handle is invalid")
	}
	return nil
}

func validateGoalSessionControlAttachment(journal GoalSessionJournal) error {
	if (journal.ControlSessionID != "" || journal.ControlAttachmentReceiptID != "") && (journal.LaunchState != GoalSessionLaunchStateAttached || journal.BindingID == "" || journal.ControlSessionID == "") {
		return errors.New("goal session control attachment is invalid")
	}
	if journal.ControlAttachmentLineage != nil && !validGoalSessionControlAttachmentLineage(*journal.ControlAttachmentLineage) {
		return errors.New("goal session control attachment lineage is invalid")
	}
	if journal.ControlAttachmentLineage != nil && journal.ControlSessionID != "" &&
		(journal.ControlAttachmentLineage.Original.SessionID != journal.ControlSessionID || journal.ControlAttachmentLineage.Current.SessionID != journal.ControlSessionID) {
		return errors.New("goal session control attachment lineage is invalid")
	}
	return nil
}

func validateGoalSessionStopReceiptHistory(journal GoalSessionJournal) error {
	if journal.ResumeSourceStopCertificate != nil && !validGoalSessionStopCertificate(*journal.ResumeSourceStopCertificate) {
		return errors.New("goal session resume source receipt is invalid")
	}
	if journal.ConsumedStopCertificates != nil && !validGoalSessionConsumedStopCertificateHistory(*journal.ConsumedStopCertificates) {
		return errors.New("goal session consumed stop receipt history is invalid")
	}
	if journal.ResumeSourceStopCertificate != nil && journal.ConsumedStopCertificates != nil && !journal.ConsumedStopCertificates.containsExact(*journal.ResumeSourceStopCertificate) {
		return errors.New("goal session resume source receipt history is invalid")
	}
	return nil
}

func validateGoalSessionResumeState(journal GoalSessionJournal) error {
	if journal.ResumeStartPending && (journal.SessionMode != GoalSessionModeResume || journal.ResumeSourceStopCertificate == nil || journal.StopCertificate != nil ||
		journal.SessionState != GoalSessionStateBusy || journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "") {
		return errors.New("goal session resume pre-start state is invalid")
	}
	if journal.ResumeNativeStopKnown && !journal.HasKnownRetainedResumeNativeStop() {
		return errors.New("goal session retained native stop state is invalid")
	}
	if journal.ResumeTerminalReason != "" && (!journal.HasKnownRetainedResumeNativeStop() || journal.ResumeTerminalReason != "resume_rejected") {
		return errors.New("goal session retained resume terminal reason is invalid")
	}
	return nil
}

func validateGoalSessionStopReceipt(journal GoalSessionJournal) error {
	if journal.StopCertificate != nil && (!validGoalSessionStopCertificate(*journal.StopCertificate) || journal.SessionState != GoalSessionStateAvailable || journal.ControlSessionID != journal.StopCertificate.SessionID || journal.BindingID != journal.StopCertificate.BindingID || journal.RunID != journal.StopCertificate.RunID || journal.Generation != journal.StopCertificate.Generation || journal.LocalHandleID != journal.StopCertificate.LocalHandleID) {
		return errors.New("goal session stop receipt is invalid")
	}
	return nil
}

func validGoalSessionStopCertificate(certificate GoalSessionStopCertificate) bool {
	return validRequiredString(certificate.RunID, 4096) && certificate.Generation > 0 &&
		validGoalSessionUUID(certificate.SessionID) && validGoalSessionUUID(certificate.LocalHandleID) &&
		validGoalSessionUUID(certificate.BindingID) && validGoalDeliveryDigest(certificate.DeliveryDigest) &&
		validGoalSessionUUID(certificate.ReceiptID)
}

func validGoalSessionConsumedStopCertificateHistory(history goalSessionConsumedStopCertificateHistory) bool {
	if len(history.Certificates) == 0 || len(history.Certificates) > goalSessionConsumedStopLimit {
		return false
	}
	seen := make(map[GoalSessionStopCertificate]struct{}, len(history.Certificates))
	for _, certificate := range history.Certificates {
		if !validGoalSessionStopCertificate(certificate) {
			return false
		}
		if _, exists := seen[certificate]; exists {
			return false
		}
		seen[certificate] = struct{}{}
	}
	return true
}

func validWorkspaceOwnerRunKey(key WorkspaceOwnerRunKey) bool {
	return validRequiredString(key.RunID, 4096) && key.Generation > 0
}

func validGoalSessionControlAttachmentLineage(lineage goalSessionControlAttachmentLineage) bool {
	return validGoalSessionControlAttachment(lineage.Original) && validGoalSessionControlAttachment(lineage.Current) &&
		lineage.Original.SessionID == lineage.Current.SessionID
}

func validGoalSessionControlAttachment(attachment goalSessionControlAttachmentRecord) bool {
	return validRequiredString(attachment.RunID, 4096) && attachment.Generation > 0 &&
		validRequiredString(attachment.TaskID, 4096) && validRequiredString(attachment.AdmissionID, 4096) &&
		validGoalSessionUUID(attachment.SessionID) && validGoalSessionUUID(attachment.BindingID) &&
		validGoalSessionUUID(attachment.ReceiptID)
}

func goalSessionControlAttachment(journal GoalSessionJournal, sessionID, bindingID, receiptID string) goalSessionControlAttachmentRecord {
	return goalSessionControlAttachmentRecord{
		RunID: journal.RunID, Generation: journal.Generation, TaskID: journal.TaskID, AdmissionID: journal.AdmissionID,
		SessionID: sessionID, BindingID: bindingID, ReceiptID: receiptID,
	}
}

func matchesGoalSessionControlAttachment(attachment goalSessionControlAttachmentRecord, journal GoalSessionJournal) bool {
	return attachment.RunID == journal.RunID && attachment.Generation == journal.Generation &&
		attachment.TaskID == journal.TaskID && attachment.AdmissionID == journal.AdmissionID &&
		attachment.SessionID == journal.ControlSessionID && attachment.BindingID == journal.BindingID &&
		attachment.ReceiptID == journal.ControlAttachmentReceiptID
}

func validateGoalSessionResumeRebind(rebind GoalSessionResumeRebind) error {
	if !validRequiredString(rebind.RunID, 4096) || rebind.Generation <= 0 ||
		!validRequiredString(rebind.TaskID, 4096) || !validRequiredString(rebind.AdmissionID, 4096) ||
		!validGoalSessionUUID(rebind.BindingID) || !validGoalSessionStopCertificate(rebind.ExactStopCertificate) {
		return errors.New("goal session resume rebind is invalid")
	}
	if rebind.Compatibility.RuntimeEpoch <= 0 || !completeGoalSessionResumeCompatibility(rebind.Compatibility) {
		return ErrGoalSessionCompatibilityIncomplete
	}
	if rebind.RunID == rebind.ExactStopCertificate.RunID || rebind.BindingID == rebind.ExactStopCertificate.BindingID {
		return ErrGoalSessionConflict
	}
	return nil
}

func completeGoalSessionResumeCompatibility(value GoalSessionCompatibility) bool {
	return validRequiredString(value.MachineID, 4096) && validRequiredString(value.RuntimeID, 4096) &&
		validRequiredString(value.HarnessKind, 4096) &&
		validRequiredString(value.HarnessVersion, 4096) && validRequiredString(value.AdapterVersion, 4096) &&
		value.AdapterProtocolVersion > 0 && validRequiredString(value.WorkspaceFingerprint, 4096) &&
		validGoalSessionUUID(value.RepositoryResourceID)
}

func sameGoalSessionResumeTarget(journal GoalSessionJournal, rebind GoalSessionResumeRebind) bool {
	return journal.RunID == rebind.RunID && journal.Generation == rebind.Generation &&
		journal.TaskID == rebind.TaskID && journal.AdmissionID == rebind.AdmissionID &&
		journal.BindingID == rebind.BindingID && journal.SessionMode == GoalSessionModeResume &&
		journal.SessionState == GoalSessionStateBusy && journal.LaunchState == GoalSessionLaunchStateAttached &&
		journal.StopCertificate == nil && journal.ControlAttachmentReceiptID == "" &&
		journal.ResumeSourceStopCertificate != nil && *journal.ResumeSourceStopCertificate == rebind.ExactStopCertificate &&
		journal.ResumeStartPending && journal.NativeSessionID != "" && !journal.NeedsReconciliation()
}

func validateGoalSessionResumeSource(journal GoalSessionJournal, rebind GoalSessionResumeRebind) error {
	if journal.isClosed() {
		return ErrGoalSessionClosed
	}
	if journal.NeedsReconciliation() {
		return ErrGoalSessionUncertain
	}
	if journal.ResumeSourceStopCertificate != nil {
		// Exact target replay was already handled; any other request after a
		// prior resume CAS is a stale concurrent consumer.
		return ErrGoalSessionConflict
	}
	if journal.SessionState != GoalSessionStateAvailable || journal.LaunchState != GoalSessionLaunchStateAttached ||
		journal.NativeSessionID == "" || !journal.HasVerifiedControlAttachment() ||
		journal.StopCertificate == nil || !validWorkspaceOwnerRunKey(journal.WorkspaceOwnerRunKey) ||
		journal.RepositoryResourceID == "" {
		return ErrGoalSessionCompatibilityIncomplete
	}
	if *journal.StopCertificate != rebind.ExactStopCertificate {
		return ErrGoalSessionConflict
	}
	if err := compareGoalSessionResumeCompatibilityFields(journal, rebind.Compatibility); err != nil {
		return err
	}
	if rebind.Compatibility.RuntimeEpoch < journal.RuntimeEpoch {
		return ErrGoalSessionOwnerMismatch
	}
	return nil
}

func compareGoalSessionResumeCompatibility(journal GoalSessionJournal, expected GoalSessionCompatibility) error {
	if err := compareGoalSessionResumeCompatibilityFields(journal, expected); err != nil {
		return err
	}
	if journal.RuntimeEpoch != expected.RuntimeEpoch {
		return ErrGoalSessionOwnerMismatch
	}
	return nil
}

func compareGoalSessionResumeCompatibilityFields(journal GoalSessionJournal, expected GoalSessionCompatibility) error {
	if !completeGoalSessionResumeCompatibility(expected) || !completeGoalSessionResumeCompatibility(journal.Compatibility()) {
		return ErrGoalSessionCompatibilityIncomplete
	}
	if journal.MachineID != expected.MachineID || journal.RuntimeID != expected.RuntimeID {
		return ErrGoalSessionOwnerMismatch
	}
	if journal.HarnessKind != expected.HarnessKind || journal.HarnessVersion != expected.HarnessVersion ||
		journal.AdapterVersion != expected.AdapterVersion || journal.AdapterProtocolVersion != expected.AdapterProtocolVersion {
		return ErrGoalSessionVersionMismatch
	}
	if journal.WorkspaceFingerprint != expected.WorkspaceFingerprint || journal.RepositoryResourceID != expected.RepositoryResourceID {
		return ErrGoalSessionWorkspaceMismatch
	}
	return nil
}

func sameGoalSessionCertificateExecution(left, right GoalSessionStopCertificate) bool {
	return left.RunID == right.RunID && left.Generation == right.Generation &&
		left.SessionID == right.SessionID && left.LocalHandleID == right.LocalHandleID
}

func (journal *GoalSessionJournal) appendConsumedStopCertificate(certificate GoalSessionStopCertificate) error {
	if !validGoalSessionStopCertificate(certificate) {
		return errors.New("goal session consumed stop receipt is invalid")
	}
	history := goalSessionConsumedStopCertificateHistory{}
	if journal.ConsumedStopCertificates != nil {
		history.Certificates = append(history.Certificates, journal.ConsumedStopCertificates.Certificates...)
	}
	if history.containsExact(certificate) || len(history.Certificates) >= goalSessionConsumedStopLimit {
		return ErrGoalSessionConflict
	}
	history.Certificates = append(history.Certificates, certificate)
	journal.ConsumedStopCertificates = &history
	return nil
}

func (history goalSessionConsumedStopCertificateHistory) containsExact(certificate GoalSessionStopCertificate) bool {
	for _, existing := range history.Certificates {
		if existing == certificate {
			return true
		}
	}
	return false
}

// consumedStopCertificate reports whether the certificate refers to a known
// consumed predecessor and whether it is an exact receipt match.
func (journal GoalSessionJournal) consumedStopCertificate(certificate GoalSessionStopCertificate) (bool, bool) {
	if journal.ConsumedStopCertificates != nil {
		for _, existing := range journal.ConsumedStopCertificates.Certificates {
			if existing == certificate {
				return true, true
			}
			if sameGoalSessionCertificateExecution(existing, certificate) {
				return true, false
			}
		}
	}
	// Legacy journals written before durable history existed may hold only
	// ResumeSourceStopCertificate until MarkGoalSessionAvailable promotes it.
	if journal.ConsumedStopCertificates == nil && journal.ResumeSourceStopCertificate != nil {
		if *journal.ResumeSourceStopCertificate == certificate {
			return true, true
		}
		if sameGoalSessionCertificateExecution(*journal.ResumeSourceStopCertificate, certificate) {
			return true, false
		}
	}
	return false, false
}

func (journal GoalSessionJournal) resumeTargetConflictsWithConsumedHistory(rebind GoalSessionResumeRebind) bool {
	if journal.ConsumedStopCertificates == nil {
		return false
	}
	for _, certificate := range journal.ConsumedStopCertificates.Certificates {
		if rebind.RunID == certificate.RunID || rebind.BindingID == certificate.BindingID {
			return true
		}
	}
	return false
}

func validateGoalSessionHandle(handle GoalSessionHandle) error {
	if !validRequiredString(handle.NativeSessionID, 65536) || len(handle.NativeSessionFilename) > 32768 {
		return errors.New("goal session native handle is invalid")
	}
	return nil
}

func validGoalSessionState(value string) bool {
	switch value {
	case GoalSessionStateAvailable, GoalSessionStateBusy, GoalSessionStateUnavailable, GoalSessionStateClosed:
		return true
	default:
		return false
	}
}

func validGoalSessionLaunchState(value string) bool {
	switch value {
	case GoalSessionLaunchStateIntent, GoalSessionLaunchStateLaunching, GoalSessionLaunchStateAttached, GoalSessionLaunchStateUncertain, GoalSessionLaunchStateClosed:
		return true
	default:
		return false
	}
}

func validGoalSessionMode(value string) bool {
	switch value {
	case GoalSessionModeFresh, GoalSessionModeResume, GoalSessionModeHandoff:
		return true
	default:
		return false
	}
}

func validGoalSessionUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index, character := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if character != '-' {
				return false
			}
			continue
		}
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return value[14] >= '1' && value[14] <= '5' && strings.ContainsRune("89ab", rune(value[19]))
}

func sameGoalSessionIntent(left, right GoalSessionLaunchIntent) bool {
	return left == right
}

func compareGoalSessionCompatibility(journal GoalSessionJournal, expected GoalSessionCompatibility) error {
	if err := compareGoalSessionIdentity(journal, expected); err != nil {
		return err
	}
	if journal.isClosed() {
		return ErrGoalSessionClosed
	}
	if journal.NeedsReconciliation() {
		return ErrGoalSessionUncertain
	}
	if journal.IsLegacyControlAttachment() || !journal.HasVerifiedControlAttachment() {
		return ErrGoalSessionCompatibilityIncomplete
	}
	if journal.LaunchState != GoalSessionLaunchStateAttached || journal.NativeSessionID == "" {
		return ErrGoalSessionNotAttached
	}
	return nil
}

func compareGoalSessionIdentity(journal GoalSessionJournal, expected GoalSessionCompatibility) error {
	if expected.OwnerID != "" && journal.OwnerID != expected.OwnerID ||
		expected.MachineID != "" && journal.MachineID != expected.MachineID ||
		expected.RuntimeID != "" && journal.RuntimeID != expected.RuntimeID ||
		expected.RuntimeEpoch > 0 && journal.RuntimeEpoch != expected.RuntimeEpoch ||
		expected.DaemonInstanceID != "" && journal.DaemonInstanceID != expected.DaemonInstanceID {
		return ErrGoalSessionOwnerMismatch
	}
	if expected.HarnessKind != "" && journal.HarnessKind != expected.HarnessKind ||
		expected.HarnessVersion != "" && journal.HarnessVersion != expected.HarnessVersion ||
		expected.AdapterVersion != "" && journal.AdapterVersion != expected.AdapterVersion ||
		expected.AdapterProtocolVersion > 0 && journal.AdapterProtocolVersion != expected.AdapterProtocolVersion {
		return ErrGoalSessionVersionMismatch
	}
	if expected.WorkspaceFingerprint != "" && journal.WorkspaceFingerprint != expected.WorkspaceFingerprint ||
		expected.RepositoryResourceID != "" && journal.RepositoryResourceID != expected.RepositoryResourceID {
		return ErrGoalSessionWorkspaceMismatch
	}
	return nil
}

// compareGoalSessionIdentityStrict requires every recorded compatibility field
// to match exactly; zero values are never treated as caller wildcards.
func compareGoalSessionIdentityStrict(journal GoalSessionJournal, expected GoalSessionCompatibility) error {
	recorded := journal.Compatibility()
	if expected == (GoalSessionCompatibility{}) ||
		(recorded.OwnerID != "" && expected.OwnerID == "") ||
		(recorded.MachineID != "" && expected.MachineID == "") ||
		(recorded.RuntimeID != "" && expected.RuntimeID == "") ||
		(recorded.RuntimeEpoch > 0 && expected.RuntimeEpoch <= 0) ||
		(recorded.DaemonInstanceID != "" && expected.DaemonInstanceID == "") ||
		(recorded.HarnessKind != "" && expected.HarnessKind == "") ||
		(recorded.HarnessVersion != "" && expected.HarnessVersion == "") ||
		(recorded.AdapterVersion != "" && expected.AdapterVersion == "") ||
		(recorded.AdapterProtocolVersion > 0 && expected.AdapterProtocolVersion <= 0) ||
		(recorded.WorkspaceFingerprint != "" && expected.WorkspaceFingerprint == "") ||
		(recorded.RepositoryResourceID != "" && expected.RepositoryResourceID == "") {
		return ErrGoalSessionCompatibilityIncomplete
	}
	if expected.OwnerID != recorded.OwnerID || expected.MachineID != recorded.MachineID || expected.RuntimeID != recorded.RuntimeID || expected.RuntimeEpoch != recorded.RuntimeEpoch || expected.DaemonInstanceID != recorded.DaemonInstanceID {
		return ErrGoalSessionOwnerMismatch
	}
	if expected.HarnessKind != recorded.HarnessKind || expected.HarnessVersion != recorded.HarnessVersion || expected.AdapterVersion != recorded.AdapterVersion || expected.AdapterProtocolVersion != recorded.AdapterProtocolVersion {
		return ErrGoalSessionVersionMismatch
	}
	if expected.WorkspaceFingerprint != recorded.WorkspaceFingerprint || expected.RepositoryResourceID != recorded.RepositoryResourceID {
		return ErrGoalSessionWorkspaceMismatch
	}
	return nil
}
