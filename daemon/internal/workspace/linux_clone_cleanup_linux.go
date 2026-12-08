//go:build linux && amd64

package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"golang.org/x/sys/unix"
)

// RemoveLinuxCloneTarget performs only the ROOT-owned B effect. A first effect
// requires the original checkout inode to be present and pinned; ENOENT without
// an exact Store-persisted removal proof is unresolved, never success. A prior
// proof permits only a read-only absence replay.
func (manager *Manager) RemoveLinuxCloneTarget(ctx context.Context, grant authority.LinuxCloneGrant, checkout authority.LinuxCloneCheckoutReceipt, journal state.RunJournal, deleter LinuxCloneTargetDeleter) (result authority.LinuxCloneTargetRemovalProof, resultErr error) {
	if manager == nil {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("Linux clone target-removal context is nil")
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, err
	}
	if err := grant.Validate(); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, err
	}
	if err := validateLinuxCloneCheckoutReceipt(grant, checkout); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, err
	}
	cleanupIntent, _, storedProof, err := validateLinuxCloneCleanupJournal(grant, checkout, journal)
	if err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, err
	}
	binding, _, err := manager.linuxCloneBinding(grant.Intent)
	if err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, err
	}
	if binding.Root != cleanupIntent.RootPath {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("cleanup intent B root differs from the configured clone root")
	}
	target, err := openLinuxCloneCleanupTarget(ctx, binding.Root, grant.Intent.Target, checkout)
	if err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("pin exact B clone cleanup target: %w", err)
	}
	defer func() {
		if closeErr := target.close(); closeErr != nil {
			result = authority.LinuxCloneTargetRemovalProof{}
			resultErr = errors.Join(resultErr, fmt.Errorf("close pinned B clone cleanup descriptors: %w", closeErr))
		}
	}()
	if storedProof != nil {
		if err := validateLinuxCloneTargetRemovalProof(*storedProof, cleanupIntent, target); err != nil {
			return authority.LinuxCloneTargetRemovalProof{}, err
		}
		if target.targetFD >= 0 {
			return authority.LinuxCloneTargetRemovalProof{}, errors.New("B target reappeared after its durable removal proof")
		}
		if err := target.verifyAbsent(ctx); err != nil {
			return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("reverify B target absence from exact stored proof: %w", err)
		}
		return storedProof.Clone(), nil
	}
	if deleter == nil {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("Linux clone target removal requires the authenticated ROOT deleter")
	}
	if target.targetFD < 0 {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("B target is absent without an exact stored inode-removal proof")
	}
	if err := target.verifyRootPinned(ctx); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, err
	}
	targetProof, err := deleter(ctx, target.rootFD, target.targetFD, grant.Clone(), cleanupIntent.Clone(), nil)
	if err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("trusted root B clone deletion is unresolved: %w", err)
	}
	if err := validateLinuxCloneTargetRemovalProof(targetProof, cleanupIntent, target); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("trusted root returned an invalid B removal proof: %w", err)
	}
	var pinnedTarget unix.Stat_t
	if err := unix.Fstat(target.targetFD, &pinnedTarget); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("recheck original pinned B inode after root removal: %w", err)
	}
	if uint64(pinnedTarget.Dev) != checkout.TargetDevice || uint64(pinnedTarget.Ino) != checkout.TargetInode ||
		pinnedTarget.Mode&unix.S_IFMT != unix.S_IFDIR || pinnedTarget.Nlink != 0 {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("root effect did not remove the original pinned B checkout inode")
	}
	if err := target.verifyAbsent(ctx); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("independently verify B target absence after root cleanup: %w", err)
	}
	if err := target.closeTarget(); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("close removed B target O_PATH pin: %w", err)
	}
	return targetProof.Clone(), nil
}

