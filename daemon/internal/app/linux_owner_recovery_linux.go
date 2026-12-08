//go:build linux && amd64

package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/linuxpreflight"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

func init() {
	containmentOnlyRecovery = runLinuxContainmentOnlyRecovery
	recoverLinuxV2ContainmentOwner = recoverLinuxV2OwnerJournal
	linuxCloneAbortRecovery = recoverLinuxCloneAbortJournal
	linuxCloneTargetDeleterForRun = linuxCloneTargetRemovalDeleter
	linuxCloneCleanupPersistMutation = func(
		daemon *daemon,
		store journalStore,
		key state.RunKey,
		fence protocol.Fence,
		stage string,
		write func() (state.RunJournal, error),
		matches func(state.RunJournal) bool,
	) error {
		if daemon == nil {
			return errors.New("Linux clone cleanup persistence has no App owner")
		}
		return daemon.persistLinuxV2Mutation(store, key, fence, stage, write, matches)
	}
}

func linuxCloneTargetRemovalDeleter(
	daemon *daemon,
	grant authority.LinuxCloneGrant,
	cleanup authority.LinuxCloneCleanupIntent,
	priorRemoval *authority.LinuxCloneTargetRemovalProof,
) (workspace.LinuxCloneTargetDeleter, error) {
	if daemon == nil || grant.Validate() != nil || cleanup.Validate() != nil ||
		!grant.Intent.Equal(cleanup.Intent) || !grant.Seed.Equal(cleanup.SeedReceipt) {
		return nil, errors.New("Linux clone cleanup anchor callback lacks the exact Begin-cleanup grant")
	}
	if priorRemoval != nil && (priorRemoval.Validate() != nil || !priorRemoval.Intent.Equal(cleanup) ||
		priorRemoval.Disposition != authority.LinuxCloneTargetDispositionRemoved) {
		return nil, errors.New("Linux clone cleanup prior proof differs from the exact persisted target-removal receipt")
	}
	owner, err := daemon.linuxV2OwnerForRecovery()
	if err != nil {
		return nil, err
	}
	anchor := owner.anchor
	if anchor == nil {
		return nil, errors.New("Linux clone cleanup has no authenticated owner anchor")
	}
	anchorIdentity := authority.LinuxCgroupProcessIdentity{
		PID: cleanup.NormalReleaseProof.AnchorPID, Identity: cleanup.NormalReleaseProof.AnchorIdentity,
	}
	return func(
		ctx context.Context,
		rootFD, targetFD int,
		callbackGrant authority.LinuxCloneGrant,
		callbackCleanup authority.LinuxCloneCleanupIntent,
		callbackPrior *authority.LinuxCloneTargetRemovalProof,
	) (authority.LinuxCloneTargetRemovalProof, error) {
		if ctx == nil || !callbackGrant.Intent.Equal(grant.Intent) || !callbackGrant.Seed.Equal(grant.Seed) ||
			!callbackCleanup.Equal(cleanup) || anchorIdentity.Validate() != nil ||
			(priorRemoval == nil && (targetFD < 0 || callbackPrior != nil)) ||
			(priorRemoval != nil && (targetFD >= 0 || callbackPrior == nil || !callbackPrior.Equal(*priorRemoval))) {
			return authority.LinuxCloneTargetRemovalProof{}, errors.New("Workspace clone removal changed its exact Begin-cleanup authority")
		}
		proof, err := anchor.RemoveBCloneAfterReceipt(ctx, rootFD, targetFD, callbackGrant, callbackCleanup, callbackPrior)
		if err != nil {
			return authority.LinuxCloneTargetRemovalProof{}, err
		}
		if proof.Validate() != nil || !proof.Intent.Equal(cleanup) ||
			!proof.RootDeleterExit.ValidFor(proof.RootDeleter, anchorIdentity) {
			return authority.LinuxCloneTargetRemovalProof{}, errors.New("owner anchor returned no exact NormalReleaseProof-bound target-removal witness")
		}
		if priorRemoval != nil && !proof.Equal(*priorRemoval) ||
			priorRemoval == nil && proof.Disposition != authority.LinuxCloneTargetDispositionRemoved {
			return authority.LinuxCloneTargetRemovalProof{}, errors.New("owner anchor target-removal proof differs from its fresh/prior proof mode")
		}
		return proof.Clone(), nil
	}, nil
}

func recoverLinuxCloneAbortJournal(ctx context.Context, daemon *daemon, journal state.RunJournal) error {
	if ctx == nil || daemon == nil || journal.LinuxCloneIntent == nil {
		return errors.New("Linux clone abort recovery lacks its exact context, daemon, or intent")
	}
	fence := linuxV2FenceFromJournal(journal)
	if !linuxV2JournalMatchesFence(journal, journal.Key(), fence) {
		return errors.New("Linux clone abort journal has no exact claim fence")
	}
	return daemon.abortLinuxV2CloneBeforeCheckout(ctx, journal.Key(), fence, *journal.LinuxCloneIntent)
}

