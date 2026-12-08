package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

const (
	maxGoalEvidenceBatchItems        = 256
	goalContextSnapshotSchemaVersion = "symmetry.context_snapshot.v1"
	goalAcceptanceSchemaVersion      = "symmetry.acceptance.v1"
)

func validateGoalFence(runID string, fence protocol.Fence) error {
	if err := validateGoalUUID(runID, "run ID"); err != nil {
		return err
	}
	for field, value := range map[string]string{
		"runtime ID":  fence.RuntimeID,
		"claim ID":    fence.ClaimID,
		"lease token": fence.LeaseToken,
	} {
		if err := validateGoalUUID(value, field); err != nil {
			return err
		}
	}
	if fence.RuntimeEpoch <= 0 || fence.Generation <= 0 {
		return errors.New("fence runtime_epoch and generation must be positive")
	}
	return nil
}

func validateGoalSessionAttach(runID string, request GoalSessionAttachRequest) error {
	if err := validateGoalFence(runID, request.Fence); err != nil {
		return err
	}
	for field, value := range map[string]string{
		"local handle ID":       request.LocalHandleID,
		"harness version":       request.HarnessVersion,
		"adapter version":       request.AdapterVersion,
		"workspace fingerprint": request.WorkspaceFingerprint,
		"workspace":             request.Workspace,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s must not be empty", field)
		}
	}
	// Control's attach gate admits only the six native kinds; generic must fail locally
	// before any request is sent, while the wire set itself stays owned by protocol.
	if kind, ok := protocol.ParseHarnessKind(request.HarnessKind); !ok || kind == protocol.HarnessKindGeneric {
		return fmt.Errorf("harness_kind %q is invalid", request.HarnessKind)
	}
	if request.RepositoryResourceID != nil {
		if err := validateGoalUUID(*request.RepositoryResourceID, "repository resource ID"); err != nil {
			return err
		}
	}
	if err := validateGoalUUID(request.LocalHandleID, "local handle ID"); err != nil {
		return err
	}
	if request.BindingID != nil {
		if err := validateGoalUUID(*request.BindingID, "binding ID"); err != nil {
			return err
		}
	}
	return nil
}

func validateGoalSessionStopped(runID string, request GoalSessionStoppedRequest) error {
	if err := validateGoalFence(runID, request.Fence); err != nil {
		return err
	}
	for field, value := range map[string]string{
		"session ID":      request.SessionID,
		"local handle ID": request.LocalHandleID,
		"binding ID":      request.BindingID,
	} {
		if err := validateGoalUUID(value, field); err != nil {
			return err
		}
	}
	return nil
}

func validateGoalEvidence(runID string, fence protocol.Fence, evidence protocol.Evidence) error {
	if err := validateGoalFence(runID, fence); err != nil {
		return err
	}
	if evidence.RunID != runID {
		return errors.New("evidence run_id does not match the path run ID")
	}
	if err := evidence.Validate(); err != nil {
		return fmt.Errorf("invalid evidence request: %w", err)
	}
	return nil
}

func validateGoalEvidenceBatch(runID string, fence protocol.Fence, batch GoalEvidenceBatch) error {
	if err := validateGoalFence(runID, fence); err != nil {
		return err
	}
	if batch.SchemaVersion != "symmetry.evidence_batch.v1" {
		return errors.New("evidence batch schema_version is not recognized")
	}
	if batch.RunID != runID {
		return errors.New("evidence batch run_id does not match the path run ID")
	}
	if len(batch.Items) == 0 {
		return errors.New("evidence batch must contain at least one item")
	}
	if len(batch.Items) > maxGoalEvidenceBatchItems {
		return fmt.Errorf("evidence batch contains %d items; maximum is %d", len(batch.Items), maxGoalEvidenceBatchItems)
	}

	seenIDs := make(map[string]struct{}, len(batch.Items))
	seenKeys := make(map[string]struct{}, len(batch.Items))
	for index, evidence := range batch.Items {
		if err := validateGoalEvidence(runID, fence, evidence); err != nil {
			return fmt.Errorf("evidence batch item %d: %w", index, err)
		}
		if _, exists := seenIDs[evidence.EvidenceID]; exists {
			return fmt.Errorf("evidence batch item %d duplicates evidence_id %q", index, evidence.EvidenceID)
		}
		if _, exists := seenKeys[evidence.EvidenceKey]; exists {
			return fmt.Errorf("evidence batch item %d duplicates evidence_key %q", index, evidence.EvidenceKey)
		}
		seenIDs[evidence.EvidenceID] = struct{}{}
		seenKeys[evidence.EvidenceKey] = struct{}{}
	}
	return nil
}