// CleanupLinuxClone retires A-owned material only after the exact ROOT proof
// has been persisted in the pending RunJournal. A completed-proof replay is
// read-only and never repeats the B effect.
func (manager *Manager) CleanupLinuxClone(ctx context.Context, grant authority.LinuxCloneGrant, checkout authority.LinuxCloneCheckoutReceipt, journal state.RunJournal) (result authority.LinuxCloneCleanupProof, resultErr error) {
	if manager == nil {
		return authority.LinuxCloneCleanupProof{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return authority.LinuxCloneCleanupProof{}, errors.New("Linux clone cleanup context is nil")
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	if err := grant.Validate(); err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	if err := validateLinuxCloneCheckoutReceipt(grant, checkout); err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	cleanupIntent, completed, storedProof, err := validateLinuxCloneCleanupJournal(grant, checkout, journal)
	if err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	if storedProof == nil {
		return authority.LinuxCloneCleanupProof{}, errors.New("A cleanup requires the exact Store-persisted ROOT target-removal proof")
	}
	binding, repository, err := manager.linuxCloneBinding(grant.Intent)
	if err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	if binding.Root != cleanupIntent.RootPath {
		return authority.LinuxCloneCleanupProof{}, errors.New("cleanup intent B root differs from the configured clone root")
	}
	if err := verifyLinuxCloneSource(ctx, repository); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("validate A-owned Git source for cleanup: %w", err)
	}
	if err := verifyLinuxCloneBase(ctx, repository, grant.Intent); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("verify A-owned Linux clone base for cleanup: %w", err)
	}
	if err := verifyLinuxClonePromotion(ctx, repository, grant.Intent, cleanupIntent.PromotionReceipt); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("verify retained A promotion ref before cleanup: %w", err)
	}
	target, err := openLinuxCloneCleanupTarget(ctx, binding.Root, grant.Intent.Target, checkout)
	if err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("pin exact B clone cleanup target: %w", err)
	}
	defer func() {
		if closeErr := target.close(); closeErr != nil {
			result = authority.LinuxCloneCleanupProof{}
			resultErr = errors.Join(resultErr, fmt.Errorf("close pinned B clone cleanup descriptors: %w", closeErr))
		}
	}()
	if uint64(target.rootInfo.Dev) != storedProof.RootDevice || uint64(target.rootInfo.Ino) != storedProof.RootInode {
		return authority.LinuxCloneCleanupProof{}, errors.New("stored ROOT removal proof belongs to a different pinned B root")
	}
	if target.targetFD >= 0 {
		return authority.LinuxCloneCleanupProof{}, errors.New("B target reappeared after the exact stored ROOT removal proof")
	}
	if err := target.verifyAbsent(ctx); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("verify absent B target from exact stored ROOT proof: %w", err)
	}
	parentFD, seedName, err := openLinuxCloneSeedParent(binding.SeedRoot, grant.Intent.SeedPath, false)
	if err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("open exact A seed/scratch parent for cleanup: %w", err)
	}
	defer func() {
		if closeErr := unix.Close(parentFD); closeErr != nil {
			result = authority.LinuxCloneCleanupProof{}
			resultErr = errors.Join(resultErr, fmt.Errorf("close A seed/scratch parent: %w", closeErr))
		}
	}()
	scratch, err := inspectLinuxCloneScratchEntries(ctx, parentFD, grant.Intent)
	if err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("inspect exact A clone scratch before cleanup: %w", err)
	}
	seedPresent, err := verifyLinuxCloneCleanupSeedFile(ctx, repository, parentFD, seedName, cleanupIntent)
	if err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("verify exact A seed before cleanup: %w", err)
	}
	if err := verifyLinuxCloneCleanupBaseRef(ctx, repository, cleanupIntent); err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	if completed {
		if seedPresent {
			return authority.LinuxCloneCleanupProof{}, errors.New("completed cleanup proof does not match a present A seed")
		}
		if err := requireLinuxCloneRefLockAbsent(ctx, repository, cleanupIntent.BaseRef); err != nil {
			return authority.LinuxCloneCleanupProof{}, err
		}
		if err := requireLinuxCloneRefAbsent(ctx, repository, cleanupIntent.BaseRef); err != nil {
			return authority.LinuxCloneCleanupProof{}, fmt.Errorf("verify completed base ref absence: %w", err)
		}
		if scratch.seedTemp || scratch.quarantine || scratch.template {
			return authority.LinuxCloneCleanupProof{}, errors.New("completed cleanup proof does not match present A scratch")
		}
		if err := verifyLinuxClonePromotion(ctx, repository, grant.Intent, cleanupIntent.PromotionReceipt); err != nil {
			return authority.LinuxCloneCleanupProof{}, fmt.Errorf("reverify retained A promotion ref: %w", err)
		}
		return journal.LinuxCloneCleanupProof.Clone(), nil
	}
	if err := removeLinuxCloneCleanupSeed(ctx, repository, parentFD, seedName, cleanupIntent); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("remove exact A-owned seed after stored ROOT proof: %w", err)
	}
	if err := removeLinuxCloneBaseRefExact(ctx, repository, cleanupIntent.BaseRef, grant.Intent.BaseCommit); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("compare-delete exact A base ref: %w", err)
	}
	if err := removeLinuxCloneCleanupScratch(ctx, parentFD, grant.Intent); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("retire exact A clone scratch: %w", err)
	}
	if seedPresent, err := verifyLinuxCloneCleanupSeedFile(ctx, repository, parentFD, seedName, cleanupIntent); err != nil || seedPresent {
		return authority.LinuxCloneCleanupProof{}, errors.Join(errors.New("A clone seed absence readback failed"), err)
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, cleanupIntent.BaseRef); err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	if err := requireLinuxCloneRefAbsent(ctx, repository, cleanupIntent.BaseRef); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("verify A base ref absence: %w", err)
	}
	remainingScratch, err := inspectLinuxCloneScratchEntries(ctx, parentFD, grant.Intent)
	if err != nil {
		return authority.LinuxCloneCleanupProof{}, err
	}
	if remainingScratch.seedTemp || remainingScratch.quarantine || remainingScratch.template {
		return authority.LinuxCloneCleanupProof{}, errors.New("A clone scratch remains after cleanup")
	}
	if err := verifyLinuxClonePromotion(ctx, repository, grant.Intent, cleanupIntent.PromotionReceipt); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("reverify retained A promotion ref after cleanup: %w", err)
	}
	if err := target.verifyAbsent(ctx); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("reverify B target absence after A cleanup: %w", err)
	}
	proof := authority.LinuxCloneCleanupProof{
		Version: authority.LinuxCloneVersion, Intent: cleanupIntent.Clone(),
		TargetRemovalProof: storedProof.Clone(), SeedAbsent: true, BaseRefAbsent: true,
		ScratchAbsent: true, PromotionRefPresent: true,
	}
	if err := proof.Validate(); err != nil {
		return authority.LinuxCloneCleanupProof{}, fmt.Errorf("validate final Linux clone cleanup proof: %w", err)
	}
	return proof, nil
}