func recoverLinuxV2OwnerJournal(ctx context.Context, daemon *daemon, journal state.RunJournal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !hasLinuxV2ContainmentState(journal) {
		return nil
	}
	if !hasPendingLinuxV2Containment(journal) {
		if journal.HasProcessDetails() || journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil ||
			journal.ContainmentScans != nil || journal.ContainmentUnproven {
			return errors.New("released Linux v2 tombstone still has a live process marker or authority")
		}
		if journal.ContainmentCgroup != nil && journal.ContainmentCgroup.AbortProof != nil {
			return retireLinuxV2AbortTombstone(ctx, daemon, journal, *journal.ContainmentCgroup, *journal.ContainmentCgroup.AbortProof)
		}
		if journal.ContainmentCgroupPreGateReleaseProof != nil {
			return retireLinuxV2PreGateClearedTombstone(ctx, daemon, journal, *journal.ContainmentCgroupPreGateReleaseProof)
		}
		if journal.ContainmentCgroupReleaseProof != nil {
			if err := daemon.reconcileLinuxClonePromotion(ctx, journal, platform.LinuxCgroupV2Release{}); err != nil {
				return fmt.Errorf("reconcile promotion from the durable Linux v2 release tombstone: %w", err)
			}
			return retireLinuxV2ClearedTombstone(ctx, daemon, journal, *journal.ContainmentCgroupReleaseProof)
		}
		return errors.New("Linux v2 release tombstone cannot be reconciled until the anchor exposes its exact post-clear retirement proof")
	}
	if journal.ContainmentCgroup == nil || journal.ContainmentCgroup.AbortProof != nil ||
		journal.ContainmentScans != nil || journal.ContainmentUnproven {
		return errors.New("Linux v2 journal lacks a complete recoverable cgroup reservation")
	}
	reservation := journal.ContainmentCgroup.Clone()
	if !reservation.CreateStarted {
		fence := linuxV2FenceFromJournal(journal)
		if !linuxV2JournalMatchesFence(journal, journal.Key(), fence) {
			return errors.New("never-created Linux reservation has no exact claim fence")
		}
		return daemon.abortNeverCreatedLinuxV2Reservation(journal.Key(), fence, reservation)
	}
	if !reservation.CreateStarted || reservation.LeafIdentity == nil || reservation.Helper == nil ||
		reservation.Mirror == nil || reservation.RecoveryEndpoint == "" {
		return errors.New("Linux v2 reservation has no pinned leaf/helper identity for recovery")
	}
	fence := linuxV2FenceFromJournal(journal)
	if !linuxV2JournalMatchesFence(journal, journal.Key(), fence) {
		return errors.New("Linux v2 journal claim fence is incomplete")
	}
	grant := linuxV2GrantFromJournal(journal.Key(), fence, reservation)
	if err := grant.Validate(); err != nil {
		return fmt.Errorf("validate exact Linux v2 anchor grant from RunJournal: %w", err)
	}
	owner, err := daemon.linuxV2OwnerForRecovery()
	if err != nil {
		return err
	}
	anchor, err := owner.anchor.Discover(ctx)
	if err != nil {
		return fmt.Errorf("discover exact Linux v2 recovery anchor: %w", err)
	}
	if !anchor.Process.Equal(reservation.Anchor) || !anchor.Parent.Equal(reservation.Parent) || anchor.OwnerUID != reservation.OwnerUID {
		return errors.New("Linux v2 recovery anchor or delegated parent differs from the durable reservation")
	}
	helper, lookupErr := owner.anchor.LookupHelper(ctx, grant)
	if lookupErr != nil {
		return fmt.Errorf("lookup exact RunKey-bound Linux owner helper: %w", lookupErr)
	}
	defer helper.Close()
	if helper.Identity != reservation.Helper.Identity || helper.PID != reservation.Helper.PID {
		return errors.New("Linux owner anchor returned a helper that differs from the durable reservation")
	}
	if helper.ParentFD == nil || helper.LeafFD == nil {
		return errors.New("anchor did not transfer both continuous v2 parent and leaf pins")
	}
	parent, err := platform.AdoptLinuxCgroupV2Parent(int(helper.ParentFD.Fd()), reservation.Parent)
	if err != nil {
		return fmt.Errorf("adopt anchor-transferred pinned Linux cgroup parent: %w", err)
	}
	defer parent.Close()
	callbacks := daemon.linuxV2JournalCallbacks(journal.Key(), fence)
	if reservation.PreGateStopReceipt != nil {
		return recoverLinuxV2PreGateStop(ctx, daemon, parent, owner.anchor, helper, grant, reservation, callbacks)
	}
	if (journal.ContainmentHandoff == nil) == (journal.ContainmentAuthority == nil) {
		if journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil {
			return errors.New("Linux v2 reservation has conflicting pending and committed owners")
		}
		noLauncherGrant := !reservation.LauncherGrantPossible && reservation.Launcher == nil &&
			reservation.LauncherExit == nil && reservation.Gate == nil
		if noLauncherGrant {
			var evidence *platform.LinuxOwnerHelperV2StopEvidence
			if helper.Control != nil && helper.HelperExit == nil && reservation.HelperExit == nil {
				measured, err := helper.Control.Stop(ctx)
				if err != nil {
					return fmt.Errorf("stop exact pre-launcher Linux v2 helper: %w", err)
				}
				if measured.PreGate == nil || measured.PreGate.PrepareAttempted {
					return errors.New("pre-launcher helper stop lacks the exact no-Prepare producer fence")
				}
				if err := measured.PreGate.ValidateFor(grant, *reservation.Helper); err != nil {
					return fmt.Errorf("validate exact pre-launcher helper stop evidence: %w", err)
				}
				evidence = &measured
			}
			return recoverLinuxV2NoPrepareAbort(ctx, daemon, parent, owner.anchor, helper, grant, journal, reservation, evidence, callbacks)
		}
		if !reservation.LauncherGrantPossible || reservation.Launcher == nil {
			return errors.New("pre-handoff Linux v2 owner lacks the exact launcher-granted reservation")
		}
		if helper.Control == nil || helper.HelperExit != nil || reservation.HelperExit != nil {
			reaped, err := owner.anchor.WaitReapRun(ctx, grant, *reservation.Helper)
			if err != nil {
				return fmt.Errorf("anchor could not stop and reap the exact unhanded RunKey after helper death: %w", err)
			}
			facts, err := linuxV2AnchorReapFactsForReservation(grant, reservation, reaped)
			if err != nil {
				return err
			}
			if helper.HelperExit != nil && !helper.HelperExit.Equal(facts.helperExit) {
				return errors.New("anchor run-reap helper exit differs from the exact RunKey lookup")
			}
			if facts.gate == nil {
				if reaped.Stop.GateOutcome == nil {
					return errors.New("dead pre-handoff helper left neither an exact gate nor authenticated gate-never-produced outcome")
				}
				journal, reservation, err = bindRecoveredV2AnchorPreGateStopReceipt(
					ctx, daemon, journal, reservation, grant, reaped, callbacks,
				)
				if err != nil {
					return err
				}
				return recoverLinuxV2PreGateStop(ctx, daemon, parent, owner.anchor, helper, grant, reservation, callbacks)
			}
			journal, reservation, err = bindRecoveredV2AnchorGate(
				ctx, daemon, journal, reservation, grant, reaped, callbacks,
			)
			if err != nil {
				return err
			}
			return recoverLinuxV2GateStop(
				ctx, daemon, parent, owner.anchor, helper, grant, journal, reservation, callbacks, nil, &reaped,
			)
		}
		journal, reservation, evidence, preGate, err := bindRecoveredV2UnhandedHelperStop(ctx, daemon, journal, reservation, grant, helper.Control, callbacks)
		if err != nil {
			return err
		}
		if preGate {
			return recoverLinuxV2PreGateStop(ctx, daemon, parent, owner.anchor, helper, grant, reservation, callbacks)
		}
		return recoverLinuxV2GateStop(ctx, daemon, parent, owner.anchor, helper, grant, journal, reservation, callbacks, &evidence, nil)
	}
	return recoverLinuxV2GateStop(ctx, daemon, parent, owner.anchor, helper, grant, journal, reservation, callbacks, nil, nil)
}

