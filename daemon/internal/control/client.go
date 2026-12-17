// Package control is the daemon's HTTPS client for the v2 control plane.
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

// AuthConfig is the public Entra configuration returned by Control.
type AuthConfig struct {
	SchemaVersion string   `json:"schema_version"`
	AuthorityURL  string   `json:"authority_url"`
	ClientID      string   `json:"client_id"`
	TenantID      string   `json:"tenant_id"`
	BrowserScopes []string `json:"browser_scopes"`
	EnrollScope   string   `json:"enroll_scope"`
	JWKSURL       string   `json:"jwks_url,omitempty"`
}

// EnrollAttrs is the machine identity submitted during enrollment.
type EnrollAttrs struct {
	InstanceKind       string `json:"instance_kind"`
	Hostname           string `json:"hostname"`
	OS                 string `json:"os"`
	Arch               string `json:"arch"`
	MachineFingerprint string `json:"machine_fingerprint"`
}

// EnrollResult is the durable instance credential issued by Control.
type EnrollResult struct {
	SchemaVersion  string    `json:"schema_version"`
	InstanceID     string    `json:"instance_id"`
	InstanceToken  string    `json:"instance_token"`
	TokenExpiresAt time.Time `json:"token_expires_at"`
}

// TerminalReceipt is Control's settled terminal decision.
type TerminalReceipt struct {
	RunID        string `json:"run_id"`
	TransitionID string `json:"transition_id"`
	State        string `json:"state"`
	Replayed     bool   `json:"replayed"`
	Outcome      string `json:"outcome"`
}

// ReceiptAck is Control's authoritative acknowledgement for stop-proof or external-effect receipts.
type ReceiptAck struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Replayed bool   `json:"replayed"`
	Outcome  string `json:"outcome"`
}

// SwitchCompletionAck is Control's durable switch completion decision.
type SwitchCompletionAck struct {
	SwitchID      string `json:"switch_id"`
	State         string `json:"state"`
	WakeRequestID string `json:"wake_request_id,omitempty"`
	Replayed      bool   `json:"replayed"`
}

// AdmitRequest filters optional workroom request admission.
type AdmitRequest struct {
	RequestID          string `json:"request_id,omitempty"`
	TargetAgentProfile string `json:"target_agent_profile,omitempty"`
	LaunchID           string `json:"launch_id,omitempty"`
	ReceiptID          string `json:"receipt_id,omitempty"`
}

// AdmittedRun is Control's fenced admission receipt for one queued execution_request.
type AdmittedRun struct {
	RunID              string         `json:"run_id"`
	ExecutionRequestID string         `json:"execution_request_id"`
	WorkroomID         string         `json:"workroom_id"`
	TaskID             string         `json:"task_id,omitempty"`
	WorktreeID         string         `json:"worktree_id,omitempty"`
	LocalWorktreeID    string         `json:"local_worktree_id,omitempty"`
	TargetAgentProfile string         `json:"target_agent_profile"`
	AccessMode         string         `json:"access_mode"`
	Kind               string         `json:"kind"`
	Generation         int64          `json:"generation"`
	ClaimID            string         `json:"claim_id"`
	RuntimeEpoch       int64          `json:"runtime_epoch"`
	RunToken           string         `json:"run_token"`
	LeaseExpiresAt     string         `json:"lease_expires_at"`
	SeedRoomSeq        int64          `json:"seed_room_seq"`
	SeedSHA256         string         `json:"seed_sha256,omitempty"`
	OwnerSessionID     string         `json:"owner_session_id,omitempty"`
	LaunchID           string         `json:"launch_id,omitempty"`
	ReceiptID          string         `json:"receipt_id,omitempty"`
	RedactionVersion   int64          `json:"redaction_version"`
	ObservedRoomSeq    int64          `json:"observed_room_seq"`
	EpochID            int64          `json:"epoch_id"`
	SeedPayload        map[string]any `json:"seed_payload,omitempty"`
	CanonicalSeedJSON  string         `json:"canonical_seed_json,omitempty"`
}

// ApprovalRequestBody creates a pending tool approval prompt on Control bound to `(run_id, turn_id)` (P1-08).
type ApprovalRequestBody struct {
	ClaimID      string         `json:"claim_id"`
	Generation   int64          `json:"generation"`
	RuntimeEpoch int64          `json:"runtime_epoch"`
	WorkroomID   string         `json:"workroom_id"`
	TurnID       string         `json:"turn_id"`
	ApprovalID   string         `json:"approval_id,omitempty"`
	Payload      map[string]any `json:"payload,omitempty"`
}

