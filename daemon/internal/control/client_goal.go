package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

// GoalSessionAttachRequest is the flat request body accepted by the fenced
// machine-only session endpoint. The run ID remains authoritative in the URL;
// it is intentionally not duplicated in this body.
type GoalSessionAttachRequest struct {
	protocol.Fence
	LocalHandleID        string  `json:"local_handle_id"`
	BindingID            *string `json:"binding_id,omitempty"`
	HarnessKind          string  `json:"harness_kind"`
	HarnessVersion       string  `json:"harness_version"`
	AdapterVersion       string  `json:"adapter_version"`
	WorkspaceFingerprint string  `json:"workspace_fingerprint"`
	Workspace            string  `json:"workspace"`
	RepositoryResourceID *string `json:"repository_resource_id,omitempty"`
}

// GoalSessionReceipt is the durable session identity returned by attach. The
// endpoint may omit optional projection fields, but never private native
// session payloads or credentials.
type GoalSessionReceipt struct {
	ID                   string `json:"id"`
	SessionID            string `json:"session_id,omitempty"`
	AttachmentReceiptID  string `json:"attachment_receipt_id,omitempty"`
	GoalID               string `json:"goal_id,omitempty"`
	TaskID               string `json:"task_id,omitempty"`
	RunID                string `json:"run_id"`
	MachineID            string `json:"machine_id,omitempty"`
	RuntimeID            string `json:"runtime_id,omitempty"`
	RepositoryResourceID string `json:"repository_resource_id,omitempty"`
	ActiveRunID          string `json:"active_run_id,omitempty"`
	HarnessKind          string `json:"harness_kind,omitempty"`
	HarnessVersion       string `json:"harness_version,omitempty"`
	AdapterVersion       string `json:"adapter_version,omitempty"`
	LocalHandleID        string `json:"local_handle_id,omitempty"`
	BindingID            string `json:"binding_id,omitempty"`
	WorkspaceFingerprint string `json:"workspace_fingerprint,omitempty"`
	Workspace            string `json:"workspace,omitempty"`
	State                string `json:"state,omitempty"`
	LockVersion          int64  `json:"lock_version,omitempty"`
	InsertedAt           string `json:"inserted_at,omitempty"`
	UpdatedAt            string `json:"updated_at,omitempty"`
}

// GoalSessionStoppedRequest is the exact durable proof that one native
// attachment stopped. The run ID is authoritative in the endpoint path.
type GoalSessionStoppedRequest struct {
	protocol.Fence
	SessionID     string `json:"session_id"`
	LocalHandleID string `json:"local_handle_id"`
	BindingID     string `json:"binding_id"`
}

// GoalSessionStoppedReceipt is the immutable control-plane receipt for a
// released retained session. It never includes native private identity.
type GoalSessionStoppedReceipt struct {
	ReceiptID     string  `json:"receipt_id"`
	RunID         string  `json:"run_id"`
	SessionID     string  `json:"session_id"`
	LocalHandleID string  `json:"local_handle_id"`
	BindingID     string  `json:"binding_id"`
	State         string  `json:"state"`
	ActiveRunID   *string `json:"active_run_id"`
	LockVersion   int64   `json:"lock_version"`
}

// GoalEvidenceReceipt is the compact receipt returned after an evidence item
// is durably inserted or replayed. ObservedAt is supplied by the server and is
// retained for both the legacy single-item and batch response shapes.
type GoalEvidenceReceipt struct {
	ID          string `json:"id"`
	RunID       string `json:"run_id"`
	EvidenceKey string `json:"evidence_key"`
	Kind        string `json:"kind"`
	SubjectHash string `json:"subject_hash"`
	Verdict     string `json:"verdict"`
	ObservedAt  string `json:"observed_at,omitempty"`
	Disposition string `json:"disposition,omitempty"`
}

// GoalEvidenceBatch is the schema-described batch document; the fence is
// carried beside it on the wire.
type GoalEvidenceBatch struct {
	SchemaVersion string              `json:"schema_version"`
	RunID         string              `json:"run_id"`
	Items         []protocol.Evidence `json:"items"`
}

// GoalEvidenceBatchReceipt is the durable response for a batch append. The
// receipt order is the request order and is validated before it is returned.
type GoalEvidenceBatchReceipt struct {
	RunID    string                `json:"run_id"`
	Receipts []GoalEvidenceReceipt `json:"receipts"`
}