// AbortLinuxCloneBeforeCheckout returns a no-target cleanup proof only after
// the caller has durably fenced every possible clone producer in State. The
// optional seed and at most one cgroup proof must be exact Store readbacks.
// It removes only this intent's nonce-bound partial seed temp; other scratch
// remains unresolved.
// A normal release proves stopped containment, not that B never ran, and never
// authorizes this no-checkout cleanup path. This method never writes State.
func (manager *Manager) AbortLinuxCloneBeforeCheckout(ctx context.Context, intent authority.LinuxCloneIntent, seedReceipt *authority.LinuxCloneSeedReceipt, preGateRelease *authority.LinuxCgroupPreGateReleaseProof, cgroupAbortProof *authority.LinuxCgroupReservationAbortProof, normalRelease *authority.SupervisorHandoffReleaseProof) (authority.LinuxCloneAbortProof, error) {
	if manager == nil {
		return authority.LinuxCloneAbortProof{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return authority.LinuxCloneAbortProof{}, errors.New("Linux clone abort context is nil")
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxCloneAbortProof{}, err
	}
	binding, repository, err := manager.linuxCloneBinding(intent)
	if err != nil {
		return authority.LinuxCloneAbortProof{}, err
	}
	if seedReceipt != nil && (seedReceipt.Validate() != nil || seedReceipt.BaseCommit != intent.BaseCommit) {
		return authority.LinuxCloneAbortProof{}, errors.New("Store-bound Linux clone seed receipt differs from the abort intent")
	}
	if preGateRelease != nil && preGateRelease.Validate() != nil {
		return authority.LinuxCloneAbortProof{}, errors.New("Store-bound pre-gate release proof is invalid")
	}
	if cgroupAbortProof != nil && cgroupAbortProof.Validate() != nil {
		return authority.LinuxCloneAbortProof{}, errors.New("Store-bound cgroup abort proof is invalid")
	}
	if normalRelease != nil && (normalRelease.Validate() != nil || normalRelease.Version != authority.SupervisorHandoffVersionV2 ||
		normalRelease.Status != "released" || normalRelease.StopReceipt == nil ||
		(normalRelease.LeafDisposition != authority.LinuxCgroupLeafRemoved && normalRelease.LeafDisposition != authority.LinuxCgroupLeafAbsentAfterReceipt)) {
		return authority.LinuxCloneAbortProof{}, errors.New("Store-bound normal Linux v2 release proof is invalid")
	}
	proofInputs := 0
	for _, present := range []bool{preGateRelease != nil, cgroupAbortProof != nil, normalRelease != nil} {
		if present {
			proofInputs++
		}
	}
	if proofInputs > 1 {
		return authority.LinuxCloneAbortProof{}, errors.New("Linux clone abort containment proofs are mutually exclusive")
	}
	if normalRelease != nil {
		return authority.LinuxCloneAbortProof{}, errors.New("normal Linux v2 release cannot authorize no-checkout abort because B may have executed")
	}
	if err := verifyLinuxCloneSource(ctx, repository); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("validate A-owned Git source for abort: %w", err)
	}
	if err := verifyLinuxCloneTargetAbsentUnderRoot(ctx, binding.Root, intent.Target); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("verify B target absent before clone abort: %w", err)
	}
	baseRef, err := authority.LinuxCloneBaseRef(intent.RunID, intent.Generation)
	if err != nil {
		return authority.LinuxCloneAbortProof{}, err
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, baseRef); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("A-owned base ref lock is unresolved before abort: %w", err)
	}
	promotionRef, err := authority.LinuxClonePromotionRef(intent.RunID, intent.Generation)
	if err != nil {
		return authority.LinuxCloneAbortProof{}, err
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, promotionRef); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("A-owned promotion ref lock is unresolved before abort: %w", err)
	}
	if err := requireLinuxCloneRefAbsent(ctx, repository, promotionRef); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("refuse precheckout abort with a promotion ref: %w", err)
	}
	if value, err := linuxCloneRefValue(ctx, repository, baseRef); err == nil {
		if value != intent.BaseCommit {
			return authority.LinuxCloneAbortProof{}, errors.New("refuse to remove a base ref that differs from the abort intent")
		}
		if err := verifyLinuxCloneRef(ctx, repository, baseRef, intent.BaseCommit); err != nil {
			return authority.LinuxCloneAbortProof{}, fmt.Errorf("verify A-owned base ref before abort: %w", err)
		}
	} else if !errors.Is(err, errLinuxCloneRefMissing) {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("read A-owned base ref before abort: %w", err)
	}
	if err := removeLinuxCloneSeedForAbort(ctx, repository, binding.SeedRoot, intent, baseRef, seedReceipt); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("remove exact A-owned Linux clone seed: %w", err)
	}
	if err := removeLinuxCloneBaseRefExact(ctx, repository, baseRef, intent.BaseCommit); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("remove exact A-owned Linux clone base ref: %w", err)
	}
	if err := requireLinuxCloneRefAbsent(ctx, repository, baseRef); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("verify A-owned base ref absent after abort: %w", err)
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, baseRef); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("verify A-owned base ref lock absent after abort: %w", err)
	}
	if err := requireLinuxCloneRefAbsent(ctx, repository, promotionRef); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("verify A-owned promotion ref absent after abort: %w", err)
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, promotionRef); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("verify A-owned promotion ref lock absent after abort: %w", err)
	}
	if err := verifyLinuxCloneTargetAbsentUnderRoot(ctx, binding.Root, intent.Target); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("verify B target absent after clone abort: %w", err)
	}
	proof := authority.LinuxCloneAbortProof{
		Version: authority.LinuxCloneVersion, Intent: intent.Clone(),
		SeedReceipt: cloneLinuxCloneSeedReceipt(seedReceipt),
		BaseRef:     baseRef, PromotionRef: promotionRef,
		TargetAbsent: true, SeedAbsent: true, BaseRefAbsent: true, PromotionRefAbsent: true,
	}
	if preGateRelease != nil {
		release := preGateRelease.Clone()
		proof.PreGateReleaseProof = &release
	}
	if cgroupAbortProof != nil {
		abortProof := cgroupAbortProof.Clone()
		proof.CgroupAbortProof = &abortProof
	}
	if err := proof.Validate(); err != nil {
		return authority.LinuxCloneAbortProof{}, fmt.Errorf("validate Linux clone no-target proof: %w", err)
	}
	return proof, nil
}

