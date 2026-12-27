package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// WorktreeAck is Control's authoritative worktree registration or claim state.
type WorktreeAck struct {
	SchemaVersion   string  `json:"schema_version"`
	InstanceID      string  `json:"instance_id"`
	WorktreeID      string  `json:"worktree_id,omitempty"`
	LocalWorktreeID string  `json:"local_worktree_id"`
	OwnerRunID      *string `json:"owner_run_id"`

	State       string `json:"state"`
	LockVersion int64  `json:"lock_version"`
	Outcome     string `json:"outcome"`
}

// BundleSummary identifies the selected harness bundle revision.
type BundleSummary struct {
	RevisionID     string `json:"revision_id"`
	Revision       int64  `json:"revision"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

// HeartbeatAckReconcile requests immediate journal reconciliation for one
// worktree whose heartbeat claim report diverges from Control occupancy.
type HeartbeatAckReconcile struct {
	LocalWorktreeID         string  `json:"local_worktree_id"`
	Reason                  string  `json:"reason"`
	AuthoritativeOwnerRunID *string `json:"authoritative_owner_run_id,omitempty"`
	ReportedOwnerRunID      *string `json:"reported_owner_run_id,omitempty"`
}

// HeartbeatAck is Control's acceptance of one worktree/heartbeat report.
type HeartbeatAck struct {
	SchemaVersion       string                  `json:"schema_version"`
	InstanceID          string                  `json:"instance_id"`
	TeamID              string                  `json:"team_id,omitempty"`
	AcceptedAt          string                  `json:"accepted_at"`
	RegisteredWorktrees int                     `json:"registered_worktrees"`
	Bundle              *BundleSummary          `json:"bundle"`
	Reconcile           []HeartbeatAckReconcile `json:"reconcile,omitempty"`
}

// HarnessBundleFile is one base64-encoded bundle file.
type HarnessBundleFile struct {
	Path          string `json:"path"`
	Mode          uint32 `json:"mode"`
	ContentBase64 string `json:"content_base64"`
}

// HarnessBundleArtifact is one immutable bundle entry delivered by Control.
type HarnessBundleArtifact struct {
	ID                   string              `json:"id"`
	Kind                 string              `json:"kind"`
	Scope                string              `json:"scope"`
	TargetPath           string              `json:"target_path"`
	Transport            string              `json:"transport"`
	MixedConfig          bool                `json:"mixed_config"`
	ManagedKeys          []string            `json:"managed_keys"`
	CredentialReferences map[string]string   `json:"credential_references"`
	ContentSHA256        string              `json:"content_sha256"`
	Files                []HarnessBundleFile `json:"files"`
}

// HarnessBundleRevision is one immutable content-addressed Team Harness Bundle.
type HarnessBundleRevision struct {
	RevisionID       string                  `json:"revision_id"`
	Revision         int64                   `json:"revision"`
	ManifestSHA256   string                  `json:"manifest_sha256"`
	GitCommitOID     string                  `json:"git_commit_oid"`
	ApprovedByUserID *string                 `json:"approved_by_user_id"`
	ApprovedAt       *string                 `json:"approved_at"`
	Artifacts        []HarnessBundleArtifact `json:"artifacts"`
}

// HarnessBundleResponse is Control's current bundle projection.
type HarnessBundleResponse struct {
	SchemaVersion string                 `json:"schema_version"`
	Bundle        *HarnessBundleRevision `json:"bundle"`
}

// HarnessApproval is one exact executable artifact approval.
type HarnessApproval struct {
	ArtifactID       string `json:"artifact_id"`
	ContentSHA256    string `json:"content_sha256"`
	ApprovedByUserID string `json:"approved_by_user_id"`
	ApprovedAt       string `json:"approved_at"`
}

// HarnessApprovals is Control's authoritative approval set for the instance team.
type HarnessApprovals struct {
	SchemaVersion string            `json:"schema_version"`
	Approvals     []HarnessApproval `json:"approvals"`
}

// MergeProposalAck is Control's proposal state after submission or consent.
type MergeProposalAck struct {
	SchemaVersion string `json:"schema_version"`
	ProposalID    string `json:"proposal_id"`
	ArtifactID    string `json:"artifact_id"`
	State         string `json:"state"`
	PreviewSHA256 string `json:"preview_sha256,omitempty"`
	UpdatedAt     string `json:"updated_at"`
}

// RegisterWorktree submits one physically identified worktree.
func (c *Client) RegisterWorktree(ctx context.Context, instanceToken, instanceID, localWorktreeID string, body []byte) (*WorktreeAck, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/worktrees/" + url.PathEscape(localWorktreeID)

	var ack WorktreeAck
	if err := c.doJSON(ctx, http.MethodPut, path, body, "worktree-ack", &ack, requestOptions{bearer: instanceToken, requestSchema: "worktree-registration"}); err != nil {
		return nil, err
	}
	if err := validateWorktreeAck(&ack, instanceID, localWorktreeID); err != nil {
		return nil, err
	}
	return &ack, nil
}

// Heartbeat reports physical worktree state, discovered harnesses, and drift.
func (c *Client) Heartbeat(ctx context.Context, instanceToken, instanceID string, body []byte) (*HeartbeatAck, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/heartbeat"

	var ack HeartbeatAck
	if err := c.doJSON(ctx, http.MethodPost, path, body, "worktree-heartbeat-ack", &ack, requestOptions{bearer: instanceToken, requestSchema: "worktree-heartbeat"}); err != nil {
		return nil, err
	}
	if ack.InstanceID != instanceID {
		return nil, fmt.Errorf("heartbeat ack instance %q does not match %q", ack.InstanceID, instanceID)
	}
	return &ack, nil
}

// ReleaseWorktree clears the writer claim with a same-owner StopProof.
func (c *Client) ReleaseWorktree(ctx context.Context, instanceToken, instanceID, localWorktreeID string, body []byte) (*WorktreeAck, error) {
	return c.stopWorktreeClaim(ctx, instanceToken, instanceID, localWorktreeID, "release", "worktree-release", body)
}

// StopUnlaunchedWorktree clears a verified never-started writer claim.
func (c *Client) StopUnlaunchedWorktree(ctx context.Context, instanceToken, instanceID, localWorktreeID string, body []byte) (*WorktreeAck, error) {
	return c.stopWorktreeClaim(ctx, instanceToken, instanceID, localWorktreeID, "no-launch-stop", "no-launch-stop", body)
}

func (c *Client) stopWorktreeClaim(ctx context.Context, instanceToken, instanceID, localWorktreeID, action, schema string, body []byte) (*WorktreeAck, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/worktree-claims/" + action
	var ack WorktreeAck
	if err := c.doJSON(ctx, http.MethodPost, path, body, "worktree-ack", &ack, requestOptions{bearer: instanceToken, requestSchema: schema, skipScrub: true}); err != nil {
		return nil, err
	}
	if err := validateWorktreeAck(&ack, instanceID, localWorktreeID); err != nil {
		return nil, err
	}
	if ack.State != "unclaimed" || ack.OwnerRunID != nil || ack.Outcome != "released" {
		return nil, fmt.Errorf("%s did not acknowledge release of local worktree %q", action, localWorktreeID)
	}
	return &ack, nil
}

// FetchHarnessBundle returns the current Team Harness Bundle revision.
func (c *Client) FetchHarnessBundle(ctx context.Context, instanceToken, instanceID string) (*HarnessBundleResponse, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/harness/bundle"
	return c.fetchHarnessBundlePath(ctx, instanceToken, path)
}

// FetchHarnessBundleByID returns one specific immutable bundle revision by ID.
func (c *Client) FetchHarnessBundleByID(ctx context.Context, instanceToken, instanceID, revisionID string) (*HarnessBundleResponse, error) {
	query := url.Values{}
	query.Set("revision_id", revisionID)
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/harness/bundle?" + query.Encode()
	return c.fetchHarnessBundlePath(ctx, instanceToken, path)
}

func (c *Client) fetchHarnessBundlePath(ctx context.Context, instanceToken, path string) (*HarnessBundleResponse, error) {
	var bundle HarnessBundleResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "harness-bundle", &bundle, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	if bundle.Bundle != nil {
		if bundle.Bundle.ManifestSHA256 == "" || bundle.Bundle.RevisionID == "" {
			return nil, errors.New("harness bundle is missing its content identity")
		}
	}
	return &bundle, nil
}

// FetchHarnessApprovals returns the exact executable artifact approvals in force.
func (c *Client) FetchHarnessApprovals(ctx context.Context, instanceToken, instanceID string) (*HarnessApprovals, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/harness/approvals"

	var approvals HarnessApprovals
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "harness-approvals", &approvals, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return &approvals, nil
}

// MergeProposalStatus returns Control's authoritative decision for one proposal
// bound to the exact reviewed preview digest without mutating admission state.
func (c *Client) MergeProposalStatus(ctx context.Context, instanceToken, instanceID, proposalID, previewSHA256 string) (*MergeProposalAck, error) {
	return c.mergeProposalStatus(ctx, instanceToken, instanceID, proposalID, previewSHA256, false, "")
}

// AdmitMergeProposalApply checks Control's authoritative decision for one
// proposal AND atomically reserves apply admission for the exact preview digest
// and exclusive per-attempt token (`attemptID`).
func (c *Client) AdmitMergeProposalApply(ctx context.Context, instanceToken, instanceID, proposalID, previewSHA256, attemptID string) (*MergeProposalAck, error) {
	return c.mergeProposalStatus(ctx, instanceToken, instanceID, proposalID, previewSHA256, true, attemptID)
}

func (c *Client) mergeProposalStatus(ctx context.Context, instanceToken, instanceID, proposalID, previewSHA256 string, admit bool, attemptID string) (*MergeProposalAck, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/harness/merge-proposals/" + url.PathEscape(proposalID)
	query := url.Values{}
	if previewSHA256 != "" {
		query.Set("proposal_sha256", previewSHA256)
	}
	if admit {
		query.Set("admit", "true")
		if attemptID != "" {
			query.Set("attempt_id", attemptID)
		}
	} else {
		query.Set("admit", "false")
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var ack MergeProposalAck
	if err := c.doJSON(ctx, http.MethodGet, path, nil, "harness-merge-proposal-ack", &ack, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return &ack, nil
}

// ReleaseMergeProposalAdmission releases a previously reserved apply admission
// ONLY for the exact owning attemptID after the daemon proves no local write
// occurred (target still at base or failed preflight before any write).
func (c *Client) ReleaseMergeProposalAdmission(ctx context.Context, instanceToken, instanceID, proposalID, previewSHA256, attemptID string) (*MergeProposalAck, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/harness/merge-proposals/" + url.PathEscape(proposalID) + "/release-admission"
	query := url.Values{}
	if previewSHA256 != "" {
		query.Set("proposal_sha256", previewSHA256)
	}
	if attemptID != "" {
		query.Set("attempt_id", attemptID)
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var ack MergeProposalAck
	if err := c.doJSON(ctx, http.MethodPost, path, nil, "harness-merge-proposal-ack", &ack, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	return &ack, nil
}

// MarkMergeProposalApplied reports the exact preview digest and owning attemptID
// that this daemon applied.
func (c *Client) MarkMergeProposalApplied(ctx context.Context, instanceToken, instanceID, proposalID, previewSHA256, attemptID string) (*MergeProposalAck, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/harness/merge-proposals/" + url.PathEscape(proposalID) + "/applied"
	query := url.Values{}
	if previewSHA256 != "" {
		query.Set("proposal_sha256", previewSHA256)
	}
	if attemptID != "" {
		query.Set("attempt_id", attemptID)
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var ack MergeProposalAck
	if err := c.doJSON(ctx, http.MethodPost, path, nil, "harness-merge-proposal-ack", &ack, requestOptions{bearer: instanceToken}); err != nil {
		return nil, err
	}
	if ack.State != "applied" {
		return nil, fmt.Errorf("merge proposal ack state %q is not applied", ack.State)
	}
	return &ack, nil
}

// SubmitMergeProposal publishes one daemon-computed mixed-config proposal.
func (c *Client) SubmitMergeProposal(ctx context.Context, instanceToken, instanceID string, body []byte) (*MergeProposalAck, error) {
	path := "/api/v2/instances/" + url.PathEscape(instanceID) + "/harness/merge-proposals"

	var ack MergeProposalAck
	if err := c.doJSON(ctx, http.MethodPost, path, body, "harness-merge-proposal-ack", &ack, requestOptions{bearer: instanceToken, requestSchema: "harness-merge-proposal"}); err != nil {
		return nil, err
	}
	return &ack, nil
}

func validateWorktreeAck(ack *WorktreeAck, instanceID, localWorktreeID string) error {
	if ack == nil {
		return errors.New("worktree ack is empty")
	}
	if ack.InstanceID != instanceID {
		return fmt.Errorf("worktree ack instance %q does not match %q", ack.InstanceID, instanceID)
	}
	if ack.LocalWorktreeID != localWorktreeID {
		return fmt.Errorf("worktree ack local id %q does not match %q", ack.LocalWorktreeID, localWorktreeID)
	}
	switch ack.State {
	case "writer", "unclaimed":
	default:
		return fmt.Errorf("worktree ack has invalid state %q", ack.State)
	}
	switch ack.Outcome {
	case "created", "updated", "retained", "released":
	default:
		return fmt.Errorf("worktree ack has invalid outcome %q", ack.Outcome)
	}
	return nil
}
