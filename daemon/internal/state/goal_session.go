package state

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	goalSessionsDirectoryName       = "sessions"
	goalSessionFilePrefix           = "session-"
	goalSessionFileSuffix           = ".json"
	goalSessionLineageFilePrefix    = "lineage-"
	goalSessionLineageFileSuffix    = ".json"
	goalSessionSchemaVersion        = 1
	goalSessionLineageSchemaVersion = 1
	goalSessionConsumedStopLimit    = 4096
)

const (
	// Goal session lifecycle states mirror the durable harness_sessions state
	// values in docs/design/data.md.
	GoalSessionStateAvailable   = "available"
	GoalSessionStateBusy        = "busy"
	GoalSessionStateUnavailable = "unavailable"
	GoalSessionStateClosed      = "closed"

	// Launch states are local recovery facts, deliberately separate from
	// SessionState exposed to the control plane.
	GoalSessionLaunchStateIntent    = "intent"
	GoalSessionLaunchStateLaunching = "launching"
	GoalSessionLaunchStateAttached  = "attached"
	GoalSessionLaunchStateUncertain = "uncertain"
	GoalSessionLaunchStateClosed    = "closed"

	GoalSessionModeFresh   = "fresh"
	GoalSessionModeResume  = "resume"
	GoalSessionModeHandoff = "handoff"
)

var (
	// ErrGoalSessionConflict means that an idempotent launch replay contains
	// different identity or launch data, or that another active session already
	// owns the requested local handle.
	ErrGoalSessionConflict = errors.New("goal session journal conflict")
	// ErrGoalSessionUncertain means that native launch effects cannot be proved
	// from the local journal. Callers must reconcile before starting again.
	ErrGoalSessionUncertain = errors.New("goal session launch is uncertain")
	// ErrGoalSessionOwnerMismatch means that a session is being used by a
	// different machine/runtime/daemon owner.
	ErrGoalSessionOwnerMismatch = errors.New("goal session owner mismatch")
	// ErrGoalSessionVersionMismatch means that the installed native harness or
	// adapter does not match the version recorded at launch.
	ErrGoalSessionVersionMismatch = errors.New("goal session version mismatch")
	// ErrGoalSessionWorkspaceMismatch means that a session is being resumed in
	// a different machine-local workspace.
	ErrGoalSessionWorkspaceMismatch = errors.New("goal session workspace mismatch")
	// ErrGoalSessionClosed means that a closed session cannot be resumed.
	ErrGoalSessionClosed = errors.New("goal session is closed")
	// ErrGoalSessionNotAttached means that a native identity has not yet been
	// durably recorded for the requested resume operation.
	ErrGoalSessionNotAttached = errors.New("goal session native handle is not attached")
	// ErrGoalSessionCompatibilityIncomplete means that a reconciliation attempt
	// did not provide an exact recorded identity. Reconciliation never treats
	// zero values as wildcards.
	ErrGoalSessionCompatibilityIncomplete = errors.New("goal session compatibility is incomplete")
)

// GoalSessionKey identifies a local native session without exposing the raw
// native handle to the control plane. A goal may own more than one session.
type GoalSessionKey struct {
	GoalID        string
	LocalHandleID string
}