// GoalUsageReceipt is the compact receipt returned after usage accounting is
// durably inserted or replayed. cost_microusd follows the wire decimal-string
// convention and may be null when cost_basis is unknown.
type GoalUsageReceipt struct {
	ID           string  `json:"id"`
	RunID        string  `json:"run_id"`
	UsageKey     string  `json:"usage_key"`
	CostMicrousd *string `json:"cost_microusd"`
	CostBasis    string  `json:"cost_basis"`
}

// UnmarshalJSON accepts only the documented decimal-string form or null.
// Unknown fields remain rejected.
func (receipt *GoalUsageReceipt) UnmarshalJSON(data []byte) error {
	var wire struct {
		ID           string          `json:"id"`
		RunID        string          `json:"run_id"`
		UsageKey     string          `json:"usage_key"`
		CostMicrousd json.RawMessage `json:"cost_microusd"`
		CostBasis    string          `json:"cost_basis"`
	}
	if err := decodeStrictObjectJSON(data, &wire, "id", "run_id", "usage_key", "cost_microusd", "cost_basis"); err != nil {
		return err
	}
	var cost *string
	trimmed := bytes.TrimSpace(wire.CostMicrousd)
	if !bytes.Equal(trimmed, []byte("null")) {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return errors.New("cost_microusd must be a decimal string or null")
		}
		if err := protocol.ValidateMicroUSD(text); err != nil {
			return err
		}
		cost = &text
	}
	*receipt = GoalUsageReceipt{ID: wire.ID, RunID: wire.RunID, UsageKey: wire.UsageKey, CostMicrousd: cost, CostBasis: wire.CostBasis}
	return nil
}

// ApprovedGoal is the authority-bearing portion of a canonical context
// snapshot. It contains policy data, but no executable command or credential.
type ApprovedGoal struct {
	GoalID          string          `json:"goal_id"`
	Revision        int64           `json:"revision"`
	Objective       string          `json:"objective"`
	AuthorityPolicy AuthorityPolicy `json:"authority_policy"`
}

// AuthorityPolicy describes the operator boundaries carried by an approved
// goal. It is descriptive context; it never grants authority to the daemon.
type AuthorityPolicy struct {
	OperatorRequiredForScopeChange bool     `json:"operator_required_for_scope_change"`
	OperatorRequiredForCompletion  bool     `json:"operator_required_for_completion"`
	PublicationAllowed             bool     `json:"publication_allowed"`
	AllowedActions                 []string `json:"allowed_actions"`
}

// AcceptancePredicate is one typed acceptance condition in a work contract.
// The populated identity fields depend on Kind.
type AcceptancePredicate struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	ValidatorProfile string `json:"validator_profile,omitempty"`
	ResourceID       string `json:"resource_id,omitempty"`
	Path             string `json:"path,omitempty"`
	ReviewerProfile  string `json:"reviewer_profile,omitempty"`
	present          map[string]struct{}
}

// AcceptanceContract is the versioned predicate contract embedded in a work
// contract.
type AcceptanceContract struct {
	SchemaVersion string                `json:"schema_version"`
	Description   string                `json:"description"`
	Predicates    []AcceptancePredicate `json:"predicates"`
}

// WorkContract identifies the bounded work and its acceptance rules.
type WorkContract struct {
	Title              string                         `json:"title"`
	Description        string                         `json:"description"`
	Purpose            string                         `json:"purpose"`
	ChangeTarget       *protocol.ProviderChangeTarget `json:"change_target"`
	Acceptance         AcceptanceContract             `json:"acceptance"`
	ValidationBindings []ValidationBinding            `json:"validation_bindings"`
}

// ValidationBinding freezes one server-resolved validation profile and the
// runtimes authorized to produce its evidence for this context snapshot.
type ValidationBinding struct {
	ProfileName       string   `json:"profile_name"`
	Kind              string   `json:"kind"`
	ProfileDigest     string   `json:"profile_digest"`
	AllowedRuntimeIDs []string `json:"allowed_runtime_ids"`
}

// ContextContent is the safe, typed content carried by a context source.
type ContextContent struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// ContextSource identifies one bounded source included in a snapshot.
type ContextSource struct {
	ResourceID     string         `json:"resource_id"`
	SourceKind     string         `json:"source_kind"`
	SourceRevision string         `json:"source_revision"`
	ContentHash    string         `json:"content_hash"`
	ObservedAt     string         `json:"observed_at"`
	Trust          string         `json:"trust"`
	Required       bool           `json:"required"`
	Content        ContextContent `json:"content"`
	Stale          *bool          `json:"stale,omitempty"`
	present        map[string]struct{}
}

