package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// HarnessBundle is the cached selected Team Harness Bundle revision.
type HarnessBundle struct {
	RevisionID       string
	Revision         int64
	ManifestSHA256   string
	GitCommitOID     string
	ApprovedByUserID string
	ApprovedAt       time.Time
	Artifacts        []byte
	FetchedAt        time.Time
}

// SaveHarnessBundle caches one fetched immutable revision.
func (s *Store) SaveHarnessBundle(ctx context.Context, bundle HarnessBundle) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if bundle.RevisionID == "" || bundle.ManifestSHA256 == "" {
		return errors.New("harness bundle identity is required")
	}
	if bundle.FetchedAt.IsZero() {
		bundle.FetchedAt = time.Now().UTC()
	}
	approvedAt := ""
	if !bundle.ApprovedAt.IsZero() {
		approvedAt = formatTime(bundle.ApprovedAt)
	}
	if len(bundle.Artifacts) == 0 {
		bundle.Artifacts = []byte("[]")
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO harness_bundles
  (revision_id, revision, manifest_sha256, git_commit_oid, approved_by_user_id, approved_at, artifacts, fetched_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (revision_id) DO UPDATE SET
  revision = excluded.revision,
  manifest_sha256 = excluded.manifest_sha256,
  git_commit_oid = excluded.git_commit_oid,
  approved_by_user_id = excluded.approved_by_user_id,
  approved_at = excluded.approved_at,
  artifacts = excluded.artifacts,
  fetched_at = excluded.fetched_at`,
		bundle.RevisionID, bundle.Revision, bundle.ManifestSHA256, bundle.GitCommitOID,
		bundle.ApprovedByUserID, approvedAt, string(bundle.Artifacts), formatTime(bundle.FetchedAt))
	if err != nil {
		return fmt.Errorf("save harness bundle: %w", classify(err))
	}
	return classify(tx.Commit())
}

// HarnessBundle returns the highest cached revision.
func (s *Store) HarnessBundle(ctx context.Context) (*HarnessBundle, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `
SELECT revision_id, revision, manifest_sha256, git_commit_oid, approved_by_user_id, approved_at, artifacts, fetched_at
FROM harness_bundles ORDER BY revision DESC LIMIT 1`)

	return scanHarnessBundle(row)
}

// HarnessBundleByID returns one specific cached revision by ID, if present.
func (s *Store) HarnessBundleByID(ctx context.Context, revisionID string) (*HarnessBundle, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `
SELECT revision_id, revision, manifest_sha256, git_commit_oid, approved_by_user_id, approved_at, artifacts, fetched_at
FROM harness_bundles WHERE revision_id = ?`, revisionID)
	return scanHarnessBundle(row)
}

func scanHarnessBundle(row *sql.Row) (*HarnessBundle, error) {
	var bundle HarnessBundle
	var approvedAt string
	var artifacts string
	var fetchedAt string
	if err := row.Scan(
		&bundle.RevisionID, &bundle.Revision, &bundle.ManifestSHA256, &bundle.GitCommitOID,
		&bundle.ApprovedByUserID, &approvedAt, &artifacts, &fetchedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	var err error
	if approvedAt != "" {
		if bundle.ApprovedAt, err = parseTime(approvedAt); err != nil {
			return nil, err
		}
	}
	if bundle.FetchedAt, err = parseTime(fetchedAt); err != nil {
		return nil, err
	}
	bundle.Artifacts = []byte(artifacts)
	return &bundle, nil
}

// HarnessState is the persisted managed projection plus its bound revision.
type HarnessState struct {
	Scope          string
	RevisionID     string
	Revision       int64
	ManifestSHA256 string
	State          []byte
	UpdatedAt      time.Time
}

// SaveHarnessState replaces the managed state for one scope.
func (s *Store) SaveHarnessState(ctx context.Context, harness HarnessState) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if harness.Scope == "" || harness.RevisionID == "" {
		return errors.New("harness state scope and revision are required")
	}
	if harness.UpdatedAt.IsZero() {
		harness.UpdatedAt = time.Now().UTC()
	}
	if len(harness.State) == 0 {
		harness.State = []byte("{}")
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO harness_state (scope, revision_id, revision, manifest_sha256, state, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (scope) DO UPDATE SET
  revision_id = excluded.revision_id,
  revision = excluded.revision,
  manifest_sha256 = excluded.manifest_sha256,
  state = excluded.state,
  updated_at = excluded.updated_at`,
		harness.Scope, harness.RevisionID, harness.Revision, harness.ManifestSHA256, string(harness.State), formatTime(harness.UpdatedAt))
	if err != nil {
		return fmt.Errorf("save harness state: %w", classify(err))
	}
	return classify(tx.Commit())
}

