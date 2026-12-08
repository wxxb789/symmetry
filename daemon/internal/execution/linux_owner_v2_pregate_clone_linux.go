//go:build linux && amd64

package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func (owner *linuxV2ProcessOwner) recordLinuxCloneCheckoutReady(ctx context.Context, receipt authority.LinuxCloneCheckoutReceipt) error {
	if ctx == nil {
		return errors.New("Linux clone checkout ACK context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	owner.mu.Lock()
	grant := owner.cloneGrant
	if grant == nil {
		owner.mu.Unlock()
		return errors.New("Linux owner gate reported a clone checkout without a reserved clone grant")
	}
	if owner.cloneCheckout != nil {
		previous := *owner.cloneCheckout
		owner.mu.Unlock()
		if !previous.Equal(receipt) {
			return errors.New("Linux owner gate changed its exact clone checkout receipt")
		}
		return nil
	}
	grantCopy := grant.Clone()
	owner.mu.Unlock()
	if err := validateLinuxCloneCheckoutReceipt(grantCopy, receipt); err != nil {
		return err
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.RecordLinuxCloneCheckoutReady(receipt.Clone())
	}); err != nil {
		return fmt.Errorf("persist exact B-owned Linux clone checkout before native exec ACK: %w", err)
	}
	owner.mu.Lock()
	copy := receipt.Clone()
	owner.cloneCheckout = &copy
	owner.mu.Unlock()
	return nil
}

func validateLinuxCloneCheckoutReceipt(grant authority.LinuxCloneGrant, receipt authority.LinuxCloneCheckoutReceipt) error {
	if err := grant.Validate(); err != nil {
		return fmt.Errorf("validate exact Linux clone RELEASE grant: %w", err)
	}
	intent := grant.Intent
	if err := receipt.Validate(); err != nil || receipt.RunID != intent.RunID || receipt.Generation != intent.Generation ||
		receipt.BindingKey != intent.BindingKey || receipt.ResourceID != intent.ResourceID || receipt.Target != intent.Target || receipt.Nonce != intent.Nonce ||
		receipt.SeedDigest != grant.Seed.Digest || receipt.BaseCommit != intent.BaseCommit {
		return errors.Join(errors.New("B checkout-ready receipt differs from the exact Linux clone grant"), err)
	}
	return nil
}

func (owner *linuxV2ProcessOwner) promoteCloneAfterStop(ctx context.Context, stopReceipt authority.StopReceipt, release platform.LinuxCgroupV2Release) error {
	owner.mu.Lock()
	grant := owner.cloneGrant
	if grant == nil {
		owner.mu.Unlock()
		return nil
	}
	grantCopy := grant.Clone()
	handoff := cloneSupervisorHandoff(owner.handoff)
	checkout := cloneLinuxV2CheckoutReceipt(owner.cloneCheckout)
	runOutcome := owner.cloneRunOutcome
	runContext := owner.runContext
	outcomeKnown := owner.cloneOutcomeKnown
	proposed := owner.cloneProposed
	proposedCommit := owner.cloneProposedCommit
	retained := owner.cloneRetained
	promotion := cloneLinuxV2PromotionReceipt(owner.clonePromotion)
	promotionDone := owner.clonePromotionDone
	owner.mu.Unlock()
	releaseProof, issued := release.Snapshot()
	if !issued || handoff == nil || !stopReceipt.ValidForHandoff(*handoff) || handoff.StopReceipt == nil ||
		!handoff.StopReceipt.Equal(stopReceipt) || !releaseProof.ValidFor(*handoff) {
		return errors.New("Linux clone promotion requires the exact durable stop receipt and opaque removed-leaf release")
	}
	if promotionDone {
		return nil
	}
	if runOutcome == nil {
		return errors.New("Linux clone promotion requires Runner's completed backend outcome")
	}
	promotionContext, cancelPromotion := context.WithCancel(ctx)
	stopRunCancellation := func() bool { return true }
	if runContext != nil {
		stopRunCancellation = context.AfterFunc(runContext, cancelPromotion)
	}
	defer func() {
		stopRunCancellation()
		cancelPromotion()
	}()
	outcome := *runOutcome
	outcome.StopReceiptValid = true
	outcome.LeafRemovalProven = true
	if runContext != nil && runContext.Err() != nil {
		outcome.RunContextCancelled = true
	}
	if checkout != nil {
		if err := validateLinuxCloneCheckoutReceipt(grantCopy, *checkout); err != nil {
			return fmt.Errorf("validate durable B checkout before clone promotion: %w", err)
		}
	}
	promotionAlreadyApplied := promotion != nil
	if promotionAlreadyApplied {
		expectedRef, refErr := authority.LinuxClonePromotionRef(grantCopy.Intent.RunID, grantCopy.Intent.Generation)
		if checkout == nil || promotion.Validate() != nil || promotion.Ref != expectedRef ||
			proposedCommit != "" && promotion.Commit != proposedCommit {
			return errors.Join(errors.New("cached Linux clone promotion differs from its exact checkout and RunKey"), refErr)
		}
		proposed, proposedCommit = true, promotion.Commit
	}
	if !outcomeKnown && !promotionAlreadyApplied {
		commit, candidate, err := owner.invocation.Callbacks.LinuxCloneProposedCommit(promotionContext, outcome)
		if err != nil {
			if runContext == nil || runContext.Err() == nil {
				return fmt.Errorf("read final Linux clone candidate commit: %w", err)
			}
			commit, candidate = "", false
		}
		if runContext != nil && runContext.Err() != nil {
			outcome.RunContextCancelled = true
			candidate = false
			commit = ""
		}
		if !outcome.PromotionEligible() && candidate {
			return errors.New("Linux clone candidate was proposed for a failed, cancelled, noisy, or unproven run")
		}
		if candidate && commit == "" || !candidate && commit != "" {
			return errors.New("Linux clone proposed-commit callback returned an inconsistent candidate state")
		}
		owner.mu.Lock()
		owner.cloneOutcomeKnown = true
		owner.cloneProposed = candidate
		owner.cloneProposedCommit = commit
		owner.mu.Unlock()
		proposed, proposedCommit = candidate, commit
	}
	if runContext != nil && runContext.Err() != nil {
		outcome.RunContextCancelled = true
	}
	if !outcome.PromotionEligible() && !promotionAlreadyApplied {
		proposed, proposedCommit = false, ""
		owner.mu.Lock()
		owner.cloneOutcomeKnown = true
		owner.cloneProposed = false
		owner.cloneProposedCommit = ""
		owner.mu.Unlock()
	}
	if checkout == nil {
		if proposed {
			return errors.New("Linux clone cannot propose a commit without a durable CheckoutReady receipt")
		}
		if !retained {
			if err := owner.retainUnpromotedClone(ctx); err != nil {
				return fmt.Errorf("retain Linux clone with no durable CheckoutReady receipt: %w", err)
			}
		}
		return nil
	}
	if !proposed && !promotionAlreadyApplied {
		if !retained {
			if err := owner.retainUnpromotedClone(ctx); err != nil {
				return fmt.Errorf("durably retain unpromoted B-owned Linux clone: %w", err)
			}
		}
		return nil
	}
	if proposedCommit == "" {
		return errors.New("Linux clone candidate has no commit identity")
	}
	if !promotionAlreadyApplied && runContext != nil && runContext.Err() != nil {
		owner.mu.Lock()
		owner.cloneOutcomeKnown = true
		owner.cloneProposed = false
		owner.cloneProposedCommit = ""
		owner.mu.Unlock()
		return owner.retainUnpromotedClone(ctx)
	}
	if promotion == nil {
		created, err := owner.invocation.Callbacks.PromoteLinuxClone(promotionContext, grantCopy, *checkout,
			proposedCommit, stopReceipt, release)
		if err != nil {
			return fmt.Errorf("validate and promote stopped B-owned Linux clone: %w", err)
		}
		expectedRef, refErr := authority.LinuxClonePromotionRef(grantCopy.Intent.RunID, grantCopy.Intent.Generation)
		if refErr != nil || created.Validate() != nil || created.Commit != proposedCommit || created.Ref != expectedRef {
			return errors.Join(errors.New("Linux clone promotion receipt differs from the exact proposed commit and RunKey ref"), refErr)
		}
		promotion = &created
		owner.mu.Lock()
		copy := created.Clone()
		owner.clonePromotion = &copy
		owner.mu.Unlock()
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.RecordLinuxClonePromotion(promotion.Clone())
	}); err != nil {
		return fmt.Errorf("persist A-owned Linux clone promotion receipt: %w", err)
	}
	owner.mu.Lock()
	owner.clonePromotionDone = true
	owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) retainUnpromotedClone(ctx context.Context) error {
	owner.mu.Lock()
	if owner.cloneGrant == nil || owner.cloneRetained {
		owner.mu.Unlock()
		return nil
	}
	owner.mu.Unlock()
	if err := retryMutation(func() error { return owner.invocation.Callbacks.RetainUnpromotedLinuxClone(ctx) }); err != nil {
		return err
	}
	owner.mu.Lock()
	owner.cloneRetained = true
	owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) recordHelperExitBeforeNoPrepareAbort(
	reservation state.LinuxCgroupReservation,
	helperExit authority.LinuxCgroupExitProof,
) (state.LinuxCgroupReservation, error) {
	if reservation.Helper == nil || !helperExit.ValidFor(*reservation.Helper, reservation.Anchor) {
		return state.LinuxCgroupReservation{}, errors.New("no-Prepare helper wait proof differs from the exact reserved helper and anchor")
	}
	if reservation.HelperExit != nil {
		if !reservation.HelperExit.Equal(helperExit) {
			return state.LinuxCgroupReservation{}, errors.New("no-Prepare helper wait differs from the durable reservation proof")
		}
		return reservation, nil
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.RecordHelperExit(reservation.Clone(), helperExit)
	}); err != nil {
		return state.LinuxCgroupReservation{}, fmt.Errorf("durably record exact no-Prepare helper wait before leaf removal: %w", err)
	}
	copy := helperExit
	reservation.HelperExit = &copy
	owner.mu.Lock()
	if owner.reservation.HelperExit != nil && !owner.reservation.HelperExit.Equal(helperExit) {
		owner.mu.Unlock()
		return state.LinuxCgroupReservation{}, errors.New("cached no-Prepare helper wait differs from its durable proof")
	}
	owner.reservation.HelperExit = &copy
	owner.mu.Unlock()
	return reservation, nil
}

