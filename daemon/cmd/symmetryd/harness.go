package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const harnessScope = "default"

var errNoCachedBundle = errors.New("no team harness bundle has been fetched yet")

// processBootNonce uniquely identifies this daemon process instance for
// diagnostics and owner_id tagging; actual cross-process exclusion is owned by
// the OS kernel advisory lock (`acquireMergeApplyOSLock`).
var processBootNonce = fmt.Sprintf("%d-%s", os.Getpid(), newLaunchIncarnationID())

func newMergeApplyOwnerID() string {
	return processBootNonce + ":" + newLaunchIncarnationID()
}

// bundleSyncOutcome reports one pull of the selected revision.
type bundleSyncOutcome struct {
	Revision        int64
	ManifestSHA256  string
	StagedSHA256    string
	Applied         int
	Skipped         int
	Proposals       int
	ProposalErrors  []error
	ApprovalsStored int
}

func runHarness(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("harness requires a subcommand: sync|status|apply-merge")
	}

	var proposalID string
	switch args[0] {
	case "sync", "status":
		flags := flag.NewFlagSet("harness "+args[0], flag.ContinueOnError)
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
	case "apply-merge":
		flags := flag.NewFlagSet("harness apply-merge", flag.ContinueOnError)
		flags.StringVar(&proposalID, "proposal", "", "merge proposal id")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if proposalID == "" {
			return errors.New("harness apply-merge requires --proposal")
		}
	default:
		return fmt.Errorf("unknown harness subcommand %q", args[0])
	}

	runtime, err := openRuntime(ctx)
	if err != nil {
		return err
	}
	defer runtime.close()

	switch args[0] {
	case "sync":
		outcome, err := syncSelectedBundle(ctx, runtime)
		if err != nil {
			return err
		}
		if outcome == nil {
			_, writeErr := fmt.Fprintln(stdout, "no team harness bundle published")
			return writeErr
		}
		_, writeErr := fmt.Fprintf(
			stdout,
			"harness revision %d (%s): staged %s, applied %d, skipped %d, proposals submitted %d\n",
			outcome.Revision, outcome.ManifestSHA256, outcome.StagedSHA256,
			outcome.Applied, outcome.Skipped, outcome.Proposals,
		)
		return errors.Join(writeErr, errors.Join(outcome.ProposalErrors...))
	case "status":
		return harnessStatus(ctx, runtime, stdout)
	default:
		return applyMerge(ctx, runtime, proposalID, stdout)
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
		return harnesssync.BundleRevision{}, nil, errNoCachedBundle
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

// revisionByID resolves one exact immutable bundle revision by ID from local
// SQLite cache first, falling back to Control (`?revision_id=`) when a newer
// revision was cached locally, and verifying its manifest digest.
func revisionByID(ctx context.Context, runtime *daemonRuntime, revisionID, expectedManifestSHA string) (harnesssync.BundleRevision, error) {
	if revisionID == "" {
		return harnesssync.BundleRevision{}, errors.New("bundle revision id is required")
	}
	var revision harnesssync.BundleRevision
	if cached, err := runtime.store.HarnessBundleByID(ctx, revisionID); err != nil {
		return harnesssync.BundleRevision{}, err
	} else if cached != nil {
		var wire control.HarnessBundleRevision
		if err := json.Unmarshal(cached.Artifacts, &wire); err != nil {
			return harnesssync.BundleRevision{}, fmt.Errorf("decode cached harness bundle %s: %w", revisionID, err)
		}
		revision, err = wireRevision(&wire)
		if err != nil {
			return harnesssync.BundleRevision{}, err
		}
	} else {
		response, err := runtime.client.FetchHarnessBundleByID(ctx, runtime.token, runtime.instanceID(), revisionID)
		if err != nil {
			return harnesssync.BundleRevision{}, fmt.Errorf("fetch exact bundle revision %s: %w", revisionID, err)
		}
		if response == nil || response.Bundle == nil {
			return harnesssync.BundleRevision{}, fmt.Errorf("bundle revision %s not found on Control", revisionID)
		}
		revision, err = wireRevision(response.Bundle)
		if err != nil {
			return harnesssync.BundleRevision{}, err
		}
		if err := cacheBundle(ctx, runtime.store, response); err != nil {
			return harnesssync.BundleRevision{}, err
		}
	}
	if revision.ID != revisionID || (expectedManifestSHA != "" && revision.ManifestSHA256 != expectedManifestSHA) {
		return harnesssync.BundleRevision{}, fmt.Errorf("%w: revision %s manifest %s does not match proposal (%s)",
			harnesssync.ErrStaleMergeProposal, revision.ID, revision.ManifestSHA256, expectedManifestSHA)
	}
	return revision, nil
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

// syncSelectedBundle pulls Control's selected revision, verifies it, projects
// it into the enrollment-scoped managed root, and returns nil when Control has
// published nothing yet.
func syncSelectedBundle(ctx context.Context, runtime *daemonRuntime) (*bundleSyncOutcome, error) {
	response, err := runtime.client.FetchHarnessBundle(ctx, runtime.token, runtime.instanceID())
	if err != nil {
		return nil, err
	}
	if response.Bundle == nil {
		return nil, nil
	}

	revision, err := wireRevision(response.Bundle)
	if err != nil {
		return nil, err
	}
	approvals, err := runtime.client.FetchHarnessApprovals(ctx, runtime.token, runtime.instanceID())
	if err != nil {
		return nil, err
	}
	if err := saveApprovals(ctx, runtime.store, approvals); err != nil {
		return nil, err
	}

	engine, err := harnessEngine(ctx, runtime.store, runtime.enrollment, utcNow)
	if err != nil {
		return nil, err
	}
	staged, err := engine.Stage(revision)
	if err != nil {
		return nil, fmt.Errorf("stage harness bundle: %w", err)
	}
	managed, err := loadManagedState(ctx, runtime.store)
	if err != nil {
		return nil, err
	}
	if err := engine.ReconcileInterruptedSwaps(revision); err != nil {
		return nil, fmt.Errorf("reconcile interrupted swaps: %w", err)
	}
	managed, err = engine.ReconcileInterruptedFileInstalls(managed)
	if err != nil {
		return nil, fmt.Errorf("reconcile interrupted file installs: %w", err)
	}

	plan, err := engine.Plan(revision, managed)
	if err != nil {
		return nil, fmt.Errorf("plan harness projection: %w", err)
	}

	submitted, submitErrors := submitMergeProposals(ctx, runtime, revision, plan)

	result, err := engine.Apply(revision, plan, managed)
	if err != nil {
		return nil, fmt.Errorf("apply harness bundle: %w", err)
	}
	if err := saveManagedState(ctx, runtime.store, revision, result.State); err != nil {
		return nil, err
	}
	// Do NOT mark the revision adopted/cached if any merge proposal failed to
	// submit; leaving the cache uncommitted guarantees the next heartbeat or
	// sync tick retries submission instead of short-circuiting.
	if len(submitErrors) > 0 {
		return &bundleSyncOutcome{
			Revision:        revision.Revision,
			ManifestSHA256:  revision.ManifestSHA256,
			StagedSHA256:    staged.ManifestSHA256,
			Applied:         len(result.Applied),
			Skipped:         len(result.Skipped),
			Proposals:       submitted,
			ProposalErrors:  submitErrors,
			ApprovalsStored: len(approvals.Approvals),
		}, fmt.Errorf("submit %d merge proposal(s): %w", len(submitErrors), errors.Join(submitErrors...))
	}
	// Persist the cached bundle revision ONLY AFTER staging, proposal
	// submission, and projection all succeed.
	if err := cacheBundle(ctx, runtime.store, response); err != nil {
		return nil, err
	}

	return &bundleSyncOutcome{
		Revision:        revision.Revision,
		ManifestSHA256:  revision.ManifestSHA256,
		StagedSHA256:    staged.ManifestSHA256,
		Applied:         len(result.Applied),
		Skipped:         len(result.Skipped),
		Proposals:       submitted,
		ProposalErrors:  submitErrors,
		ApprovalsStored: len(approvals.Approvals),
	}, nil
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

		// Project and scrub the entire merge-proposal envelope ONCE through
		// the mandatory strict-JSON boundary, then compute preview_sha256 from
		// the exact post-scrub field values that will be persisted and posted.
		// This guarantees Control's recomputed digest always matches and raw
		// secrets never reach SQLite or Control.
		rawDraft, err := json.Marshal(map[string]any{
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
			"managed_patch":       string(proposal.ManagedPatch),
		})
		if err != nil {
			failures = append(failures, err)
			continue
		}
		scrubbedDraft, err := runtime.scrubStructured(rawDraft)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		var env struct {
			ArtifactID        string   `json:"artifact_id"`
			TargetPath        string   `json:"target_path"`
			BundleRevisionID  string   `json:"bundle_revision_id"`
			ManifestSHA256    string   `json:"manifest_sha256"`
			ContentSHA256     string   `json:"content_sha256"`
			BaseContentSHA256 string   `json:"base_content_sha256"`
			UnifiedDiff       string   `json:"unified_diff"`
			ManagedKeys       []string `json:"managed_keys"`
			ManagedPatch      string   `json:"managed_patch"`
		}
		if err := json.Unmarshal(scrubbedDraft, &env); err != nil {
			failures = append(failures, fmt.Errorf("decode scrubbed proposal %s: %w", proposalID, err))
			continue
		}
		preview := previewSHA256([]string{
			env.ArtifactID,
			env.TargetPath,
			env.ContentSHA256,
			env.BaseContentSHA256,
			env.UnifiedDiff,
			env.ManagedPatch,
		})

		var wireMap map[string]any
		if err := json.Unmarshal(scrubbedDraft, &wireMap); err != nil {
			failures = append(failures, err)
			continue
		}
		wireMap["preview_sha256"] = preview
		wireBody, err := json.Marshal(wireMap)
		if err != nil {
			failures = append(failures, err)
			continue
		}

		persisted := state.Proposal{
			ProposalID:        proposalID,
			ArtifactID:        env.ArtifactID,
			TargetPath:        env.TargetPath,
			BundleRevisionID:  env.BundleRevisionID,
			ManifestSHA256:    env.ManifestSHA256,
			ContentSHA256:     env.ContentSHA256,
			BaseContentSHA256: env.BaseContentSHA256,
			UnifiedDiff:       env.UnifiedDiff,
			ManagedKeys:       env.ManagedKeys,
			ManagedPatch:      []byte(env.ManagedPatch),
			PreviewSHA256:     preview,
			State:             "pending",
		}

		// Persist locally ONLY AFTER Control accepts the submission so a failed
		// submit cannot silently replace a previously consented preview A with
		// unsubmitted preview B.
		if _, err := runtime.client.SubmitMergeProposal(ctx, runtime.token, runtime.instanceID(), wireBody); err != nil {
			failures = append(failures, fmt.Errorf("submit proposal %s: %w", proposalID, err))
			continue
		}
		if err := runtime.store.SaveProposal(ctx, persisted); err != nil {
			failures = append(failures, err)
			continue
		}
		submitted++
	}
	return submitted, failures
}

// proposalPreviewSHA256 binds the exact preview a reviewer consented to: the
// sealed artifact identity, the base bytes the patch applies to, and both the
// human-readable diff and the machine patch. Control recomputes the same
// length-prefixed digest before honouring a consent.
func proposalPreviewSHA256(proposal harnesssync.MergeProposal) string {
	return previewSHA256([]string{
		proposal.ArtifactID,
		proposal.TargetPath,
		proposal.ContentSHA256,
		proposal.BaseContentSHA256,
		proposal.UnifiedDiff,
		string(proposal.ManagedPatch),
	})
}

// previewSHA256 is the shared preview encoding: every field is length-prefixed
// with a big-endian uint64 so distinct tuples can never concatenate equally.
func previewSHA256(fields []string) string {
	digest := sha256.New()
	var size [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		digest.Write(size[:])
		digest.Write([]byte(field))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func mergeProposalID(revisionID, artifactID string) string {
	digest := sha256.Sum256([]byte(revisionID + "\x00" + artifactID))
	return hex.EncodeToString(digest[:16])
}

func computeDriftWithManaged(ctx context.Context, store *state.Store, enrollment *state.Enrollment, revision harnesssync.BundleRevision, managed harnesssync.ManagedState) (harnesssync.DriftReport, error) {
	engine, err := harnessEngine(ctx, store, enrollment, utcNow)
	if err != nil {
		return harnesssync.DriftReport{}, err
	}
	return engine.Drift(revision, managed)
}

func harnessStatus(ctx context.Context, runtime *daemonRuntime, stdout io.Writer) error {
	revision, cached, err := cachedRevision(ctx, runtime.store)
	if err != nil {
		return err
	}
	managed, err := loadManagedState(ctx, runtime.store)
	if err != nil {
		return err
	}
	report, err := computeDriftWithManaged(ctx, runtime.store, runtime.enrollment, revision, managed)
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

	previewSHA := target.PreviewSHA256
	if previewSHA == "" {
		previewSHA = previewSHA256([]string{
			target.ArtifactID,
			target.TargetPath,
			target.ContentSHA256,
			target.BaseContentSHA256,
			target.UnifiedDiff,
			string(target.ManagedPatch),
		})
	}

	// Load the EXACT immutable bundle revision bound to this proposal (never
	// the newest cached revision) so recovery and apply always verify and
	// reconstruct state from the exact proposal revision.
	revision, err := revisionByID(ctx, runtime, target.BundleRevisionID, target.ManifestSHA256)
	if err != nil {
		return err
	}
	engine, err := harnessEngine(ctx, runtime.store, runtime.enrollment, utcNow)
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
		ManagedPatch:      target.ManagedPatch,
	}

	// Acquire the OS-owned exclusive lock (`flock` / `LockFileEx`) for this
	// proposal BEFORE touching SQLite, Control, or the target file. The OS
	// kernel automatically releases this lock on process exit/crash with zero
	// PID-reuse hazard, so holding it proves no other live invocation exists.
	osLock, err := acquireMergeApplyOSLock(runtime.store.Path(), proposalID)
	if err != nil {
		return err
	}
	defer osLock.Release()

	ownerID := newMergeApplyOwnerID()
	noOtherLiveOwner := func(string) bool { return false }

	freshAttemptID := newLaunchIncarnationID()
	acquireReq := state.MergeApplyIntent{
		ProposalID:        proposalID,
		PreviewSHA256:     previewSHA,
		AttemptID:         freshAttemptID,
		BundleRevisionID:  target.BundleRevisionID,
		ManifestSHA256:    target.ManifestSHA256,
		ArtifactID:        target.ArtifactID,
		BaseContentSHA256: target.BaseContentSHA256,
		TargetPath:        target.TargetPath,
		UpdatedAt:         utcNow(),
	}
	acquired, priorOutcome, err := runtime.store.AcquireMergeApplyIntent(ctx, acquireReq, ownerID, noOtherLiveOwner)
	if errors.Is(err, state.ErrMergeApplyInFlight) && acquired != nil && acquired.PreviewSHA256 != "" && acquired.PreviewSHA256 != previewSHA {
		// An earlier un-released row exists for a DIFFERENT preview digest
		// (e.g. crash after remote release or after a non-admitted preview A
		// was replaced by preview B under the same proposal ID). Reconcile via
		// authoritative Control readback/release before replacing the journal.
		if recErr := reconcileStalePriorMergeIntent(ctx, runtime, engine, proposalID, previewSHA, acquired); recErr != nil {
			return recErr
		}
		acquired, priorOutcome, err = runtime.store.AcquireMergeApplyIntent(ctx, acquireReq, ownerID, noOtherLiveOwner)
	}
	if err != nil {
		return err
	}
	attemptID := acquired.AttemptID
	expectedSHA := acquired.ExpectedContentSHA256
	defer func() {
		_ = runtime.store.ReleaseMergeApplyOwnership(context.WithoutCancel(ctx), proposalID, attemptID, ownerID)
	}()

	updateOwned := func(outcome, appliedSHA string) error {
		return runtime.store.UpdateOwnedMergeApplyIntent(ctx, state.MergeApplyIntent{
			ProposalID:            proposalID,
			PreviewSHA256:         previewSHA,
			AttemptID:             attemptID,
			BundleRevisionID:      target.BundleRevisionID,
			ManifestSHA256:        target.ManifestSHA256,
			ArtifactID:            target.ArtifactID,
			BaseContentSHA256:     target.BaseContentSHA256,
			ExpectedContentSHA256: expectedSHA,
			TargetPath:            target.TargetPath,
			Outcome:               outcome,
			AppliedSHA256:         appliedSHA,
			OwnerID:               ownerID,
			InFlight:              true,
			UpdatedAt:             utcNow(),
		})
	}

	alreadyAppliedLocally := false
	if priorOutcome != "" && priorOutcome != "released" {
		if (acquired.BundleRevisionID != "" && acquired.BundleRevisionID != target.BundleRevisionID) ||
			(acquired.ManifestSHA256 != "" && acquired.ManifestSHA256 != target.ManifestSHA256) ||
			(acquired.ArtifactID != "" && acquired.ArtifactID != target.ArtifactID) {
			return fmt.Errorf("%w: journaled intent identity mismatch for proposal %s", harnesssync.ErrStaleMergeProposal, proposalID)
		}
		switch priorOutcome {
		case "applied_local", "acked":
			if expectedSHA == "" || (acquired.AppliedSHA256 != "" && acquired.AppliedSHA256 != expectedSHA) {
				return fmt.Errorf("%w: journaled applied_local digest mismatch for proposal %s",
					harnesssync.ErrStaleMergeProposal, proposalID)
			}
			// NEVER suppress recovery errors on applied_local replay.
			recoveredState, recErr := engine.RecoverMergedManagedState(revision, proposal, managed, expectedSHA)
			if recErr != nil {
				return fmt.Errorf("recover managed state for %s: %w", proposalID, recErr)
			}
			if err := saveManagedState(ctx, runtime.store, revision, recoveredState); err != nil {
				return err
			}
			alreadyAppliedLocally = true
		case "admitting", "pending":
			currentSHA, readErr := engine.ReadManagedFileSHA256(target.TargetPath)
			if readErr != nil {
				return fmt.Errorf("verify pending merge apply %s: %w", proposalID, readErr)
			}
			switch {
			case expectedSHA != "" && currentSHA == expectedSHA:
				recoveredState, recErr := engine.RecoverMergedManagedState(revision, proposal, managed, expectedSHA)
				if recErr != nil {
					return fmt.Errorf("recover managed state for %s: %w", proposalID, recErr)
				}
				if err := saveManagedState(ctx, runtime.store, revision, recoveredState); err != nil {
					return err
				}
				if err := updateOwned("applied_local", currentSHA); err != nil {
					return err
				}
				alreadyAppliedLocally = true
			case currentSHA == target.BaseContentSHA256:
				// File is still at base; reconcile with the same attemptID.
			default:
				// File diverged to an unrelated digest BEFORE our write landed.
				// Release our own attempt_id admission on Control so corrected
				// previews are not stranded behind merge_proposal_apply_in_flight.
				if _, relErr := runtime.client.ReleaseMergeProposalAdmission(ctx, runtime.token, runtime.instanceID(), proposalID, previewSHA, attemptID); relErr != nil {
					return fmt.Errorf("%w: pending apply %s diverged (%s) and release failed: %v",
						harnesssync.ErrStaleMergeProposal, proposalID, currentSHA, relErr)
				}
				_ = updateOwned("released", "")
				return fmt.Errorf("%w: pending apply %s found unrelated target digest %s (base=%s expected=%s)",
					harnesssync.ErrStaleMergeProposal, proposalID, currentSHA, target.BaseContentSHA256, expectedSHA)
			}
		}
	}

	// Verify local base & expected post-image BEFORE reserving apply admission
	// on Control so an editor change before write never permanently bricks
	// subsequent corrected previews with merge_proposal_apply_in_flight.
	if !alreadyAppliedLocally {
		expected, _, previewErr := engine.PreviewMergeResult(revision, proposal, managed)
		if previewErr != nil {
			// If an earlier interrupted attempt for this proposal/preview had
			// already been journaled (`admitting`/`pending`), release that
			// exact attempt_id on Control because no local write occurred.
			if priorOutcome == "admitting" || priorOutcome == "pending" {
				if curSHA, rErr := engine.ReadManagedFileSHA256(target.TargetPath); rErr == nil && (expectedSHA == "" || curSHA != expectedSHA) {
					if _, relErr := runtime.client.ReleaseMergeProposalAdmission(ctx, runtime.token, runtime.instanceID(), proposalID, previewSHA, attemptID); relErr != nil {
						return errors.Join(previewErr, fmt.Errorf("release apply admission: %w", relErr))
					}
					_ = updateOwned("released", "")
				}
			} else {
				// Fresh attempt failed local preview BEFORE ever calling Control;
				// mark released so no stale admitting row blocks future previews.
				_ = updateOwned("released", "")
			}
			return previewErr
		}
		expectedSHA = expected
		if err := updateOwned("admitting", ""); err != nil {
			return err
		}
	}

	// Consent is Control's decision and MUST bind the exact reviewed preview
	// digest and exclusive attempt_id so preview A consent can never authorize
	// preview B and two invocations cannot release each other's admission.
	status, err := runtime.client.AdmitMergeProposalApply(ctx, runtime.token, runtime.instanceID(), proposalID, previewSHA, attemptID)
	if err != nil {
		// Proven non-admission from Control: Control never created an admission
		// for this fresh attempt (e.g. preview replaced/mismatched or proposal
		// absent/already decided). Clear the local `admitting` journal only
		// when no prior in-progress attempt existed so replacement previews are
		// never stranded behind a ghost local row.
		var apiErr *control.APIError
		if priorOutcome == "" || priorOutcome == "released" {
			if errors.As(err, &apiErr) && (apiErr.Code == "merge_proposal_preview_mismatch" || apiErr.Code == "merge_proposal_not_found" || apiErr.Code == "merge_proposal_already_decided") {
				_ = updateOwned("released", "")
			}
		}
		return err
	}
	if status.PreviewSHA256 != "" && status.PreviewSHA256 != previewSHA {
		if priorOutcome == "" || priorOutcome == "released" {
			_ = updateOwned("released", "")
		}
		return fmt.Errorf("merge proposal %q preview digest mismatch: control has %s, local has %s", proposalID, status.PreviewSHA256, previewSHA)
	}
	switch status.State {
	case "consented":
	case "applied":
		_ = updateOwned("acked", expectedSHA)
		if target.State != "applied" {
			target.State = "applied"
			if err := runtime.store.SaveProposal(ctx, *target); err != nil {
				return err
			}
		}
		_, writeErr := fmt.Fprintf(stdout, "merge proposal %s was already applied\n", proposalID)
		return writeErr
	default:
		// Control returned a non-consented state (e.g. `pending` / `rejected`):
		// Control did NOT grant apply admission (`admit_or_read_proposal` is a
		// read-only ack for non-consented states). Mark the local journal
		// `released` immediately so a replacement preview B under the same
		// proposal ID is never permanently blocked as merge_proposal_apply_in_flight.
		_ = updateOwned("released", "")
		return fmt.Errorf("merge proposal %q is %s on Control; consent is required before applying", proposalID, status.State)
	}

	if !alreadyAppliedLocally {
		if err := updateOwned("pending", ""); err != nil {
			if _, relErr := runtime.client.ReleaseMergeProposalAdmission(ctx, runtime.token, runtime.instanceID(), proposalID, previewSHA, attemptID); relErr != nil {
				return errors.Join(err, fmt.Errorf("release apply admission: %w", relErr))
			}
			return err
		}

		result, applyErr := engine.ApplyMerge(revision, proposal, managed)
		if applyErr != nil {
			// Release Control admission ONLY if the local file is proven unchanged
			// (still at base digest or stale before any write). Never release on
			// an uncertain local effect.
			if errors.Is(applyErr, harnesssync.ErrStaleMergeProposal) || errors.Is(applyErr, harnesssync.ErrApprovalRequired) {
				if curSHA, rErr := engine.ReadManagedFileSHA256(target.TargetPath); rErr == nil && curSHA != expectedSHA {
					if _, relErr := runtime.client.ReleaseMergeProposalAdmission(ctx, runtime.token, runtime.instanceID(), proposalID, previewSHA, attemptID); relErr != nil {
						return errors.Join(applyErr, fmt.Errorf("release apply admission: %w", relErr))
					}
					_ = updateOwned("released", "")
				}
			}
			return applyErr
		}
		appliedSHA, err := engine.ReadManagedFileSHA256(target.TargetPath)
		if err != nil {
			return fmt.Errorf("verify applied merge target %s: %w", target.TargetPath, err)
		}
		if appliedSHA != expectedSHA {
			return fmt.Errorf("%w: applied target %s digest %s does not match expected %s",
				harnesssync.ErrStaleMergeProposal, target.TargetPath, appliedSHA, expectedSHA)
		}
		if err := saveManagedState(ctx, runtime.store, revision, result.State); err != nil {
			return err
		}
		if err := updateOwned("applied_local", appliedSHA); err != nil {
			return err
		}
	}

	applied, err := runtime.client.MarkMergeProposalApplied(ctx, runtime.token, runtime.instanceID(), proposalID, previewSHA, attemptID)
	if err != nil {
		return err
	}

	_ = updateOwned("acked", expectedSHA)
	target.State = applied.State
	target.AppliedAt = utcNow()
	if err := runtime.store.SaveProposal(ctx, *target); err != nil {
		return err
	}
	_, writeErr := fmt.Fprintf(stdout, "applied merge proposal %s to %s\n", proposalID, target.TargetPath)
	return writeErr
}

// reconcileStalePriorMergeIntent performs authoritative Control readback and
// release checks when an un-released local journal row exists for an older
// preview digest (`prior.PreviewSHA256 != currentPreviewSHA`) under the same
// proposal ID. Caller MUST already hold the exclusive OS lock for proposalID.
func reconcileStalePriorMergeIntent(
	ctx context.Context,
	runtime *daemonRuntime,
	engine *harnesssync.Engine,
	proposalID, currentPreviewSHA string,
	prior *state.MergeApplyIntent,
) error {
	if prior == nil {
		return state.ErrMergeApplyInFlight
	}
	// First ask Control for authoritative status of the CURRENT preview digest
	// (read-only, admit=false). If Control already holds currentPreviewSHA as
	// `pending` or `consented`, Control's submit_proposal already proved no
	// active admission for the superseded preview A remained when preview B was
	// accepted (Control rejects replacing an admitted preview with
	// :proposal_apply_in_flight).
	if status, err := runtime.client.MergeProposalStatus(ctx, runtime.token, runtime.instanceID(), proposalID, currentPreviewSHA); err == nil {
		if status.PreviewSHA256 == "" || status.PreviewSHA256 == currentPreviewSHA {
			switch status.State {
			case "pending", "consented":
				return runtime.store.ClearStaleMergeApplyIntent(ctx, proposalID, prior.PreviewSHA256, prior.AttemptID)
			}
		}
	} else {
		// If Control says preview mismatch / not found for currentPreviewSHA,
		// check whether Control still holds prior.PreviewSHA256 and attempt an
		// explicit release ONLY if we can prove the prior write never landed.
		var apiErr *control.APIError
		if !errors.As(err, &apiErr) || (apiErr.Code != "merge_proposal_preview_mismatch" && apiErr.Code != "merge_proposal_not_found") {
			return fmt.Errorf("%w: authoritative readback failed for prior attempt %s: %v", state.ErrMergeApplyInFlight, prior.AttemptID, err)
		}
	}

	// Fallback: Control did not confirm currentPreviewSHA is active; check if
	// prior's local write never landed, then release prior.AttemptID on Control.
	if prior.Outcome == "applied_local" || prior.Outcome == "acked" {
		return state.ErrMergeApplyInFlight
	}
	if prior.ExpectedContentSHA256 != "" && prior.TargetPath != "" {
		if curSHA, rErr := engine.ReadManagedFileSHA256(prior.TargetPath); rErr != nil || curSHA == prior.ExpectedContentSHA256 {
			return state.ErrMergeApplyInFlight
		}
	}
	if _, relErr := runtime.client.ReleaseMergeProposalAdmission(ctx, runtime.token, runtime.instanceID(), proposalID, prior.PreviewSHA256, prior.AttemptID); relErr != nil {
		var apiErr *control.APIError
		if !errors.As(relErr, &apiErr) || (apiErr.Code != "merge_proposal_preview_mismatch" && apiErr.Code != "merge_proposal_not_found") {
			return fmt.Errorf("%w: prior preview %s release failed: %v", state.ErrMergeApplyInFlight, prior.PreviewSHA256, relErr)
		}
	}
	return runtime.store.ClearStaleMergeApplyIntent(ctx, proposalID, prior.PreviewSHA256, prior.AttemptID)
}
