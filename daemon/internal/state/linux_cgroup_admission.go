package state

import (
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

func (store *Store) checkLinuxV2NativeAdmissionLocked(
	target RunJournal,
	key RunKey,
	fence protocol.Fence,
	now time.Time,
	liveOwners map[RunKey]protocol.Fence,
	reservation *LinuxCgroupReservation,
	cloneIntent *authority.LinuxCloneIntent,
) error {
	if target.Key() != key || target.Fence() != fence || !target.hasClaimGrant() ||
		!validLinuxV2AdmissionFence(key, fence) || now.IsZero() {
		return errors.New("Linux v2 native admission target RunKey/fence is stale")
	}
	if !linuxV2TargetCanStartNativeEffects(target, now) {
		return errors.New("Linux v2 native admission target lease or lifecycle is not effect-ready")
	}
	return store.scanLinuxV2NativeAdmissionLocked(&key, fence, now, liveOwners, reservation, cloneIntent)
}

func linuxV2TargetCanStartNativeEffects(journal RunJournal, now time.Time) bool {
	if !journal.hasClaimGrant() || !journal.LeaseExpiresAt.After(now) || journal.NativeUsageRecoveryRequired ||
		journal.ContainmentUnproven || journal.TerminalState != "" || journal.TerminalVerdict != "" ||
		hasPendingTerminalTransition(journal.PendingTransitions) || journal.LinuxCloneAbortPending ||
		journal.LinuxCloneAbortProof != nil || journal.LinuxCloneCleanupPending || journal.LinuxCloneCleanupIntent != nil ||
		journal.LinuxCloneTargetRemovalProof != nil || journal.LinuxCloneCleanupProof != nil ||
		journal.LinuxCloneReuseRetired || journal.LinuxCloneReuseAbortedBeforeNativeStart {
		return false
	}
	switch journal.LocalState {
	case "claimed", "running":
		return true
	default:
		return false
	}
}

func (store *Store) scanLinuxV2NativeAdmissionLocked(
	targetKey *RunKey,
	targetFence protocol.Fence,
	now time.Time,
	liveOwners map[RunKey]protocol.Fence,
	reservation *LinuxCgroupReservation,
	cloneIntent *authority.LinuxCloneIntent,
) error {
	if now.IsZero() {
		return errors.New("Linux v2 admission clock is missing")
	}
	for candidateKey, candidateFence := range liveOwners {
		if !validLinuxV2AdmissionFence(candidateKey, candidateFence) ||
			targetKey != nil && candidateKey == *targetKey && candidateFence != targetFence {
			return errors.New("Linux v2 live-owner snapshot contains an invalid RunKey/fence")
		}
	}
	matchedLiveOwners := 0
	targetFound := targetKey == nil
	err := store.forEachJournalLocked(func(foreign RunJournal) error {
		foreignKey := foreign.Key()
		if targetKey != nil && foreignKey == *targetKey {
			targetFound = foreign.Fence() == targetFence
			if !targetFound {
				return errors.New("Linux v2 admission target changed fence during Store scan")
			}
			if _, hasLiveOwner := liveOwners[foreignKey]; hasLiveOwner {
				matchedLiveOwners++
			}
			return nil
		}
		liveFence, hasLiveOwner := liveOwners[foreignKey]
		if hasLiveOwner {
			if liveFence != foreign.Fence() || !linuxV2ForeignOwnerIsHealthy(foreign, now) {
				return fmt.Errorf("foreign Linux v2 live-owner snapshot is stale or unhealthy for %s/%d", foreignKey.RunID, foreignKey.Generation)
			}
			matchedLiveOwners++
		} else if !linuxV2ForeignJournalIsSafelyRetired(foreign) {
			return fmt.Errorf("foreign RunJournal %s/%d has unresolved native ownership", foreignKey.RunID, foreignKey.Generation)
		}
		if cloneIntent != nil && foreign.LinuxCloneIntent != nil &&
			!(foreign.LinuxCloneAbortProof != nil && !foreign.LinuxCloneAbortPending) {
			other := foreign.LinuxCloneIntent
			if linuxClonePathAliases(cloneIntent.SeedPath, other.SeedPath) ||
				linuxClonePathAliases(cloneIntent.Target, other.Target) ||
				linuxClonePathAliases(cloneIntent.SeedPath, other.Target) ||
				linuxClonePathAliases(cloneIntent.Target, other.SeedPath) {
				return errors.New("Linux clone seed or target path is already reserved")
			}
		}
		if reservation != nil {
			if other := foreign.ContainmentCgroup; other != nil {
				if other.Parent.Path == reservation.Parent.Path && other.LeafName == reservation.LeafName {
					return errors.New("Linux cgroup leaf path is already reserved")
				}
			} else if linuxV2RetainedReleaseNamesLeaf(foreign, *reservation) {
				return errors.New("Linux cgroup leaf path is already reserved")
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("scan State journals before Linux v2 native admission: %w", err)
	}
	if !targetFound {
		return errors.New("Linux v2 admission target journal is missing from the locked Store scan")
	}
	if matchedLiveOwners != len(liveOwners) {
		return errors.New("Linux v2 live-owner snapshot has no current RunJournal for every fenced owner")
	}
	return nil
}

func validLinuxV2AdmissionFence(key RunKey, fence protocol.Fence) bool {
	return validateKey(key) == nil && fence.Generation == key.Generation &&
		validRequiredString(fence.RuntimeID, 4096) && fence.RuntimeEpoch > 0 &&
		validRequiredString(fence.ClaimID, 4096) && validRequiredString(fence.LeaseToken, 65536)
}

// linuxV2RetainedReleaseNamesLeaf keeps a retained pre-checkout clone's leaf name reserved:
// its release proof still names the parent path and leaf a new reservation must not reuse.
func linuxV2RetainedReleaseNamesLeaf(journal RunJournal, reservation LinuxCgroupReservation) bool {
	proof := journal.ContainmentCgroupReleaseProof
	return proof != nil && proof.CgroupIdentity != nil && LinuxV2ReleasedCloneRetainedAfterRelease(journal) &&
		proof.CgroupIdentity.Parent.Path == reservation.Parent.Path &&
		proof.CgroupIdentity.LeafName == reservation.LeafName
}

func linuxV2ForeignJournalIsSafelyRetired(journal RunJournal) bool {
	noActiveMarkers := !journal.HasProcessDetails() && journal.ContainmentAuthority == nil &&
		journal.ContainmentHandoff == nil && journal.ContainmentScans == nil && !journal.ContainmentUnproven
	if journal.LinuxCloneReuseAbortedBeforeNativeStart {
		return noActiveMarkers && journal.LinuxCloneReuseGrant != nil && journal.LinuxCloneReuseRetired &&
			journal.ContainmentCgroup == nil && journal.ContainmentCgroupReleaseProof == nil &&
			journal.ContainmentCgroupPreGateReleaseProof == nil && !journal.LinuxCloneAbortPending &&
			journal.LinuxCloneAbortProof == nil && !journal.NativeUsageRecoveryRequired &&
			linuxV2ReleasedCloneStateSafe(journal)
	}
	if release := journal.ContainmentCgroupReleaseProof; release != nil {
		return noActiveMarkers && journal.ContainmentCgroup == nil && journal.ContainmentCgroupPreGateReleaseProof == nil &&
			release.Validate() == nil && release.Version == authority.SupervisorHandoffVersionV2 && release.StopReceipt != nil &&
			(release.LeafDisposition == authority.LinuxCgroupLeafRemoved || release.LeafDisposition == authority.LinuxCgroupLeafAbsentAfterReceipt) &&
			linuxV2ReleasedCloneStateSafe(journal)
	}
	if release := journal.ContainmentCgroupPreGateReleaseProof; release != nil {
		return noActiveMarkers && journal.ContainmentCgroup == nil && journal.ContainmentCgroupReleaseProof == nil &&
			release.Validate() == nil && release.Version == authority.SupervisorHandoffVersionV2 &&
			release.Receipt.Proof.GateOutcome.Outcome == authority.LinuxCgroupGateOutcomeNeverCreated
	}
	if reservation := journal.ContainmentCgroup; reservation != nil && reservation.AbortProof != nil {
		return noActiveMarkers && journal.ContainmentCgroupReleaseProof == nil && journal.ContainmentCgroupPreGateReleaseProof == nil &&
			reservation.Validate() == nil && linuxCgroupReservationAbortMatches(*reservation, *reservation.AbortProof)
	}
	if proof := journal.LinuxCloneAbortProof; proof != nil {
		return noActiveMarkers && proof.Validate() == nil && linuxCloneAbortHistoryMatches(journal, proof)
	}
	if owner := journal.ContainmentAuthority; owner != nil && owner.Version == authority.SupervisorVersion && owner.StopReceipt != nil {
		return linuxV1StopReceiptSafelyRetires(journal, *owner)
	}
	return false
}

func linuxV1StopReceiptSafelyRetires(journal RunJournal, owner authority.Supervisor) bool {
	switch journal.LocalState {
	case "terminal_pending", "cleanup_pending", "stale":
	default:
		return false
	}
	return owner.Validate() == nil && owner.Version == authority.SupervisorVersion && owner.StopReceipt != nil &&
		owner.StopReceipt.ValidFor(owner) && journal.HasProcessDetails() && journal.PID == owner.TargetPID &&
		journal.ProcessIdentity == owner.TargetIdentity && journal.ContainmentHandoff == nil &&
		journal.ContainmentCgroup == nil && journal.ContainmentCgroupReleaseProof == nil &&
		journal.ContainmentCgroupPreGateReleaseProof == nil && !journal.ContainmentUnproven &&
		!journal.NativeUsageRecoveryRequired && journal.requireLinuxScansSealedForAuthority(owner) == nil &&
		!linuxV2JournalHasPendingEffects(journal)
}

func linuxV2JournalHasPendingEffects(journal RunJournal) bool {
	return journal.ContainmentCgroup != nil || journal.ContainmentCgroupReleaseProof != nil ||
		journal.ContainmentCgroupPreGateReleaseProof != nil || journal.LinuxCloneIntent != nil || journal.LinuxCloneSeedReceipt != nil ||
		journal.LinuxCloneCheckoutReceipt != nil || journal.LinuxCloneReuseGrant != nil ||
		journal.LinuxClonePromotionIntent != nil || journal.LinuxClonePromotionReceipt != nil ||
		journal.LinuxCloneAbortPending || journal.LinuxCloneAbortProof != nil || journal.LinuxCloneCleanupPending ||
		journal.LinuxCloneCleanupIntent != nil || journal.LinuxCloneTargetRemovalProof != nil || journal.LinuxCloneCleanupProof != nil
}

func linuxV2ForeignOwnerIsHealthy(journal RunJournal, now time.Time) bool {
	reservation := journal.ContainmentCgroup
	owner := journal.ContainmentAuthority
	switch journal.LocalState {
	case "claimed", "running", "paused", "waiting_for_input":
	default:
		return false
	}
	return reservation != nil && owner != nil && owner.Version == authority.SupervisorVersionV2 && owner.StopReceipt == nil &&
		reservation.Validate() == nil && reservation.AbortProof == nil && reservation.PreGateStopReceipt == nil &&
		linuxCgroupReservationMatchesAuthority(*reservation, *owner) && journal.ContainmentHandoff == nil &&
		journal.ContainmentCgroupReleaseProof == nil && journal.ContainmentCgroupPreGateReleaseProof == nil &&
		journal.ContainmentScans == nil && !journal.ContainmentUnproven && !journal.LinuxCloneAbortPending &&
		journal.LinuxCloneAbortProof == nil && !journal.LinuxCloneCleanupPending && journal.LinuxCloneCleanupIntent == nil &&
		journal.LinuxCloneTargetRemovalProof == nil && journal.LinuxCloneCleanupProof == nil && journal.HasProcessDetails() &&
		journal.PID == owner.TargetPID && journal.ProcessIdentity == owner.TargetIdentity &&
		journal.TerminalState == "" && journal.TerminalVerdict == "" && !journal.NativeUsageRecoveryRequired &&
		journal.LeaseExpiresAt.After(now) && journal.hasClaimGrant()
}

// CheckLinuxV2NativeAdmissionBeforeClaim is a read-only dispatch gate for a
// fresh native assignment, before Control has issued the target RunKey/fence.
// It never authorizes launch; the claimed-key checks and reservation CAS are
// still mandatory before seed, cgroup, or producer effects.
func (store *Store) CheckLinuxV2NativeAdmissionBeforeClaim(now time.Time, liveOwners map[RunKey]protocol.Fence) error {
	if err := requireLinuxV2NativeAdmissionPlatform(); err != nil {
		return err
	}
	if now.IsZero() {
		return errors.New("Linux v2 native admission time is missing")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return err
	}
	return store.scanLinuxV2NativeAdmissionLocked(nil, protocol.Fence{}, now, liveOwners, nil, nil)
}

// CheckLinuxV2NativeAdmission performs the post-claim read-only admission scan.
// The live-owner map is an App snapshot; State verifies every full fence against
// the current journals while holding the Store lock.
func (store *Store) CheckLinuxV2NativeAdmission(key RunKey, fence protocol.Fence, now time.Time, liveOwners map[RunKey]protocol.Fence) error {
	if err := requireLinuxV2NativeAdmissionPlatform(); err != nil {
		return err
	}
	if err := validateKey(key); err != nil || !validLinuxV2AdmissionFence(key, fence) || now.IsZero() {
		return errors.New("Linux v2 native admission RunKey, fence, or time is invalid")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return err
	}
	journal, err := store.loadJournalLocked(key)
	if err != nil {
		return err
	}
	return store.checkLinuxV2NativeAdmissionLocked(journal, key, fence, now, liveOwners, nil, nil)
}

func requireLinuxV2NativeAdmissionPlatform() error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return errors.New("Linux v2 native admission is supported only on Linux/amd64")
	}
	return nil
}