func (owner *linuxV2ProcessOwner) abortNoPrepareReservationAfterHelperExit(
	ctx context.Context,
	reservation state.LinuxCgroupReservation,
	helperExit authority.LinuxCgroupExitProof,
	cachedProof *authority.LinuxCgroupReservationAbortProof,
	removeLeaf func(context.Context, state.LinuxCgroupReservation, authority.LinuxCgroupExitProof) (authority.LinuxCgroupReservationAbortProof, error),
) (state.LinuxCgroupReservation, authority.LinuxCgroupReservationAbortProof, error) {
	reservation, err := owner.recordHelperExitBeforeNoPrepareAbort(reservation, helperExit)
	if err != nil {
		return state.LinuxCgroupReservation{}, authority.LinuxCgroupReservationAbortProof{}, err
	}
	var proof authority.LinuxCgroupReservationAbortProof
	if cachedProof != nil {
		proof = cachedProof.Clone()
	} else {
		if removeLeaf == nil {
			return state.LinuxCgroupReservation{}, authority.LinuxCgroupReservationAbortProof{}, errors.New("no-Prepare abort leaf remover is unavailable")
		}
		proof, err = removeLeaf(ctx, reservation.Clone(), helperExit)
		if err != nil {
			return state.LinuxCgroupReservation{}, authority.LinuxCgroupReservationAbortProof{}, err
		}
	}
	if reservation.Mirror == nil || !proof.ValidFor(reservation.LaunchToken, reservation.Parent, reservation.LeafName,
		reservation.CreateStarted, reservation.OwnerUID, reservation.Anchor, *reservation.Mirror,
		reservation.Helper, reservation.Launcher) {
		return state.LinuxCgroupReservation{}, authority.LinuxCgroupReservationAbortProof{}, errors.New("no-Prepare leaf removal proof differs from the helper-exit-bound reservation")
	}
	if cachedProof == nil {
		owner.mu.Lock()
		copy := proof.Clone()
		owner.abortProof = &copy
		owner.mu.Unlock()
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.AbortReservation(reservation.Clone(), proof.Clone())
	}); err != nil {
		return state.LinuxCgroupReservation{}, authority.LinuxCgroupReservationAbortProof{}, err
	}
	return reservation, proof, nil
}