func validateGoalUsage(runID string, fence protocol.Fence, usage protocol.Usage) error {
	if err := validateGoalFence(runID, fence); err != nil {
		return err
	}
	if usage.RunID != runID {
		return errors.New("usage run_id does not match the path run ID")
	}
	if err := usage.Validate(); err != nil {
		return fmt.Errorf("invalid usage request: %w", err)
	}
	return nil
}

func validateGoalSessionReceipt(runID string, request GoalSessionAttachRequest, receipt GoalSessionReceipt) error {
	if err := validateGoalSessionAttachmentReceipt("attach session", runID, request.Fence, receipt); err != nil {
		return err
	}
	if receipt.LocalHandleID != request.LocalHandleID {
		return invalidResponse("attach session", "session local_handle_id does not match the request")
	}
	if request.BindingID != nil && receipt.BindingID != *request.BindingID {
		return invalidResponse("attach session", "session binding_id does not match the request")
	}
	if receipt.HarnessKind != request.HarnessKind || receipt.HarnessVersion != request.HarnessVersion ||
		receipt.AdapterVersion != request.AdapterVersion || receipt.WorkspaceFingerprint != request.WorkspaceFingerprint {
		return invalidResponse("attach session", "session harness or workspace identity does not match the request")
	}
	if receipt.Workspace != "" && receipt.Workspace != request.Workspace {
		return invalidResponse("attach session", "session workspace does not match the request")
	}
	if request.RepositoryResourceID != nil && receipt.RepositoryResourceID != *request.RepositoryResourceID {
		return invalidResponse("attach session", "session repository_resource_id does not match the request")
	}
	return nil
}

func validateGoalSessionAttachmentReadback(runID string, fence protocol.Fence, receipt GoalSessionReceipt) error {
	return validateGoalSessionAttachmentReceipt("fetch session attachment", runID, fence, receipt)
}

