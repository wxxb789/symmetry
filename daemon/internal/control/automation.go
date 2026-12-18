package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// PendingPrReview is one review request awaiting a dedicated automation poster.
type PendingPrReview struct {
	ID         string `json:"id"`
	TaskID     string `json:"task_id"`
	ActionKey  string `json:"action_key"`
	Provider   string `json:"provider"`
	Repository string `json:"repository"`
	PRNumber   int    `json:"pr_number"`
	HeadOID    string `json:"head_oid"`
	State      string `json:"state"`
}

// PrReviewSubmission matches contracts/generated/schemas/pr-review-submission.schema.json.
type PrReviewSubmission struct {
	SchemaVersion        string  `json:"schema_version"`
	TaskID               string  `json:"task_id"`
	RequestID            string  `json:"request_id,omitempty"`
	ActionKey            string  `json:"action_key"`
	AdmissionDisposition string  `json:"admission_disposition"`
	Provider             string  `json:"provider"`
	Repository           string  `json:"repository"`
	Organization         *string `json:"organization,omitempty"`
	RepositoryID         *string `json:"repository_id,omitempty"`
	Project              *string `json:"project,omitempty"`
	ExpectedActor        *string `json:"expected_actor,omitempty"`
	PRNumber             int     `json:"pr_number"`
	CommitOID            string  `json:"commit_oid"`
	IterationID          *int    `json:"iteration_id,omitempty"`
	Event                string  `json:"event"`
	BodyMarkdown         string  `json:"body_markdown"`
}

// GddIntentDestination stores trusted publication destination coordinates persisted on
// Control before any external push or PR creation.
type GddIntentDestination struct {
	Provider       string  `json:"provider,omitempty"`
	Repository     *string `json:"repository,omitempty"`
	Organization   *string `json:"organization,omitempty"`
	Project        *string `json:"project,omitempty"`
	RepositoryID   *string `json:"repository_id,omitempty"`
	SourceBranch   *string `json:"source_branch,omitempty"`
	TargetBranch   *string `json:"target_branch,omitempty"`
	ExpectedAuthor *string `json:"expected_author,omitempty"`
}

// GddHumanGrant is a server-persisted human confirmation grant returned by Control on admission.
type GddHumanGrant struct {
	GrantID         string `json:"grant_id"`
	TaskID          string `json:"task_id"`
	ActionKey       string `json:"action_key"`
	Provider        string `json:"provider"`
	DestinationRepo string `json:"destination_repo"`
	TargetBranch    string `json:"target_branch"`
	GrantedBy       string `json:"granted_by"`
}

// GddIntentProjection is one pending or reconcilable GDD stage intent from Control.
type GddIntentProjection struct {
	ID                   string                `json:"id"`
	TaskID               string                `json:"task_id"`
	ModeGeneration       int64                 `json:"mode_generation"`
	Stage                string                `json:"stage"`
	SubjectCommitOID     string                `json:"subject_commit_oid"`
	ContractRev          int                   `json:"contract_rev"`
	CheckPolicySHA256    string                `json:"check_policy_sha256"`
	BundleRevisionID     *string               `json:"bundle_revision_id,omitempty"`
	AdmittedInstanceID   *string               `json:"admitted_instance_id,omitempty"`
	AdmittedRunID        *string               `json:"admitted_run_id,omitempty"`
	ActionKey            string                `json:"action_key"`
	State                string                `json:"state"`
	AdmissionDisposition string                `json:"admission_disposition,omitempty"`
	Destination          *GddIntentDestination `json:"destination,omitempty"`
	HumanGrant           *GddHumanGrant        `json:"human_grant,omitempty"`
	// IsolatedVCSCustodyVerified is attested by Control on intent admission from the
	// operator-granted `instances.isolated_vcs_custody_verified` flag (NEVER self-asserted!) (P1-04).
	IsolatedVCSCustodyVerified       bool           `json:"isolated_vcs_custody_verified,omitempty"`
	IsolatedVCSProvider              *string        `json:"isolated_vcs_provider,omitempty"`
	IsolatedVCSPrincipal             *string        `json:"isolated_vcs_principal,omitempty"`
	IsolatedVCSCredentialFingerprint *string        `json:"isolated_vcs_credential_fingerprint,omitempty"`
	RemoteReceipt                    map[string]any `json:"remote_receipt,omitempty"`
}

