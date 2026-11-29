package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"

	contractdto "github.com/wxxb789/symmetry/daemon/internal/contracts"
)

// TaskResultKind is the semantic result vocabulary emitted by a native turn.
type TaskResultKind string

const (
	TaskResultProgress            TaskResultKind = "progress"
	TaskResultCandidateCompletion TaskResultKind = "candidate_completion"
	TaskResultBlocked             TaskResultKind = "blocked"
	TaskResultRepairRequired      TaskResultKind = "repair_required"
	TaskResultReplanRequired      TaskResultKind = "replan_required"
	TaskResultFailed              TaskResultKind = "failed"
	TaskResultPlanProposed        TaskResultKind = "plan_proposed"
)

// BlockerKind identifies why a task cannot continue without another action.
type BlockerKind string

const (
	BlockerDecision    BlockerKind = "decision"
	BlockerExternal    BlockerKind = "external"
	BlockerDependency  BlockerKind = "dependency"
	BlockerEnvironment BlockerKind = "environment"
)

// Blocker is a typed, non-executable explanation for a blocked result.
type Blocker struct {
	Kind        BlockerKind `json:"kind"`
	DecisionID  string      `json:"decision_id,omitempty"`
	ResourceID  string      `json:"resource_id,omitempty"`
	ExternalRef string      `json:"external_ref,omitempty"`
	NextCheckAt string      `json:"next_check_at,omitempty"`
	WorkItemIDs []string    `json:"work_item_ids,omitempty"`
	Code        string      `json:"code,omitempty"`
	Detail      string      `json:"detail,omitempty"`
}

func (blocker Blocker) Validate() error {
	switch blocker.Kind {
	case BlockerDecision:
		if err := validateUUID(blocker.DecisionID, "blocker.decision_id"); err != nil {
			return err
		}
		if blocker.ResourceID != "" || blocker.ExternalRef != "" || blocker.NextCheckAt != "" ||
			len(blocker.WorkItemIDs) != 0 || blocker.Code != "" || blocker.Detail != "" {
			return fmt.Errorf("decision blocker contains fields for another kind")
		}
	case BlockerExternal:
		if err := validateUUID(blocker.ResourceID, "blocker.resource_id"); err != nil {
			return err
		}
		if err := validateLongText(blocker.ExternalRef, "blocker.external_ref"); err != nil {
			return err
		}
		if err := validateUTCTimestamp(blocker.NextCheckAt, "blocker.next_check_at"); err != nil {
			return err
		}
		if blocker.DecisionID != "" || len(blocker.WorkItemIDs) != 0 || blocker.Code != "" || blocker.Detail != "" {
			return fmt.Errorf("external blocker contains fields for another kind")
		}
	case BlockerDependency:
		if len(blocker.WorkItemIDs) == 0 {
			return fmt.Errorf("blocker.work_item_ids must not be empty")
		}
		if err := validateUniqueUUIDs(blocker.WorkItemIDs, "blocker.work_item_ids"); err != nil {
			return err
		}
		if blocker.DecisionID != "" || blocker.ResourceID != "" || blocker.ExternalRef != "" ||
			blocker.NextCheckAt != "" || blocker.Code != "" || blocker.Detail != "" {
			return fmt.Errorf("dependency blocker contains fields for another kind")
		}
	case BlockerEnvironment:
		if err := validateShortIdentifier(blocker.Code, "blocker.code"); err != nil {
			return err
		}
		if err := validateLongText(blocker.Detail, "blocker.detail"); err != nil {
			return err
		}
		if blocker.DecisionID != "" || blocker.ResourceID != "" || blocker.ExternalRef != "" ||
			blocker.NextCheckAt != "" || len(blocker.WorkItemIDs) != 0 {
			return fmt.Errorf("environment blocker contains fields for another kind")
		}
	default:
		return fmt.Errorf("blocker.kind %q is invalid", blocker.Kind)
	}
	return nil
}

func (blocker *Blocker) UnmarshalJSON(data []byte) error {
	var decoded blockerWire
	if err := decodeStrictObject(data, &decoded, "kind"); err != nil {
		return err
	}
	value := Blocker(decoded)
	if err := value.Validate(); err != nil {
		return err
	}
	*blocker = value
	return nil
}

type blockerWire Blocker

// NextActionKind identifies a proposed follow-up. It is data only and never a
// shell command or an authorization to perform the action.
type NextActionKind string