func validateLinuxCloneCleanupJournal(grant authority.LinuxCloneGrant, checkout authority.LinuxCloneCheckoutReceipt, journal state.RunJournal) (authority.LinuxCloneCleanupIntent, bool, *authority.LinuxCloneTargetRemovalProof, error) {
	key := state.RunKey{RunID: grant.Intent.RunID, Generation: grant.Intent.Generation}
	fence := journal.Fence()
	if journal.Key() != key || fence.Generation != key.Generation || fence.RuntimeID == "" || fence.RuntimeEpoch <= 0 || fence.ClaimID == "" || fence.LeaseToken == "" {
		return authority.LinuxCloneCleanupIntent{}, false, nil, errors.New("RunJournal clone cleanup fence is incomplete")
	}
	if journal.LinuxCloneCleanupIntent == nil {
		return authority.LinuxCloneCleanupIntent{}, false, nil, errors.New("RunJournal has no durable Begin cleanup intent")
	}
	cleanupIntent, err := state.LinuxCloneCleanupIntentForJournal(journal)
	if err != nil {
		return authority.LinuxCloneCleanupIntent{}, false, nil, fmt.Errorf("validate immutable State cleanup intent: %w", err)
	}
	if cleanupIntent.Validate() != nil || !cleanupIntent.Intent.Equal(grant.Intent) ||
		!cleanupIntent.SeedReceipt.Equal(grant.Seed) || !cleanupIntent.CheckoutReceipt.Equal(checkout) ||
		journal.LinuxCloneIntent == nil || !journal.LinuxCloneIntent.Equal(grant.Intent) ||
		journal.LinuxCloneSeedReceipt == nil || !journal.LinuxCloneSeedReceipt.Equal(grant.Seed) ||
		journal.LinuxCloneCheckoutReceipt == nil || !journal.LinuxCloneCheckoutReceipt.Equal(checkout) ||
		journal.LinuxClonePromotionIntent == nil || !journal.LinuxClonePromotionIntent.Equal(cleanupIntent.PromotionIntent) ||
		journal.LinuxClonePromotionReceipt == nil || !journal.LinuxClonePromotionReceipt.Equal(cleanupIntent.PromotionReceipt) ||
		journal.ContainmentCgroupReleaseProof == nil || !journal.ContainmentCgroupReleaseProof.Equal(cleanupIntent.NormalReleaseProof) ||
		journal.ContainmentCgroupPreGateReleaseProof != nil || journal.LinuxCloneAbortPending || journal.LinuxCloneAbortProof != nil {
		return authority.LinuxCloneCleanupIntent{}, false, nil, errors.New("RunJournal clone authority does not match cleanup intent, grant, and checkout")
	}
	var targetRemovalProof *authority.LinuxCloneTargetRemovalProof
	if journal.LinuxCloneTargetRemovalProof != nil {
		proof := journal.LinuxCloneTargetRemovalProof.Clone()
		if proof.Validate() != nil || !proof.Intent.Equal(cleanupIntent) || proof.Disposition != authority.LinuxCloneTargetDispositionRemoved {
			return authority.LinuxCloneCleanupIntent{}, false, nil, errors.New("RunJournal target-removal proof differs from the exact cleanup intent")
		}
		targetRemovalProof = &proof
	}
	if journal.LinuxCloneCleanupPending {
		if journal.LinuxCloneCleanupProof != nil || !journal.LinuxCloneCleanupBeginEligible(key, fence) ||
			journal.WorkspacePath != grant.Intent.Target || journal.WorkspaceBindingKey != grant.Intent.BindingKey ||
			!journal.WorkspaceRecoveryRequired {
			return authority.LinuxCloneCleanupIntent{}, false, nil, errors.New("RunJournal does not contain the exact pending Begin cleanup readback")
		}
		return cleanupIntent, false, targetRemovalProof, nil
	}
	if targetRemovalProof == nil || journal.LinuxCloneCleanupProof == nil || journal.LinuxCloneCleanupProof.Validate() != nil ||
		!journal.LinuxCloneCleanupProof.TargetRemovalProof.Equal(*targetRemovalProof) ||
		!journal.LinuxCloneCleanupProof.Intent.Equal(cleanupIntent) || !journal.LinuxCloneCleanupEligible(key, fence) ||
		journal.WorkspacePath != "" || journal.WorkspaceRecoveryRequired {
		return authority.LinuxCloneCleanupIntent{}, false, nil, errors.New("RunJournal does not contain the exact completed cleanup readback")
	}
	return cleanupIntent, true, targetRemovalProof, nil
}