func (owner *linuxV2ProcessOwner) finalizeNoCheckoutCloneAfterRetirement(
	ctx context.Context,
	preGateProof *authority.LinuxCgroupPreGateReleaseProof,
	cgroupAbortProof *authority.LinuxCgroupReservationAbortProof,
) error {
	if ctx == nil {
		return errors.New("Linux clone abort finalization context is nil")
	}
	owner.mu.Lock()
	grant := owner.cloneGrant
	if grant == nil || owner.cloneAbortDone {
		owner.mu.Unlock()
		return nil
	}
	grantCopy := grant.Clone()
	reservation := owner.reservation.Clone()
	callback := owner.invocation.Callbacks.FinalizeNoCheckoutLinuxCloneAfterRetirement
	helperStarted := owner.helperStartAttempted
	helperReleased := owner.helperReleased
	anchorRetired := owner.anchorRetired
	ownerReleased := owner.ownerReleased
	owner.mu.Unlock()
	if (preGateProof == nil) == (cgroupAbortProof == nil) {
		return errors.New("Linux clone abort finalization requires exactly one pre-gate or cgroup-abort proof")
	}
	if err := grantCopy.Validate(); err != nil {
		return fmt.Errorf("validate exact no-checkout Linux clone grant: %w", err)
	}
	if callback == nil {
		return errors.New("Linux clone post-retirement abort callback is unavailable")
	}
	if !anchorRetired || helperStarted && !helperReleased || ownerReleased {
		return errors.New("Linux clone abort finalization requires exact helper/anchor retirement before owner close")
	}
	var preGateCopy *authority.LinuxCgroupPreGateReleaseProof
	var abortCopy *authority.LinuxCgroupReservationAbortProof
	if preGateProof != nil {
		if reservation.PreGateStopReceipt == nil || reservation.Gate != nil ||
			!preGateProof.ValidFor(*reservation.PreGateStopReceipt) {
			return errors.New("Linux clone abort pre-gate release proof differs from the exact never-produced receipt")
		}
		copy := preGateProof.Clone()
		preGateCopy = &copy
	} else {
		if reservation.Mirror == nil || reservation.AbortProof == nil || !reservation.AbortProof.Equal(*cgroupAbortProof) ||
			!cgroupAbortProof.ValidFor(reservation.LaunchToken, reservation.Parent, reservation.LeafName,
				reservation.CreateStarted, reservation.OwnerUID, reservation.Anchor, *reservation.Mirror,
				reservation.Helper, reservation.Launcher) {
			return errors.New("Linux clone cgroup-abort proof differs from the exact durable no-producer tombstone")
		}
		copy := cgroupAbortProof.Clone()
		abortCopy = &copy
	}
	intent := grantCopy.Intent.Clone()
	seed := grantCopy.Seed.Clone()
	if err := callback(ctx, intent, &seed, preGateCopy, abortCopy); err != nil {
		return fmt.Errorf("finalize exact no-checkout Linux clone after producer retirement: %w", err)
	}
	owner.mu.Lock()
	owner.cloneAbortDone = true
	owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) finalizeNoPrepareAbort(ctx context.Context, evidence *platform.LinuxOwnerHelperV2StopEvidence) error {
	if evidence == nil || evidence.PreGate == nil || evidence.PreGate.PrepareAttempted || !evidence.PreGate.NoProducerCanAct {
		return errors.New("Linux v2 no-prepare abort lacks exact helper producer-fence evidence")
	}
	owner.mu.Lock()
	reservation := owner.reservation.Clone()
	helper := owner.helper
	proofCached := owner.abortProof
	helperFenced := owner.helperFencedBeforeAbort
	owner.mu.Unlock()
	if reservation.AbortProof != nil {
		if proofCached == nil || !reservation.AbortProof.Equal(*proofCached) {
			return errors.New("Linux v2 no-Prepare abort tombstone differs from the exact cached removal proof")
		}
		reservation.AbortProof = nil
	}
	if reservation.LeafIdentity == nil || reservation.Mirror == nil || reservation.Helper == nil ||
		reservation.Launcher != nil || reservation.LauncherGrantPossible || reservation.Gate != nil ||
		helper == nil {
		return errors.New("Linux v2 no-prepare reservation contains a launcher, gate, or incomplete helper binding")
	}
	helperIdentity := *reservation.Helper
	if !helperIdentity.Equal(authority.LinuxCgroupProcessIdentity{PID: helper.PID, Identity: helper.Identity}) {
		return errors.New("Linux v2 no-prepare helper identity differs from the durable reservation")
	}
	var helperExit authority.LinuxCgroupExitProof
	if proofCached != nil {
		if proofCached.HelperExit == nil {
			return errors.New("cached no-Prepare cgroup abort lacks its exact helper wait proof")
		}
		helperExit = *proofCached.HelperExit
	} else {
		if !helperFenced {
			fenceEvidence, err := helper.Control.FenceBeforeAbort(ctx)
			if err == nil {
				if err := fenceEvidence.ValidateFor(owner.grant, helperIdentity); err != nil ||
					fenceEvidence.PrepareAttempted || !fenceEvidence.NoProducerCanAct {
					return errors.Join(errors.New("helper did not prove the exact no-Prepare abort boundary"), err)
				}
			} else if _, waitErr := owner.anchor.WaitHelper(ctx, owner.grant, helperIdentity); waitErr != nil {
				return errors.Join(fmt.Errorf("fence helper after exact no-Prepare stop before reservation abort: %w", err),
					fmt.Errorf("resolve lost fence ACK with exact anchor helper reap: %w", waitErr))
			}
			owner.mu.Lock()
			owner.helperFencedBeforeAbort = true
			owner.mu.Unlock()
		}
		var err error
		helperExit, err = owner.anchor.WaitHelper(ctx, owner.grant, helperIdentity)
		if err != nil {
			return fmt.Errorf("anchor could not reap exact no-Prepare helper before abort: %w", err)
		}
	}
	if !helperExit.ValidFor(helperIdentity, reservation.Anchor) {
		return errors.New("anchor wait result does not prove reaping the exact no-Prepare helper")
	}
	if reservation.HelperExit != nil && !reservation.HelperExit.Equal(helperExit) {
		return errors.New("anchor helper exit differs from its previously retained wait proof")
	}
	var err error
	var removeLeaf func(context.Context, state.LinuxCgroupReservation, authority.LinuxCgroupExitProof) (authority.LinuxCgroupReservationAbortProof, error)
	if proofCached == nil {
		removeLeaf = func(ctx context.Context, reservation state.LinuxCgroupReservation, helperExit authority.LinuxCgroupExitProof) (authority.LinuxCgroupReservationAbortProof, error) {
			helperExitCopy := helperExit
			authorization := platform.LinuxCgroupV2AbortAuthorization{
				LaunchToken: reservation.LaunchToken, OwnerUID: reservation.OwnerUID,
				ReservedLeafIdentity: *reservation.LeafIdentity, CreateStarted: reservation.CreateStarted,
				LauncherGrantPossible: false, Anchor: reservation.Anchor, Mirror: *reservation.Mirror,
				HelperWasCreated: true, Helper: helperIdentity, HelperExit: &helperExitCopy,
				CreatorFenced: true, NoProducerCanAct: true,
			}
			return owner.leaf.RemoveEmptyReservationAfterAbort(ctx, authorization)
		}
	}
	reservation, proof, err := owner.abortNoPrepareReservationAfterHelperExit(ctx, reservation, helperExit, proofCached, removeLeaf)
	if err != nil {
		return fmt.Errorf("complete exact no-Prepare helper-exit/leaf-abort Store sequence: %w", err)
	}
	if err := retryMutation(func() error {
		return owner.anchor.RetireAbortedHelper(ctx, owner.grant.RunKey, owner.grant.Fence, helperIdentity, proof)
	}); err != nil {
		return fmt.Errorf("retire anchor helper only after durable no-Prepare abort: %w", err)
	}
	return owner.completeAbortedReservation(ctx, proof, "finalize no-checkout Linux clone after exact aborted-helper retirement")
}