// GoalSessionLaunchIntent is the exact admission and local ownership data
// persisted before starting a native session. Native session ID and filename
// are written only after native creation.
type GoalSessionLaunchIntent struct {
	LaunchIntentID string `json:"launch_intent_id"`
	GoalID         string `json:"goal_id"`
	GoalRevision   int64  `json:"goal_revision"`
	WorkItemID     string `json:"work_item_id,omitempty"`
	TaskID         string `json:"task_id,omitempty"`
	RunID          string `json:"run_id,omitempty"`
	Generation     int64  `json:"generation,omitempty"`
	AdmissionID    string `json:"admission_id,omitempty"`
	// HandoffSourceRunID records the completed Run whose accepted context is
	// continuing in a newly created local native session. It is provenance,
	// never a native-session handle, and only applies to handoff admissions.
	HandoffSourceRunID     string `json:"handoff_source_run_id,omitempty"`
	LocalHandleID          string `json:"local_handle_id"`
	BindingID              string `json:"binding_id,omitempty"`
	OwnerID                string `json:"owner_id,omitempty"`
	MachineID              string `json:"machine_id,omitempty"`
	RuntimeID              string `json:"runtime_id,omitempty"`
	RuntimeEpoch           int64  `json:"runtime_epoch,omitempty"`
	DaemonInstanceID       string `json:"daemon_instance_id,omitempty"`
	HarnessKind            string `json:"harness_kind"`
	HarnessVersion         string `json:"harness_version"`
	AdapterVersion         string `json:"adapter_version"`
	AdapterProtocolVersion int    `json:"adapter_protocol_version"`
	WorkspaceFingerprint   string `json:"workspace_fingerprint"`
	WorkspacePath          string `json:"workspace_path,omitempty"`
	// WorkspaceOwnerRunKey permanently identifies the Run that materialized the
	// retained worktree. Resume changes the current execution Run, never this
	// original workspace owner.
	WorkspaceOwnerRunKey WorkspaceOwnerRunKey `json:"workspace_owner_run_key,omitempty"`
	// RepositoryResourceID is the canonical Control repository identity bound to
	// the workspace fingerprint. It is required for a retained native resume.
	RepositoryResourceID string `json:"repository_resource_id,omitempty"`
	SessionMode          string `json:"session_mode"`
}

// WorkspaceOwnerRunKey identifies the immutable original owner of a retained
// workspace, separate from GoalSessionLaunchIntent's current RunID/Generation.
type WorkspaceOwnerRunKey struct {
	RunID      string `json:"run_id,omitempty"`
	Generation int64  `json:"generation,omitempty"`
}

// GoalSessionJournal is a machine-local recovery record for one native Goal
// session. NativeSessionID and NativeSessionFilename are intentionally local:
// callers must use ControlProjection when building a control request.
type GoalSessionJournal struct {
	GoalSessionLaunchIntent
	SchemaVersion              int       `json:"schema_version"`
	SessionState               string    `json:"session_state"`
	LaunchState                string    `json:"launch_state"`
	LaunchAttempted            bool      `json:"launch_attempted,omitempty"`
	LaunchAttemptedAt          time.Time `json:"launch_attempted_at,omitempty"`
	RecoveryRequired           bool      `json:"recovery_required,omitempty"`
	NativeSessionID            string    `json:"native_session_id,omitempty"`
	NativeSessionFilename      string    `json:"native_session_filename,omitempty"`
	ControlSessionID           string    `json:"control_session_id,omitempty"`
	ControlAttachmentReceiptID string    `json:"control_attachment_receipt_id,omitempty"`
	// ControlAttachmentLineage preserves the first verified Control attachment
	// while current attachment fields rotate for each resumed Run.
	ControlAttachmentLineage *goalSessionControlAttachmentLineage `json:"control_attachment_lineage,omitempty"`
	// ResumeSourceStopCertificate is the exact available certificate consumed by
	// the current resume Run so retries prove the same predecessor.
	ResumeSourceStopCertificate *GoalSessionStopCertificate `json:"resume_source_stop_certificate,omitempty"`
	// ConsumedStopCertificates retains every predecessor stop certificate that
	// a later rebind consumed so delayed replays cannot mutate the current Run.
	ConsumedStopCertificates *goalSessionConsumedStopCertificateHistory `json:"consumed_stop_certificates,omitempty"`
	// ResumeStartPending proves a rebind completed before any native Start
	// boundary was crossed; MarkGoalSessionResumeStartAttempted clears it right before Start.
	ResumeStartPending bool `json:"resume_start_pending,omitempty"`
	// ResumeNativeStopKnown proves the current retained pi turn is known stopped
	// locally even if its new Control attachment has not been read back yet.
	ResumeNativeStopKnown bool `json:"resume_native_stop_known,omitempty"`
	// ResumeTerminalReason records a known terminal classification before the
	// Run terminal outbox is written so restart recovery cannot weaken it.
	ResumeTerminalReason string                      `json:"resume_terminal_reason,omitempty"`
	StopCertificate      *GoalSessionStopCertificate `json:"stop_certificate,omitempty"`
	UncertainReason      string                      `json:"uncertain_reason,omitempty"`
	CreatedAt            time.Time                   `json:"created_at"`
	UpdatedAt            time.Time                   `json:"updated_at"`
}