const (
	NextActionValidate NextActionKind = "validate"
	NextActionRepair   NextActionKind = "repair"
	NextActionObserve  NextActionKind = "observe"
	NextActionReplan   NextActionKind = "replan"
	NextActionWait     NextActionKind = "wait"
)

// NextAction is a typed proposal attached to a TaskResult.
type NextAction struct {
	Kind            NextActionKind `json:"kind"`
	ProducingTaskID string         `json:"producing_task_id,omitempty"`
	WorkItemID      string         `json:"work_item_id,omitempty"`
	Reason          string         `json:"reason,omitempty"`
	ResourceID      string         `json:"resource_id,omitempty"`
	ExternalRef     string         `json:"external_ref,omitempty"`
	Blocker         *Blocker       `json:"blocker,omitempty"`
}

func (action NextAction) Validate() error {
	switch action.Kind {
	case NextActionValidate:
		if err := validateUUID(action.ProducingTaskID, "proposed_next_action.producing_task_id"); err != nil {
			return err
		}
		if action.WorkItemID != "" || action.Reason != "" || action.ResourceID != "" || action.ExternalRef != "" || action.Blocker != nil {
			return fmt.Errorf("validate next action contains fields for another kind")
		}
	case NextActionRepair:
		if err := validateUUID(action.WorkItemID, "proposed_next_action.work_item_id"); err != nil {
			return err
		}
		if err := validateLongText(action.Reason, "proposed_next_action.reason"); err != nil {
			return err
		}
		if action.ProducingTaskID != "" || action.ResourceID != "" || action.ExternalRef != "" || action.Blocker != nil {
			return fmt.Errorf("repair next action contains fields for another kind")
		}
	case NextActionObserve:
		if err := validateUUID(action.ResourceID, "proposed_next_action.resource_id"); err != nil {
			return err
		}
		if err := validateLongText(action.ExternalRef, "proposed_next_action.external_ref"); err != nil {
			return err
		}
		if action.ProducingTaskID != "" || action.WorkItemID != "" || action.Reason != "" || action.Blocker != nil {
			return fmt.Errorf("observe next action contains fields for another kind")
		}
	case NextActionReplan:
		if err := validateLongText(action.Reason, "proposed_next_action.reason"); err != nil {
			return err
		}
		if action.ProducingTaskID != "" || action.WorkItemID != "" || action.ResourceID != "" || action.ExternalRef != "" || action.Blocker != nil {
			return fmt.Errorf("replan next action contains fields for another kind")
		}
	case NextActionWait:
		if action.Blocker == nil {
			return fmt.Errorf("proposed_next_action.blocker is required")
		}
		if err := action.Blocker.Validate(); err != nil {
			return fmt.Errorf("proposed_next_action.blocker: %w", err)
		}
		if action.ProducingTaskID != "" || action.WorkItemID != "" || action.Reason != "" || action.ResourceID != "" || action.ExternalRef != "" {
			return fmt.Errorf("wait next action contains fields for another kind")
		}
	default:
		return fmt.Errorf("proposed_next_action.kind %q is invalid", action.Kind)
	}
	return nil
}

func (action *NextAction) UnmarshalJSON(data []byte) error {
	var decoded nextActionWire
	if err := decodeStrictObject(data, &decoded, "kind"); err != nil {
		return err
	}
	value := NextAction(decoded)
	if err := value.Validate(); err != nil {
		return err
	}
	*action = value
	return nil
}

type nextActionWire NextAction

// TaskResultReason identifies a normalized failure or stopping reason.
type TaskResultReason string

const (
	TaskResultReasonAuth               TaskResultReason = "auth"
	TaskResultReasonQuota              TaskResultReason = "quota"
	TaskResultReasonRateLimit          TaskResultReason = "rate_limit"
	TaskResultReasonNetwork            TaskResultReason = "network"
	TaskResultReasonUnsupportedVersion TaskResultReason = "unsupported_version"
	TaskResultReasonResumeRejected     TaskResultReason = "resume_rejected"
	TaskResultReasonHandoffUnsupported TaskResultReason = "handoff_unsupported"
	TaskResultReasonContextOverflow    TaskResultReason = "context_overflow"
	TaskResultReasonMissingResult      TaskResultReason = "missing_result"
	TaskResultReasonProcessFailure     TaskResultReason = "process_failure"
	TaskResultReasonCancelled          TaskResultReason = "cancelled"
	TaskResultReasonUnknownOutcome     TaskResultReason = "unknown_outcome"
	TaskResultReasonNoVerifiedProgress TaskResultReason = "no_verified_progress"
	TaskResultReasonValidationFailed   TaskResultReason = "validation_failed"
)

