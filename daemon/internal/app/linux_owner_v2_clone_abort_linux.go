//go:build linux && amd64

package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func (daemon *daemon) abortLinuxV2CloneBeforeCheckout(
	ctx context.Context,
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
) error {
	unlockCloneOperation := daemon.lockLinuxCloneOperation(key)
	defer unlockCloneOperation()
	return daemon.abortLinuxV2CloneBeforeCheckoutLocked(ctx, key, fence, intent)
}

func (daemon *daemon) abortLinuxV2CloneBeforeCheckoutLocked(
	ctx context.Context,
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	journal, err := daemon.store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read Linux clone before no-checkout cleanup: %w", err)
	}
	seed, preGate, cgroupAbort, _, err := linuxCloneAbortEvidence(journal, key, fence, intent)
	if err != nil {
		return err
	}
	return daemon.abortLinuxV2CloneAfterRetirementLocked(ctx, key, fence, intent, seed, preGate, cgroupAbort)
}

func (daemon *daemon) abortLinuxV2CloneAfterRetirement(
	ctx context.Context,
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
	expectedSeed *authority.LinuxCloneSeedReceipt,
	expectedPreGate *authority.LinuxCgroupPreGateReleaseProof,
	expectedCgroupAbort *authority.LinuxCgroupReservationAbortProof,
) error {
	unlockCloneOperation := daemon.lockLinuxCloneOperation(key)
	defer unlockCloneOperation()
	return daemon.abortLinuxV2CloneAfterRetirementLocked(ctx, key, fence, intent, expectedSeed, expectedPreGate, expectedCgroupAbort)
}

func (daemon *daemon) abortLinuxV2CloneAfterRetirementLocked(
	ctx context.Context,
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
	expectedSeed *authority.LinuxCloneSeedReceipt,
	expectedPreGate *authority.LinuxCgroupPreGateReleaseProof,
	expectedCgroupAbort *authority.LinuxCgroupReservationAbortProof,
) error {
	if ctx == nil {
		return errors.New("Linux clone no-checkout cleanup context is nil")
	}
	cleanupContext, cancel := daemon.cleanupContext(context.WithoutCancel(ctx))
	defer cancel()
	if intent.Validate() != nil || intent.RunID != key.RunID || intent.Generation != key.Generation {
		return errors.New("Linux clone no-checkout cleanup intent differs from its RunKey")
	}
	journal, err := daemon.store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read Linux clone abort journal: %w", err)
	}
	seed, preGate, cgroupAbort, normalRelease, err := linuxCloneAbortEvidence(journal, key, fence, intent)
	if err != nil {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, expectedSeed, err)
	}
	if !sameOptionalEqual(seed, expectedSeed) ||
		!sameOptionalEqual(preGate, expectedPreGate) ||
		!sameOptionalEqual(cgroupAbort, expectedCgroupAbort) {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, expectedSeed,
			errors.New("Linux clone abort callback proof differs from exact Store readback"))
	}
	if journal.LinuxCloneAbortProof != nil {
		proof := journal.LinuxCloneAbortProof.Clone()
		if !linuxCloneAbortProofMatchesStore(proof, intent, seed, preGate, cgroupAbort, normalRelease) {
			return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
				errors.New("persisted Linux clone abort tombstone differs from its exact Store evidence"))
		}
		return daemon.completeLinuxCloneAbort(key, fence, intent, proof)
	}

	if err := daemon.persistLinuxV2Mutation(daemon.store, key, fence, "fence Linux clone before checkout", func() (state.RunJournal, error) {
		return daemon.store.FenceLinuxCloneBeforeCheckout(key, fence, intent)
	}, func(current state.RunJournal) bool {
		return linuxCloneAbortFenceMatches(current, key, fence, intent, seed, preGate, cgroupAbort, normalRelease) &&
			current.LinuxCloneAbortPending && current.LinuxCloneAbortProof == nil
	}); err != nil {
		latest, loadErr := daemon.store.LoadJournal(key)
		if loadErr == nil && latest.LinuxCloneAbortProof != nil {
			proof := latest.LinuxCloneAbortProof.Clone()
			if linuxCloneAbortProofMatchesStore(proof, intent, seed, preGate, cgroupAbort, normalRelease) {
				return daemon.completeLinuxCloneAbort(key, fence, intent, proof)
			}
		}
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
			errors.Join(fmt.Errorf("fence Linux clone producer before no-target cleanup: %w", err), loadErr))
	}
	journal, err = daemon.store.LoadJournal(key)
	if err != nil {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
			fmt.Errorf("read back fenced Linux clone before workspace cleanup: %w", err))
	}
	seed, preGate, cgroupAbort, currentNormalRelease, err := linuxCloneAbortEvidence(journal, key, fence, intent)
	if err != nil || !sameOptionalEqual(seed, expectedSeed) ||
		!sameOptionalEqual(preGate, expectedPreGate) ||
		!sameOptionalEqual(cgroupAbort, expectedCgroupAbort) ||
		!sameOptionalEqual(currentNormalRelease, normalRelease) ||
		!linuxCloneAbortFenceMatches(journal, key, fence, intent, seed, preGate, cgroupAbort, normalRelease) ||
		!journal.LinuxCloneAbortPending || journal.LinuxCloneAbortProof != nil {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
			errors.Join(errors.New("Linux clone no-producer fence did not read back exactly"), err))
	}

	cloneWorkspace, ok := daemon.workspace.(linuxV2CloneWorkspace)
	if !ok {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
			errors.New("workspace service does not implement Linux clone no-checkout cleanup"))
	}
	retained, retainErr := daemon.linuxCloneAbortHasRetentionOwner(journal)
	if retainErr != nil || retained {
		cause := errors.New("Linux clone no-checkout cleanup has a retained GoalSession or other workspace owner")
		if retainErr != nil {
			cause = errors.Join(cause, retainErr)
		}
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed, cause)
	}
	proof, err := cloneWorkspace.AbortLinuxCloneBeforeCheckout(cleanupContext, intent, seed, preGate, cgroupAbort, normalRelease)
	if err != nil {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
			fmt.Errorf("clean exact A-owned clone seed/ref and prove B target absent: %w", err))
	}
	if !linuxCloneAbortProofMatchesStore(proof, intent, seed, preGate, cgroupAbort, normalRelease) {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
			errors.New("Workspace Linux clone abort proof differs from exact fenced Store evidence"))
	}
	return daemon.completeLinuxCloneAbort(key, fence, intent, proof)
}

