//go:build linux && amd64

package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"golang.org/x/sys/unix"
)

// PromoteLinuxClone imports a proposed commit only after an issued normal v2
// release proves stopped-and-removed containment. The App must first bind that
// release to this RunKey/fence with Store readback; the release itself carries
// no RunKey. Candidate bytes are read only through the checkout-receipt inode.
func (manager *Manager) PromoteLinuxClone(ctx context.Context, grant authority.LinuxCloneGrant, checkout authority.LinuxCloneCheckoutReceipt, candidate authority.LinuxClonePromotionIntent, release platform.LinuxCgroupV2Release) (result authority.LinuxClonePromotionReceipt, resultErr error) {
	if manager == nil {
		return authority.LinuxClonePromotionReceipt{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion context is nil")
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := grant.Validate(); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := validateLinuxCloneCheckoutReceipt(grant, checkout); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := validateLinuxClonePromotionIntent(grant.Intent, candidate); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := validateLinuxCloneRelease(release); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	binding, repository, err := manager.linuxCloneBinding(grant.Intent)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := verifyLinuxCloneGrant(ctx, repository, binding, grant); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	target, err := openLinuxCloneTarget(grant.Intent, checkout, binding.Root)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("open stopped Linux clone target: %w", err)
	}
	defer target.close()
	scratchParentFD, _, err := openLinuxCloneSeedParent(binding.SeedRoot, grant.Intent.SeedPath, false)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("open A-owned Linux clone scratch parent: %w", err)
	}
	defer unix.Close(scratchParentFD)

	quarantine, err := createLinuxCloneQuarantine(ctx, target, filepath.Dir(grant.Intent.SeedPath), grant.Intent, len(grant.Intent.BaseCommit))
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("copy stopped Linux clone objects to A-only quarantine: %w", err)
	}
	keepScratch := false
	defer func() {
		if keepScratch {
			return
		}
		if err := removeLinuxClonePromotionScratch(context.WithoutCancel(ctx), scratchParentFD, grant.Intent); err != nil {
			result = authority.LinuxClonePromotionReceipt{}
			resultErr = errors.Join(resultErr, fmt.Errorf("remove exact A-only Linux clone promotion scratch: %w", err))
		}
	}()
	if err := verifyLinuxCloneTargetStillBound(target); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := verifyLinuxCloneCandidate(ctx, quarantine, grant.Intent.BaseCommit, candidate.Commit); err != nil {
		if errors.Is(err, ErrLinuxCloneProcessUnresolved) {
			keepScratch = true
		}
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("validate proposed Linux clone commit: %w", err)
	}
	treeDigest, err := linuxCloneTreeDigest(ctx, quarantine, candidate.Commit)
	if err != nil {
		if errors.Is(err, ErrLinuxCloneProcessUnresolved) {
			keepScratch = true
		}
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("digest proposed Linux clone tree: %w", err)
	}
	if treeDigest != candidate.TreeDigest {
		return authority.LinuxClonePromotionReceipt{}, errors.New("proposed Linux clone tree differs from its durable promotion intent")
	}
	if err := verifyLinuxCloneTargetStillBound(target); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := importLinuxCloneCandidate(ctx, repository, quarantine, candidate.Commit); err != nil {
		if errors.Is(err, ErrLinuxCloneProcessUnresolved) {
			keepScratch = true
		}
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("import validated Linux clone objects into A source: %w", err)
	}
	receipt, err := promoteLinuxCloneRef(ctx, repository, grant.Intent, candidate.Commit, treeDigest)
	if err != nil {
		if errors.Is(err, ErrLinuxCloneProcessUnresolved) {
			keepScratch = true
		}
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if receipt.Commit != candidate.Commit || receipt.TreeDigest != candidate.TreeDigest {
		return authority.LinuxClonePromotionReceipt{}, errors.New("A promotion ref readback differs from its durable candidate intent")
	}
	return receipt, nil
}