// ApprovalReceipt is Control's response when a native approval prompt is registered (P1-08).
type ApprovalReceipt struct {
	ApprovalID string `json:"approval_id"`
	State      string `json:"state"`
	Status     string `json:"status,omitempty"`
	Decision   string `json:"decision,omitempty"`
	Replayed   bool   `json:"replayed"`
}

// SeedReceipt proves that the launched child/adapter consumed the exact materialized
// `seed.json` cut before `StartTurn` advances `observed_room_seq` (P1-03).
type SeedReceipt struct {
	RunID       string `json:"run_id"`
	TurnID      string `json:"turn_id"`
	SeedRoomSeq int64  `json:"seed_room_seq"`
	SeedSHA256  string `json:"seed_sha256"`
}

// StartTurnRequest starts one fenced native turn on an admitted run.
type StartTurnRequest struct {
	TurnID           string       `json:"turn_id"`
	SteerMode        string       `json:"steer_mode"`
	SeedRoomSeq      *int64       `json:"seed_room_seq,omitempty"`
	SeedReceipt      *SeedReceipt `json:"seed_receipt,omitempty"`
	RedactionVersion *int64       `json:"redaction_version,omitempty"`
	DispatchOnly     bool         `json:"dispatch_only,omitempty"`
	RuntimeEpoch     int64        `json:"runtime_epoch"`
	ClaimID          string       `json:"claim_id"`
	Generation       int64        `json:"generation"`
}

// StartTurnReceipt is Control's response for `POST /api/v2/runs/:run_id/turns`,
// including the irreversible dispatch authorization boundary and authoritative canonical
// seed cut returned when `dispatch_only: true` (P1-06).
type StartTurnReceipt struct {
	Replayed                   bool   `json:"replayed"`
	Authorized                 bool   `json:"authorized,omitempty"`
	RunID                      string `json:"run_id,omitempty"`
	TurnID                     string `json:"turn_id,omitempty"`
	RedactionVersion           *int64 `json:"redaction_version,omitempty"`
	DispatchedRedactionVersion *int64 `json:"dispatched_redaction_version,omitempty"`
	DispatchedAt               string `json:"dispatched_at,omitempty"`
	CanonicalSeedJSON          string `json:"canonical_seed_json,omitempty"`
	SeedSHA256                 string `json:"seed_sha256,omitempty"`
	ObservedRoomSeq            int64  `json:"observed_room_seq"`
}

// RoomMessageRequest settles a turn's reply or silent NO_REPLY with before/after worktree evidence (P1-11).
// MutatingTools uses `*[]string` with `omitempty` so `nil` (unknown) is omitted while `&[]string{}`
// (measured zero mutations) serializes explicitly as `"mutating_tools": []`!
type RoomMessageRequest struct {
	WorkroomID             string    `json:"workroom_id"`
	TurnID                 string    `json:"turn_id"`
	Body                   string    `json:"body"`
	SilenceIntent          bool      `json:"silence_intent,omitempty"`
	ClaimID                string    `json:"claim_id"`
	Generation             int64     `json:"generation"`
	RuntimeEpoch           int64     `json:"runtime_epoch"`
	BeforeHead             string    `json:"before_head,omitempty"`
	AfterHead              string    `json:"after_head,omitempty"`
	BeforeStatusSHA256     string    `json:"before_status_sha256,omitempty"`
	AfterStatusSHA256      string    `json:"after_status_sha256,omitempty"`
	BeforeContentSHA256    string    `json:"before_content_sha256,omitempty"`
	AfterContentSHA256     string    `json:"after_content_sha256,omitempty"`
	MutatedFiles           int       `json:"mutated_files,omitempty"`
	MutatingTools          *[]string `json:"mutating_tools,omitempty"`
	MutationEvidenceStatus string    `json:"mutation_evidence_status,omitempty"`
	ObservedNativeSession  string    `json:"observed_native_session_id,omitempty"`
}

// RoomMessageAck is Control's settlement response for a turn reply.
type RoomMessageAck struct {
	Silent  bool  `json:"silent"`
	Seq     int64 `json:"seq"`
	RoomSeq int64 `json:"room_seq"`
}