func (daemon *daemon) completeLinuxCloneAbort(
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
	proof authority.LinuxCloneAbortProof,
) error {
	if err := proof.Validate(); err != nil || !proof.Intent.Equal(intent) {
		return errors.New("Linux clone abort tombstone is invalid for the exact intent")
	}
	if err := daemon.persistLinuxV2Mutation(daemon.store, key, fence, "complete fenced Linux clone abort", func() (state.RunJournal, error) {
		return daemon.store.CompleteLinuxCloneAbort(key, fence, intent, proof)
	}, func(journal state.RunJournal) bool {
		return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
			journal.LinuxCloneAbortProof != nil && journal.LinuxCloneAbortProof.Equal(proof) &&
			sameOptionalEqual(journal.LinuxCloneSeedReceipt, proof.SeedReceipt) &&
			!journal.LinuxCloneAbortPending && journal.WorkspacePath == "" && !journal.WorkspaceRecoveryRequired
	}); err != nil {
		latest, loadErr := daemon.store.LoadJournal(key)
		if loadErr == nil && latest.LinuxCloneAbortProof != nil && latest.LinuxCloneAbortProof.Equal(proof) &&
			!latest.LinuxCloneAbortPending {
			if retryErr := daemon.persistLinuxV2Mutation(daemon.store, key, fence, "replay completed Linux clone abort", func() (state.RunJournal, error) {
				return daemon.store.CompleteLinuxCloneAbort(key, fence, intent, proof)
			}, func(journal state.RunJournal) bool {
				return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
					journal.LinuxCloneAbortProof != nil && journal.LinuxCloneAbortProof.Equal(proof) &&
					!journal.LinuxCloneAbortPending && journal.WorkspacePath == "" && !journal.WorkspaceRecoveryRequired
			}); retryErr == nil {
				return nil
			} else {
				err = errors.Join(err, retryErr)
			}
		}
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, proof.SeedReceipt,
			errors.Join(fmt.Errorf("persist exact Linux clone abort tombstone: %w", err), loadErr))
	}
	journal, err := daemon.store.LoadJournal(key)
	if err != nil || journal.LinuxCloneAbortProof == nil || !journal.LinuxCloneAbortProof.Equal(proof) ||
		journal.LinuxCloneAbortPending || journal.WorkspacePath != "" || journal.WorkspaceRecoveryRequired {
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, proof.SeedReceipt,
			errors.Join(errors.New("completed Linux clone abort did not read back exactly"), err))
	}
	retained, retainErr := daemon.linuxCloneAbortHasRetentionOwner(journal)
	if retainErr != nil || retained {
		cause := errors.New("completed Linux clone abort still has a retained GoalSession or other workspace owner")
		if retainErr != nil {
			cause = errors.Join(cause, retainErr)
		}
		return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, proof.SeedReceipt, cause)
	}
	if journal.RetainWorkspace {
		if err := daemon.persistLinuxV2Mutation(daemon.store, key, fence, "clear retention after exact no-target abort", func() (state.RunJournal, error) {
			return daemon.store.ClearLinuxCloneNoTargetRetention(key, fence, proof)
		}, func(current state.RunJournal) bool {
			return linuxV2JournalMatchesFence(current, key, fence) && current.LinuxCloneIntent != nil &&
				current.LinuxCloneIntent.Equal(intent) && current.LinuxCloneAbortProof != nil &&
				current.LinuxCloneAbortProof.Equal(proof) && !current.LinuxCloneAbortPending && !current.RetainWorkspace &&
				current.WorkspacePath == "" && !current.WorkspaceRecoveryRequired
		}); err != nil {
			return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, proof.SeedReceipt,
				fmt.Errorf("clear retention after exact no-target abort: %w", err))
		}
		journal, err = daemon.store.LoadJournal(key)
		if err != nil || journal.LinuxCloneAbortProof == nil || !journal.LinuxCloneAbortProof.Equal(proof) ||
			journal.RetainWorkspace || journal.LinuxCloneAbortPending || journal.WorkspacePath != "" || journal.WorkspaceRecoveryRequired {
			return daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, proof.SeedReceipt,
				errors.Join(errors.New("no-target retention clear did not read back exactly"), err))
		}
	}
	daemon.forgetWorkspaceRetention(key)
	return nil
}