func (owner *linuxV2ProcessOwner) completeAbortedReservation(
	ctx context.Context,
	proof authority.LinuxCgroupReservationAbortProof,
	cloneErrPrefix string,
) error {
	owner.mu.Lock()
	owner.reservation.AbortProof = &proof
	owner.clearDone = true
	owner.helperReleased = true
	// The persisted exact abort proof (and any helper retirement above) is the
	// no-producer retirement fence for the clone cleanup callback below.
	owner.anchorRetired = true
	owner.mu.Unlock()
	if err := owner.finalizeNoCheckoutCloneAfterRetirement(ctx, nil, &proof); err != nil {
		return fmt.Errorf("%s: %w", cloneErrPrefix, err)
	}
	owner.mu.Lock()
	owner.ownerReleased = true
	owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) finalizePreGate(ctx context.Context) error {
	if !owner.grantArmed || owner.noGateOutcome == nil || owner.reservation.Launcher == nil || owner.reservation.LauncherExit == nil {
		return errors.New("Linux v2 pre-gate stop lacks an armed grant and authenticated never-created outcome")
	}
	evidence, err := owner.stop(ctx)
	if err != nil {
		return err
	}
	if evidence.PreGate == nil || evidence.PreGate.Proof == nil || evidence.PreGate.GateOutcome == nil || evidence.PreGate.LauncherExit == nil {
		return errors.New("Linux v2 helper returned no authenticated pre-gate physical-stop evidence")
	}
	preGate := evidence.PreGate
	if err := preGate.ValidateFor(owner.grant, authority.LinuxCgroupProcessIdentity{PID: owner.helper.PID, Identity: owner.helper.Identity}); err != nil {
		return fmt.Errorf("validate exact Linux v2 pre-gate helper evidence: %w", err)
	}
	if !preGate.GateOutcome.Equal(*owner.noGateOutcome) || !preGate.LauncherExit.Equal(*owner.reservation.LauncherExit) {
		return errors.New("Linux v2 pre-gate stop evidence differs from the durably armed launcher outcome")
	}
	candidate := authority.LinuxCgroupPreGateStopReceipt{
		Version:        authority.LinuxCgroupIdentityVersion,
		LaunchToken:    owner.reservation.LaunchToken,
		CgroupIdentity: *owner.reservation.LeafIdentity,
		OwnerUID:       owner.reservation.OwnerUID, LauncherUID: owner.reservation.LauncherUID,
		Anchor: owner.reservation.Anchor, Helper: *owner.reservation.Helper,
		Launcher: *owner.reservation.Launcher, Mirror: *owner.reservation.Mirror,
		Proof: *preGate.Proof,
	}
	if err := candidate.Validate(); err != nil {
		return fmt.Errorf("construct exact authenticated Linux pre-gate stop receipt: %w", err)
	}
	owner.mu.Lock()
	reservation := owner.reservation
	receiptPersisted := owner.reservation.PreGateStopReceipt != nil
	var cachedReceipt authority.LinuxCgroupPreGateStopReceipt
	if receiptPersisted {
		cachedReceipt = owner.reservation.PreGateStopReceipt.Clone()
	}
	preGateAcked := owner.preGateReceiptAcked
	preGateRelease := owner.preGateRelease
	clearDone := owner.clearDone
	helperReleased := owner.helperReleased
	anchorRetired := owner.anchorRetired
	owner.mu.Unlock()
	var receipt authority.LinuxCgroupPreGateStopReceipt
	if receiptPersisted {
		receipt = cachedReceipt
		if !receipt.Equal(candidate) {
			return errors.New("cached Linux v2 pre-gate receipt differs from exact physical-stop evidence")
		}
	} else {
		receipt = candidate
	}
	return owner.runClosePipeline(&linuxV2ClosePreGateSteps{
		owner: owner, ctx: ctx, reservation: reservation, receipt: receipt,
		receiptPersisted: receiptPersisted, receiptAcked: preGateAcked,
		release: preGateRelease, clearDone: clearDone,
		helperReleased: helperReleased, anchorRetired: anchorRetired,
	})
}