// DecisionReference is a compact reference to a durable decision.
type DecisionReference struct {
	DecisionID string `json:"decision_id"`
	ActionHash string `json:"action_hash"`
	State      string `json:"state"`
}

// EvidenceReference is a compact reference to validated evidence.
type EvidenceReference struct {
	EvidenceID  string `json:"evidence_id"`
	PredicateID string `json:"predicate_id"`
	SubjectHash string `json:"subject_hash"`
	Verdict     string `json:"verdict"`
}

// FailedAttempt records a prior execution attempt without exposing native
// transcripts or local session identifiers.
type FailedAttempt struct {
	TaskID     string  `json:"task_id"`
	RunID      *string `json:"run_id"`
	Reason     string  `json:"reason"`
	ObservedAt string  `json:"observed_at"`
}

// Blocker is the typed blocker used by a wait next action.
type Blocker struct {
	Kind        string   `json:"kind"`
	DecisionID  string   `json:"decision_id,omitempty"`
	ResourceID  string   `json:"resource_id,omitempty"`
	ExternalRef string   `json:"external_ref,omitempty"`
	NextCheckAt string   `json:"next_check_at,omitempty"`
	WorkItemIDs []string `json:"work_item_ids,omitempty"`
	Code        string   `json:"code,omitempty"`
	Detail      string   `json:"detail,omitempty"`
	present     map[string]struct{}
}

// NextAction is a typed, non-authoritative follow-up proposal.
type NextAction struct {
	Kind            string   `json:"kind"`
	ProducingTaskID string   `json:"producing_task_id,omitempty"`
	WorkItemID      string   `json:"work_item_id,omitempty"`
	Reason          string   `json:"reason,omitempty"`
	ResourceID      string   `json:"resource_id,omitempty"`
	ExternalRef     string   `json:"external_ref,omitempty"`
	Blocker         *Blocker `json:"blocker,omitempty"`
	present         map[string]struct{}
}

// ContextSize reports the bounded size accounting for a canonical snapshot.
type ContextSize struct {
	MandatoryBytes int64  `json:"mandatory_bytes"`
	OptionalBytes  int64  `json:"optional_bytes"`
	TotalBytes     int64  `json:"total_bytes"`
	ByteBudget     int64  `json:"byte_budget"`
	TokenEstimate  *int64 `json:"token_estimate"`
}

// GoalContextSnapshot is the canonical symmetry.context_snapshot.v1 payload
// returned to the owning machine. It is deliberately modeled as typed data so
// additive or legacy DB projections cannot be mistaken for canonical context.
type GoalContextSnapshot struct {
	SchemaVersion string `json:"schema_version"`
	SnapshotID    string `json:"snapshot_id"`
	GoalID        string `json:"goal_id"`
	GoalRevision  int64  `json:"goal_revision"`
	// WorkItemID is nil only for a planning context. Keep the nullable wire
	// identity explicit instead of treating an empty string as absence.
	WorkItemID        *string             `json:"work_item_id"`
	ContentHash       string              `json:"content_hash"`
	CreatedAt         string              `json:"created_at"`
	ApprovedGoal      ApprovedGoal        `json:"approved_goal"`
	WorkContract      WorkContract        `json:"work_contract"`
	Subject           protocol.Subject    `json:"subject"`
	Sources           []ContextSource     `json:"sources"`
	CurrentDecisions  []DecisionReference `json:"current_decisions"`
	ValidatedEvidence []EvidenceReference `json:"validated_evidence"`
	FailedAttempts    []FailedAttempt     `json:"failed_attempts"`
	AdvisoryRecall    []ContextSource     `json:"advisory_recall"`
	NextAction        *NextAction         `json:"next_action"`
	Size              ContextSize         `json:"size"`
}

// GoalRunContext binds the sanitized context to the current run/session.
type GoalRunContext struct {
	GoalID     string              `json:"goal_id"`
	TaskID     string              `json:"task_id"`
	RunID      string              `json:"run_id"`
	Generation int64               `json:"generation"`
	SessionID  *string             `json:"session_id"`
	Context    GoalContextSnapshot `json:"context"`
}