func validateGoalSessionAttachmentReceipt(operation, runID string, fence protocol.Fence, receipt GoalSessionReceipt) error {
	if err := validateGoalFence(runID, fence); err != nil {
		return invalidResponse(operation, err.Error())
	}
	if err := validateGoalUUID(receipt.ID, "session.id"); err != nil {
		return invalidResponse(operation, err.Error())
	}
	if err := validateGoalUUID(receipt.AttachmentReceiptID, "session.attachment_receipt_id"); err != nil {
		return invalidResponse(operation, err.Error())
	}
	if err := validateGoalUUID(receipt.RunID, "session.run_id"); err != nil {
		return invalidResponse(operation, err.Error())
	}
	if receipt.RunID != runID {
		return invalidResponse(operation, "session run_id does not match the path run ID")
	}
	if receipt.State != "busy" {
		return invalidResponse(operation, "session state must be busy")
	}
	if receipt.SessionID == "" || receipt.GoalID == "" || receipt.TaskID == "" || receipt.MachineID == "" || receipt.RepositoryResourceID == "" ||
		receipt.RuntimeID == "" || receipt.ActiveRunID == "" || receipt.LocalHandleID == "" ||
		receipt.HarnessKind == "" || receipt.HarnessVersion == "" || receipt.AdapterVersion == "" ||
		receipt.WorkspaceFingerprint == "" {
		return invalidResponse(operation, "session receipt is missing immutable identity fields")
	}
	for field, value := range map[string]string{
		"session.goal_id":                receipt.GoalID,
		"session.task_id":                receipt.TaskID,
		"session.machine_id":             receipt.MachineID,
		"session.repository_resource_id": receipt.RepositoryResourceID,
		"session.local_handle_id":        receipt.LocalHandleID,
	} {
		if err := validateGoalUUID(value, field); err != nil {
			return invalidResponse(operation, err.Error())
		}
	}
	if err := validateGoalUUID(receipt.RuntimeID, "session.runtime_id"); err != nil || receipt.RuntimeID != fence.RuntimeID {
		return invalidResponse(operation, "session runtime_id does not match the fence")
	}
	if err := validateGoalUUID(receipt.ActiveRunID, "session.active_run_id"); err != nil || receipt.ActiveRunID != runID {
		return invalidResponse(operation, "session active_run_id does not match the run")
	}
	if err := validateGoalUUID(receipt.BindingID, "session.binding_id"); err != nil {
		return invalidResponse(operation, err.Error())
	}
	if err := validateGoalUUID(receipt.SessionID, "session.session_id"); err != nil {
		return invalidResponse(operation, err.Error())
	}
	if receipt.SessionID != receipt.ID {
		return invalidResponse(operation, "session session_id does not match id")
	}
	if receipt.LockVersion < 0 {
		return invalidResponse(operation, "session lock_version is invalid")
	}
	for field, value := range map[string]string{
		"session.inserted_at": receipt.InsertedAt,
		"session.updated_at":  receipt.UpdatedAt,
	} {
		if value != "" {
			if err := validateGoalUTCTimestamp(value, field); err != nil {
				return invalidResponse(operation, err.Error())
			}
		}
	}
	return nil
}

func validateGoalSessionStoppedReceipt(runID string, request GoalSessionStoppedRequest, receipt GoalSessionStoppedReceipt) error {
	if err := validateGoalSessionStopped(runID, request); err != nil {
		return invalidResponse("session stopped", err.Error())
	}
	for field, value := range map[string]string{
		"session_stopped.receipt_id":      receipt.ReceiptID,
		"session_stopped.run_id":          receipt.RunID,
		"session_stopped.session_id":      receipt.SessionID,
		"session_stopped.local_handle_id": receipt.LocalHandleID,
		"session_stopped.binding_id":      receipt.BindingID,
	} {
		if err := validateGoalUUID(value, field); err != nil {
			return invalidResponse("session stopped", err.Error())
		}
	}
	if receipt.RunID != runID || receipt.SessionID != request.SessionID || receipt.LocalHandleID != request.LocalHandleID || receipt.BindingID != request.BindingID {
		return invalidResponse("session stopped", "receipt identity does not match the request")
	}
	if receipt.State != "available" || receipt.ActiveRunID != nil || receipt.LockVersion <= 0 {
		return invalidResponse("session stopped", "receipt must release the session to available")
	}
	return nil
}

func validateGoalEvidenceReceipt(runID string, evidence protocol.Evidence, receipt GoalEvidenceReceipt) error {
	if err := validateGoalUUID(receipt.ID, "evidence.id"); err != nil || receipt.ID != evidence.EvidenceID || receipt.RunID != runID {
		return invalidResponse("evidence", "id and run_id must match the request and path run ID")
	}
	if err := validateGoalUUID(receipt.RunID, "evidence.run_id"); err != nil || receipt.RunID != evidence.RunID {
		return invalidResponse("evidence", "run_id must match the request and path run ID")
	}
	if receipt.EvidenceKey != evidence.EvidenceKey {
		return invalidResponse("evidence", "evidence_key does not match the request")
	}
	if err := validateGoalShortIdentifier(receipt.EvidenceKey, "evidence.evidence_key"); err != nil {
		return invalidResponse("evidence", err.Error())
	}
	if receipt.Kind != string(evidence.Kind) {
		return invalidResponse("evidence", "kind does not match the request")
	}
	if receipt.Verdict != string(evidence.Verdict) {
		return invalidResponse("evidence", "verdict does not match the request")
	}
	if receipt.SubjectHash != evidence.SubjectHash {
		return invalidResponse("evidence", "subject_hash does not match the request")
	}
	if !validGoalDigest(receipt.SubjectHash) {
		return invalidResponse("evidence", "subject_hash is invalid")
	}
	if receipt.ObservedAt != "" {
		if err := validateGoalUTCTimestamp(receipt.ObservedAt, "evidence.observed_at"); err != nil {
			return invalidResponse("evidence", err.Error())
		}
	}
	if receipt.Disposition != "" {
		return invalidResponse("evidence", "disposition is only valid in a batch receipt")
	}
	return nil
}