// HeldDraftRequest holds a stale reply for bounded read-only reconciliation (P1-04).
type HeldDraftRequest struct {
	WorkroomID            string `json:"workroom_id"`
	TurnID                string `json:"turn_id"`
	Body                  string `json:"body"`
	ClaimID               string `json:"claim_id"`
	Generation            int64  `json:"generation"`
	RuntimeEpoch          int64  `json:"runtime_epoch"`
	ObservedNativeSession string `json:"observed_native_session_id,omitempty"`
}

// SteerAppliedRequest acknowledges turn-bound native steer application (P1-03).
type SteerAppliedRequest struct {
	TurnID         string `json:"turn_id"`
	CoveredRoomSeq int64  `json:"covered_room_seq"`
	RuntimeEpoch   int64  `json:"runtime_epoch"`
	ClaimID        string `json:"claim_id"`
	Generation     int64  `json:"generation"`
}

// RelayStageRequest stages an immutable candidate on Control for driver consent (P2-09).
type RelayStageRequest struct {
	CandidateOID       string         `json:"candidate_oid"`
	FileManifestSHA256 string         `json:"file_manifest_sha256"`
	TargetInstanceID   string         `json:"target_instance_id"`
	Manifest           map[string]any `json:"manifest"`
	ExcludedPaths      []string       `json:"excluded_paths"`
}

// RelayStageReceipt is Control's staged transfer receipt.
type RelayStageReceipt struct {
	TransferID         string `json:"transfer_id"`
	TaskID             string `json:"task_id"`
	CandidateOID       string `json:"candidate_oid"`
	FileManifestSHA256 string `json:"file_manifest_sha256"`
	TargetInstanceID   string `json:"target_instance_id"`
	State              string `json:"state"`
	ExpiresAt          string `json:"expires_at"`
}

// RelayCompleteRequest reports verified destination import readback to Control (P2-09).
type RelayCompleteRequest struct {
	VerifiedCandidateOID   string `json:"verified_candidate_oid"`
	VerifiedManifestSHA256 string `json:"verified_manifest_sha256"`
	TargetWorktreeID       string `json:"target_worktree_id"`
}

// RelayCompleteReceipt is Control's final transfer receipt.
type RelayCompleteReceipt struct {
	TransferID   string `json:"transfer_id"`
	State        string `json:"state"`
	CandidateOID string `json:"candidate_oid"`
	Replayed     bool   `json:"replayed"`
}

// RelayReserveRequest pre-commits destination reservation on Control before mutating files (R3 New P1).
type RelayReserveRequest struct {
	TargetWorktreeID string `json:"target_worktree_id"`
}

// RelayReserveReceipt is Control's pre-commit reservation receipt.
type RelayReserveReceipt struct {
	TransferID       string `json:"transfer_id"`
	State            string `json:"state"`
	TargetWorktreeID string `json:"target_worktree_id"`
	Replayed         bool   `json:"replayed"`
}

// RelayReconcileReceipt is Control's serialized commit-or-cancel decision on ambiguous completion (R3 New P1).
type RelayReconcileReceipt struct {
	TransferID               string `json:"transfer_id"`
	State                    string `json:"state"`
	VerifiedTargetWorktreeID string `json:"verified_target_worktree_id,omitempty"`
	CandidateOID             string `json:"candidate_oid,omitempty"`
}

// RelayTransferGrant is Control's authoritative committed transfer grant returned by
// `GET /api/v2/relay-transfers/:transfer_id` (New P1, P2-09).
type RelayTransferGrant struct {
	TransferID               string         `json:"transfer_id"`
	TaskID                   string         `json:"task_id"`
	WorkroomID               string         `json:"workroom_id"`
	SourceInstanceID         string         `json:"source_instance_id"`
	SourceWorktreeID         string         `json:"source_worktree_id"`
	SourceLocalWorktreeID    string         `json:"source_local_worktree_id,omitempty"`
	TargetInstanceID         string         `json:"target_instance_id"`
	CandidateOID             string         `json:"candidate_oid"`
	FileManifestSHA256       string         `json:"file_manifest_sha256"`
	Manifest                 map[string]any `json:"manifest,omitempty"`
	ExcludedPaths            []string       `json:"excluded_paths"`
	State                    string         `json:"state"`
	Consented                bool           `json:"consented"`
	ConsentedByUserID        string         `json:"consented_by_user_id,omitempty"`
	ConsentedAt              string         `json:"consented_at,omitempty"`
	ExpiresAt                string         `json:"expires_at"`
	VerifiedTargetWorktreeID string         `json:"verified_target_worktree_id,omitempty"`
	CompletedAt              string         `json:"completed_at,omitempty"`
}