// AttachHarnessSession attaches a daemon-local native session to a fenced run.
// The response is decoded with the Goal strict decoder; legacy endpoint
// decoders remain tolerant of additive fields.
func (client *Client) AttachHarnessSession(ctx context.Context, runID string, request GoalSessionAttachRequest) (GoalSessionReceipt, error) {
	if err := validateGoalSessionAttach(runID, request); err != nil {
		return GoalSessionReceipt{}, err
	}
	var wire struct {
		Session GoalSessionReceipt `json:"session"`
	}
	statusCode, err := client.requestGoalWithStatus(ctx, http.MethodPut, "v1/runs/"+runID+"/session", nil, "", request, &wire)
	if err != nil {
		return GoalSessionReceipt{}, err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return GoalSessionReceipt{}, responseErrorf("invalid attach session response: expected HTTP 200 or 201, got HTTP %d", statusCode)
	}
	if err := validateGoalSessionReceipt(runID, request, wire.Session); err != nil {
		return GoalSessionReceipt{}, err
	}
	return wire.Session, nil
}

// FetchHarnessSessionAttachment returns the immutable attach receipt for the
// current fenced run. It is used to recover an attach request whose response
// was lost after Control committed it.
func (client *Client) FetchHarnessSessionAttachment(ctx context.Context, runID string, fence protocol.Fence) (GoalSessionReceipt, error) {
	if err := validateGoalFence(runID, fence); err != nil {
		return GoalSessionReceipt{}, err
	}
	var wire struct {
		Session GoalSessionReceipt `json:"session"`
	}
	statusCode, err := client.requestGoalWithStatus(ctx, http.MethodGet, "v1/runs/"+runID+"/session", goalFenceQuery(fence), "", nil, &wire)
	if err != nil {
		return GoalSessionReceipt{}, err
	}
	if statusCode != http.StatusOK {
		return GoalSessionReceipt{}, responseErrorf("invalid fetch session attachment response: expected HTTP 200, got HTTP %d", statusCode)
	}
	if err := validateGoalSessionAttachmentReadback(runID, fence, wire.Session); err != nil {
		return GoalSessionReceipt{}, err
	}
	return wire.Session, nil
}

// MarkHarnessSessionStopped releases a retained native attachment only after
// the control plane has accepted the run's terminal transition.
func (client *Client) MarkHarnessSessionStopped(ctx context.Context, runID string, request GoalSessionStoppedRequest) (GoalSessionStoppedReceipt, error) {
	if err := validateGoalSessionStopped(runID, request); err != nil {
		return GoalSessionStoppedReceipt{}, err
	}
	var wire struct {
		SessionStopped GoalSessionStoppedReceipt `json:"session_stopped"`
	}
	statusCode, err := client.requestGoalWithStatus(ctx, http.MethodPut, "v1/runs/"+runID+"/session/stopped", nil, "", request, &wire)
	if err != nil {
		return GoalSessionStoppedReceipt{}, err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return GoalSessionStoppedReceipt{}, responseErrorf("invalid session stopped response: expected HTTP 200 or 201, got HTTP %d", statusCode)
	}
	if err := validateGoalSessionStoppedReceipt(runID, request, wire.SessionStopped); err != nil {
		return GoalSessionStoppedReceipt{}, err
	}
	return wire.SessionStopped, nil
}

// AppendEvidence submits one normalized evidence receipt under the current
// run fence. The request's run_id must match the path run ID.
func (client *Client) AppendEvidence(ctx context.Context, runID string, fence protocol.Fence, evidence protocol.Evidence) (GoalEvidenceReceipt, error) {
	if err := validateGoalEvidence(runID, fence, evidence); err != nil {
		return GoalEvidenceReceipt{}, err
	}
	body := struct {
		protocol.Fence
		protocol.Evidence
	}{Fence: fence, Evidence: evidence}
	var wire struct {
		Evidence GoalEvidenceReceipt `json:"evidence"`
	}
	statusCode, err := client.requestGoalWithStatus(ctx, http.MethodPost, "v1/runs/"+runID+"/evidence", nil, "", body, &wire)
	if err != nil {
		return GoalEvidenceReceipt{}, err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return GoalEvidenceReceipt{}, responseErrorf("invalid evidence response: expected HTTP 200 or 201, got HTTP %d", statusCode)
	}
	if err := validateGoalEvidenceReceipt(runID, evidence, wire.Evidence); err != nil {
		return GoalEvidenceReceipt{}, err
	}
	return wire.Evidence, nil
}