// DiagnosticSeverity controls the presentation of an optional normalized
// diagnostic without changing task semantics.
type DiagnosticSeverity string

const (
	DiagnosticInfo    DiagnosticSeverity = "info"
	DiagnosticWarning DiagnosticSeverity = "warning"
	DiagnosticError   DiagnosticSeverity = "error"
)

// Diagnostic is bounded non-authoritative context attached to a result.
type Diagnostic struct {
	Code     string              `json:"code"`
	Message  string              `json:"message"`
	Severity *DiagnosticSeverity `json:"severity,omitempty"`
	present  map[string]json.RawMessage
}

func (diagnostic Diagnostic) Validate() error {
	if err := validateShortIdentifier(diagnostic.Code, "diagnostic.code"); err != nil {
		return err
	}
	if err := validateLongText(diagnostic.Message, "diagnostic.message"); err != nil {
		return err
	}
	if diagnostic.Severity != nil {
		switch *diagnostic.Severity {
		case DiagnosticInfo, DiagnosticWarning, DiagnosticError:
		default:
			return fmt.Errorf("diagnostic.severity %q is invalid", *diagnostic.Severity)
		}
	}
	if value, present := diagnostic.present["severity"]; present && string(bytes.TrimSpace(value)) == "null" {
		return fmt.Errorf("diagnostic.severity must be an enum when present")
	}
	return nil
}

func (diagnostic *Diagnostic) UnmarshalJSON(data []byte) error {
	var decoded diagnosticWire
	if err := decodeStrictObject(data, &decoded, "code", "message"); err != nil {
		return err
	}
	value := Diagnostic(decoded)
	fields, err := objectFields(data)
	if err != nil {
		return err
	}
	value.present = fields
	if err := value.Validate(); err != nil {
		return err
	}
	*diagnostic = value
	return nil
}

type diagnosticWire Diagnostic

// TaskResult is the normalized semantic outcome of one bounded native turn.
// Every result names its complete subject. A candidate_completion therefore
// carries the candidate artifact, while acceptance remains a control-plane
// decision rather than a producer action.
type TaskResult struct {
	SchemaVersion      string         `json:"schema_version"`
	ResultID           string         `json:"result_id"`
	Kind               TaskResultKind `json:"kind"`
	Summary            string         `json:"summary"`
	Subject            Subject        `json:"subject"`
	SubjectHash        string         `json:"subject_hash"`
	EvidenceRefs       []string       `json:"evidence_refs"`
	Blocker            *Blocker       `json:"blocker"`
	ProposedNextAction *NextAction    `json:"proposed_next_action"`
	// Proposal is present only for plan_proposed. Keeping the raw, schema-valid
	// JSON here avoids creating a second Go model for the shared PlanProposal
	// contract while preserving the exact wire payload for control-plane use.
	Proposal    *json.RawMessage  `json:"proposal"`
	Reason      *TaskResultReason `json:"reason"`
	Diagnostics []Diagnostic      `json:"diagnostics"`
}