type linuxV2ClosePreGateSteps struct {
	owner *linuxV2ProcessOwner
	ctx   context.Context

	reservation      state.LinuxCgroupReservation
	receipt          authority.LinuxCgroupPreGateStopReceipt
	receiptPersisted bool

	release      *platform.LinuxCgroupV2Release
	releaseProof authority.LinuxCgroupPreGateReleaseProof

	receiptAcked   bool
	clearDone      bool
	helperReleased bool
	anchorRetired  bool
}

func (steps *linuxV2ClosePreGateSteps) claimsCapabilityAfterClear() bool { return true }

func (steps *linuxV2ClosePreGateSteps) persistReceipt() error {
	if steps.receiptPersisted {
		return nil
	}
	if err := retryMutation(func() error {
		return steps.owner.invocation.Callbacks.RecordPreGateStopReceipt(steps.reservation.Clone(), steps.receipt.Clone())
	}); err != nil {
		return fmt.Errorf("persist authenticated Linux v2 pre-gate stop receipt: %w", err)
	}
	steps.reservation.PreGateStopReceipt = cloneLinuxV2PreGateReceipt(&steps.receipt)
	steps.owner.mu.Lock()
	steps.owner.reservation.PreGateStopReceipt = steps.reservation.PreGateStopReceipt
	steps.owner.mu.Unlock()
	return nil
}