func validateLinuxCloneTargetRemovalProof(proof authority.LinuxCloneTargetRemovalProof, intent authority.LinuxCloneCleanupIntent, target *linuxCloneCleanupTarget) error {
	if target == nil || proof.Validate() != nil || !proof.Intent.Equal(intent) ||
		uint64(target.rootInfo.Dev) != proof.RootDevice || uint64(target.rootInfo.Ino) != proof.RootInode ||
		proof.TargetDevice != intent.CheckoutReceipt.TargetDevice || proof.TargetInode != intent.CheckoutReceipt.TargetInode ||
		proof.Disposition != authority.LinuxCloneTargetDispositionRemoved || !proof.TargetNlinkZero || !proof.BOwnedMountConfined {
		return errors.New("root target-removal receipt differs from the exact cleanup intent and pinned inode")
	}
	return nil
}

func matchesLinuxCloneCleanupSeedStat(info unix.Stat_t, receipt authority.LinuxCloneSeedReceipt) bool {
	return info.Mode&unix.S_IFMT == unix.S_IFREG && uint32(info.Uid) == uint32(os.Geteuid()) && info.Nlink == 1 &&
		info.Mode&0o022 == 0 && info.Mode&0o007 == 0 &&
		uint64(info.Dev) == receipt.Device && uint64(info.Ino) == receipt.Inode && info.Size == receipt.Size
}