func (daemon *daemon) linuxCloneAbortHasRetentionOwner(journal state.RunJournal) (bool, error) {
	if daemon == nil || daemon.store == nil || journal.LinuxCloneIntent == nil ||
		journal.LinuxCloneCheckoutReceipt != nil || journal.LinuxClonePromotionIntent != nil || journal.LinuxClonePromotionReceipt != nil ||
		journal.HasProcessDetails() || journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil ||
		journal.ContainmentScans != nil || journal.ContainmentUnproven ||
		!journal.LinuxCloneAbortPending && journal.LinuxCloneAbortProof == nil {
		return false, errors.New("Linux clone retention check lacks the exact stopped no-checkout journal")
	}
	if journal.HasPendingGoalDeliveries() {
		return true, nil
	}
	sessions, err := daemon.store.ListGoalSessions()
	if err != nil {
		return false, fmt.Errorf("list Goal sessions before Linux clone no-target cleanup: %w", err)
	}
	key := journal.Key()
	for _, session := range sessions {
		owner := session.WorkspaceOwnerRunKey
		if owner.RunID == "" || owner.Generation <= 0 {
			if session.WorkspacePath == "" || session.WorkspacePath == journal.LinuxCloneIntent.Target {
				return true, nil
			}
			owner = state.WorkspaceOwnerRunKey{RunID: session.RunID, Generation: session.Generation}
		}
		if owner.RunID != key.RunID || owner.Generation != key.Generation {
			if session.WorkspacePath != "" && session.WorkspacePath == journal.LinuxCloneIntent.Target {
				return true, nil
			}
			continue
		}
		if session.SessionState != state.GoalSessionStateClosed || session.LaunchState != state.GoalSessionLaunchStateClosed ||
			session.NeedsReconciliation() {
			return true, nil
		}
		currentKey := state.RunKey{RunID: session.RunID, Generation: session.Generation}
		current := journal
		if currentKey != key {
			current, err = daemon.store.LoadJournal(currentKey)
			if err != nil {
				return false, fmt.Errorf("load current retained GoalSession RunJournal: %w", err)
			}
		}
		if current.HasPendingGoalDeliveries() || currentKey != key &&
			(current.RetainWorkspace || current.WorkspaceRecoveryRequired) {
			return true, nil
		}
	}
	journals, err := daemon.store.ListJournals()
	if err != nil {
		return false, fmt.Errorf("list RunJournals before Linux clone no-target cleanup: %w", err)
	}
	intent := journal.LinuxCloneIntent
	for _, other := range journals {
		if other.Key() == key {
			continue
		}
		if other.WorkspacePath != "" && other.WorkspacePath == intent.Target {
			return true, nil
		}
		if other.LinuxCloneIntent != nil &&
			(other.LinuxCloneIntent.Target == intent.Target || other.LinuxCloneIntent.SeedPath == intent.SeedPath) {
			if other.LinuxCloneAbortProof != nil && !other.LinuxCloneAbortPending && !other.RetainWorkspace &&
				other.WorkspacePath == "" && !other.WorkspaceRecoveryRequired && linuxCloneAbortProofMatchesJournal(other) {
				continue
			}
			return true, nil
		}
	}
	return false, nil
}