func (steps *linuxV2ClosePreGateSteps) acknowledgeReceipt() error {
	if steps.receiptAcked {
		return nil
	}
	return steps.owner.acknowledgeHelperReceipt(
		func() error {
			return steps.owner.helperControl().AcknowledgePreGateStopReceipt(steps.ctx, steps.receipt)
		},
		"acknowledge durable Linux v2 pre-gate stop receipt",
		&steps.owner.preGateReceiptAcked,
	)
}

// Never the gate-bound handoff release method or a generic receipt.
func (steps *linuxV2ClosePreGateSteps) removeLeaf() error {
	if steps.release != nil {
		return nil
	}
	authorization := platform.LinuxCgroupV2PreGateRemovalAuthorization{
		Receipt: steps.receipt, Secret: steps.reservation.Secret, LauncherGrantPossible: true,
	}
	release, removeErr := steps.owner.leaf.RemoveAfterPreGateStopReceipt(steps.ctx, authorization)
	if removeErr != nil {
		release, removeErr = steps.owner.parent.CompletePreGateRemovalAfterReceipt(steps.ctx, *steps.reservation.LeafIdentity, authorization)
	}
	if removeErr != nil {
		return fmt.Errorf("remove authenticated no-gate Linux v2 leaf: %w", removeErr)
	}
	steps.release = &release
	steps.owner.mu.Lock()
	steps.owner.preGateRelease = steps.release
	steps.owner.mu.Unlock()
	return nil
}