// SwitchHandoff is Control's authoritative initiated switch handoff record returned by
// `GET /api/v2/switches/:switch_id` (P1-09, P2-05).
type SwitchHandoff struct {
	SwitchID        string         `json:"switch_id"`
	TaskID          string         `json:"task_id"`
	WorkroomID      string         `json:"workroom_id"`
	WorktreeID      string         `json:"worktree_id"`
	LocalWorktreeID string         `json:"local_worktree_id,omitempty"`
	FromRunID       string         `json:"from_run_id"`
	FromFence       map[string]any `json:"from_fence"`
	ToAgentProfile  string         `json:"to_agent_profile"`
	SourceSessionID string         `json:"source_session_id,omitempty"`
	SourceEndOffset int64          `json:"source_end_offset"`
	RoomSeqCut      int64          `json:"room_seq_cut"`
	Contract        string         `json:"contract,omitempty"`
	Plan            []string       `json:"plan,omitempty"`
	TailTurns       []string       `json:"tail_turns,omitempty"`
	State           string         `json:"state"`
}

// DiffProjectionRequest reports scrubbed live worktree diff stats & patch preview to Control (P2-08/P2-09).
type DiffProjectionRequest struct {
	ClaimID         string `json:"claim_id"`
	Generation      int64  `json:"generation"`
	RuntimeEpoch    int64  `json:"runtime_epoch"`
	RunID           string `json:"run_id,omitempty"`
	WorktreeID      string `json:"worktree_id,omitempty"`
	LocalWorktreeID string `json:"local_worktree_id,omitempty"`
	LaunchID        string `json:"launch_id,omitempty"`
	ReceiptID       string `json:"receipt_id,omitempty"`
	Branch          string `json:"branch"`
	Head            string `json:"head"`
	Dirty           bool   `json:"dirty"`
	ChangedPaths    int    `json:"changed_paths"`
	DiffStat        string `json:"diff_stat,omitempty"`
	PatchPreview    string `json:"patch_preview,omitempty"`
}
type enrollRequest struct {
	SchemaVersion string `json:"schema_version"`
	AccessToken   string `json:"access_token"`
	EnrollAttrs
}

// Client calls the v2 HTTP API.
type Client struct {
	baseURL   *url.URL
	http      *http.Client
	validator *contracts.Validator
	scrub     func([]byte) ([]byte, error)
}

// SetScrubber installs the runtime pre-emission scrubbing boundary applied to
// typed control request bodies at the transport seam.
func (c *Client) SetScrubber(scrub func([]byte) ([]byte, error)) {
	if c != nil {
		c.scrub = scrub
	}
}

// AuthConfig fetches the pinned tenant and public client configuration.
func (c *Client) AuthConfig(ctx context.Context) (*AuthConfig, error) {
	var config AuthConfig
	if err := c.doJSON(ctx, http.MethodGet, "/api/v2/auth/config", nil, "auth-config", &config, requestOptions{}); err != nil {
		return nil, err
	}
	return &config, nil
}

// Enroll exchanges a delegated v2 API access token for a durable instance token.
func (c *Client) Enroll(ctx context.Context, accessToken string, attrs EnrollAttrs) (*EnrollResult, error) {
	payload, err := json.Marshal(enrollRequest{
		SchemaVersion: "symmetry.v2.enroll_request",
		AccessToken:   accessToken,
		EnrollAttrs:   attrs,
	})
	if err != nil {
		return nil, err
	}

	var result EnrollResult
	if err := c.doJSON(ctx, http.MethodPost, "/api/v2/instances/enroll", payload, "enroll-response", &result, requestOptions{requestSchema: "enroll-request", skipScrub: true}); err != nil {
		return nil, err
	}
	return &result, nil
}

// ReEnroll explicitly re-enrolls a previously revoked instance identity.
func (c *Client) ReEnroll(ctx context.Context, instanceID, accessToken string, attrs EnrollAttrs) (*EnrollResult, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, errors.New("instance id is required for re-enrollment")
	}
	payload, err := json.Marshal(enrollRequest{
		SchemaVersion: "symmetry.v2.enroll_request",
		AccessToken:   accessToken,
		EnrollAttrs:   attrs,
	})
	if err != nil {
		return nil, err
	}

	var result EnrollResult
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/re-enroll"
	if err := c.doJSON(ctx, http.MethodPost, path, payload, "enroll-response", &result, requestOptions{requestSchema: "enroll-request", skipScrub: true}); err != nil {
		return nil, err
	}
	return &result, nil
}