func (result TaskResult) Validate() error {
	if result.SchemaVersion != TaskResultSchemaVersion {
		return fmt.Errorf("schema_version must be %q", TaskResultSchemaVersion)
	}
	if err := validateUUID(result.ResultID, "result_id"); err != nil {
		return err
	}
	switch result.Kind {
	case TaskResultProgress, TaskResultCandidateCompletion, TaskResultBlocked,
		TaskResultRepairRequired, TaskResultReplanRequired, TaskResultFailed,
		TaskResultPlanProposed:
	default:
		return fmt.Errorf("kind %q is invalid", result.Kind)
	}
	if err := validateLongText(result.Summary, "summary"); err != nil {
		return err
	}
	if err := result.Subject.Validate(); err != nil {
		return fmt.Errorf("subject: %w", err)
	}
	if err := validateSHA256(result.SubjectHash, "subject_hash"); err != nil {
		return err
	}
	computedSubjectHash, err := result.Subject.Hash()
	if err != nil {
		return fmt.Errorf("hash task result subject: %w", err)
	}
	if result.SubjectHash != computedSubjectHash {
		return fmt.Errorf("subject_hash does not match canonical subject")
	}
	if result.EvidenceRefs == nil {
		return fmt.Errorf("evidence_refs is required")
	}
	if result.Diagnostics == nil {
		return fmt.Errorf("diagnostics is required")
	}
	switch result.Kind {
	case TaskResultPlanProposed:
		if result.Proposal == nil {
			return fmt.Errorf("proposal is required when kind is %q", result.Kind)
		}
		if err := ValidatePlanProposal(*result.Proposal); err != nil {
			return fmt.Errorf("proposal: %w", err)
		}
	default:
		if result.Proposal != nil {
			return fmt.Errorf("proposal is only valid when kind is %q", TaskResultPlanProposed)
		}
	}
	if err := validateUniqueUUIDs(result.EvidenceRefs, "evidence_refs"); err != nil {
		return err
	}
	if len(result.EvidenceRefs) > 1024 {
		return fmt.Errorf("evidence_refs must contain at most 1024 items")
	}
	if result.Reason != nil {
		switch *result.Reason {
		case TaskResultReasonAuth, TaskResultReasonQuota, TaskResultReasonRateLimit,
			TaskResultReasonNetwork, TaskResultReasonUnsupportedVersion,
			TaskResultReasonResumeRejected, TaskResultReasonHandoffUnsupported,
			TaskResultReasonContextOverflow,
			TaskResultReasonMissingResult, TaskResultReasonProcessFailure,
			TaskResultReasonCancelled, TaskResultReasonUnknownOutcome,
			TaskResultReasonNoVerifiedProgress, TaskResultReasonValidationFailed:
		default:
			return fmt.Errorf("reason %q is invalid", *result.Reason)
		}
	}
	if result.Kind == TaskResultBlocked && result.Blocker == nil {
		return fmt.Errorf("blocker is required when kind is %q", TaskResultBlocked)
	}
	if result.Kind != TaskResultBlocked && result.Blocker != nil {
		return fmt.Errorf("blocker is only valid when kind is %q", TaskResultBlocked)
	}
	if result.Kind == TaskResultFailed {
		if result.Reason == nil {
			return fmt.Errorf("reason is required when kind is %q", TaskResultFailed)
		}
		if !isTerminalTaskResultFailureReason(*result.Reason) {
			return fmt.Errorf("reason %q is not valid when kind is %q", *result.Reason, TaskResultFailed)
		}
	} else if result.Reason != nil {
		return fmt.Errorf("reason is only valid when kind is %q", TaskResultFailed)
	}
	if len(result.Diagnostics) > 128 {
		return fmt.Errorf("diagnostics must contain at most 128 items")
	}
	for index := range result.Diagnostics {
		if err := result.Diagnostics[index].Validate(); err != nil {
			return fmt.Errorf("diagnostics[%d]: %w", index, err)
		}
	}
	if result.Blocker != nil {
		if err := result.Blocker.Validate(); err != nil {
			return fmt.Errorf("blocker: %w", err)
		}
	}
	if result.ProposedNextAction != nil {
		if err := result.ProposedNextAction.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// ValidateTaskResultForAdmission enforces the cross-envelope result
// vocabulary. A planning admission has one legal semantic result, while a
// non-planning admission must never smuggle a plan proposal through the
// ordinary task-result path.
func ValidateTaskResultForAdmission(admission Admission, result TaskResult) error {
	if admission.Purpose == AdmissionPurposePlan {
		if result.Kind != TaskResultPlanProposed {
			return fmt.Errorf("purpose %q requires result kind %q, got %q", admission.Purpose, TaskResultPlanProposed, result.Kind)
		}
		return nil
	}
	if result.Kind == TaskResultPlanProposed {
		return fmt.Errorf("result kind %q is only valid for purpose %q admissions", result.Kind, AdmissionPurposePlan)
	}
	return nil
}

func isTerminalTaskResultFailureReason(reason TaskResultReason) bool {
	switch reason {
	case TaskResultReasonAuth, TaskResultReasonQuota, TaskResultReasonRateLimit,
		TaskResultReasonNetwork, TaskResultReasonUnsupportedVersion,
		TaskResultReasonResumeRejected, TaskResultReasonHandoffUnsupported,
		TaskResultReasonContextOverflow,
		TaskResultReasonMissingResult, TaskResultReasonProcessFailure,
		TaskResultReasonCancelled, TaskResultReasonUnknownOutcome:
		return true
	default:
		return false
	}
}

func (result *TaskResult) UnmarshalJSON(data []byte) error {
	var decoded taskResultWire
	if err := decodeStrictObject(data, &decoded,
		"schema_version", "result_id", "kind", "summary", "subject", "subject_hash",
		"evidence_refs", "blocker", "proposed_next_action", "proposal", "reason", "diagnostics"); err != nil {
		return err
	}
	value := TaskResult(decoded)
	if err := value.Validate(); err != nil {
		return err
	}
	*result = value
	return nil
}

type taskResultWire TaskResult

// ParseTaskResult decodes and validates a normalized semantic result.
func ParseTaskResult(data []byte) (TaskResult, error) {
	var wire contractdto.SymmetryTaskResultV1
	var result TaskResult
	if err := decodeGoalEnvelope(data, contractdto.EnvelopeTaskResult, &wire, &result); err != nil {
		return TaskResult{}, err
	}
	return result, nil
}

// CostBasis identifies the provenance of a monetary usage amount.
type CostBasis string

const (
	CostReported  CostBasis = "reported"
	CostEstimated CostBasis = "estimated"
	CostUnknown   CostBasis = "unknown"
)

// Usage is normalized provider accounting. Monetary values remain decimal
// strings on the wire so they never pass through JSON floating point numbers.
type Usage struct {
	SchemaVersion     string    `json:"schema_version"`
	UsageID           string    `json:"usage_id"`
	RunID             string    `json:"run_id"`
	UsageKey          string    `json:"usage_key"`
	Provider          string    `json:"provider"`
	Model             string    `json:"model"`
	InputTokens       *int64    `json:"input_tokens"`
	OutputTokens      *int64    `json:"output_tokens"`
	CachedInputTokens *int64    `json:"cached_input_tokens"`
	CostMicrousd      *string   `json:"cost_microusd"`
	CostBasis         CostBasis `json:"cost_basis"`
	PriceVersion      *string   `json:"price_version"`
	SupersedesID      *string   `json:"supersedes_id"`
	ObservedAt        string    `json:"observed_at"`
}

func (usage Usage) Validate() error {
	if usage.SchemaVersion != UsageSchemaVersion {
		return fmt.Errorf("schema_version must be %q", UsageSchemaVersion)
	}
	if err := validateUUID(usage.UsageID, "usage_id"); err != nil {
		return err
	}
	if err := validateUUID(usage.RunID, "run_id"); err != nil {
		return err
	}
	if err := validateShortIdentifier(usage.UsageKey, "usage_key"); err != nil {
		return err
	}
	if err := validateShortIdentifier(usage.Provider, "provider"); err != nil {
		return err
	}
	if err := validateShortIdentifier(usage.Model, "model"); err != nil {
		return err
	}
	for field, value := range map[string]*int64{
		"input_tokens":        usage.InputTokens,
		"output_tokens":       usage.OutputTokens,
		"cached_input_tokens": usage.CachedInputTokens,
	} {
		if value != nil {
			if err := validateSafeNonNegativeInt(*value, field); err != nil {
				return err
			}
		}
	}
	switch usage.CostBasis {
	case CostReported, CostEstimated:
		if usage.CostMicrousd == nil {
			return fmt.Errorf("cost_microusd is required when cost_basis is %q", usage.CostBasis)
		}
		if err := ValidateMicroUSD(*usage.CostMicrousd); err != nil {
			return err
		}
	case CostUnknown:
		if usage.CostMicrousd != nil {
			return fmt.Errorf("cost_microusd must be null when cost_basis is %q", usage.CostBasis)
		}
	default:
		return fmt.Errorf("cost_basis %q is invalid", usage.CostBasis)
	}
	if usage.PriceVersion != nil {
		if err := validateShortIdentifier(*usage.PriceVersion, "price_version"); err != nil {
			return err
		}
	}
	if usage.SupersedesID != nil {
		if err := validateUUID(*usage.SupersedesID, "supersedes_id"); err != nil {
			return err
		}
	}
	return validateUTCTimestamp(usage.ObservedAt, "observed_at")
}

func (usage *Usage) UnmarshalJSON(data []byte) error {
	var decoded usageWire
	if err := decodeStrictObject(data, &decoded,
		"schema_version", "usage_id", "run_id", "usage_key", "provider", "model",
		"input_tokens", "output_tokens", "cached_input_tokens", "cost_microusd",
		"cost_basis", "price_version", "supersedes_id", "observed_at"); err != nil {
		return err
	}
	value := Usage(decoded)
	if err := value.Validate(); err != nil {
		return err
	}
	*usage = value
	return nil
}

type usageWire Usage