func verifyLinuxCloneCleanupSeedFile(ctx context.Context, repository string, parentFD int, seedName string, intent authority.LinuxCloneCleanupIntent) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var named unix.Stat_t
	if err := unix.Fstatat(parentFD, seedName, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			return false, err
		}
		if err := verifyLinuxCloneSeedAbsent(parentFD, seedName); err != nil {
			return false, err
		}
		return false, nil
	}
	receipt, err := readLinuxCloneSeed(ctx, repository, parentFD, seedName, intent.Intent, intent.BaseRef, expectedLinuxCloneSeedDigest(&intent.SeedReceipt))
	if err != nil {
		return false, err
	}
	if !matchesLinuxCloneCleanupSeedStat(named, receipt) {
		return false, errors.New("A-owned seed name changed during cleanup receipt readback")
	}
	return true, nil
}

func removeLinuxCloneCleanupSeed(ctx context.Context, repository string, parentFD int, seedName string, intent authority.LinuxCloneCleanupIntent) error {
	present, err := verifyLinuxCloneCleanupSeedFile(ctx, repository, parentFD, seedName, intent)
	if err != nil || !present {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var before unix.Stat_t
	if err := unix.Fstatat(parentFD, seedName, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !matchesLinuxCloneCleanupSeedStat(before, intent.SeedReceipt) {
		return errors.New("A seed inode changed after exact receipt verification")
	}
	if err := unix.Unlinkat(parentFD, seedName, 0); err != nil {
		if absentErr := verifyLinuxCloneSeedAbsent(parentFD, seedName); absentErr == nil {
			if syncErr := unix.Fsync(parentFD); syncErr != nil {
				return fmt.Errorf("sync read-back A-owned seed removal: %w", syncErr)
			}
			return verifyLinuxCloneSeedAbsent(parentFD, seedName)
		}
		return err
	}
	if err := unix.Fsync(parentFD); err != nil {
		return fmt.Errorf("sync exact A-owned seed removal: %w", err)
	}
	return verifyLinuxCloneSeedAbsent(parentFD, seedName)
}

func verifyLinuxCloneCleanupBaseRef(ctx context.Context, repository string, intent authority.LinuxCloneCleanupIntent) error {
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, intent.BaseRef); err != nil {
		return fmt.Errorf("A base ref lock is unresolved before cleanup: %w", err)
	}
	value, err := linuxCloneRefValue(ctx, repository, intent.BaseRef)
	if errors.Is(err, errLinuxCloneRefMissing) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read A base ref before cleanup: %w", err)
	}
	if value != intent.Intent.BaseCommit {
		return errors.New("A base ref differs from the immutable cleanup intent")
	}
	if err := verifyLinuxCloneRef(ctx, repository, intent.BaseRef, intent.Intent.BaseCommit); err != nil {
		return fmt.Errorf("verify exact A base ref before cleanup: %w", err)
	}
	return nil
}