// ReadExistingLinuxClonePromotion reconciles only a ref that an exact
// Store-reserved candidate intent could have created. It never adopts an
// arbitrary A ref and never reads B's Target; the App supplies fresh journal
// readback and either the live issued release or its durable clear tombstone.
// It leaves run-bound A scratch untouched; the later fenced normal cleanup
// retires only exact nonce-derived scratch names.
func (manager *Manager) ReadExistingLinuxClonePromotion(ctx context.Context, intent authority.LinuxCloneIntent, candidate authority.LinuxClonePromotionIntent, journal state.RunJournal, release platform.LinuxCgroupV2Release) (authority.LinuxClonePromotionReceipt, error) {
	if manager == nil {
		return authority.LinuxClonePromotionReceipt{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion readback context is nil")
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := intent.Validate(); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := validateLinuxClonePromotionIntent(intent, candidate); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := validateLinuxClonePromotionReadbackJournal(intent, candidate, journal, release); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	binding, repository, err := manager.linuxCloneBinding(intent)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	grant := authority.LinuxCloneGrant{Intent: intent.Clone(), Seed: journal.LinuxCloneSeedReceipt.Clone()}
	if err := verifyLinuxCloneGrant(ctx, repository, binding, grant); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	ref, err := authority.LinuxClonePromotionRef(intent.RunID, intent.Generation)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, ref); err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("A promotion ref lock is unresolved: %w", err)
	}
	objectID, err := linuxCloneRefValue(ctx, repository, ref)
	if errors.Is(err, errLinuxCloneRefMissing) {
		if journal.LinuxClonePromotionReceipt != nil {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Store has a promotion receipt but the A promotion ref is absent")
		}
		return authority.LinuxClonePromotionReceipt{}, ErrLinuxClonePromotionRefMissing
	}
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("read deterministic A promotion ref: %w", err)
	}
	if objectID != candidate.Commit {
		return authority.LinuxClonePromotionReceipt{}, errors.New("deterministic A promotion ref differs from the reserved candidate commit")
	}
	if err := verifyLinuxCloneRef(ctx, repository, ref, candidate.Commit); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := verifyLinuxCloneCandidate(ctx, repository, intent.BaseCommit, candidate.Commit); err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("verify existing A promotion graph and ancestry: %w", err)
	}
	treeDigest, err := linuxCloneTreeDigest(ctx, repository, candidate.Commit)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if treeDigest != candidate.TreeDigest {
		return authority.LinuxClonePromotionReceipt{}, errors.New("existing A promotion ref tree digest differs from the reserved candidate")
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, ref); err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("A promotion ref lock appeared during readback: %w", err)
	}
	finalObjectID, err := linuxCloneRefValue(ctx, repository, ref)
	if err != nil || finalObjectID != candidate.Commit {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("A promotion ref changed during exact graph/tree readback: %w", linuxCloneErrorOr(err, errors.New("promotion ref object changed")))
	}
	receipt := authority.LinuxClonePromotionReceipt{
		Version: authority.LinuxCloneVersion, Commit: candidate.Commit, TreeDigest: treeDigest, Ref: ref,
	}
	if err := receipt.Validate(); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if journal.LinuxClonePromotionReceipt != nil && !journal.LinuxClonePromotionReceipt.Equal(receipt) {
		return authority.LinuxClonePromotionReceipt{}, errors.New("existing A promotion ref differs from the Store receipt")
	}
	return receipt, nil
}

func validateLinuxClonePromotionIntent(intent authority.LinuxCloneIntent, candidate authority.LinuxClonePromotionIntent) error {
	if err := candidate.Validate(); err != nil {
		return err
	}
	if candidate.ResourceID != intent.ResourceID || len(candidate.Commit) != len(intent.BaseCommit) {
		return errors.New("Linux clone promotion intent differs from the admitted resource or object format")
	}
	return nil
}