func retireLinuxV2ClearedTombstone(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	proof authority.SupervisorHandoffReleaseProof,
) error {
	if ctx == nil || daemon == nil || proof.Validate() != nil ||
		proof.Version != authority.SupervisorHandoffVersionV2 || proof.OwnerKind != authority.OwnerKindLinuxHelper ||
		proof.CgroupIdentity == nil || proof.StopReceipt == nil ||
		journal.ContainmentCgroup != nil || journal.ContainmentCgroupPreGateReleaseProof != nil ||
		journal.HasProcessDetails() || journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil ||
		journal.ContainmentScans != nil || journal.ContainmentUnproven {
		return errors.New("Linux v2 normal release tombstone is not exact or still has an active owner")
	}
	fence := linuxV2FenceFromJournal(journal)
	if !linuxV2JournalMatchesFence(journal, journal.Key(), fence) {
		return errors.New("Linux v2 normal release tombstone has no exact claim fence")
	}
	owner, err := daemon.linuxV2OwnerForRecovery()
	if err != nil {
		return err
	}
	identity, err := owner.anchor.Discover(ctx)
	if err != nil {
		return fmt.Errorf("discover anchor for cleared Linux v2 run retirement: %w", err)
	}
	if !identity.Process.Equal(authority.LinuxCgroupProcessIdentity{PID: proof.AnchorPID, Identity: proof.AnchorIdentity}) ||
		!identity.Parent.Equal(proof.CgroupIdentity.Parent) || identity.OwnerUID != proof.OwnerUID {
		return errors.New("cleared Linux v2 run anchor differs from its exact release tombstone")
	}
	helper := authority.LinuxCgroupProcessIdentity{PID: proof.SupervisorPID, Identity: proof.SupervisorIdentity}
	key := platform.LinuxOwnerAnchorRunKey{RunID: journal.RunID, Generation: journal.Generation}
	if err := owner.anchor.RetireClearedRunWithProof(ctx, key, fence, helper, proof); err != nil {
		return fmt.Errorf("retire exact cleared Linux v2 run after durable release: %w", err)
	}
	return nil
}