// goalSessionControlAttachmentLineage preserves the immutable first fenced
// Control attachment across resume rebinds.
type goalSessionControlAttachmentLineage struct {
	Original goalSessionControlAttachmentRecord `json:"original"`
	Current  goalSessionControlAttachmentRecord `json:"current"`
}

// goalSessionControlAttachmentRecord records one immutable Control attachment
// receipt. Original never changes; Current advances only after a new resume
// Run's attachment is durably persisted.
type goalSessionControlAttachmentRecord struct {
	RunID       string `json:"run_id"`
	Generation  int64  `json:"generation"`
	TaskID      string `json:"task_id,omitempty"`
	AdmissionID string `json:"admission_id,omitempty"`
	SessionID   string `json:"session_id"`
	BindingID   string `json:"binding_id"`
	ReceiptID   string `json:"receipt_id"`
}

// GoalSessionStopCertificate is durable local proof that Control accepted a
// precise stopped attachment. It survives deletion of the completed Run journal.
type GoalSessionStopCertificate struct {
	RunID          string `json:"run_id"`
	Generation     int64  `json:"generation"`
	SessionID      string `json:"session_id"`
	LocalHandleID  string `json:"local_handle_id"`
	BindingID      string `json:"binding_id"`
	DeliveryDigest string `json:"delivery_digest"`
	ReceiptID      string `json:"receipt_id"`
}

// goalSessionConsumedStopCertificateHistory is append-only predecessor receipt
// provenance retained across later stop cycles for delayed outbox replays.
type goalSessionConsumedStopCertificateHistory struct {
	Certificates []GoalSessionStopCertificate `json:"certificates"`
}

// GoalSessionHandle is the local native identity obtained after a successful
// native launch. It must not be serialized into control-plane payloads.
type GoalSessionHandle struct {
	NativeSessionID       string
	NativeSessionFilename string
}

// GoalSessionCompatibility is the set of values that must match before a
// retained native session can be inspected or explicitly reattached.
type GoalSessionCompatibility struct {
	OwnerID                string
	MachineID              string
	RuntimeID              string
	RuntimeEpoch           int64
	DaemonInstanceID       string
	HarnessKind            string
	HarnessVersion         string
	AdapterVersion         string
	AdapterProtocolVersion int
	WorkspaceFingerprint   string
	RepositoryResourceID   string
}

// GoalSessionResumeRebind is the complete CAS input for moving a stopped,
// retained native session to a newly admitted execution.
type GoalSessionResumeRebind struct {
	RunID                string
	Generation           int64
	TaskID               string
	AdmissionID          string
	BindingID            string
	ExactStopCertificate GoalSessionStopCertificate
	Compatibility        GoalSessionCompatibility
}

// goalSessionControlProjection is safe to put on the control wire: it carries
// local_handle_id without raw native ID or filename.
type goalSessionControlProjection struct {
	GoalID                 string `json:"goal_id"`
	GoalRevision           int64  `json:"goal_revision"`
	WorkItemID             string `json:"work_item_id,omitempty"`
	TaskID                 string `json:"task_id,omitempty"`
	RunID                  string `json:"run_id,omitempty"`
	Generation             int64  `json:"generation,omitempty"`
	AdmissionID            string `json:"admission_id,omitempty"`
	LocalHandleID          string `json:"local_handle_id"`
	OwnerID                string `json:"owner_id,omitempty"`
	MachineID              string `json:"machine_id,omitempty"`
	RuntimeID              string `json:"runtime_id,omitempty"`
	RuntimeEpoch           int64  `json:"runtime_epoch,omitempty"`
	HarnessKind            string `json:"harness_kind"`
	HarnessVersion         string `json:"harness_version"`
	AdapterVersion         string `json:"adapter_version"`
	AdapterProtocolVersion int    `json:"adapter_protocol_version"`
	WorkspaceFingerprint   string `json:"workspace_fingerprint"`
	SessionState           string `json:"session_state"`
	LaunchState            string `json:"launch_state"`
	RecoveryRequired       bool   `json:"recovery_required,omitempty"`
}

func (intent GoalSessionLaunchIntent) Key() GoalSessionKey {
	return GoalSessionKey{GoalID: intent.GoalID, LocalHandleID: intent.LocalHandleID}
}