func linuxCloneAbortEvidence(
	journal state.RunJournal,
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
) (*authority.LinuxCloneSeedReceipt, *authority.LinuxCgroupPreGateReleaseProof,
	*authority.LinuxCgroupReservationAbortProof, *authority.SupervisorHandoffReleaseProof, error) {
	if !linuxV2JournalMatchesFence(journal, key, fence) || journal.LinuxCloneIntent == nil ||
		!journal.LinuxCloneIntent.Equal(intent) || journal.LinuxCloneCheckoutReceipt != nil ||
		journal.LinuxClonePromotionIntent != nil || journal.LinuxClonePromotionReceipt != nil || journal.HasProcessDetails() ||
		journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil ||
		journal.ContainmentScans != nil || journal.ContainmentUnproven {
		return nil, nil, nil, nil, errors.New("Linux clone abort is not fenced to an exact no-checkout stopped RunJournal")
	}
	var seed *authority.LinuxCloneSeedReceipt
	if journal.LinuxCloneSeedReceipt != nil {
		copy := journal.LinuxCloneSeedReceipt.Clone()
		seed = &copy
	}
	var normalRelease *authority.SupervisorHandoffReleaseProof
	if journal.ContainmentCgroupReleaseProof != nil {
		proof := journal.ContainmentCgroupReleaseProof.Clone()
		if proof.Validate() != nil || proof.Version != authority.SupervisorHandoffVersionV2 ||
			proof.StopReceipt == nil || proof.CgroupIdentity == nil {
			return nil, nil, nil, nil, errors.New("Linux clone normal release proof is invalid for no-checkout cleanup")
		}
		normalRelease = &proof
	}
	var preGate *authority.LinuxCgroupPreGateReleaseProof
	if journal.ContainmentCgroupPreGateReleaseProof != nil {
		copy := journal.ContainmentCgroupPreGateReleaseProof.Clone()
		preGate = &copy
	}
	var cgroupAbort *authority.LinuxCgroupReservationAbortProof
	if journal.ContainmentCgroup != nil {
		if journal.ContainmentCgroup.AbortProof == nil {
			return nil, nil, nil, nil, errors.New("Linux clone abort has an unresolved cgroup reservation")
		}
		copy := journal.ContainmentCgroup.AbortProof.Clone()
		cgroupAbort = &copy
	}
	if normalRelease != nil && (preGate != nil || cgroupAbort != nil || journal.ContainmentCgroup != nil) ||
		preGate != nil && (cgroupAbort != nil || journal.ContainmentCgroup != nil) ||
		preGate == nil && cgroupAbort != nil && journal.ContainmentCgroup == nil ||
		preGate == nil && cgroupAbort == nil && normalRelease == nil &&
			(journal.ContainmentCgroup != nil || journal.ContainmentCgroupPreGateReleaseProof != nil || journal.ContainmentCgroupReleaseProof != nil) ||
		normalRelease == nil && journal.ContainmentCgroupReleaseProof != nil ||
		normalRelease != nil && journal.ContainmentCgroupReleaseProof == nil {
		return nil, nil, nil, nil, errors.New("Linux clone abort proof variant does not match the exact cgroup history")
	}
	return seed, preGate, cgroupAbort, normalRelease, nil
}