func retireLinuxV2PreGateClearedTombstone(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	proof authority.LinuxCgroupPreGateReleaseProof,
) error {
	if ctx == nil || daemon == nil || proof.Validate() != nil ||
		journal.ContainmentCgroup != nil || journal.ContainmentCgroupReleaseProof != nil ||
		journal.HasProcessDetails() || journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil ||
		journal.ContainmentScans != nil || journal.ContainmentUnproven {
		return errors.New("Linux v2 pre-gate release tombstone is not exact or still has an active owner")
	}
	fence := linuxV2FenceFromJournal(journal)
	if !linuxV2JournalMatchesFence(journal, journal.Key(), fence) {
		return errors.New("Linux v2 pre-gate release tombstone has no exact claim fence")
	}
	owner, err := daemon.linuxV2OwnerForRecovery()
	if err != nil {
		return err
	}
	identity, err := owner.anchor.Discover(ctx)
	if err != nil {
		return fmt.Errorf("discover anchor for cleared Linux v2 pre-gate retirement: %w", err)
	}
	if !identity.Process.Equal(proof.Receipt.Anchor) || !identity.Parent.Equal(proof.Receipt.CgroupIdentity.Parent) ||
		identity.OwnerUID != proof.Receipt.OwnerUID {
		return errors.New("cleared Linux v2 pre-gate anchor differs from its exact receipt")
	}
	key := platform.LinuxOwnerAnchorRunKey{RunID: journal.RunID, Generation: journal.Generation}
	if err := owner.anchor.RetirePreGateClearedRunWithProof(ctx, key, fence, proof.Receipt.Helper, proof); err != nil {
		return fmt.Errorf("retire exact cleared Linux v2 pre-gate run: %w", err)
	}
	return nil
}

func recoverLinuxV2NoPrepareAbort(
	ctx context.Context,
	daemon *daemon,
	parent *platform.LinuxCgroupV2Parent,
	anchor *platform.LinuxOwnerAnchorClient,
	helper *platform.LinuxOwnerAnchorHelper,
	grant platform.LinuxOwnerAnchorGrant,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	stopEvidence *platform.LinuxOwnerHelperV2StopEvidence,
	callbacks execution.LinuxV2JournalCallbacks,
) error {
	if ctx == nil || daemon == nil || parent == nil || anchor == nil || helper == nil ||
		reservation.Validate() != nil || reservation.Helper == nil || reservation.LeafIdentity == nil || reservation.Mirror == nil ||
		!reservation.CreateStarted || reservation.LauncherGrantPossible || reservation.Launcher != nil ||
		reservation.LauncherExit != nil || reservation.Gate != nil || reservation.PreGateStopReceipt != nil ||
		reservation.AbortProof != nil || helper.LeafFD == nil {
		return errors.New("Linux no-Prepare abort lacks the exact bound helper-only reservation")
	}
	helperIdentity := *reservation.Helper
	if !helperIdentity.Equal(authority.LinuxCgroupProcessIdentity{PID: helper.PID, Identity: helper.Identity}) ||
		grant.RunKey != (platform.LinuxOwnerAnchorRunKey{RunID: journal.RunID, Generation: journal.Generation}) ||
		grant.Fence != linuxV2FenceFromJournal(journal) || !grant.Anchor.Equal(reservation.Anchor) ||
		!grant.Parent.Equal(reservation.Parent) || !grant.Leaf.Equal(*reservation.LeafIdentity) ||
		parent.OwnerUID() != reservation.OwnerUID || !parent.Identity().Equal(reservation.Parent) {
		return errors.New("Linux no-Prepare abort helper or grant differs from the exact RunJournal")
	}
	var control linuxV2RecoveryHelperControl
	if helper.Control != nil && helper.HelperExit == nil && reservation.HelperExit == nil {
		control = helper.Control
	}
	journal, reservation, helperExit, err := persistRecoveredV2NoPrepareHelperExit(
		ctx, daemon, control, anchor, grant, journal, reservation, stopEvidence, callbacks,
	)
	if err != nil {
		return err
	}
	if helper.HelperExit != nil && !helper.HelperExit.Equal(helperExit) {
		return errors.New("anchor helper exit differs from its previously retained wait proof")
	}
	leaf, err := parent.AdoptLeaf(reservation.LeafIdentity.LeafName, int(helper.LeafFD.Fd()), *reservation.LeafIdentity)
	if err != nil {
		return fmt.Errorf("adopt exact no-Prepare reserved leaf pin: %w", err)
	}
	defer leaf.Close()
	helperExitCopy := helperExit
	authorization := platform.LinuxCgroupV2AbortAuthorization{
		LaunchToken: reservation.LaunchToken, OwnerUID: reservation.OwnerUID,
		ReservedLeafIdentity: *reservation.LeafIdentity, CreateStarted: true,
		LauncherGrantPossible: false, Anchor: reservation.Anchor, Mirror: *reservation.Mirror,
		HelperWasCreated: true, Helper: helperIdentity, HelperExit: &helperExitCopy,
		CreatorFenced: true, NoProducerCanAct: true,
	}
	proof, err := leaf.RemoveEmptyReservationAfterAbort(ctx, authorization)
	if err != nil {
		return fmt.Errorf("remove only the exact empty pre-launcher leaf after helper reap: %w", err)
	}
	if err := callbacks.AbortReservation(reservation, proof); err != nil {
		return fmt.Errorf("persist exact pre-launcher cgroup abort proof: %w", err)
	}
	latest, err := daemon.store.LoadJournal(journal.Key())
	if err != nil || !linuxV2JournalMatchesFence(latest, journal.Key(), grant.Fence) ||
		latest.ContainmentCgroup == nil || latest.ContainmentCgroup.AbortProof == nil ||
		!latest.ContainmentCgroup.AbortProof.Equal(proof) || latest.HasProcessDetails() ||
		latest.ContainmentAuthority != nil || latest.ContainmentHandoff != nil {
		return fmt.Errorf("read back exact pre-launcher cgroup abort proof: %w", appErrorOr(err, "abort proof is missing"))
	}
	if err := anchor.RetireAbortedHelper(ctx, grant.RunKey, grant.Fence, helperIdentity, proof); err != nil {
		return fmt.Errorf("retire exact pre-launcher helper after durable no-producer abort: %w", err)
	}
	return nil
}