func (steps *linuxV2ClosePreGateSteps) clearJournal() error {
	if steps.clearDone {
		return nil
	}
	if err := retryMutation(func() error {
		return steps.owner.invocation.Callbacks.ClearReservationV2(steps.reservation, *steps.release)
	}); err != nil {
		return fmt.Errorf("clear exact no-gate Linux v2 reservation with opaque release: %w", err)
	}
	steps.owner.mu.Lock()
	steps.owner.clearDone = true
	steps.owner.mu.Unlock()
	return nil
}

func (steps *linuxV2ClosePreGateSteps) claimRelease() error {
	releaseProof, issued := steps.owner.preGateReleaseProof(*steps.release)
	if !issued || !releaseProof.ValidFor(steps.receipt) {
		return errors.New("Linux v2 pre-gate release capability differs from its receipt")
	}
	steps.releaseProof = releaseProof
	return nil
}

// No hop here: a never-created launcher cannot own a promoted clone.
func (steps *linuxV2ClosePreGateSteps) promoteClone() error { return nil }

func (steps *linuxV2ClosePreGateSteps) releaseHelper() error {
	if steps.helperReleased {
		return nil
	}
	retired, err := steps.owner.releaseHelperWithAnchorFallback(
		func() error {
			return steps.owner.helperControl().ReleaseAfterPreGateClear(steps.ctx, steps.releaseProof)
		},
		func() error { return steps.owner.retireAnchorPreGate(steps.ctx, steps.releaseProof) },
		"release no-gate Linux v2 helper after durable clear",
		"read back exact anchor pre-gate retirement after lost helper release ACK",
	)
	if err != nil {
		return err
	}
	steps.helperReleased = true
	if retired {
		steps.anchorRetired = true
	}
	return nil
}

func (steps *linuxV2ClosePreGateSteps) retireAnchor() error {
	if steps.anchorRetired {
		return nil
	}
	if err := steps.owner.retireAnchorPreGate(steps.ctx, steps.releaseProof); err != nil {
		return err
	}
	steps.owner.mu.Lock()
	steps.owner.anchorRetired = true
	steps.owner.mu.Unlock()
	return nil
}