func validateGoalEvidenceBatchReceipt(statusCode int, runID string, evidence []protocol.Evidence, receipt GoalEvidenceBatchReceipt) error {
	if err := validateGoalUUID(receipt.RunID, "evidence_batch.run_id"); err != nil {
		return invalidResponse("evidence batch", err.Error())
	}
	if receipt.RunID != runID {
		return invalidResponse("evidence batch", "run_id does not match the path run ID")
	}
	if len(receipt.Receipts) != len(evidence) {
		return invalidResponse("evidence batch", "receipts must match the request item count")
	}
	created := false
	for index, item := range receipt.Receipts {
		switch item.Disposition {
		case "created":
			created = true
		case "replayed":
		default:
			return invalidResponse("evidence batch", fmt.Sprintf("receipt %d disposition is not recognized", index))
		}
		if item.ObservedAt == "" {
			return invalidResponse("evidence batch", fmt.Sprintf("receipt %d observed_at is required", index))
		}
		if err := validateGoalEvidenceReceipt(runID, evidence[index], GoalEvidenceReceipt{
			ID:          item.ID,
			RunID:       item.RunID,
			EvidenceKey: item.EvidenceKey,
			Kind:        item.Kind,
			SubjectHash: item.SubjectHash,
			Verdict:     item.Verdict,
			ObservedAt:  item.ObservedAt,
		}); err != nil {
			return invalidResponse("evidence batch", fmt.Sprintf("receipt %d: %v", index, err))
		}
	}
	expectedStatus := http.StatusOK
	if created {
		expectedStatus = http.StatusCreated
	}
	if statusCode != expectedStatus {
		return invalidResponse("evidence batch", fmt.Sprintf("HTTP %d does not match receipt dispositions; expected HTTP %d", statusCode, expectedStatus))
	}
	return nil
}

func validateGoalUsageReceipt(runID string, usage protocol.Usage, receipt GoalUsageReceipt) error {
	if err := validateGoalUUID(receipt.ID, "usage.id"); err != nil || receipt.ID != usage.UsageID || receipt.RunID != runID {
		return invalidResponse("usage", "id and run_id must match the request and path run ID")
	}
	if err := validateGoalUUID(receipt.RunID, "usage.run_id"); err != nil || receipt.RunID != usage.RunID {
		return invalidResponse("usage", "run_id must match the request and path run ID")
	}
	if receipt.UsageKey != usage.UsageKey {
		return invalidResponse("usage", "usage_key does not match the request")
	}
	if err := validateGoalShortIdentifier(receipt.UsageKey, "usage.usage_key"); err != nil {
		return invalidResponse("usage", err.Error())
	}
	if receipt.CostBasis != string(usage.CostBasis) {
		return invalidResponse("usage", "cost_basis does not match the request")
	}
	if !equalGoalOptionalString(receipt.CostMicrousd, usage.CostMicrousd) {
		return invalidResponse("usage", "cost_microusd does not match the request")
	}
	switch receipt.CostBasis {
	case "reported", "estimated":
		if receipt.CostMicrousd == nil {
			return invalidResponse("usage", "reported or estimated cost requires cost_microusd")
		}
	case "unknown":
	default:
		return invalidResponse("usage", "cost_basis is not recognized")
	}
	if receipt.CostMicrousd != nil {
		if err := protocol.ValidateMicroUSD(*receipt.CostMicrousd); err != nil {
			return invalidResponse("usage", err.Error())
		}
	}
	return nil
}

func equalGoalOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (receipt *GoalSessionStoppedReceipt) UnmarshalJSON(data []byte) error {
	var wire struct {
		ReceiptID     string          `json:"receipt_id"`
		RunID         string          `json:"run_id"`
		SessionID     string          `json:"session_id"`
		LocalHandleID string          `json:"local_handle_id"`
		BindingID     string          `json:"binding_id"`
		State         string          `json:"state"`
		ActiveRunID   json.RawMessage `json:"active_run_id"`
		LockVersion   int64           `json:"lock_version"`
	}
	if err := decodeStrictObjectJSON(data, &wire,
		"receipt_id", "run_id", "session_id", "local_handle_id", "binding_id", "state", "active_run_id", "lock_version"); err != nil {
		return err
	}
	if !bytes.Equal(bytes.TrimSpace(wire.ActiveRunID), []byte("null")) {
		return errors.New("session_stopped.active_run_id must be explicitly null")
	}
	if wire.LockVersion <= 0 {
		return errors.New("session_stopped.lock_version must be positive")
	}
	*receipt = GoalSessionStoppedReceipt{
		ReceiptID:     wire.ReceiptID,
		RunID:         wire.RunID,
		SessionID:     wire.SessionID,
		LocalHandleID: wire.LocalHandleID,
		BindingID:     wire.BindingID,
		State:         wire.State,
		ActiveRunID:   nil,
		LockVersion:   wire.LockVersion,
	}
	return nil
}

func validGoalDigest(value string) bool {
	if strings.HasPrefix(value, "sha256:") {
		return len(value) == len("sha256:")+64 && strings.Trim(value[len("sha256:"):], "0123456789abcdef") == ""
	}
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

func validateGoalUUID(value, field string) error {
	return protocol.ValidateUUID(value, field, protocol.GoalMachineUUIDPolicy)
}

func validateGoalSafePositiveInteger(value int64, field string) error {
	if value <= 0 || value > protocol.MaxJSONSafeInteger {
		return fmt.Errorf("%s must be a positive JSON-safe integer", field)
	}
	return nil
}

func validateGoalSafeNonNegativeInteger(value int64, field string) error {
	if value < 0 || value > protocol.MaxJSONSafeInteger {
		return fmt.Errorf("%s must be a non-negative JSON-safe integer", field)
	}
	return nil
}

func validateGoalShortIdentifier(value, field string) error {
	return protocol.ValidateShortIdentifier(value, field)
}

func validateGoalLongText(value, field string) error {
	return protocol.ValidateLongText(value, field)
}

func validateGoalUTCTimestamp(value, field string) error {
	return protocol.ValidateUTCTimestamp(value, field)
}

func validateGoalSHA256(value, field string) error {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") ||
		strings.Trim(value[len("sha256:"):], "0123456789abcdef") != "" {
		return fmt.Errorf("%s must be sha256:<64 lowercase hex characters>", field)
	}
	return nil
}

func validateGoalCommitPath(value, field string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s is not a normalized relative commit path", field)
	}
	length := utf8.RuneCountInString(value)
	if length < 1 || length > 1024 || value[0] == '/' || strings.ContainsRune(value, '\x00') ||
		strings.ContainsRune(value, '\\') || strings.Contains(value, "//") {
		return fmt.Errorf("%s is not a normalized relative commit path", field)
	}
	for _, part := range strings.Split(value, "/") {
		if part == ".." {
			return fmt.Errorf("%s must not traverse parent directories", field)
		}
	}
	return nil
}

func validateGoalUniqueShortIdentifiers(values []string, field string) error {
	seen := make(map[string]struct{}, len(values))
	for index, value := range values {
		if err := validateGoalShortIdentifier(value, fmt.Sprintf("%s[%d]", field, index)); err != nil {
			return err
		}
		if _, exists := seen[value]; exists {
			return fmt.Errorf("%s must not contain duplicates", field)
		}
		seen[value] = struct{}{}
	}
	return nil
}