// HarnessStateFor loads one scope's managed state.
func (s *Store) HarnessStateFor(ctx context.Context, scope string) (*HarnessState, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `
SELECT scope, revision_id, revision, manifest_sha256, state, updated_at
FROM harness_state WHERE scope = ?`, scope)

	var harness HarnessState
	var state string
	var updatedAt string
	if err := row.Scan(&harness.Scope, &harness.RevisionID, &harness.Revision, &harness.ManifestSHA256, &state, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, classify(err)
	}
	if harness.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	harness.State = []byte(state)
	return &harness, nil
}

// Approval gates one exact executable artifact digest.
type Approval struct {
	ArtifactID       string
	ContentSHA256    string
	ApprovedByUserID string
	ApprovedAt       time.Time
}

// ReplaceApprovals installs the authoritative approval set from Control.
func (s *Store) ReplaceApprovals(ctx context.Context, approvals []Approval) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM harness_approvals`); err != nil {
		return fmt.Errorf("clear approvals: %w", classify(err))
	}
	statement, err := tx.PrepareContext(ctx, `
INSERT INTO harness_approvals (artifact_id, content_sha256, approved_by_user_id, approved_at)
VALUES (?, ?, ?, ?)`)
	if err != nil {
		return classify(err)
	}
	defer statement.Close()

	for _, approval := range approvals {
		if approval.ArtifactID == "" || approval.ContentSHA256 == "" {
			return errors.New("approval requires an artifact id and content digest")
		}
		approvedAt := approval.ApprovedAt
		if approvedAt.IsZero() {
			approvedAt = time.Now().UTC()
		}
		if _, err := statement.ExecContext(ctx, approval.ArtifactID, approval.ContentSHA256, approval.ApprovedByUserID, formatTime(approvedAt)); err != nil {
			return fmt.Errorf("store approval: %w", classify(err))
		}
	}
	return classify(tx.Commit())
}

// Approvals lists the current executable approvals.
func (s *Store) Approvals(ctx context.Context) ([]Approval, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT artifact_id, content_sha256, approved_by_user_id, approved_at
FROM harness_approvals ORDER BY artifact_id, content_sha256`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var approvals []Approval
	for rows.Next() {
		var approval Approval
		var approvedAt string
		if err := rows.Scan(&approval.ArtifactID, &approval.ContentSHA256, &approval.ApprovedByUserID, &approvedAt); err != nil {
			return nil, classify(err)
		}
		if approval.ApprovedAt, err = parseTime(approvedAt); err != nil {
			return nil, err
		}
		approvals = append(approvals, approval)
	}
	return approvals, classify(rows.Err())
}