// LineageKey excludes fenced run/generation so retries across generations
// remain guarded by the unresolved-launch barrier.
func (intent GoalSessionLaunchIntent) LineageKey() goalSessionLineageKey {
	return goalSessionLineageKey{GoalID: intent.GoalID, WorkItemID: intent.WorkItemID, TaskID: intent.TaskID}
}

func (journal GoalSessionJournal) Key() GoalSessionKey {
	return journal.GoalSessionLaunchIntent.Key()
}

func (journal GoalSessionJournal) LineageKey() goalSessionLineageKey {
	return journal.GoalSessionLaunchIntent.LineageKey()
}

func (journal GoalSessionJournal) Intent() GoalSessionLaunchIntent {
	return journal.GoalSessionLaunchIntent
}

func (journal GoalSessionJournal) Compatibility() GoalSessionCompatibility {
	return GoalSessionCompatibility{
		OwnerID: journal.OwnerID, MachineID: journal.MachineID, RuntimeID: journal.RuntimeID,
		RuntimeEpoch: journal.RuntimeEpoch, DaemonInstanceID: journal.DaemonInstanceID,
		HarnessKind: journal.HarnessKind, HarnessVersion: journal.HarnessVersion,
		AdapterVersion: journal.AdapterVersion, AdapterProtocolVersion: journal.AdapterProtocolVersion,
		WorkspaceFingerprint: journal.WorkspaceFingerprint, RepositoryResourceID: journal.RepositoryResourceID,
	}
}

// NeedsReconciliation reports whether starting a replacement could duplicate
// an unverified native launch.
func (journal GoalSessionJournal) NeedsReconciliation() bool {
	return journal.RecoveryRequired || (journal.LaunchAttempted && journal.LaunchState != GoalSessionLaunchStateAttached && journal.LaunchState != GoalSessionLaunchStateClosed)
}

// HasVerifiedControlAttachment reports whether the attachment has the
// immutable Control receipt required for release or native-session reuse.
func (journal GoalSessionJournal) HasVerifiedControlAttachment() bool {
	return journal.LaunchState == GoalSessionLaunchStateAttached && journal.NativeSessionID != "" &&
		validGoalSessionUUID(journal.ControlSessionID) && validGoalSessionUUID(journal.BindingID) &&
		validGoalSessionUUID(journal.ControlAttachmentReceiptID) && journal.ControlAttachmentLineage != nil &&
		validGoalSessionControlAttachmentLineage(*journal.ControlAttachmentLineage) &&
		matchesGoalSessionControlAttachment(journal.ControlAttachmentLineage.Current, journal)
}

// IsLegacyControlAttachment identifies a journal written before attachment
// receipts existed. It remains readable for recovery, but cannot resume or
// release until readback supplies the immutable receipt.
func (journal GoalSessionJournal) IsLegacyControlAttachment() bool {
	return journal.LaunchState == GoalSessionLaunchStateAttached && journal.NativeSessionID != "" &&
		validGoalSessionUUID(journal.ControlSessionID) && validGoalSessionUUID(journal.BindingID) &&
		journal.ControlAttachmentLineage == nil
}

func (journal GoalSessionJournal) IsUncertainLaunch() bool {
	return journal.LaunchState == GoalSessionLaunchStateUncertain || journal.NeedsReconciliation()
}

// HasKnownRetainedResumeNativeStop reports local proof that the current
// retained resume turn stopped, without implying Control accepted the stop receipt.
func (journal GoalSessionJournal) HasKnownRetainedResumeNativeStop() bool {
	return journal.ResumeNativeStopKnown && journal.SessionMode == GoalSessionModeResume &&
		journal.ResumeSourceStopCertificate != nil && journal.StopCertificate == nil &&
		journal.SessionState == GoalSessionStateUnavailable && journal.LaunchState == GoalSessionLaunchStateAttached &&
		journal.NativeSessionID != "" && !journal.NeedsReconciliation()
}