// PendingGddStageRequest is one pending Mode 2 stage execution_request queued by Control.
type PendingGddStageRequest struct {
	ExecutionRequestID string         `json:"execution_request_id"`
	WorkroomID         string         `json:"workroom_id"`
	TaskID             string         `json:"task_id"`
	Kind               string         `json:"kind"`
	Stage              string         `json:"stage"`
	AccessMode         string         `json:"access_mode"`
	ModeGeneration     int64          `json:"mode_generation"`
	ContractRev        int            `json:"contract_rev"`
	CheckPolicySHA256  string         `json:"check_policy_sha256"`
	BundleRevisionID   *string        `json:"bundle_revision_id,omitempty"`
	WorktreePath       *string        `json:"worktree_path,omitempty"`
	SeedPayload        map[string]any `json:"seed_payload,omitempty"`
}

// CreateGddIntentRequest matches contracts/generated/schemas/gdd-intent-create.schema.json.
type CreateGddIntentRequest struct {
	SchemaVersion     string                `json:"schema_version,omitempty"`
	TaskID            string                `json:"task_id"`
	ModeGeneration    int64                 `json:"mode_generation"`
	Stage             string                `json:"stage"`
	SubjectCommitOID  string                `json:"subject_commit_oid"`
	ContractRev       int                   `json:"contract_rev"`
	CheckPolicySHA256 string                `json:"check_policy_sha256"`
	BundleRevisionID  *string               `json:"bundle_revision_id,omitempty"`
	Destination       *GddIntentDestination `json:"destination,omitempty"`
}