// AppendEvidenceBatch submits an ordered, fenced batch of normalized evidence
// items. The server commits the batch atomically and returns receipts in the
// same order as the request. This method is intentionally an additive client
// capability; callers that require it should use an optional interface.
func (client *Client) AppendEvidenceBatch(ctx context.Context, runID string, fence protocol.Fence, evidence []protocol.Evidence) (GoalEvidenceBatchReceipt, error) {
	batch := GoalEvidenceBatch{
		SchemaVersion: "symmetry.evidence_batch.v1",
		RunID:         runID,
		Items:         evidence,
	}
	if err := validateGoalEvidenceBatch(runID, fence, batch); err != nil {
		return GoalEvidenceBatchReceipt{}, err
	}

	body := struct {
		protocol.Fence
		GoalEvidenceBatch
	}{
		Fence:             fence,
		GoalEvidenceBatch: batch,
	}
	var wire contracts.SymmetryEvidenceBatchResponseV1
	statusCode, err := client.requestGoalContractWithStatus(ctx, http.MethodPost, "v1/runs/"+runID+"/evidence", nil, "", body, contracts.EnvelopeEvidenceBatchResponse, &wire)
	if err != nil {
		var apiError *APIError
		if errors.As(err, &apiError) && apiError.detailsDecodeErr != nil {
			return GoalEvidenceBatchReceipt{}, responseErrorf("decode evidence batch conflict details: %w", apiError.detailsDecodeErr)
		}
		return GoalEvidenceBatchReceipt{}, err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return GoalEvidenceBatchReceipt{}, responseErrorf("invalid evidence batch response: expected HTTP 200 or 201, got HTTP %d", statusCode)
	}
	localReceipt := goalEvidenceBatchReceiptFromContract(wire)
	if err := validateGoalEvidenceBatchReceipt(statusCode, runID, evidence, localReceipt); err != nil {
		return GoalEvidenceBatchReceipt{}, err
	}
	return localReceipt, nil
}

func goalEvidenceBatchReceiptFromContract(response contracts.SymmetryEvidenceBatchResponseV1) GoalEvidenceBatchReceipt {
	receipt := GoalEvidenceBatchReceipt{
		RunID:    response.EvidenceBatch.RunID,
		Receipts: make([]GoalEvidenceReceipt, len(response.EvidenceBatch.Receipts)),
	}
	for index, item := range response.EvidenceBatch.Receipts {
		receipt.Receipts[index] = GoalEvidenceReceipt{
			ID:          item.ID,
			RunID:       item.RunID,
			EvidenceKey: item.EvidenceKey,
			Kind:        string(item.Kind),
			SubjectHash: item.SubjectHash,
			Verdict:     string(item.Verdict),
			ObservedAt:  item.ObservedAt,
			Disposition: string(item.Disposition),
		}
	}
	return receipt
}

// RecordUsage submits normalized usage under the current run fence. Late usage
// remains accepted by the server only under its documented accounting rule.
func (client *Client) RecordUsage(ctx context.Context, runID string, fence protocol.Fence, usage protocol.Usage) (GoalUsageReceipt, error) {
	if err := validateGoalUsage(runID, fence, usage); err != nil {
		return GoalUsageReceipt{}, err
	}
	body := struct {
		protocol.Fence
		protocol.Usage
	}{Fence: fence, Usage: usage}
	var wire struct {
		Usage GoalUsageReceipt `json:"usage"`
	}
	statusCode, err := client.requestGoalWithStatus(ctx, http.MethodPost, "v1/runs/"+runID+"/usage", nil, "", body, &wire)
	if err != nil {
		return GoalUsageReceipt{}, err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return GoalUsageReceipt{}, responseErrorf("invalid usage response: expected HTTP 200 or 201, got HTTP %d", statusCode)
	}
	if err := validateGoalUsageReceipt(runID, usage, wire.Usage); err != nil {
		return GoalUsageReceipt{}, err
	}
	return wire.Usage, nil
}

// FetchRunContext returns the current sanitized context for a claimed run.
// Fence values are query parameters because the endpoint has no request body.
func (client *Client) FetchRunContext(ctx context.Context, runID string, fence protocol.Fence) (GoalRunContext, error) {
	if err := validateGoalFence(runID, fence); err != nil {
		return GoalRunContext{}, err
	}
	var response GoalRunContext
	if err := client.requestGoal(ctx, http.MethodGet, "v1/runs/"+runID+"/context", goalFenceQuery(fence), "", nil, &response); err != nil {
		return GoalRunContext{}, err
	}
	if err := validateGoalRunContext(runID, fence, response); err != nil {
		return GoalRunContext{}, err
	}
	return response, nil
}

func goalFenceQuery(fence protocol.Fence) url.Values {
	return url.Values{
		"runtime_id":    []string{fence.RuntimeID},
		"runtime_epoch": []string{strconv.FormatInt(fence.RuntimeEpoch, 10)},
		"generation":    []string{strconv.FormatInt(fence.Generation, 10)},
		"claim_id":      []string{fence.ClaimID},
		"lease_token":   []string{fence.LeaseToken},
	}
}