type linuxV2RecoveryHelperControl interface {
	Stop(context.Context) (platform.LinuxOwnerHelperV2StopEvidence, error)
	FenceBeforeAbort(context.Context) (platform.LinuxOwnerHelperV2PreGateStopEvidence, error)
}

type linuxV2RecoveryRunReaper interface {
	WaitReapRun(context.Context, platform.LinuxOwnerAnchorGrant, authority.LinuxCgroupProcessIdentity) (platform.LinuxOwnerAnchorRunReapResult, error)
}

func (daemon *daemon) abortNeverCreatedLinuxV2Reservation(key state.RunKey, fence protocol.Fence, expected state.LinuxCgroupReservation) error {
	if fence.Generation != key.Generation || fence.RuntimeID == "" || fence.ClaimID == "" || fence.LeaseToken == "" {
		return errors.New("never-created Linux reservation has no exact claim fence")
	}
	if err := expected.Validate(); err != nil || expected.CreateStarted || expected.LauncherGrantPossible ||
		expected.LeafIdentity != nil || expected.Helper != nil || expected.Launcher != nil || expected.LauncherExit != nil ||
		expected.Gate != nil || expected.HelperExit != nil || expected.AbortProof != nil || expected.PreGateStopReceipt != nil ||
		expected.Mirror == nil {
		return errors.New("Linux reservation is not an exact never-created state")
	}
	return daemon.persistLinuxV2Mutation(daemon.store, key, fence, "abort never-created cgroup reservation", func() (state.RunJournal, error) {
		return daemon.store.AbortNeverCreatedLinuxCgroupReservation(key, fence, expected)
	}, func(journal state.RunJournal) bool {
		if journal.ContainmentCgroup == nil || journal.ContainmentCgroup.AbortProof == nil {
			return false
		}
		current := journal.ContainmentCgroup.Clone()
		proof := current.AbortProof.Clone()
		current.AbortProof = nil
		return current.Equal(expected) && proof.LeafDisposition == authority.LinuxCgroupAbortLeafNeverCreated &&
			proof.ValidFor(expected.LaunchToken, expected.Parent, expected.LeafName, false, expected.OwnerUID,
				expected.Anchor, *expected.Mirror, nil, nil)
	})
}

func retireLinuxV2AbortTombstone(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	proof authority.LinuxCgroupReservationAbortProof,
) error {
	if err := reservation.Validate(); err != nil || proof.Validate() != nil || reservation.AbortProof == nil ||
		!reservation.AbortProof.Equal(proof) || !proof.ValidFor(reservation.LaunchToken, reservation.Parent,
		reservation.LeafName, reservation.CreateStarted, reservation.OwnerUID, reservation.Anchor,
		*reservation.Mirror, reservation.Helper, reservation.Launcher) {
		return errors.New("Linux v2 abort tombstone does not match the exact reservation")
	}
	if proof.Helper == nil {
		if proof.Launcher != nil {
			return errors.New("Linux v2 abort tombstone has a launcher without its helper")
		}
		return nil
	}
	owner, err := daemon.linuxV2OwnerForRecovery()
	if err != nil {
		return err
	}
	identity, err := owner.anchor.Discover(ctx)
	if err != nil {
		return fmt.Errorf("discover anchor for aborted Linux v2 helper retirement: %w", err)
	}
	if !identity.Process.Equal(reservation.Anchor) || !identity.Parent.Equal(reservation.Parent) || identity.OwnerUID != reservation.OwnerUID {
		return errors.New("aborted Linux v2 helper anchor differs from its exact journal tombstone")
	}
	fence := linuxV2FenceFromJournal(journal)
	if !linuxV2JournalMatchesFence(journal, journal.Key(), fence) {
		return errors.New("aborted Linux v2 helper tombstone has no exact claim fence")
	}
	key := platform.LinuxOwnerAnchorRunKey{RunID: journal.RunID, Generation: journal.Generation}
	if err := owner.anchor.RetireAbortedHelper(ctx, key, fence, *proof.Helper, proof); err != nil {
		return fmt.Errorf("retire exact aborted Linux v2 helper: %w", err)
	}
	return nil
}

func (daemon *daemon) linuxV2OwnerForRecovery() (*linuxV2OwnerResources, error) {
	daemon.linuxV2OwnerInitMu.Lock()
	defer daemon.linuxV2OwnerInitMu.Unlock()
	if daemon.linuxV2Owner != nil {
		owner, ok := daemon.linuxV2Owner.(*linuxV2OwnerResources)
		if !ok {
			return nil, errors.New("Linux v2 recovery cannot use a non-platform test owner")
		}
		return owner, nil
	}
	factory := daemon.options.linuxV2NativeOwnerFactory
	if factory == nil {
		factory = defaultLinuxV2NativeOwnerFactory
	}
	created, err := factory(daemon.config)
	if err != nil {
		return nil, fmt.Errorf("initialize Linux v2 recovery anchor and delegated parent: %w", err)
	}
	owner, ok := created.(*linuxV2OwnerResources)
	if !ok || owner == nil {
		if created != nil {
			_ = created.Close()
		}
		return nil, errors.New("Linux v2 recovery requires the platform-pinned owner runtime")
	}
	daemon.linuxV2Owner = owner
	return owner, nil
}

