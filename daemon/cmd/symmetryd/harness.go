package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const harnessScope = "default"

func runHarness(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("harness requires a subcommand: sync|status|apply-merge")
	}

	switch args[0] {
	case "sync":
		flags := flag.NewFlagSet("harness sync", flag.ContinueOnError)
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		runtime, err := openRuntime(ctx)
		if err != nil {
			return err
		}
		defer runtime.close()
		return syncHarness(ctx, runtime, stdout)
	case "status":
		flags := flag.NewFlagSet("harness status", flag.ContinueOnError)
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		runtime, err := openRuntime(ctx)
		if err != nil {
			return err
		}
		defer runtime.close()
		return harnessStatus(ctx, runtime, stdout)
	case "apply-merge":
		flags := flag.NewFlagSet("harness apply-merge", flag.ContinueOnError)
		proposalID := flags.String("proposal", "", "merge proposal id")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *proposalID == "" {
			return errors.New("harness apply-merge requires --proposal")
		}
		runtime, err := openRuntime(ctx)
		if err != nil {
			return err
		}
		defer runtime.close()
		return applyMerge(ctx, runtime, *proposalID, stdout)
	default:
		return fmt.Errorf("unknown harness subcommand %q", args[0])
	}
}

// wireRevision converts the Control projection into the sealed bundle the
// engine projects, verifying every digest Control supplied.
func wireRevision(from *control.HarnessBundleRevision) (harnesssync.BundleRevision, error) {
	if from == nil {
		return harnesssync.BundleRevision{}, errors.New("harness bundle projection is empty")
	}

	revision := harnesssync.BundleRevision{
		ID:             from.RevisionID,
		Revision:       from.Revision,
		ManifestSHA256: from.ManifestSHA256,
		GitCommitOID:   from.GitCommitOID,
	}
	if from.ApprovedByUserID != nil {
		revision.ApprovedByUserID = *from.ApprovedByUserID
	}
	if from.ApprovedAt != nil {
		approvedAt, err := time.Parse(time.RFC3339Nano, *from.ApprovedAt)
		if err != nil {
			return harnesssync.BundleRevision{}, fmt.Errorf("parse bundle approval time: %w", err)
		}
		revision.ApprovedAt = approvedAt
	}

	for _, artifact := range from.Artifacts {
		files := make([]harnesssync.ArtifactFile, 0, len(artifact.Files))
		for _, file := range artifact.Files {
			content, err := base64.StdEncoding.DecodeString(file.ContentBase64)
			if err != nil {
				return harnesssync.BundleRevision{}, fmt.Errorf("decode artifact %q file %q: %w", artifact.ID, file.Path, err)
			}
			files = append(files, harnesssync.ArtifactFile{
				Path:    file.Path,
				Mode:    fs.FileMode(file.Mode),
				Content: content,
			})
		}

		revision.Artifacts = append(revision.Artifacts, harnesssync.Artifact{
			ID:                   artifact.ID,
			Kind:                 harnesssync.ArtifactKind(artifact.Kind),
			Scope:                artifact.Scope,
			TargetPath:           artifact.TargetPath,
			Files:                files,
			Transport:            artifact.Transport,
			MixedConfig:          artifact.MixedConfig,
			ManagedKeys:          artifact.ManagedKeys,
			CredentialReferences: artifact.CredentialReferences,
			ContentSHA256:        artifact.ContentSHA256,
		})
	}

	if err := harnesssync.SealBundle(&revision); err != nil {
		return harnesssync.BundleRevision{}, fmt.Errorf("verify harness bundle: %w", err)
	}
	return revision, nil
}