// ListPendingGddStageRequests fetches queued Mode 2 stage requests for this instance.
func (c *Client) ListPendingGddStageRequests(ctx context.Context, instanceToken string, limit int) ([]PendingGddStageRequest, error) {
	if limit <= 0 {
		limit = 20
	}
	path := fmt.Sprintf("/api/v2/gdd/stage-requests/pending?limit=%d", limit)
	var resp struct {
		Requests []PendingGddStageRequest `json:"requests"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "gdd-pending-stage-requests-view", &resp, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return resp.Requests, nil
}

// FreezeGddRunSubject binds the frozen checkpoint OID onto an active implement/simplify run.
func (c *Client) FreezeGddRunSubject(ctx context.Context, instanceToken, runID, claimID string, generation, runtimeEpoch int64, subjectOID string) error {
	body, err := json.Marshal(map[string]any{
		"claim_id":           claimID,
		"generation":         generation,
		"runtime_epoch":      runtimeEpoch,
		"subject_commit_oid": subjectOID,
	})
	if err != nil {
		return err
	}
	path := "/api/v2/gdd/runs/" + url.PathEscape(runID) + "/freeze-subject"
	return c.doJSON(ctx, http.MethodPost, path, body, "gdd-freeze-subject-view", nil, requestOptions{bearer: instanceToken, requestSchema: "gdd-freeze-subject-request"})
}

// CreateGddIntent creates (or replays) a durable Mode 2 stage intent on Control.
func (c *Client) CreateGddIntent(ctx context.Context, instanceToken string, req CreateGddIntentRequest) (*GddIntentProjection, error) {
	if req.SchemaVersion == "" {
		req.SchemaVersion = "symmetry.v2.gdd_intent_create"
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var intent GddIntentProjection
	if err := c.doJSON(ctx, http.MethodPost, "/api/v2/gdd/intents", body, "gdd-stage-intent", &intent, requestOptions{bearer: instanceToken, requestSchema: "gdd-intent-create"}); err != nil {
		return nil, err
	}
	return &intent, nil
}

// ListPendingPrReviews lists review requests ready for this dedicated automation poster.
func (c *Client) ListPendingPrReviews(ctx context.Context, instanceToken string, limit int) ([]PendingPrReview, error) {
	return c.ListPendingPrReviewsWithPrefer(ctx, instanceToken, limit, "")
}

// ListPendingPrReviewsWithPrefer lists pending review requests with an optional queue
// preference ("readback" or "fresh") so `limit=1` callers can alternate cleanly (R3-P1-01).
func (c *Client) ListPendingPrReviewsWithPrefer(ctx context.Context, instanceToken string, limit int, prefer string) ([]PendingPrReview, error) {
	if limit <= 0 {
		limit = 20
	}
	path := fmt.Sprintf("/api/v2/pr-reviews/pending?limit=%d", limit)
	if prefer == "readback" || prefer == "fresh" {
		path += "&prefer=" + prefer
	}
	var resp struct {
		Requests []PendingPrReview `json:"requests"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "pr-review-pending-view", &resp, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return resp.Requests, nil
}

// AdmitPrReview atomically admits one PR review request and validates the response against
// `pr-review-submission.schema.json`.
func (c *Client) AdmitPrReview(ctx context.Context, instanceToken, requestID string) (*PrReviewSubmission, error) {
	path := "/api/v2/pr-reviews/" + url.PathEscape(requestID) + "/admit"
	var sub PrReviewSubmission
	if err := c.doJSON(ctx, http.MethodPost, path, []byte(`{}`), "pr-review-submission", &sub, requestOptions{bearer: instanceToken, requestSchema: "pr-review-admit-request"}); err != nil {
		return nil, err
	}
	return &sub, nil
}

// SubmitPrReviewReceipt reports a schema-valid `gdd-publication-result` receipt to Control.
func (c *Client) SubmitPrReviewReceipt(ctx context.Context, instanceToken, actionKey string, receipt map[string]any) error {
	body, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	path := "/api/v2/receipts/pr-reviews/" + url.PathEscape(actionKey)
	return c.doJSON(ctx, http.MethodPut, path, body, "pr-review-receipt-ack", nil, requestOptions{bearer: instanceToken, requestSchema: "gdd-publication-result"})
}

// ListPendingGddIntents lists pending or reconcilable Mode 2 GDD stage intents for this instance.
func (c *Client) ListPendingGddIntents(ctx context.Context, instanceToken string, limit int) ([]GddIntentProjection, error) {
	if limit <= 0 {
		limit = 20
	}
	path := fmt.Sprintf("/api/v2/gdd/intents/pending?limit=%d", limit)
	var resp struct {
		Intents []GddIntentProjection `json:"intents"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "gdd-pending-intents-view", &resp, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return resp.Intents, nil
}

// AdmitGddIntent atomically admits one GDD stage intent for runID.
// Destination is frozen immutably on CreateGddIntent and never overwritten on Admit (P1-05).
func (c *Client) AdmitGddIntent(ctx context.Context, instanceToken, intentID, runID, claimID string, generation, runtimeEpoch int64) (*GddIntentProjection, error) {
	payload := map[string]any{
		"schema_version": "symmetry.v2.gdd_intent_admit",
		"run_id":         runID,
		"claim_id":       claimID,
		"generation":     generation,
		"runtime_epoch":  runtimeEpoch,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/gdd/intents/" + url.PathEscape(intentID) + "/admit"
	var intent GddIntentProjection
	if err := c.doJSON(ctx, http.MethodPost, path, body, "gdd-stage-intent", &intent, requestOptions{bearer: instanceToken, requestSchema: "gdd-intent-admit"}); err != nil {
		return nil, err
	}
	return &intent, nil
}

// SubmitEffectReceipt reports a schema-valid `gdd-publication-result` or `gdd_stage_receipt`
// to `PUT /api/v2/receipts/effects/:action_key`.
func (c *Client) SubmitEffectReceipt(ctx context.Context, instanceToken, actionKey string, receipt map[string]any) (*ReceiptAck, error) {
	body, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/receipts/effects/" + url.PathEscape(actionKey)
	var ack ReceiptAck
	if err := c.doJSON(ctx, http.MethodPut, path, body, "receipt-ack", &ack, requestOptions{bearer: instanceToken, requestSchema: receiptSchemaFor(body)}); err != nil {
		return nil, err
	}
	return &ack, nil
}

// ReconcileGddIntent reports a provider readback receipt for a fenced GDD intent.
func (c *Client) ReconcileGddIntent(ctx context.Context, instanceToken, intentID string, receipt map[string]any) (*GddIntentProjection, error) {
	body, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	path := "/api/v2/gdd/intents/" + url.PathEscape(intentID) + "/reconcile"
	var intent GddIntentProjection
	if err := c.doJSON(ctx, http.MethodPost, path, body, "gdd-reconciled-intent-view", &intent, requestOptions{bearer: instanceToken, requestSchema: receiptSchemaFor(body)}); err != nil {
		return nil, err
	}
	return &intent, nil
}