// ControlProjection strips all machine-local native identity from a journal.
func (journal GoalSessionJournal) ControlProjection() goalSessionControlProjection {
	return goalSessionControlProjection{
		GoalID: journal.GoalID, GoalRevision: journal.GoalRevision, WorkItemID: journal.WorkItemID,
		TaskID: journal.TaskID, RunID: journal.RunID, Generation: journal.Generation,
		AdmissionID: journal.AdmissionID, LocalHandleID: journal.LocalHandleID,
		OwnerID: journal.OwnerID, MachineID: journal.MachineID, RuntimeID: journal.RuntimeID,
		RuntimeEpoch: journal.RuntimeEpoch, HarnessKind: journal.HarnessKind,
		HarnessVersion: journal.HarnessVersion, AdapterVersion: journal.AdapterVersion,
		AdapterProtocolVersion: journal.AdapterProtocolVersion,
		WorkspaceFingerprint:   journal.WorkspaceFingerprint, SessionState: journal.SessionState,
		LaunchState: journal.LaunchState, RecoveryRequired: journal.NeedsReconciliation(),
	}
}

func (journal GoalSessionJournal) isClosed() bool {
	return journal.LaunchState == GoalSessionLaunchStateClosed || journal.SessionState == GoalSessionStateClosed
}

func (journal GoalSessionJournal) isFullyClosed() bool {
	return journal.LaunchState == GoalSessionLaunchStateClosed && journal.SessionState == GoalSessionStateClosed
}

func (journal GoalSessionJournal) isPreNativeBoundaryIntent() bool {
	return journal.LaunchState == GoalSessionLaunchStateIntent && !journal.LaunchAttempted &&
		!journal.RecoveryRequired && journal.NativeSessionID == "" && journal.NativeSessionFilename == ""
}

func (journal *GoalSessionJournal) clearNativeAttachmentAndResumeState() {
	journal.NativeSessionID = ""
	journal.NativeSessionFilename = ""
	journal.ControlSessionID = ""
	journal.ControlAttachmentReceiptID = ""
	journal.StopCertificate = nil
	journal.ResumeStartPending = false
	journal.ResumeNativeStopKnown = false
	journal.ResumeTerminalReason = ""
}

func NewGoalSessionLocalHandleID() (string, error) {
	return NewDaemonInstanceID()
}