func validateLinuxClonePromotionReadbackJournal(intent authority.LinuxCloneIntent, candidate authority.LinuxClonePromotionIntent, journal state.RunJournal, release platform.LinuxCgroupV2Release) error {
	key := state.RunKey{RunID: intent.RunID, Generation: intent.Generation}
	fence := journal.Fence()
	if journal.Key() != key || fence.Generation != key.Generation || fence.RuntimeID == "" || fence.RuntimeEpoch <= 0 || fence.ClaimID == "" || fence.LeaseToken == "" {
		return errors.New("Linux clone promotion readback has a stale RunKey or fence")
	}
	if journal.LinuxCloneIntent == nil || !journal.LinuxCloneIntent.Equal(intent) ||
		journal.WorkspacePath != intent.Target || journal.WorkspaceBindingKey != intent.BindingKey ||
		journal.LinuxCloneSeedReceipt == nil || journal.LinuxCloneCheckoutReceipt == nil ||
		journal.LinuxClonePromotionIntent == nil || !journal.LinuxClonePromotionIntent.Equal(candidate) ||
		journal.LinuxCloneAbortPending || journal.LinuxCloneAbortProof != nil || journal.ContainmentCgroupPreGateReleaseProof != nil {
		return errors.New("RunJournal does not contain the exact Linux clone promotion intent and checkout")
	}
	grant := authority.LinuxCloneGrant{Intent: intent, Seed: *journal.LinuxCloneSeedReceipt}
	if err := grant.Validate(); err != nil {
		return err
	}
	if err := validateLinuxCloneCheckoutReceipt(grant, *journal.LinuxCloneCheckoutReceipt); err != nil {
		return err
	}
	releaseProof, issued := release.Snapshot()
	if issued {
		if err := validateLinuxCloneRelease(release); err != nil {
			return err
		}
		if journal.ContainmentAuthority != nil {
			if journal.ContainmentAuthority.Version != authority.SupervisorVersionV2 ||
				journal.ContainmentAuthority.StopReceipt == nil || !journal.ContainmentAuthority.StopReceipt.ValidFor(*journal.ContainmentAuthority) ||
				!releaseProof.ValidForSupervisor(*journal.ContainmentAuthority) {
				return errors.New("issued release does not match the journal-bound v2 stop receipt")
			}
		} else if journal.ContainmentCgroupReleaseProof == nil || !journal.ContainmentCgroupReleaseProof.Equal(releaseProof) {
			return errors.New("issued release has no matching Store authority or clear tombstone")
		}
		if journal.ContainmentCgroupReleaseProof != nil && !journal.ContainmentCgroupReleaseProof.Equal(releaseProof) {
			return errors.New("issued release differs from the durable release tombstone")
		}
		return nil
	}
	durable := journal.ContainmentCgroupReleaseProof
	if durable == nil || durable.Validate() != nil || durable.Version != authority.SupervisorHandoffVersionV2 ||
		durable.StopReceipt == nil || journal.HasProcessDetails() || journal.HasPendingContainment() || journal.ContainmentUnproven {
		return errors.New("promotion-ref replay requires an issued release or exact durable v2 release tombstone")
	}
	return nil
}

func validateLinuxCloneRelease(release platform.LinuxCgroupV2Release) error {
	proof, issued := release.Snapshot()
	if !issued || proof.Validate() != nil || proof.Version != authority.SupervisorHandoffVersionV2 ||
		proof.Status != "released" || proof.OwnerKind != authority.OwnerKindLinuxHelper || proof.StopReceipt == nil ||
		proof.CgroupIdentity == nil || (proof.LeafDisposition != authority.LinuxCgroupLeafRemoved && proof.LeafDisposition != authority.LinuxCgroupLeafAbsentAfterReceipt) {
		return errors.New("Linux clone promotion requires an issued normal v2 stop-and-release proof")
	}
	return nil
}

func verifyLinuxClonePromotion(ctx context.Context, repository string, intent authority.LinuxCloneIntent, receipt authority.LinuxClonePromotionReceipt) error {
	if err := receipt.Validate(); err != nil {
		return err
	}
	if len(receipt.Commit) != len(intent.BaseCommit) {
		return errors.New("promoted Linux clone commit uses a different object format from the base")
	}
	expectedRef, err := authority.LinuxClonePromotionRef(intent.RunID, intent.Generation)
	if err != nil {
		return err
	}
	if receipt.Ref != expectedRef {
		return errors.New("Linux clone promotion receipt names a different RunKey ref")
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, receipt.Ref); err != nil {
		return fmt.Errorf("promoted Linux clone ref lock is unresolved: %w", err)
	}
	if err := verifyLinuxCloneRef(ctx, repository, receipt.Ref, receipt.Commit); err != nil {
		return fmt.Errorf("verify promoted Linux clone ref: %w", err)
	}
	digest, err := linuxCloneTreeDigest(ctx, repository, receipt.Commit)
	if err != nil {
		return err
	}
	if digest != receipt.TreeDigest {
		return errors.New("promoted Linux clone tree digest differs from its State receipt")
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, receipt.Ref); err != nil {
		return fmt.Errorf("promoted Linux clone ref lock appeared during tree readback: %w", err)
	}
	finalObjectID, err := linuxCloneRefValue(ctx, repository, receipt.Ref)
	if err != nil || finalObjectID != receipt.Commit {
		return fmt.Errorf("promoted Linux clone ref changed during exact readback: %w", linuxCloneErrorOr(err, errors.New("promotion ref object changed")))
	}
	return nil
}