// Proposal is one daemon-computed mixed-config merge proposal awaiting consent.
type Proposal struct {
	ProposalID        string
	ArtifactID        string
	TargetPath        string
	BundleRevisionID  string
	ManifestSHA256    string
	ContentSHA256     string
	BaseContentSHA256 string
	UnifiedDiff       string
	ManagedKeys       []string
	// ManagedPatch is the bounded, scrubbed patch the reviewer consented to.
	ManagedPatch  []byte
	PreviewSHA256 string
	State         string
	ConsentedAt   time.Time
	AppliedAt     time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// SaveProposal upserts one merge proposal.
func (s *Store) SaveProposal(ctx context.Context, proposal Proposal) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if proposal.ProposalID == "" || proposal.ArtifactID == "" {
		return errors.New("proposal id and artifact id are required")
	}
	if proposal.State == "" {
		proposal.State = "pending"
	}
	now := time.Now().UTC()
	if proposal.CreatedAt.IsZero() {
		proposal.CreatedAt = now
	}
	if proposal.UpdatedAt.IsZero() {
		proposal.UpdatedAt = now
	}
	managedKeys := proposal.ManagedKeys
	if managedKeys == nil {
		managedKeys = []string{}
	}
	encodedKeys, err := json.Marshal(managedKeys)
	if err != nil {
		return fmt.Errorf("encode managed keys: %w", err)
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.verifyEnrollmentScopeTx(ctx, tx); err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO harness_proposals
  (proposal_id, artifact_id, target_path, bundle_revision_id, manifest_sha256, content_sha256,
   base_content_sha256, unified_diff, managed_keys, managed_patch, preview_sha256, state,
   consented_at, applied_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (proposal_id) DO UPDATE SET
  artifact_id = excluded.artifact_id,
  target_path = excluded.target_path,
  bundle_revision_id = excluded.bundle_revision_id,
  manifest_sha256 = excluded.manifest_sha256,
  content_sha256 = excluded.content_sha256,
  base_content_sha256 = excluded.base_content_sha256,
  unified_diff = excluded.unified_diff,
  managed_keys = excluded.managed_keys,
  managed_patch = excluded.managed_patch,
  preview_sha256 = excluded.preview_sha256,
  state = excluded.state,
  consented_at = excluded.consented_at,
  applied_at = excluded.applied_at,
  updated_at = excluded.updated_at`,
		proposal.ProposalID, proposal.ArtifactID, proposal.TargetPath, proposal.BundleRevisionID,
		proposal.ManifestSHA256, proposal.ContentSHA256, proposal.BaseContentSHA256,
		proposal.UnifiedDiff, string(encodedKeys), string(proposal.ManagedPatch), proposal.PreviewSHA256,
		proposal.State, formatOptionalTime(proposal.ConsentedAt), formatOptionalTime(proposal.AppliedAt),
		formatTime(proposal.CreatedAt), formatTime(proposal.UpdatedAt))
	if err != nil {
		return fmt.Errorf("save proposal: %w", classify(err))
	}
	return classify(tx.Commit())
}

// Proposals lists stored merge proposals ordered by creation.
func (s *Store) Proposals(ctx context.Context) ([]Proposal, error) {
	tx, err := s.beginScopedRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT proposal_id, artifact_id, target_path, bundle_revision_id, manifest_sha256, content_sha256,
       base_content_sha256, unified_diff, managed_keys, managed_patch, preview_sha256, state,
       consented_at, applied_at, created_at, updated_at
FROM harness_proposals ORDER BY created_at, proposal_id`)
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()

	var proposals []Proposal
	for rows.Next() {
		var proposal Proposal
		var managedKeys, managedPatch, consentedAt, appliedAt, createdAt, updatedAt string
		if err := rows.Scan(
			&proposal.ProposalID, &proposal.ArtifactID, &proposal.TargetPath, &proposal.BundleRevisionID,
			&proposal.ManifestSHA256, &proposal.ContentSHA256, &proposal.BaseContentSHA256,
			&proposal.UnifiedDiff, &managedKeys, &managedPatch, &proposal.PreviewSHA256,
			&proposal.State, &consentedAt, &appliedAt, &createdAt, &updatedAt,
		); err != nil {
			return nil, classify(err)
		}
		if err := json.Unmarshal([]byte(managedKeys), &proposal.ManagedKeys); err != nil {
			return nil, fmt.Errorf("decode managed keys: %w", err)
		}
		if managedPatch != "" {
			proposal.ManagedPatch = []byte(managedPatch)
		}
		if consentedAt != "" {
			if proposal.ConsentedAt, err = parseTime(consentedAt); err != nil {
				return nil, err
			}
		}
		if appliedAt != "" {
			if proposal.AppliedAt, err = parseTime(appliedAt); err != nil {
				return nil, err
			}
		}
		if proposal.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, err
		}
		if proposal.UpdatedAt, err = parseTime(updatedAt); err != nil {
			return nil, err
		}
		proposals = append(proposals, proposal)
	}
	return proposals, classify(rows.Err())
}