// SaveGoalSessionLaunchIntent persists the launch intent before native launch.
// Replaying the exact same intent is idempotent; any changed replay conflicts
// so a caller cannot silently start a duplicate native session.
func (store *Store) SaveGoalSessionLaunchIntent(intent GoalSessionLaunchIntent) (GoalSessionJournal, error) {
	if err := normalizeGoalSessionIntent(&intent); err != nil {
		return GoalSessionJournal{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return GoalSessionJournal{}, err
	}
	path := store.goalSessionPath(intent.Key())
	existing, err := store.loadGoalSessionPathLocked(path)
	if err == nil {
		if sameGoalSessionIntent(existing.Intent(), intent) {
			if existing.NeedsReconciliation() {
				return existing, ErrGoalSessionUncertain
			}
			return existing, nil
		}
		return GoalSessionJournal{}, ErrGoalSessionConflict
	}
	if !IsNotFound(err) {
		return GoalSessionJournal{}, err
	}
	if err := store.ensureLocalHandleAvailableLocked(intent); err != nil {
		return GoalSessionJournal{}, err
	}
	now := time.Now().UTC()
	journal := GoalSessionJournal{
		GoalSessionLaunchIntent: intent,
		SchemaVersion:           goalSessionSchemaVersion,
		SessionState:            GoalSessionStateBusy,
		LaunchState:             GoalSessionLaunchStateIntent,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := validateGoalSessionJournal(journal); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := store.beginGoalSessionLineageMutationLocked(intent.LineageKey()); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := store.saveGoalSessionJournalLocked(journal); err != nil {
		// Leave the index dirty if the write outcome is not provable; the next
		// query rebuilds from authoritative journals and fails closed.
		return GoalSessionJournal{}, err
	}
	// Journal write is the commit point; a refresh error keeps the dirty marker
	// so callers do not retry a committed launch intent as uncommitted.
	_ = store.refreshGoalSessionLineageIndexLocked(intent.LineageKey())
	return journal, nil
}

func (store *Store) LoadGoalSession(key GoalSessionKey) (GoalSessionJournal, error) {
	if err := validateGoalSessionKey(key); err != nil {
		return GoalSessionJournal{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return GoalSessionJournal{}, err
	}
	return store.loadGoalSessionPathLocked(store.goalSessionPath(key))
}

func (store *Store) LoadGoalSessionByHandle(localHandleID string) (GoalSessionJournal, error) {
	if !validRequiredString(localHandleID, 4096) {
		return GoalSessionJournal{}, errors.New("local handle ID is invalid")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return GoalSessionJournal{}, err
	}
	journals, err := store.listGoalSessionsLocked()
	if err != nil {
		return GoalSessionJournal{}, err
	}
	for _, journal := range journals {
		if journal.LocalHandleID == localHandleID {
			return journal, nil
		}
	}
	return GoalSessionJournal{}, &notFoundError{Resource: "goal session journal"}
}

// LoadGoalSessionByControlSessionID finds the local retained-session record for
// one Control harness session. A duplicate mapping fails closed with conflict.
func (store *Store) LoadGoalSessionByControlSessionID(controlSessionID string) (GoalSessionJournal, error) {
	if !validGoalSessionUUID(controlSessionID) {
		return GoalSessionJournal{}, errors.New("Control session ID is invalid")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return GoalSessionJournal{}, err
	}
	journals, err := store.listGoalSessionsLocked()
	if err != nil {
		return GoalSessionJournal{}, err
	}
	var match *GoalSessionJournal
	for _, journal := range journals {
		if journal.ControlSessionID != controlSessionID {
			continue
		}
		if match != nil {
			return GoalSessionJournal{}, ErrGoalSessionConflict
		}
		candidate := journal
		match = &candidate
	}
	if match == nil {
		return GoalSessionJournal{}, &notFoundError{Resource: "goal session journal"}
	}
	return *match, nil
}

func (store *Store) ListGoalSessions() ([]GoalSessionJournal, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return nil, err
	}
	return store.listGoalSessionsLocked()
}

// DeleteGoalSession removes only a closed, fully resolved session journal.
func (store *Store) DeleteGoalSession(key GoalSessionKey) error {
	if err := validateGoalSessionKey(key); err != nil {
		return err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return err
	}
	journal, err := store.loadGoalSessionPathLocked(store.goalSessionPath(key))
	if err != nil {
		return err
	}
	if journal.NeedsReconciliation() {
		return ErrGoalSessionUncertain
	}
	if !journal.isClosed() {
		return errors.New("goal session is not closed")
	}
	lineage := journal.LineageKey()
	if err := store.beginGoalSessionLineageMutationLocked(lineage); err != nil {
		return err
	}
	if err := os.Remove(store.goalSessionPath(key)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &notFoundError{Resource: "goal session journal"}
		}
		return errors.New("delete goal session journal")
	}
	if err := syncDirectory(store.goalSessionsDir()); err != nil {
		return err
	}
	// Deletion is durably committed; a derived-index refresh error keeps the
	// dirty marker rather than making cleanup look uncommitted.
	_ = store.refreshGoalSessionLineageIndexLocked(lineage)
	return nil
}

// mutateGoalSession performs a serialized read-modify-write update using the
// same atomic fsync+rename primitive as legacy RunJournal.
func (store *Store) mutateGoalSession(key GoalSessionKey, mutate func(*GoalSessionJournal) error) (GoalSessionJournal, error) {
	if err := validateGoalSessionKey(key); err != nil {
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
	if err := mutate(&journal); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := validateGoalSessionJournal(journal); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := store.beginGoalSessionLineageMutationLocked(journal.LineageKey()); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := store.saveGoalSessionJournalLocked(journal); err != nil {
		return GoalSessionJournal{}, err
	}
	// Journal write is the commit point; a failed derived-index refresh keeps
	// the dirty marker for the next query to rebuild.
	_ = store.refreshGoalSessionLineageIndexLocked(journal.LineageKey())
	return journal, nil
}

func (store *Store) loadGoalSessionPathLocked(path string) (GoalSessionJournal, error) {
	var journal GoalSessionJournal
	if err := store.readJSONWithLimit(path, "goal session journal", &journal, maxJournalFileBytes); err != nil {
		return GoalSessionJournal{}, err
	}
	if err := validateGoalSessionJournal(journal); err != nil {
		return GoalSessionJournal{}, errors.New("invalid goal session journal")
	}
	if filepath.Base(path) != filepath.Base(store.goalSessionPath(journal.Key())) {
		return GoalSessionJournal{}, errors.New("goal session journal does not match requested key")
	}
	return journal, nil
}

func (store *Store) saveGoalSessionJournalLocked(journal GoalSessionJournal) error {
	if err := validateGoalSessionJournal(journal); err != nil {
		return err
	}
	if err := store.ensureGoalSessionsDirLocked(); err != nil {
		return fmt.Errorf("create goal session journal directory: %w", err)
	}
	return store.writeJSONWithLimit(store.goalSessionPath(journal.Key()), journal, "goal session journal", maxJournalFileBytes)
}

func (store *Store) listGoalSessionsLocked() ([]GoalSessionJournal, error) {
	if _, err := os.Stat(store.goalSessionsDir()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []GoalSessionJournal{}, nil
		}
		return nil, errors.New("list goal session journal directory")
	}
	entries, err := os.ReadDir(store.goalSessionsDir())
	if err != nil {
		return nil, errors.New("list goal session journal directory")
	}
	if err := removeOwnedGoalSessionTemps(store.goalSessionsDir(), entries); err != nil {
		return nil, err
	}
	result := make([]GoalSessionJournal, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !isGoalSessionFile(entry.Name()) {
			continue
		}
		journal, err := store.loadGoalSessionPathLocked(filepath.Join(store.goalSessionsDir(), entry.Name()))
		if err != nil {
			return nil, err
		}
		result = append(result, journal)
	}
	sort.Slice(result, func(left, right int) bool {
		if result[left].GoalID == result[right].GoalID {
			return result[left].LocalHandleID < result[right].LocalHandleID
		}
		return result[left].GoalID < result[right].GoalID
	})
	return result, nil
}

func (store *Store) ensureGoalSessionsDirLocked() error {
	return ensurePrivateDirectory(store.goalSessionsDir())
}

func (store *Store) goalSessionsDir() string {
	return filepath.Join(store.dir, goalSessionsDirectoryName)
}

func (store *Store) goalSessionPath(key GoalSessionKey) string {
	input := key.GoalID + "\x00" + key.LocalHandleID
	digest := sha256.Sum256([]byte(input))
	return filepath.Join(store.goalSessionsDir(), goalSessionFilePrefix+hex.EncodeToString(digest[:])+goalSessionFileSuffix)
}

func (store *Store) goalSessionLineagePath(lineage goalSessionLineageKey) string {
	input := lineage.GoalID + "\x00" + lineage.WorkItemID + "\x00" + lineage.TaskID
	digest := sha256.Sum256([]byte(input))
	return filepath.Join(store.goalSessionsDir(), goalSessionLineageFilePrefix+hex.EncodeToString(digest[:])+goalSessionLineageFileSuffix)
}

func (store *Store) ensureLocalHandleAvailableLocked(intent GoalSessionLaunchIntent) error {
	status, err := store.checkGoalSessionLineageLocked(intent.LineageKey())
	if err != nil {
		return err
	}
	if err := status.blockingError(); err != nil {
		return err
	}
	journals, err := store.listGoalSessionsLocked()
	if err != nil {
		return err
	}
	for _, existing := range journals {
		if existing.LocalHandleID == intent.LocalHandleID && existing.Key() != intent.Key() {
			return ErrGoalSessionConflict
		}
		if existing.GoalID == intent.GoalID && existing.WorkItemID == intent.WorkItemID && existing.TaskID == intent.TaskID && existing.RunID == intent.RunID && existing.Generation == intent.Generation && !existing.isClosed() {
			if existing.NeedsReconciliation() {
				return ErrGoalSessionUncertain
			}
			return ErrGoalSessionConflict
		}
	}
	return nil
}

func removeOwnedGoalSessionTemps(directory string, entries []os.DirEntry) error {
	for _, entry := range entries {
		if entry.IsDir() || !isOwnedTemp(entry.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("remove goal session temporary file")
		}
	}
	return nil
}

func isGoalSessionFile(name string) bool {
	if !strings.HasPrefix(name, goalSessionFilePrefix) || !strings.HasSuffix(name, goalSessionFileSuffix) {
		return false
	}
	digest := strings.TrimSuffix(strings.TrimPrefix(name, goalSessionFilePrefix), goalSessionFileSuffix)
	if len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}