func cacheBundle(ctx context.Context, store *state.Store, bundle *control.HarnessBundleResponse) error {
	if bundle == nil || bundle.Bundle == nil {
		return nil
	}
	encoded, err := json.Marshal(bundle.Bundle)
	if err != nil {
		return fmt.Errorf("encode harness bundle: %w", err)
	}

	cached := state.HarnessBundle{
		RevisionID:     bundle.Bundle.RevisionID,
		Revision:       bundle.Bundle.Revision,
		ManifestSHA256: bundle.Bundle.ManifestSHA256,
		GitCommitOID:   bundle.Bundle.GitCommitOID,
		Artifacts:      encoded,
		FetchedAt:      utcNow(),
	}
	if bundle.Bundle.ApprovedByUserID != nil {
		cached.ApprovedByUserID = *bundle.Bundle.ApprovedByUserID
	}
	if bundle.Bundle.ApprovedAt != nil {
		if approvedAt, err := time.Parse(time.RFC3339Nano, *bundle.Bundle.ApprovedAt); err == nil {
			cached.ApprovedAt = approvedAt
		}
	}
	return store.SaveHarnessBundle(ctx, cached)
}

func cachedRevision(ctx context.Context, store *state.Store) (harnesssync.BundleRevision, *state.HarnessBundle, error) {
	cached, err := store.HarnessBundle(ctx)
	if err != nil {
		return harnesssync.BundleRevision{}, nil, err
	}
	if cached == nil {
		return harnesssync.BundleRevision{}, nil, errors.New("no team harness bundle has been fetched yet")
	}

	var wire control.HarnessBundleRevision
	if err := json.Unmarshal(cached.Artifacts, &wire); err != nil {
		return harnesssync.BundleRevision{}, nil, fmt.Errorf("decode cached harness bundle: %w", err)
	}
	revision, err := wireRevision(&wire)
	if err != nil {
		return harnesssync.BundleRevision{}, nil, err
	}
	return revision, cached, nil
}

func loadManagedState(ctx context.Context, store *state.Store) (harnesssync.ManagedState, error) {
	persisted, err := store.HarnessStateFor(ctx, harnessScope)
	if err != nil {
		return harnesssync.ManagedState{}, err
	}
	if persisted == nil {
		return harnesssync.NewManagedState(), nil
	}

	var managed harnesssync.ManagedState
	if err := json.Unmarshal(persisted.State, &managed); err != nil {
		return harnesssync.ManagedState{}, fmt.Errorf("decode managed harness state: %w", err)
	}
	if managed.Entries == nil {
		managed.Entries = map[string]harnesssync.ProvenanceEntry{}
	}
	if managed.ManagedValues == nil {
		managed.ManagedValues = map[string]map[string]json.RawMessage{}
	}
	if managed.CredentialReferences == nil {
		managed.CredentialReferences = map[string]map[string]string{}
	}
	return managed, nil
}

func saveManagedState(ctx context.Context, store *state.Store, revision harnesssync.BundleRevision, managed harnesssync.ManagedState) error {
	encoded, err := json.Marshal(managed)
	if err != nil {
		return fmt.Errorf("encode managed harness state: %w", err)
	}
	return store.SaveHarnessState(ctx, state.HarnessState{
		Scope:          harnessScope,
		RevisionID:     revision.ID,
		Revision:       revision.Revision,
		ManifestSHA256: revision.ManifestSHA256,
		State:          encoded,
		UpdatedAt:      utcNow(),
	})
}

func saveApprovals(ctx context.Context, store *state.Store, approvals *control.HarnessApprovals) error {
	records := make([]state.Approval, 0, len(approvals.Approvals))
	for _, approval := range approvals.Approvals {
		approvedAt, err := time.Parse(time.RFC3339Nano, approval.ApprovedAt)
		if err != nil {
			return fmt.Errorf("parse approval time for %q: %w", approval.ArtifactID, err)
		}
		records = append(records, state.Approval{
			ArtifactID:       approval.ArtifactID,
			ContentSHA256:    approval.ContentSHA256,
			ApprovedByUserID: approval.ApprovedByUserID,
			ApprovedAt:       approvedAt,
		})
	}
	return store.ReplaceApprovals(ctx, records)
}