func recoverLinuxV2GateStop(
	ctx context.Context,
	daemon *daemon,
	parent *platform.LinuxCgroupV2Parent,
	anchor *platform.LinuxOwnerAnchorClient,
	helper *platform.LinuxOwnerAnchorHelper,
	grant platform.LinuxOwnerAnchorGrant,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	callbacks execution.LinuxV2JournalCallbacks,
	observed *platform.LinuxOwnerHelperV2StopEvidence,
	reaped *platform.LinuxOwnerAnchorRunReapResult,
) error {
	handoff, supervisor, receipt, err := linuxV2JournalOwner(journal)
	if err != nil {
		return err
	}
	if receipt == nil {
		var stopProof authority.LinuxCgroupStopProof
		if reaped != nil || helper.HelperExit != nil || reservation.HelperExit != nil || helper.Control == nil {
			if reaped == nil {
				measured, waitErr := anchor.WaitReapRun(ctx, grant, *reservation.Helper)
				if waitErr != nil {
					return fmt.Errorf("anchor could not stop and reap the exact v2 RunKey after helper death: %w", waitErr)
				}
				reaped = &measured
			}
			facts, factsErr := linuxV2AnchorReapFactsForReservation(grant, reservation, *reaped)
			if factsErr != nil {
				return factsErr
			}
			if facts.gate == nil || facts.gateExit == nil || reservation.Gate == nil || !facts.gate.Equal(*reservation.Gate) {
				return errors.New("anchor run-reap result lacks the exact durable Linux v2 gate")
			}
			if supervisor == nil && linuxV2AnchorReportsGateRelease(reaped.Stop) {
				return errors.New("pending handoff cannot authorize a reported B RELEASE attempt")
			}
			if helper.HelperExit != nil && !helper.HelperExit.Equal(facts.helperExit) {
				return errors.New("anchor run-reap helper exit differs from the exact RunKey lookup")
			}
			journal, reservation, err = persistRecoveredV2HelperExit(ctx, daemon, journal, reservation, facts.helperExit, callbacks)
			if err != nil {
				return err
			}
			stopProof, err = linuxV2MirrorStopProofFromAnchorReap(reservation, *reaped, facts)
			if err != nil {
				return err
			}
		} else {
			if observed == nil {
				var evidence platform.LinuxOwnerHelperV2StopEvidence
				evidence, err = helper.Control.Stop(ctx)
				if err != nil {
					return fmt.Errorf("request exact helper stop proof: %w", err)
				}
				observed = &evidence
			}
			if observed.PreGate != nil {
				return errors.New("pre-gate stop evidence requires the separate no-target receipt path")
			}
			if reservation.Launcher == nil || reservation.Gate == nil {
				return errors.New("Linux v2 stop evidence has no durable launcher and gate identity")
			}
			if err := observed.ValidateFor(grant, *reservation.Helper, *reservation.Launcher, *reservation.Gate); err != nil {
				return fmt.Errorf("validate exact helper physical stop observations: %w", err)
			}
			if supervisor == nil && (observed.AnchorStop == nil || linuxV2AnchorReportsGateRelease(*observed.AnchorStop)) {
				return errors.New("pending handoff cannot authorize a helper-reported B RELEASE attempt")
			}
			stopProof = observed.Proof
		}
		var value authority.Supervisor
		if supervisor != nil {
			value = supervisor.Clone()
			value.StopReceipt = nil
		} else {
			value, err = handoff.ToSupervisor()
			if err != nil {
				return fmt.Errorf("convert exact Linux v2 handoff before stop receipt: %w", err)
			}
		}
		stopReceipt := linuxV2StopReceipt(value, stopProof)
		if !stopReceipt.ValidFor(value) {
			return errors.New("measured physical stop observations do not form the exact durable v2 receipt")
		}
		if err := callbacks.RecordStopReceipt(handoff, stopReceipt); err != nil {
			return fmt.Errorf("persist observed Linux v2 stop receipt: %w", err)
		}
		receipt = &stopReceipt
	}
	if receipt == nil || handoff.StopReceipt != nil && !handoff.StopReceipt.Equal(*receipt) ||
		supervisor != nil && !receipt.ValidFor(*supervisor) ||
		supervisor == nil && !receipt.ValidForHandoff(handoff) {
		return errors.New("durable Linux v2 stop receipt differs from the exact owner")
	}
	if err := callbacks.RecordStopReceipt(handoff, *receipt); err != nil {
		return fmt.Errorf("replay exact durable Linux v2 stop receipt: %w", err)
	}
	latest, err := daemon.store.LoadJournal(journal.Key())
	if err != nil {
		return fmt.Errorf("read back durable Linux v2 stop receipt: %w", err)
	}
	if supervisor != nil {
		if latest.ContainmentAuthority == nil || latest.ContainmentAuthority.StopReceipt == nil || !latest.ContainmentAuthority.StopReceipt.Equal(*receipt) {
			return errors.New("committed Linux v2 stop receipt readback differs from the exact authority")
		}
		supervisorCopy := latest.ContainmentAuthority.Clone()
		supervisor = &supervisorCopy
	} else {
		if latest.ContainmentHandoff == nil || latest.ContainmentHandoff.StopReceipt == nil || !latest.ContainmentHandoff.StopReceipt.Equal(*receipt) {
			return errors.New("pending Linux v2 stop receipt readback differs from the exact handoff")
		}
		handoff = latest.ContainmentHandoff.Clone()
	}
	if helper.Control != nil && helper.HelperExit == nil && reaped == nil {
		if err := helper.Control.AcknowledgeStopReceipt(ctx, *receipt); err != nil {
			return fmt.Errorf("acknowledge durable Linux v2 stop receipt to helper: %w", err)
		}
	}
	identity := *reservation.LeafIdentity
	removal := platform.LinuxCgroupV2RemovalAuthorization{Handoff: &handoff, Receipt: *receipt}
	if supervisor != nil {
		removal.Handoff = nil
		removal.Supervisor = supervisor
	}
	leaf, leafErr := parent.AdoptLeaf(identity.LeafName, int(helper.LeafFD.Fd()), identity)
	var release platform.LinuxCgroupV2Release
	if leafErr == nil {
		release, leafErr = leaf.RemoveAfterStopReceipt(ctx, removal)
		_ = leaf.Close()
	}
	if leafErr != nil {
		release, err = parent.CompleteRemovalAfterStopReceipt(ctx, identity, removal)
		if err != nil {
			return errors.Join(fmt.Errorf("remove exact stopped Linux v2 leaf: %w", leafErr), fmt.Errorf("complete only receipt-backed exact absence: %w", err))
		}
	}
	proof, issued := release.Snapshot()
	if !issued {
		return errors.New("Linux cgroup platform returned no opaque post-removal release")
	}
	latest, err = daemon.store.LoadJournal(journal.Key())
	if err != nil {
		return fmt.Errorf("reload RunJournal before clone promotion reconciliation: %w", err)
	}
	if err := daemon.reconcileLinuxClonePromotion(ctx, latest, release); err != nil {
		return fmt.Errorf("reconcile exact Linux clone promotion before containment clear: %w", err)
	}
	if supervisor != nil {
		if err := callbacks.ClearProcessDetailsV2(supervisor.TargetPID, supervisor.TargetIdentity, release); err != nil {
			return fmt.Errorf("clear committed Linux v2 process after physical removal: %w", err)
		}
	} else {
		if err := callbacks.ClearHandoffV2(handoff, release); err != nil {
			return fmt.Errorf("clear pending Linux v2 handoff after physical removal: %w", err)
		}
	}
	if helper.Control != nil {
		if err := helper.Control.ReleaseAfterClear(ctx, proof); err != nil {
			return fmt.Errorf("release helper after durable v2 clear: %w", err)
		}
	}
	if anchor == nil {
		return errors.New("Linux v2 helper retirement lacks the authenticated owner anchor")
	}
	if err := anchor.RetireHelper(ctx, grant, *reservation.Helper, proof); err != nil {
		return fmt.Errorf("retire exact Linux v2 helper after release: %w", err)
	}
	return nil
}