// SubmitTerminal replays one persisted terminal receipt byte-for-byte with the durable
// instance credential, binding the path transition identity to the Idempotency-Key.
func (c *Client) SubmitTerminal(
	ctx context.Context,
	instanceToken, runID, transitionID string,
	body []byte,
) (*TerminalReceipt, error) {
	path := "/api/v2/runs/" + url.PathEscape(runID) + "/terminal/" + url.PathEscape(transitionID)

	var receipt TerminalReceipt
	options := requestOptions{bearer: instanceToken, idempotencyKey: transitionID, requestSchema: "terminal-transition"}
	if err := c.doJSON(ctx, http.MethodPut, path, body, "terminal-receipt", &receipt, options); err != nil {
		return nil, err
	}
	if err := validateTerminalReceipt(&receipt, runID, transitionID); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// SubmitReceipt delivers one persisted stop-proof or external-effect receipt to Control
// and validates the strict Draft 2020-12 ACK before returning.
func (c *Client) SubmitReceipt(
	ctx context.Context,
	instanceToken, kind, id string,
	body []byte,
) (*ReceiptAck, error) {
	var path string
	switch kind {
	case "stop_proof":
		path = "/api/v2/receipts/stop-proof/" + url.PathEscape(id)
	case "external_effect":
		path = "/api/v2/receipts/effects/" + url.PathEscape(id)
	default:
		return nil, fmt.Errorf("unsupported receipt kind %q", kind)
	}

	var ack ReceiptAck
	options := requestOptions{bearer: instanceToken, idempotencyKey: id, requestSchema: receiptSchemaFor(body)}
	if err := c.doJSON(ctx, http.MethodPut, path, body, "receipt-ack", &ack, options); err != nil {
		return nil, err
	}
	if ack.Kind != kind || ack.ID != id {
		return nil, fmt.Errorf("receipt ack identity (%q, %q) does not match requested (%q, %q)", ack.Kind, ack.ID, kind, id)
	}
	switch ack.Outcome {
	case "accepted":
		if ack.Replayed {
			return nil, errors.New("receipt ack outcome accepted conflicts with replayed=true")
		}
	case "replayed":
		if !ack.Replayed {
			return nil, errors.New("receipt ack outcome replayed conflicts with replayed=false")
		}
	default:
		return nil, fmt.Errorf("receipt ack has invalid outcome %q", ack.Outcome)
	}
	return &ack, nil
}

// GetSwitchHandoff fetches Control's authoritative switch handoff record before stop proof or conversion (P1-09, P2-05).
func (c *Client) GetSwitchHandoff(ctx context.Context, instanceToken, switchID string) (*SwitchHandoff, error) {
	path := "/api/v2/switches/" + url.PathEscape(switchID)
	var handoff SwitchHandoff
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "workroom-switch-handoff", &handoff, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return &handoff, nil
}

// SubmitSwitchCompletion reports the final four-state fidelity receipt for one switch.
func (c *Client) SubmitSwitchCompletion(
	ctx context.Context,
	instanceToken, switchID string,
	body []byte,
) (*SwitchCompletionAck, error) {
	path := "/api/v2/receipts/switch-completion/" + url.PathEscape(switchID)

	var ack SwitchCompletionAck
	options := requestOptions{bearer: instanceToken, idempotencyKey: switchID, requestSchema: "switch-completion"}
	if err := c.doJSON(ctx, http.MethodPut, path, body, "workroom-switch-completion-receipt", &ack, options); err != nil {
		return nil, err
	}
	if ack.SwitchID != switchID {
		return nil, fmt.Errorf("switch completion ack %q does not match requested %q", ack.SwitchID, switchID)
	}
	switch ack.State {
	case "completed", "aborted":
	default:
		return nil, fmt.Errorf("switch completion ack has invalid state %q", ack.State)
	}
	return &ack, nil
}

// AdmitWorkroomRequest admits the next runnable workroom execution_request for this instance (P1-01).
func (c *Client) AdmitWorkroomRequest(
	ctx context.Context,
	instanceToken, workroomID string,
	req AdmitRequest,
) (*AdmittedRun, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/workrooms/" + url.PathEscape(workroomID) + "/admit"
	var admitted AdmittedRun
	if err := c.doJSON(ctx, http.MethodPost, path, body, "workroom-admit-receipt", &admitted, requestOptions{bearer: instanceToken, requestSchema: "workroom-admit-request"}); err != nil {
		return nil, err
	}
	return &admitted, nil
}

// StartTurn registers a fenced active turn with Control (P1-01, P1-03).
func (c *Client) StartTurn(ctx context.Context, runToken, runID string, req StartTurnRequest) error {
	_, err := c.StartTurnWithReceipt(ctx, runToken, runID, req)
	return err
}

// StartTurnWithReceipt submits `POST /api/v2/runs/:run_id/turns` and returns Control's
// dispatch/turn receipt (including the dispatch-authorized canonical seed cut for P1-06).
func (c *Client) StartTurnWithReceipt(ctx context.Context, runToken, runID string, req StartTurnRequest) (*StartTurnReceipt, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/runs/" + url.PathEscape(runID) + "/turns"
	var receipt StartTurnReceipt
	if err := c.doJSON(ctx, http.MethodPost, path, body, "run-start-turn-receipt", &receipt, requestOptions{bearer: runToken, requestSchema: "start-turn-request"}); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// PublishRoomMessageBody submits a pre-scrubbed JSON turn settlement payload to Control (P1-R10-01).
func (c *Client) PublishRoomMessageBody(ctx context.Context, runToken, runID string, body []byte) (*RoomMessageAck, error) {
	path := "/api/v2/runs/" + url.PathEscape(runID) + "/room-messages"
	var ack RoomMessageAck
	if err := c.doJSON(ctx, http.MethodPost, path, body, "run-room-message-receipt", &ack, requestOptions{bearer: runToken, requestSchema: "room-message-request"}); err != nil {
		return nil, err
	}
	return &ack, nil
}

// HoldStaleReplyBody submits a pre-scrubbed JSON held-draft payload to Control (P1-R10-01).
func (c *Client) HoldStaleReplyBody(ctx context.Context, runToken, runID string, body []byte) error {
	path := "/api/v2/runs/" + url.PathEscape(runID) + "/room-held-drafts"
	return c.doJSON(ctx, http.MethodPost, path, body, "run-held-draft-receipt", nil, requestOptions{bearer: runToken, requestSchema: "room-held-draft-request"})
}

// RequestApproval registers a native CLI tool approval prompt on Control's real
// `POST /api/v2/runs/:run_id/approvals` endpoint and returns Control's approval UUID (P1-08).
func (c *Client) RequestApproval(ctx context.Context, runToken, runID string, req ApprovalRequestBody) (*ApprovalReceipt, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/runs/" + url.PathEscape(runID) + "/approvals"
	var receipt ApprovalReceipt
	if err := c.doJSON(ctx, http.MethodPost, path, body, "run-approval-receipt", &receipt, requestOptions{bearer: runToken, requestSchema: "approval-request"}); err != nil {
		return nil, err
	}
	if receipt.ApprovalID == "" {
		return nil, errors.New("control approval receipt missing approval_id")
	}
	return &receipt, nil
}

// SteerUnappliedRequest reports a steer this turn could not apply.
type SteerUnappliedRequest struct {
	TurnID       string `json:"turn_id"`
	Status       string `json:"status"`
	RuntimeEpoch int64  `json:"runtime_epoch"`
	ClaimID      string `json:"claim_id"`
	Generation   int64  `json:"generation"`
}

// SteerUnapplied submits a turn-bound `steer/unapplied` receipt.
func (c *Client) SteerUnapplied(ctx context.Context, runToken, runID, commandID string, req SteerUnappliedRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	path := "/api/v2/runs/" + url.PathEscape(runID) + "/steer/" + url.PathEscape(commandID) + "/unapplied"
	return c.doJSON(ctx, http.MethodPut, path, body, "run-steer-unapplied-receipt", nil, requestOptions{bearer: runToken, requestSchema: "steer-unapplied-request"})
}

// AckSteerApplied submits a turn-bound steer application receipt (P1-03).
func (c *Client) AckSteerApplied(ctx context.Context, runToken, runID, commandID string, req SteerAppliedRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	path := "/api/v2/runs/" + url.PathEscape(runID) + "/steer/" + url.PathEscape(commandID) + "/applied"
	return c.doJSON(ctx, http.MethodPut, path, body, "run-steer-applied-receipt", nil, requestOptions{bearer: runToken, requestSchema: "steer-applied-request"})
}

// StageRelayTransfer registers a scanned candidate on Control for driver consent (P2-09).
func (c *Client) StageRelayTransfer(ctx context.Context, instanceToken, taskID string, req RelayStageRequest) (*RelayStageReceipt, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/tasks/" + url.PathEscape(taskID) + "/relay-transfers"
	var receipt RelayStageReceipt
	if err := c.doJSON(ctx, http.MethodPost, path, body, "task-relay-stage-receipt", &receipt, requestOptions{bearer: instanceToken, requestSchema: "relay-stage-request"}); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// GetRelayTransfer fetches Control's authoritative transfer grant so daemons verify
// committed consent BEFORE exporting or materializing a snapshot (New P1, P2-09).
func (c *Client) GetRelayTransfer(ctx context.Context, instanceToken, transferID string) (*RelayTransferGrant, error) {
	path := "/api/v2/relay-transfers/" + url.PathEscape(transferID)
	var grant RelayTransferGrant
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "workroom-relay-transfer-view", &grant, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return &grant, nil
}

// UpdateDiffProjection pushes a scrubbed live worktree diff projection to `PUT /api/v2/tasks/:task_id/diff` (P2-08/P2-09).
func (c *Client) UpdateDiffProjection(ctx context.Context, instanceToken, taskID string, body []byte) error {
	path := "/api/v2/tasks/" + url.PathEscape(taskID) + "/diff"
	return c.doJSON(ctx, http.MethodPut, path, body, "workroom-diff-projection-receipt", nil, requestOptions{bearer: instanceToken, requestSchema: "diff-projection-request"})
}

// ReserveRelayTransfer validates source binding, expiry, consent, and both claim rows on
// Control BEFORE mutating destination files (R3 New P1).
func (c *Client) ReserveRelayTransfer(ctx context.Context, instanceToken, transferID string, req RelayReserveRequest) (*RelayReserveReceipt, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/relay-transfers/" + url.PathEscape(transferID) + "/reserve"
	var receipt RelayReserveReceipt
	if err := c.doJSON(ctx, http.MethodPost, path, body, "workroom-relay-reserve-receipt", &receipt, requestOptions{bearer: instanceToken, requestSchema: "relay-reserve-request"}); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// SubmitSwitchResumedBody submits a pre-scrubbed JSON body to `PUT /api/v2/switches/:switch_id/resumed` (P2-05).
func (c *Client) SubmitSwitchResumedBody(ctx context.Context, instanceToken, switchID string, body []byte) error {
	path := "/api/v2/switches/" + url.PathEscape(switchID) + "/resumed"
	return c.doJSON(ctx, http.MethodPut, path, body, "workroom-switch-resumed-receipt", nil, requestOptions{bearer: instanceToken, requestSchema: "switch-resumed-request"})
}

// ReconcileRelayTransfer atomically resolves an ambiguous completion under Control's
// transfer row lock: returns `"transferred"` if committed, or transitions
// `"reserved"` -> `"rolling_back"` (keeping Control's reservation fence active)
// until `rollbackCompleted == true` transitions `"rolling_back"` -> `"aborted"` (R3 New P1).
func (c *Client) ReconcileRelayTransfer(ctx context.Context, instanceToken, transferID string, rollbackCompleted ...bool) (*RelayReconcileReceipt, error) {
	path := "/api/v2/relay-transfers/" + url.PathEscape(transferID) + "/reconcile"
	body := []byte(`{}`)
	if len(rollbackCompleted) > 0 && rollbackCompleted[0] {
		body = []byte(`{"rollback_completed":true}`)
	}
	var receipt RelayReconcileReceipt
	if err := c.doJSON(ctx, http.MethodPost, path, body, "workroom-relay-reconcile-receipt", &receipt, requestOptions{bearer: instanceToken, requestSchema: "relay-reconcile-request"}); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// CompleteRelayTransfer reports verified destination import readback to Control (P2-09).
func (c *Client) CompleteRelayTransfer(ctx context.Context, instanceToken, transferID string, req RelayCompleteRequest) (*RelayCompleteReceipt, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/relay-transfers/" + url.PathEscape(transferID) + "/complete"
	var receipt RelayCompleteReceipt
	if err := c.doJSON(ctx, http.MethodPost, path, body, "workroom-relay-complete-receipt", &receipt, requestOptions{bearer: instanceToken, requestSchema: "relay-complete-request"}); err != nil {
		return nil, err
	}
	return &receipt, nil
}

// RecallTokenResult is a minted short-lived member-only Recall MCP bearer token.
type RecallTokenResult struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// MintRecallToken requests a short-lived member-only Recall MCP token using
// the enrolled member instance credential. Control refuses automation instances.
func (c *Client) MintRecallToken(ctx context.Context, instanceToken string, ttlSeconds int) (*RecallTokenResult, error) {
	if ttlSeconds < 60 {
		ttlSeconds = 60
	}
	if ttlSeconds > 43200 {
		ttlSeconds = 43200
	}
	payload, err := json.Marshal(struct {
		SchemaVersion    string `json:"schema_version"`
		ExpiresInSeconds int    `json:"expires_in_seconds"`
	}{
		SchemaVersion:    "symmetry.v2.recall_token_request",
		ExpiresInSeconds: ttlSeconds,
	})
	if err != nil {
		return nil, err
	}
	var result RecallTokenResult
	if err := c.doJSON(ctx, http.MethodPost, "/api/v2/recall-tokens", payload, "token-grant", &result, requestOptions{bearer: instanceToken, requestSchema: "recall-token-request"}); err != nil {
		return nil, err
	}
	if strings.TrimSpace(result.Token) == "" {
		return nil, errors.New("recall token response missing token")
	}
	return &result, nil
}

// BaseURL returns the normalized base URL bound to this client.
func (c *Client) BaseURL() string {
	if c == nil || c.baseURL == nil {
		return ""
	}
	return strings.TrimRight(c.baseURL.String(), "/")
}

func validateTerminalReceipt(receipt *TerminalReceipt, expectedRunID, expectedTransitionID string) error {
	if receipt == nil {
		return errors.New("terminal receipt response is empty")
	}
	if receipt.RunID != expectedRunID {
		return fmt.Errorf("terminal receipt run_id %q does not match requested %q", receipt.RunID, expectedRunID)
	}
	if receipt.TransitionID != expectedTransitionID {
		return fmt.Errorf("terminal receipt transition_id %q does not match requested %q", receipt.TransitionID, expectedTransitionID)
	}
	switch receipt.State {
	case "succeeded", "failed", "stopped":
	default:
		return fmt.Errorf("terminal receipt has invalid state %q", receipt.State)
	}
	switch receipt.Outcome {
	case "accepted":
		if receipt.Replayed {
			return errors.New("terminal receipt outcome accepted conflicts with replayed=true")
		}
	case "replayed":
		if !receipt.Replayed {
			return errors.New("terminal receipt outcome replayed conflicts with replayed=false")
		}
	default:
		return fmt.Errorf("terminal receipt has invalid outcome %q", receipt.Outcome)
	}
	return nil
}

func receiptSchemaFor(body []byte) string {
	var meta struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(body, &meta); err == nil && meta.SchemaVersion == "symmetry.v2.gdd_publication_result" {
		return "gdd-publication-result"
	}
	return "receipts"
}

type requestOptions struct {
	bearer         string
	idempotencyKey string
	requestSchema  string
	skipScrub      bool
}

func (c *Client) doJSON(
	ctx context.Context,
	method, path string,
	body []byte,
	schemaName string,
	target any,
	options requestOptions,
) error {
	response, err := c.send(ctx, wireRequest{
		Method:         method,
		Path:           path,
		Token:          options.bearer,
		IdempotencyKey: options.idempotencyKey,
		Body:           body,
		RequestSchema:  options.requestSchema,
		SkipScrub:      options.skipScrub,
	})
	if err != nil {
		return err
	}
	if target == nil && schemaName == "" {
		return nil
	}
	// Control already accepted the request (send returns only for 2xx), so a
	// body that cannot be decoded leaves the mutation's outcome ambiguous.
	decodeFailure := func(cause error) error {
		return &ProtocolError{Status: response.Status, AmbiguousResponse: true, Cause: cause}
	}
	if failure := contracts.ScanWireJSON(response.Body); failure != nil {
		return decodeFailure(fmt.Errorf("decode %s: %w", strings.TrimSpace(path), failure))
	}
	if target != nil {
		if err := json.Unmarshal(response.Body, target); err != nil {
			return decodeFailure(fmt.Errorf("decode %s: %w", strings.TrimSpace(path), err))
		}
	}
	if schemaName != "" {
		value, err := contracts.DecodeWireValue(response.Body)
		if err != nil {
			return decodeFailure(fmt.Errorf("decode %s for validation: %w", strings.TrimSpace(path), err))
		}
		if err := c.validator.Validate(schemaName, value); err != nil {
			return decodeFailure(fmt.Errorf("validate %s: %w", schemaName, err))
		}
	}
	return nil
}