func syncHarness(ctx context.Context, runtime *daemonRuntime, stdout io.Writer) error {
	response, err := runtime.client.FetchHarnessBundle(ctx, runtime.token, runtime.instanceID())
	if err != nil {
		return err
	}
	if response.Bundle == nil {
		_, writeErr := fmt.Fprintln(stdout, "no team harness bundle published")
		return writeErr
	}

	revision, err := wireRevision(response.Bundle)
	if err != nil {
		return err
	}
	approvals, err := runtime.client.FetchHarnessApprovals(ctx, runtime.token, runtime.instanceID())
	if err != nil {
		return err
	}
	if err := saveApprovals(ctx, runtime.store, approvals); err != nil {
		return err
	}
	if err := cacheBundle(ctx, runtime.store, response); err != nil {
		return err
	}

	engine, err := harnessEngine(ctx, runtime.store, utcNow)
	if err != nil {
		return err
	}
	staged, err := engine.Stage(revision)
	if err != nil {
		return fmt.Errorf("stage harness bundle: %w", err)
	}
	managed, err := loadManagedState(ctx, runtime.store)
	if err != nil {
		return err
	}
	if err := engine.ReconcileInterruptedSwaps(revision); err != nil {
		return fmt.Errorf("reconcile interrupted swaps: %w", err)
	}

	plan, err := engine.Plan(revision, managed)
	if err != nil {
		return fmt.Errorf("plan harness projection: %w", err)
	}

	submitted, submitErrors := submitMergeProposals(ctx, runtime, revision, plan)

	result, err := engine.Apply(revision, plan, managed)
	if err != nil {
		return fmt.Errorf("apply harness bundle: %w", err)
	}
	if err := saveManagedState(ctx, runtime.store, revision, result.State); err != nil {
		return err
	}

	_, writeErr := fmt.Fprintf(
		stdout,
		"harness revision %d (%s): staged %s, applied %d, skipped %d, proposals submitted %d\n",
		revision.Revision,
		revision.ManifestSHA256,
		staged.ManifestSHA256,
		len(result.Applied),
		len(result.Skipped),
		submitted,
	)
	return errors.Join(writeErr, errors.Join(submitErrors...))
}

func submitMergeProposals(
	ctx context.Context,
	runtime *daemonRuntime,
	revision harnesssync.BundleRevision,
	plan harnesssync.SyncPlan,
) (int, []error) {
	var submitted int
	var failures []error

	for _, action := range plan.Actions {
		if action.Action != harnesssync.ActionMergeRequired || action.Merge == nil {
			continue
		}
		proposal := action.Merge
		proposalID := mergeProposalID(revision.ID, proposal.ArtifactID)

		persisted := state.Proposal{
			ProposalID:        proposalID,
			ArtifactID:        proposal.ArtifactID,
			TargetPath:        proposal.TargetPath,
			BundleRevisionID:  revision.ID,
			ManifestSHA256:    revision.ManifestSHA256,
			ContentSHA256:     proposal.ContentSHA256,
			BaseContentSHA256: proposal.BaseContentSHA256,
			UnifiedDiff:       proposal.UnifiedDiff,
			ManagedKeys:       proposal.ManagedKeys,
			State:             "pending",
		}
		if err := runtime.store.SaveProposal(ctx, persisted); err != nil {
			failures = append(failures, err)
			continue
		}

		body, err := json.Marshal(map[string]any{
			"schema_version":      "symmetry.v2.harness_merge_proposal",
			"proposal_id":         proposalID,
			"artifact_id":         proposal.ArtifactID,
			"target_path":         proposal.TargetPath,
			"bundle_revision_id":  revision.ID,
			"manifest_sha256":     revision.ManifestSHA256,
			"content_sha256":      proposal.ContentSHA256,
			"base_content_sha256": proposal.BaseContentSHA256,
			"unified_diff":        proposal.UnifiedDiff,
			"managed_keys":        proposal.ManagedKeys,
		})
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if _, err := runtime.client.SubmitMergeProposal(ctx, runtime.token, runtime.instanceID(), body); err != nil {
			failures = append(failures, fmt.Errorf("submit proposal %s: %w", proposalID, err))
			continue
		}
		submitted++
	}
	return submitted, failures
}