func (steps *linuxV2ClosePreGateSteps) settle() error {
	if err := steps.owner.finalizeNoCheckoutCloneAfterRetirement(steps.ctx, &steps.releaseProof, nil); err != nil {
		return fmt.Errorf("finalize no-checkout Linux clone after exact pre-gate retirement: %w", err)
	}
	steps.owner.mu.Lock()
	steps.owner.ownerReleased = true
	steps.owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) retireAnchorPreGate(ctx context.Context, proof authority.LinuxCgroupPreGateReleaseProof) error {
	if owner.helper == nil {
		return errors.New("Linux v2 pre-gate helper handle is unavailable")
	}
	helper := authority.LinuxCgroupProcessIdentity{PID: owner.helper.PID, Identity: owner.helper.Identity}
	if err := retryMutation(func() error { return owner.anchor.RetirePreGateHelper(ctx, owner.grant, helper, proof) }); err != nil {
		return fmt.Errorf("retire exact cleared Linux v2 pre-gate anchor run: %w", err)
	}
	return nil
}

func (owner *linuxV2ProcessOwner) canAbortWithoutProducer() bool {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	return owner.leaf != nil && owner.reservation.LeafIdentity != nil &&
		owner.reservation.Helper == nil && owner.reservation.Launcher == nil &&
		!owner.reservation.LauncherGrantPossible && owner.helper == nil && !owner.helperStartAttempted
}

func (owner *linuxV2ProcessOwner) abortBeforeProducer(ctx context.Context) error {
	owner.mu.Lock()
	reservation := owner.reservation.Clone()
	leaf := owner.leaf
	anchor := owner.anchorID.Process
	cachedProof := owner.abortProof
	owner.mu.Unlock()
	if reservation.AbortProof != nil {
		if cachedProof == nil || !reservation.AbortProof.Equal(*cachedProof) {
			return errors.New("Linux v2 pre-effect abort tombstone differs from the exact cached removal proof")
		}
		reservation.AbortProof = nil
	}
	if reservation.LeafIdentity == nil || reservation.Mirror == nil {
		return errors.New("Linux v2 pre-effect abort is not at the exact reserved-leaf stage")
	}
	authorization := platform.LinuxCgroupV2AbortAuthorization{
		LaunchToken: reservation.LaunchToken, OwnerUID: reservation.OwnerUID,
		ReservedLeafIdentity: *reservation.LeafIdentity, CreateStarted: reservation.CreateStarted,
		LauncherGrantPossible: reservation.LauncherGrantPossible,
		Anchor:                anchor, Mirror: *reservation.Mirror,
		CreatorFenced: true, NoProducerCanAct: true,
	}
	var proof authority.LinuxCgroupReservationAbortProof
	if cachedProof != nil {
		proof = cachedProof.Clone()
	} else {
		measured, err := leaf.RemoveEmptyReservationAfterAbort(ctx, authorization)
		if err != nil {
			return fmt.Errorf("prove exact Linux v2 pre-effect leaf removal: %w", err)
		}
		proof = measured
		owner.mu.Lock()
		copy := measured.Clone()
		owner.abortProof = &copy
		owner.mu.Unlock()
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.AbortReservation(reservation, proof)
	}); err != nil {
		return fmt.Errorf("persist exact Linux v2 no-producer abort tombstone: %w", err)
	}
	// StartHelper was never attempted, so the anchor has no per-run helper record to retire.
	return owner.completeAbortedReservation(ctx, proof, "finalize no-checkout Linux clone after exact no-producer abort")
}

func (owner *linuxV2ProcessOwner) preGateReleaseProof(release platform.LinuxCgroupV2Release) (authority.LinuxCgroupPreGateReleaseProof, bool) {
	if owner.closeSeams.preGateReleaseSnapshot != nil {
		return owner.closeSeams.preGateReleaseSnapshot(release)
	}
	return release.SnapshotPreGate()
}

func cloneLinuxV2PreGateReceipt(value *authority.LinuxCgroupPreGateStopReceipt) *authority.LinuxCgroupPreGateStopReceipt {
	if value == nil {
		return nil
	}
	copy := value.Clone()
	return &copy
}

func cloneLinuxV2CheckoutReceipt(value *authority.LinuxCloneCheckoutReceipt) *authority.LinuxCloneCheckoutReceipt {
	if value == nil {
		return nil
	}
	copy := value.Clone()
	return &copy
}

func cloneLinuxV2PromotionReceipt(value *authority.LinuxClonePromotionReceipt) *authority.LinuxClonePromotionReceipt {
	if value == nil {
		return nil
	}
	copy := value.Clone()
	return &copy
}