func recoverLinuxV2PreGateStop(
	ctx context.Context,
	daemon *daemon,
	parent *platform.LinuxCgroupV2Parent,
	anchor *platform.LinuxOwnerAnchorClient,
	helper *platform.LinuxOwnerAnchorHelper,
	grant platform.LinuxOwnerAnchorGrant,
	reservation state.LinuxCgroupReservation,
	callbacks execution.LinuxV2JournalCallbacks,
) error {
	receipt := reservation.PreGateStopReceipt.Clone()
	if receipt.Validate() != nil || reservation.LeafIdentity == nil || reservation.Helper == nil {
		return errors.New("durable Linux pre-gate receipt has no exact reserved leaf/helper")
	}
	if err := callbacks.RecordPreGateStopReceipt(withoutLinuxV2PreGateReceipt(reservation), receipt); err != nil {
		return fmt.Errorf("replay exact Linux pre-gate physical receipt: %w", err)
	}
	if helper.Control != nil && helper.HelperExit == nil {
		if err := helper.Control.AcknowledgePreGateStopReceipt(ctx, receipt); err != nil {
			return fmt.Errorf("acknowledge durable Linux pre-gate receipt: %w", err)
		}
	}
	identity := *reservation.LeafIdentity
	authorization := platform.LinuxCgroupV2PreGateRemovalAuthorization{
		Receipt: receipt, Secret: reservation.Secret, LauncherGrantPossible: reservation.LauncherGrantPossible,
	}
	leaf, leafErr := parent.AdoptLeaf(identity.LeafName, int(helper.LeafFD.Fd()), identity)
	var release platform.LinuxCgroupV2Release
	if leafErr == nil {
		release, leafErr = leaf.RemoveAfterPreGateStopReceipt(ctx, authorization)
		_ = leaf.Close()
	}
	if leafErr != nil {
		var completionErr error
		release, completionErr = parent.CompletePreGateRemovalAfterReceipt(ctx, identity, authorization)
		if completionErr != nil {
			return errors.Join(fmt.Errorf("remove exact receipt-stopped pre-gate leaf: %w", leafErr), fmt.Errorf("complete only receipt-backed pre-gate absence: %w", completionErr))
		}
	}
	proof, issued := release.SnapshotPreGate()
	if !issued || !proof.ValidFor(receipt) {
		return errors.New("Linux platform returned no exact opaque pre-gate release")
	}
	latest, err := daemon.store.LoadJournal(state.RunKey{RunID: grant.RunKey.RunID, Generation: grant.RunKey.Generation})
	if err != nil || latest.ContainmentCgroup == nil {
		return fmt.Errorf("read exact pre-gate reservation before clear: %w", appErrorOr(err, "reservation is absent"))
	}
	if err := callbacks.ClearReservationV2(*latest.ContainmentCgroup, release); err != nil {
		return fmt.Errorf("clear receipt-released pre-gate reservation: %w", err)
	}
	if helper.Control != nil && helper.HelperExit == nil {
		if err := helper.Control.ReleaseAfterPreGateClear(ctx, proof); err != nil {
			return fmt.Errorf("release helper after durable pre-gate clear: %w", err)
		}
	}
	if anchor == nil {
		return errors.New("pre-gate helper retirement lacks the authenticated owner anchor")
	}
	if err := anchor.RetirePreGateHelper(ctx, grant, *reservation.Helper, proof); err != nil {
		return fmt.Errorf("retire pre-gate helper after release: %w", err)
	}
	return nil
}