func mergeProposalID(revisionID, artifactID string) string {
	digest := sha256.Sum256([]byte(revisionID + "\x00" + artifactID))
	return hex.EncodeToString(digest[:16])
}

// localDrift computes the projection drift from durable state only, so a
// heartbeat never depends on a live Control fetch.
func localDrift(ctx context.Context, runtime *daemonRuntime) (harnesssync.DriftReport, bool, error) {
	revision, _, err := cachedRevision(ctx, runtime.store)
	if err != nil {
		return harnesssync.DriftReport{}, false, nil
	}
	engine, err := harnessEngine(ctx, runtime.store, utcNow)
	if err != nil {
		return harnesssync.DriftReport{}, false, err
	}
	managed, err := loadManagedState(ctx, runtime.store)
	if err != nil {
		return harnesssync.DriftReport{}, false, err
	}
	report, err := engine.Drift(revision, managed)
	if err != nil {
		return harnesssync.DriftReport{}, false, err
	}
	return report, true, nil
}

func harnessStatus(ctx context.Context, runtime *daemonRuntime, stdout io.Writer) error {
	revision, cached, err := cachedRevision(ctx, runtime.store)
	if err != nil {
		return err
	}
	engine, err := harnessEngine(ctx, runtime.store, utcNow)
	if err != nil {
		return err
	}
	managed, err := loadManagedState(ctx, runtime.store)
	if err != nil {
		return err
	}
	report, err := engine.Drift(revision, managed)
	if err != nil {
		return err
	}

	_, writeErr := fmt.Fprintf(
		stdout,
		"bundle %s revision %d fetched %s\nclean=%t missing=%v modified=%v pending_approval=%v merge_required=%v\n",
		cached.ManifestSHA256,
		cached.Revision,
		cached.FetchedAt.UTC().Format(time.RFC3339),
		report.Clean(),
		report.Missing,
		report.Modified,
		report.PendingApproval,
		report.MergeRequired,
	)
	if writeErr != nil {
		return writeErr
	}
	for _, entry := range report.Provenance {
		if _, err := fmt.Fprintln(stdout, entry.Summary()); err != nil {
			return err
		}
	}
	return nil
}

func applyMerge(ctx context.Context, runtime *daemonRuntime, proposalID string, stdout io.Writer) error {
	stored, err := runtime.store.Proposals(ctx)
	if err != nil {
		return err
	}
	var target *state.Proposal
	for index := range stored {
		if stored[index].ProposalID == proposalID {
			target = &stored[index]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("merge proposal %q is not known to this daemon", proposalID)
	}

	revision, _, err := cachedRevision(ctx, runtime.store)
	if err != nil {
		return err
	}
	engine, err := harnessEngine(ctx, runtime.store, utcNow)
	if err != nil {
		return err
	}
	managed, err := loadManagedState(ctx, runtime.store)
	if err != nil {
		return err
	}

	proposal := harnesssync.MergeProposal{
		ArtifactID:        target.ArtifactID,
		TargetPath:        target.TargetPath,
		BundleRevisionID:  target.BundleRevisionID,
		BundleRevision:    revision.Revision,
		ManifestSHA256:    target.ManifestSHA256,
		ContentSHA256:     target.ContentSHA256,
		BaseContentSHA256: target.BaseContentSHA256,
		UnifiedDiff:       target.UnifiedDiff,
		ManagedKeys:       target.ManagedKeys,
	}
	result, err := engine.ApplyMerge(revision, proposal, managed)
	if err != nil {
		return err
	}
	if err := saveManagedState(ctx, runtime.store, revision, result.State); err != nil {
		return err
	}

	target.State = "applied"
	if err := runtime.store.SaveProposal(ctx, *target); err != nil {
		return err
	}
	_, writeErr := fmt.Fprintf(stdout, "applied merge proposal %s to %s\n", proposalID, target.TargetPath)
	return writeErr
}