func promoteLinuxCloneRef(ctx context.Context, repository string, intent authority.LinuxCloneIntent, commit, treeDigest string) (authority.LinuxClonePromotionReceipt, error) {
	ref, err := authority.LinuxClonePromotionRef(intent.RunID, intent.Generation)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, ref); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := verifyLinuxCloneRef(ctx, repository, ref, commit); err == nil {
		digest, digestErr := linuxCloneTreeDigest(ctx, repository, commit)
		if digestErr != nil {
			return authority.LinuxClonePromotionReceipt{}, digestErr
		}
		if digest != treeDigest {
			return authority.LinuxClonePromotionReceipt{}, errors.New("replayed promotion ref has a different verified tree digest")
		}
		return authority.LinuxClonePromotionReceipt{Version: authority.LinuxCloneVersion, Commit: commit, TreeDigest: digest, Ref: ref}, nil
	} else if !errors.Is(err, errLinuxCloneRefMissing) {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	zero := strings.Repeat("0", len(commit))
	_, updateErr := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git ref output exceeds limit"), "update-ref", "--no-deref", ref, commit, zero)
	if updateErr != nil {
		if errors.Is(updateErr, ErrLinuxCloneProcessUnresolved) {
			return authority.LinuxClonePromotionReceipt{}, updateErr
		}
		if err := verifyLinuxCloneRef(ctx, repository, ref, commit); err != nil {
			return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("compare-create A-owned Linux clone promotion ref: %w", updateErr)
		}
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, ref); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if err := verifyLinuxCloneRef(ctx, repository, ref, commit); err != nil {
		return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("read back A-owned Linux clone promotion ref: %w", err)
	}
	digest, err := linuxCloneTreeDigest(ctx, repository, commit)
	if err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	if digest != treeDigest {
		return authority.LinuxClonePromotionReceipt{}, errors.New("A source tree changed while promoting Linux clone commit")
	}
	receipt := authority.LinuxClonePromotionReceipt{Version: authority.LinuxCloneVersion, Commit: commit, TreeDigest: digest, Ref: ref}
	if err := receipt.Validate(); err != nil {
		return authority.LinuxClonePromotionReceipt{}, err
	}
	return receipt, nil
}

func importLinuxCloneCandidate(ctx context.Context, repository, quarantine, commit string) error {
	ref := "refs/heads/symmetry/clone-v2/candidate"
	zero := strings.Repeat("0", len(commit))
	if _, err := linuxCloneGitOutput(ctx, quarantine, 4096, errors.New("Git ref output exceeds limit"), "update-ref", "--no-deref", ref, commit, zero); err != nil {
		return fmt.Errorf("pin candidate in A-only quarantine: %w", err)
	}
	_, err := linuxCloneGitOutput(ctx, repository, 64<<10, errors.New("Git fetch output exceeds limit"),
		"fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance", quarantine, ref)
	if err != nil {
		return err
	}
	resolved, err := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git object ID output exceeds limit"), "rev-parse", "--verify", commit+"^{commit}")
	if err != nil || strings.TrimSpace(string(resolved)) != commit {
		return fmt.Errorf("verify imported Linux clone commit: %w", linuxCloneErrorOr(err, errors.New("source resolved a different commit")))
	}
	return nil
}

func verifyLinuxCloneCandidate(ctx context.Context, quarantine, baseCommit, proposedCommit string) error {
	resolved, err := linuxCloneGitOutput(ctx, quarantine, 4096, errors.New("Git object ID output exceeds limit"), "rev-parse", "--verify", proposedCommit+"^{commit}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(resolved)) != proposedCommit {
		return errors.New("quarantine resolved a different proposed commit")
	}
	typeOutput, err := linuxCloneGitOutput(ctx, quarantine, 128, errors.New("Git object type output exceeds limit"), "cat-file", "-t", proposedCommit)
	if err != nil || strings.TrimSpace(string(typeOutput)) != "commit" {
		return fmt.Errorf("proposed object is not a commit: %w", linuxCloneErrorOr(err, errors.New("object type differs")))
	}
	if _, err := linuxCloneGitOutput(ctx, quarantine, 128<<10, errors.New("Git fsck output exceeds limit"), "fsck", "--full", "--strict", "--no-reflogs", proposedCommit); err != nil {
		return fmt.Errorf("verify complete candidate object graph: %w", err)
	}
	_, err = linuxCloneGitOutput(ctx, quarantine, 128, errors.New("Git ancestry output exceeds limit"), "merge-base", "--is-ancestor", baseCommit, proposedCommit)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if exitCode, ok := linuxCloneExitCode(err); ok && exitCode == 1 {
			return errors.New("proposed Linux clone commit is not descended from its admitted base")
		}
		return fmt.Errorf("verify admitted base ancestry: %w", err)
	}
	return nil
}