func runLinuxContainmentOnlyRecovery(ctx context.Context, value config.Config) (result error) {
	if ctx == nil {
		return errors.New("Linux containment-only recovery requires a context and StateDir")
	}
	stateDir, err := linuxpreflight.NormalizeOwnerStateDir(value.StateDir)
	if err != nil {
		return fmt.Errorf("normalize Linux containment-only StateDir against root working directory: %w", err)
	}
	value.StateDir = stateDir
	if value.StateDir == "" || !filepath.IsAbs(value.StateDir) || filepath.Clean(value.StateDir) != value.StateDir {
		return errors.New("Linux containment-only recovery requires a context and StateDir")
	}
	ctx, cancel := context.WithTimeout(ctx, value.CleanupTimeout())
	defer cancel()
	store, err := state.New(value.StateDir)
	if err != nil {
		return fmt.Errorf("acquire exclusive StateDir Store lock for recovery-only command: %w", err)
	}
	recovery := &daemon{
		config: value,
		store:  store,
		options: options{
			store: store, clock: time.Now,
			terminatePersist: func(pid int, identity string) error {
				return terminatePersistedProcessWithContext(ctx, pid, identity)
			},
			terminatePersistAuthority:             terminatePersistedProcessWithAuthority,
			terminatePersistAuthorityWithScanSeal: terminatePersistedProcessWithAuthorityScanSeal,
		},
		recoveryOnly:       true,
		background:         ctx,
		running:            make(map[state.RunKey]*runningRun),
		recoveredStops:     make(map[state.RunKey]recoveredProcessStop),
		retainedWorkspaces: make(map[state.RunKey]struct{}),
	}
	defer func() {
		recovery.close()
		result = errors.Join(result, store.Close())
	}()
	journals, err := store.ListJournals()
	if err != nil {
		return fmt.Errorf("read all RunJournals under recovery-only lock: %w", err)
	}
	return recoverContainmentOnlyJournals(ctx, recovery, journals)
}

// recoverContainmentOnlyJournals performs only physical-containment recovery
// and durable proof/clear mutations. The caller must already own the Store's
// exclusive StateDir lock.
func recoverContainmentOnlyJournals(ctx context.Context, recovery *daemon, journals []state.RunJournal) error {
	var unresolved error
	for _, journal := range journals {
		if err := ctx.Err(); err != nil {
			return errors.Join(unresolved, err)
		}
		switch {
		case hasLinuxV2ContainmentState(journal):
			if err := recoverLinuxV2OwnerJournal(ctx, recovery, journal); err != nil {
				unresolved = errors.Join(unresolved, fmt.Errorf("recover v2 owner %s/%d: %w", journal.RunID, journal.Generation, err))
			}
		case journal.ContainmentHandoff != nil:
			if err := recovery.recoverPersistedSupervisorHandoff(journal.Key(), *journal.ContainmentHandoff); err != nil {
				unresolved = errors.Join(unresolved, fmt.Errorf("recover v1 handoff %s/%d: %w", journal.RunID, journal.Generation, err))
			}
		case journal.HasProcessDetails():
			if err := recovery.stopPersistedProcess(ctx, journal); err != nil {
				unresolved = errors.Join(unresolved, fmt.Errorf("stop legacy process %s/%d: %w", journal.RunID, journal.Generation, err))
				continue
			}
			if _, err := recovery.clearPersistedProcessDetails(journal.Key(), journal.PID, journal.ProcessIdentity); err != nil {
				unresolved = errors.Join(unresolved, fmt.Errorf("clear legacy process %s/%d after proof: %w", journal.RunID, journal.Generation, err))
			}
		case journal.HasPendingContainment() || journal.ContainmentUnproven:
			unresolved = errors.Join(unresolved, fmt.Errorf("legacy containment %s/%d has no exact process identity", journal.RunID, journal.Generation))
		}
	}
	return unresolved
}