func linuxCloneAbortFenceMatches(
	journal state.RunJournal,
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
	seed *authority.LinuxCloneSeedReceipt,
	preGate *authority.LinuxCgroupPreGateReleaseProof,
	cgroupAbort *authority.LinuxCgroupReservationAbortProof,
	normalRelease *authority.SupervisorHandoffReleaseProof,
) bool {
	if !linuxV2JournalMatchesFence(journal, key, fence) || journal.LinuxCloneIntent == nil ||
		!journal.LinuxCloneIntent.Equal(intent) || journal.LinuxCloneCheckoutReceipt != nil ||
		journal.LinuxClonePromotionIntent != nil || journal.LinuxClonePromotionReceipt != nil ||
		!sameOptionalEqual(journal.LinuxCloneSeedReceipt, seed) ||
		!sameOptionalEqual(journal.ContainmentCgroupPreGateReleaseProof, preGate) ||
		!sameOptionalEqual(journal.ContainmentCgroupReleaseProof, normalRelease) || journal.HasProcessDetails() ||
		journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil ||
		journal.ContainmentScans != nil || journal.ContainmentUnproven ||
		journal.WorkspacePath != intent.Target || journal.WorkspaceBindingKey != intent.BindingKey ||
		!journal.WorkspaceRecoveryRequired {
		return false
	}
	if cgroupAbort == nil {
		return journal.ContainmentCgroup == nil && (preGate == nil || journal.ContainmentCgroupPreGateReleaseProof != nil) &&
			(normalRelease == nil || journal.ContainmentCgroupReleaseProof != nil)
	}
	return normalRelease == nil && journal.ContainmentCgroup != nil && journal.ContainmentCgroup.AbortProof != nil &&
		journal.ContainmentCgroup.AbortProof.Equal(*cgroupAbort) && preGate == nil
}

func linuxCloneAbortProofMatchesStore(
	proof authority.LinuxCloneAbortProof,
	intent authority.LinuxCloneIntent,
	seed *authority.LinuxCloneSeedReceipt,
	preGate *authority.LinuxCgroupPreGateReleaseProof,
	cgroupAbort *authority.LinuxCgroupReservationAbortProof,
	normalRelease *authority.SupervisorHandoffReleaseProof,
) bool {
	return proof.Validate() == nil && proof.Intent.Equal(intent) &&
		sameOptionalEqual(proof.SeedReceipt, seed) &&
		sameOptionalEqual(proof.PreGateReleaseProof, preGate) &&
		sameOptionalEqual(proof.CgroupAbortProof, cgroupAbort) &&
		sameOptionalEqual(proof.NormalReleaseProof, normalRelease)
}

func (daemon *daemon) retainLinuxCloneAbortUncertainty(
	key state.RunKey,
	fence protocol.Fence,
	intent authority.LinuxCloneIntent,
	seed *authority.LinuxCloneSeedReceipt,
	cause error,
) error {
	daemon.rememberWorkspaceRetention(key)
	retainErr := daemon.persistLinuxV2Mutation(daemon.store, key, fence, "retain uncertain Linux clone abort", func() (state.RunJournal, error) {
		return daemon.store.RetainWorkspace(key)
	}, func(journal state.RunJournal) bool {
		return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
			journal.LinuxClonePromotionIntent == nil && journal.LinuxClonePromotionReceipt == nil && journal.RetainWorkspace &&
			sameOptionalEqual(journal.LinuxCloneSeedReceipt, seed)
	})
	return errors.Join(cause, retainErr)
}