func cloneLinuxCloneSeedReceipt(receipt *authority.LinuxCloneSeedReceipt) *authority.LinuxCloneSeedReceipt {
	if receipt == nil {
		return nil
	}
	cloned := receipt.Clone()
	return &cloned
}

func removeLinuxCloneSeedForAbort(ctx context.Context, repository, seedRoot string, intent authority.LinuxCloneIntent, baseRef string, expected *authority.LinuxCloneSeedReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expected != nil && (expected.Validate() != nil || expected.BaseCommit != intent.BaseCommit) {
		return errors.New("Store-bound Linux clone seed receipt is invalid")
	}
	rootFD, _, err := openLinuxCloneOwnedDirPath(seedRoot)
	if err != nil {
		return fmt.Errorf("open A-owned seed root for abort: %w", err)
	}
	_ = unix.Close(rootFD)
	parentFD, name, err := openLinuxCloneSeedParent(seedRoot, intent.SeedPath, false)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(parentFD)
	temporaryName, err := linuxCloneSeedTempName(intent.Nonce)
	if err != nil {
		return err
	}
	temporaryExists, err := inspectLinuxCloneSeedTemporaries(ctx, parentFD, temporaryName)
	if err != nil {
		return fmt.Errorf("inspect A-owned seed directory for in-flight build: %w", err)
	}
	if temporaryExists {
		if err := removeLinuxCloneSeedTempChecked(parentFD, temporaryName, nil); err != nil {
			return fmt.Errorf("remove exact fenced A-owned Linux clone seed temp: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var namedBefore unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &namedBefore, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			if err := verifyLinuxCloneSeedAbsent(parentFD, name); err != nil {
				return err
			}
			remaining, err := inspectLinuxCloneSeedTemporaries(ctx, parentFD, temporaryName)
			if err != nil {
				return err
			}
			if remaining {
				return errors.New("exact fenced A-owned Linux clone seed temp reappeared during abort")
			}
			return nil
		}
		return err
	}
	receipt, err := readLinuxCloneSeed(ctx, repository, parentFD, name, intent, baseRef, expectedLinuxCloneSeedDigest(expected))
	if err != nil {
		return fmt.Errorf("verify A-owned seed before abort removal: %w", err)
	}
	if uint64(namedBefore.Dev) != receipt.Device || uint64(namedBefore.Ino) != receipt.Inode || namedBefore.Size != receipt.Size {
		return errors.New("A-owned seed name changed before abort removal")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(parentFD, name, 0); err != nil {
		if absentErr := verifyLinuxCloneSeedAbsent(parentFD, name); absentErr != nil {
			return fmt.Errorf("unlink A-owned seed: %w; readback: %v", err, absentErr)
		}
	}
	if err := unix.Fsync(parentFD); err != nil {
		return fmt.Errorf("sync A-owned seed removal: %w", err)
	}
	if err := verifyLinuxCloneSeedAbsent(parentFD, name); err != nil {
		return err
	}
	remaining, err := inspectLinuxCloneSeedTemporaries(ctx, parentFD, temporaryName)
	if err != nil {
		return err
	}
	if remaining {
		return errors.New("exact fenced A-owned Linux clone seed temp reappeared during abort")
	}
	return nil
}
