//go:build linux && amd64

package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func bindRecoveredV2UnhandedHelperStop(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	grant platform.LinuxOwnerAnchorGrant,
	control linuxV2RecoveryHelperControl,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, platform.LinuxOwnerHelperV2StopEvidence, bool, error) {
	if ctx == nil || control == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, platform.LinuxOwnerHelperV2StopEvidence{}, false,
			errors.New("unhanded Linux v2 recovery has no authenticated helper Stop interface")
	}
	evidence, err := control.Stop(ctx)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, platform.LinuxOwnerHelperV2StopEvidence{}, false,
			fmt.Errorf("stop exact pre-handoff Linux v2 helper: %w", err)
	}
	journal, reservation, preGate, err := bindRecoveredV2UnhandedStopEvidence(ctx, daemon, journal, reservation, grant, evidence, callbacks)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, platform.LinuxOwnerHelperV2StopEvidence{}, false, err
	}
	return journal, reservation, evidence, preGate, nil
}

func bindRecoveredV2UnhandedStopEvidence(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	grant platform.LinuxOwnerAnchorGrant,
	evidence platform.LinuxOwnerHelperV2StopEvidence,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, bool, error) {
	if reservation.Helper == nil || reservation.Launcher == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, false, errors.New("unhanded helper stop lacks exact durable helper/launcher identity")
	}
	if evidence.PreGate != nil {
		if err := evidence.ValidateFor(grant, *reservation.Helper, authority.LinuxCgroupProcessIdentity{}, authority.LinuxCgroupGateIdentity{}); err != nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, false, fmt.Errorf("validate exact pre-handoff Stop envelope: %w", err)
		}
		if err := evidence.PreGate.ValidateFor(grant, *reservation.Helper); err != nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, false, fmt.Errorf("validate exact pre-handoff helper stop evidence: %w", err)
		}
		if !evidence.PreGate.PrepareAttempted || evidence.PreGate.Launcher == nil || evidence.PreGate.LauncherExit == nil ||
			!evidence.PreGate.Launcher.Equal(*reservation.Launcher) {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, false, errors.New("authenticated gate-never-produced evidence lacks its exact armed launcher identity")
		}
		updatedJournal, updatedReservation, err := bindRecoveredV2PreGateStopReceipt(ctx, daemon, journal, reservation, grant, evidence, callbacks)
		return updatedJournal, updatedReservation, true, err
	}
	updatedJournal, updatedReservation, err := bindRecoveredV2Gate(ctx, daemon, journal, reservation, evidence, callbacks)
	return updatedJournal, updatedReservation, false, err
}

func bindRecoveredV2PreGateStopReceipt(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	grant platform.LinuxOwnerAnchorGrant,
	evidence platform.LinuxOwnerHelperV2StopEvidence,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, error) {
	if ctx == nil || daemon == nil || reservation.Helper == nil || reservation.Launcher == nil ||
		!reservation.LauncherGrantPossible || reservation.Gate != nil || evidence.PreGate == nil ||
		!evidence.PreGate.PrepareAttempted || evidence.PreGate.Launcher == nil || evidence.PreGate.LauncherExit == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("recovered pre-gate evidence lacks the exact armed launcher")
	}
	if err := evidence.ValidateFor(grant, *reservation.Helper, authority.LinuxCgroupProcessIdentity{}, authority.LinuxCgroupGateIdentity{}); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("validate measured pre-gate helper stop evidence: %w", err)
	}
	if !evidence.PreGate.Launcher.Equal(*reservation.Launcher) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("measured pre-gate launcher differs from the durable reservation")
	}
	var (
		updatedJournal     state.RunJournal
		updatedReservation state.LinuxCgroupReservation
		err                error
	)
	if evidence.PreGate.Proof != nil && evidence.PreGate.Proof.HelperExit != nil {
		updatedJournal, updatedReservation, err = persistRecoveredV2HelperExit(
			ctx, daemon, journal, reservation, *evidence.PreGate.Proof.HelperExit, callbacks,
		)
		if err != nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist exact helper wait before pre-gate receipt: %w", err)
		}
		journal, reservation = updatedJournal, updatedReservation
	}
	updatedJournal, updatedReservation, err = persistRecoveredV2LauncherExit(
		ctx, daemon, journal, reservation, *evidence.PreGate.LauncherExit, callbacks,
	)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist authenticated pre-gate launcher wait before receipt: %w", err)
	}
	receipt, err := linuxV2PreGateReceipt(updatedReservation, grant, *updatedReservation.Helper, evidence)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, err
	}
	if updatedReservation.PreGateStopReceipt != nil {
		if !updatedReservation.PreGateStopReceipt.Equal(receipt) {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("recovered pre-gate receipt differs from its existing State binding")
		}
	} else {
		if err := callbacks.RecordPreGateStopReceipt(withoutLinuxV2PreGateReceipt(updatedReservation), receipt); err != nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist authenticated recovered pre-gate receipt: %w", err)
		}
		updatedJournal, err = daemon.store.LoadJournal(journal.Key())
		if err != nil || !linuxV2JournalMatchesFence(updatedJournal, journal.Key(), grant.Fence) ||
			updatedJournal.ContainmentCgroup == nil || updatedJournal.ContainmentCgroup.PreGateStopReceipt == nil ||
			!updatedJournal.ContainmentCgroup.PreGateStopReceipt.Equal(receipt) {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("read back recovered pre-gate receipt: %w", appErrorOr(err, "reservation or receipt is missing"))
		}
		updatedReservation = updatedJournal.ContainmentCgroup.Clone()
	}
	return updatedJournal, updatedReservation, nil
}

func persistRecoveredV2HelperExit(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	proof authority.LinuxCgroupExitProof,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, error) {
	if ctx == nil || daemon == nil || reservation.Helper == nil ||
		proof.Validate() != nil || !proof.ValidFor(*reservation.Helper, reservation.Anchor) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("anchor helper wait/reap proof differs from the exact durable reservation")
	}
	if reservation.HelperExit != nil {
		if !reservation.HelperExit.Equal(proof) {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("anchor helper wait/reap proof differs from the durable reservation")
		}
		return journal, reservation, nil
	}
	if err := callbacks.RecordHelperExit(reservation, proof); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist exact helper wait/reap before receipt or leaf removal: %w", err)
	}
	fence := linuxV2FenceFromJournal(journal)
	latest, err := daemon.store.LoadJournal(journal.Key())
	if err != nil || !linuxV2JournalMatchesFence(latest, journal.Key(), fence) || latest.ContainmentCgroup == nil ||
		latest.ContainmentCgroup.HelperExit == nil || !latest.ContainmentCgroup.HelperExit.Equal(proof) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("read back exact helper wait/reap: %w", appErrorOr(err, "reservation or helper exit is missing"))
	}
	return latest, latest.ContainmentCgroup.Clone(), nil
}

func persistRecoveredV2NoPrepareHelperExit(
	ctx context.Context,
	daemon *daemon,
	control linuxV2RecoveryHelperControl,
	anchor linuxV2RecoveryRunReaper,
	grant platform.LinuxOwnerAnchorGrant,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	stopEvidence *platform.LinuxOwnerHelperV2StopEvidence,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, authority.LinuxCgroupExitProof, error) {
	if ctx == nil || daemon == nil || anchor == nil || reservation.Helper == nil || reservation.Mirror == nil ||
		!reservation.CreateStarted || reservation.LauncherGrantPossible || reservation.Launcher != nil ||
		reservation.LauncherExit != nil || reservation.Gate != nil || reservation.PreGateStopReceipt != nil ||
		reservation.AbortProof != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, errors.New("no-Prepare helper wait lacks an exact helper-only reservation")
	}
	helperIdentity := *reservation.Helper
	if stopEvidence == nil && control != nil && reservation.HelperExit == nil {
		measured, err := control.Stop(ctx)
		if err != nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{},
				fmt.Errorf("stop exact pre-launcher helper before abort: %w", err)
		}
		stopEvidence = &measured
	}
	if stopEvidence != nil && (stopEvidence.PreGate == nil || stopEvidence.PreGate.PrepareAttempted ||
		stopEvidence.ValidateFor(grant, helperIdentity, authority.LinuxCgroupProcessIdentity{}, authority.LinuxCgroupGateIdentity{}) != nil) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, errors.New("no-Prepare helper Stop result differs from the exact helper grant")
	}
	var fenceErr error
	if control != nil {
		fenced, err := control.FenceBeforeAbort(ctx)
		fenceErr = err
		if err == nil {
			if fenced.PrepareAttempted || fenced.ValidateFor(grant, helperIdentity) != nil {
				return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, errors.New("helper fence-before-abort differs from the exact no-Prepare reservation")
			}
			if stopEvidence != nil && !sameLinuxV2NoPrepareEvidence(stopEvidence.PreGate, &fenced) {
				return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, errors.New("helper no-Prepare fence differs from its exact measured Stop result")
			}
		}
	}
	reaped, err := anchor.WaitReapRun(ctx, grant, helperIdentity)
	if err != nil {
		if fenceErr != nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, errors.Join(
				fmt.Errorf("fence helper before no-Prepare abort: %w", fenceErr), fmt.Errorf("wait/reap exact RunKey-owned processes: %w", err))
		}
		return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, fmt.Errorf("wait/reap exact no-Prepare RunKey-owned processes: %w", err)
	}
	facts, factsErr := linuxV2AnchorReapFactsForReservation(grant, reservation, reaped)
	if factsErr != nil || reaped.Stop.Launcher != nil || reaped.Stop.Gate != nil || reaped.Stop.GateOutcome != nil ||
		facts.launcherExit != nil || facts.gate != nil || facts.gateExit != nil ||
		reaped.Stop.ProducerFence != nil && (reaped.Stop.ProducerFence.PrepareAttempted ||
			reaped.Stop.ProducerFence.ReleaseAttempted || reaped.Stop.ProducerFence.Released) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{},
			errors.Join(errors.New("anchor RunReap result contains a producer or lacks the exact no-Prepare stop"), factsErr)
	}
	if stopEvidence != nil && (stopEvidence.PreGate == nil || stopEvidence.PreGate.AnchorStop == nil ||
		!sameLinuxOwnerAnchorStopObservation(*stopEvidence.PreGate.AnchorStop, reaped.Stop)) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, errors.New("anchor RunReap physical stop differs from the helper's exact no-Prepare Stop response")
	}
	helperExit := facts.helperExit.Clone()
	if !helperExit.ValidFor(helperIdentity, reservation.Anchor) ||
		reservation.HelperExit != nil && !reservation.HelperExit.Equal(helperExit) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, errors.New("anchor RunReap helper exit differs from the exact no-Prepare reservation")
	}
	updatedJournal, updatedReservation, err := persistRecoveredV2HelperExit(ctx, daemon, journal, reservation, helperExit, callbacks)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, authority.LinuxCgroupExitProof{}, err
	}
	return updatedJournal, updatedReservation, helperExit, nil
}

func bindRecoveredV2Gate(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	evidence platform.LinuxOwnerHelperV2StopEvidence,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, error) {
	if err := ctx.Err(); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, err
	}
	if reservation.Helper == nil || reservation.Launcher == nil || reservation.LeafIdentity == nil || reservation.Mirror == nil ||
		!evidence.Launcher.Equal(*reservation.Launcher) || !evidence.Gate.Cgroup.Equal(*reservation.LeafIdentity) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("helper stop evidence cannot bind a nonmatching pre-handoff launcher or gate")
	}
	if err := evidence.ValidateFor(
		linuxV2GrantFromJournal(journal.Key(), linuxV2FenceFromJournal(journal), reservation),
		*reservation.Helper, *reservation.Launcher, evidence.Gate,
	); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("validate measured pre-handoff gate stop evidence: %w", err)
	}
	if evidence.AnchorStop == nil || linuxV2AnchorReportsGateRelease(*evidence.AnchorStop) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("pre-handoff helper attempted B RELEASE before a durable handoff commit")
	}
	updatedJournal, updatedReservation, err := persistRecoveredV2LauncherExit(ctx, daemon, journal, reservation, evidence.Proof.LauncherExit, callbacks)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist exact root-launcher wait before recovery bind: %w", err)
	}
	return bindRecoveredV2GateAndHandoff(daemon, updatedJournal, updatedReservation, evidence.Gate, callbacks, linuxV2GateBindSpec{
		bindGateErr: "bind helper-observed A gate before stop receipt: %w", readGateErr: "read back helper-observed A gate: %w",
		mismatchErr: "helper stop gate differs from the durable reservation", prepareErr: "persist measured pre-authority handoff: %w",
		bindHandoffErr: "bind exact v2 handoff owners: %w", readHandoffErr: "read back bound v2 handoff: %w",
	})
}

func bindRecoveredV2AnchorGate(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	grant platform.LinuxOwnerAnchorGrant,
	reaped platform.LinuxOwnerAnchorRunReapResult,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, error) {
	if journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil || reservation.Launcher == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("anchor gate recovery is not for an unhanded exact launcher reservation")
	}
	facts, err := linuxV2AnchorReapFactsForReservation(grant, reservation, reaped)
	if err != nil || facts.gate == nil || facts.gateExit == nil || facts.launcherExit == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.Join(errors.New("anchor run-reap evidence cannot bind the exact pre-handoff gate"), err)
	}
	if linuxV2AnchorReportsGateRelease(reaped.Stop) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("pre-handoff anchor evidence reports B RELEASE before a durable handoff commit")
	}
	journal, reservation, err = persistRecoveredV2HelperExit(ctx, daemon, journal, reservation, facts.helperExit, callbacks)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, err
	}
	journal, reservation, err = persistRecoveredV2LauncherExit(ctx, daemon, journal, reservation, *facts.launcherExit, callbacks)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist anchor-observed launcher exit before gate bind: %w", err)
	}
	return bindRecoveredV2GateAndHandoff(daemon, journal, reservation, *facts.gate, callbacks, linuxV2GateBindSpec{
		bindGateErr: "bind anchor-observed A gate: %w", readGateErr: "read back anchor-observed A gate: %w",
		mismatchErr: "anchor run-reap gate differs from the durable reservation", prepareErr: "persist anchor-measured pre-authority handoff: %w",
		bindHandoffErr: "bind exact anchor-measured v2 handoff owners: %w", readHandoffErr: "read back exact anchor-measured v2 handoff: %w",
		verifyProducers: true, expectedLauncherExit: facts.launcherExit, expectedHelperExit: &facts.helperExit,
	})
}

type linuxV2GateBindSpec struct {
	bindGateErr          string
	readGateErr          string
	mismatchErr          string
	prepareErr           string
	bindHandoffErr       string
	readHandoffErr       string
	verifyProducers      bool
	expectedLauncherExit *authority.LinuxCgroupExitProof
	expectedHelperExit   *authority.LinuxCgroupExitProof
}

func bindRecoveredV2GateAndHandoff(
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	gate authority.LinuxCgroupGateIdentity,
	callbacks execution.LinuxV2JournalCallbacks,
	spec linuxV2GateBindSpec,
) (state.RunJournal, state.LinuxCgroupReservation, error) {
	if reservation.Gate == nil {
		if err := callbacks.BindGate(reservation, gate); err != nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf(spec.bindGateErr, err)
		}
		var err error
		journal, err = daemon.store.LoadJournal(journal.Key())
		if err != nil || journal.ContainmentCgroup == nil {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf(spec.readGateErr, appErrorOr(err, "reservation is missing"))
		}
		reservation = journal.ContainmentCgroup.Clone()
	}
	if reservation.Gate == nil || !reservation.Gate.Equal(gate) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New(spec.mismatchErr)
	}
	handoff, err := linuxV2HandoffFromReservation(reservation)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, err
	}
	if err := callbacks.PrepareHandoff(handoff); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf(spec.prepareErr, err)
	}
	if err := callbacks.BindHandoffV2(handoff, *reservation.Helper, *reservation.Mirror); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf(spec.bindHandoffErr, err)
	}
	journal, err = daemon.store.LoadJournal(journal.Key())
	if spec.verifyProducers {
		if err != nil || journal.ContainmentCgroup == nil || journal.ContainmentHandoff == nil ||
			journal.ContainmentCgroup.Gate == nil || !journal.ContainmentCgroup.Gate.Equal(gate) ||
			spec.expectedLauncherExit == nil || journal.ContainmentCgroup.LauncherExit == nil || !journal.ContainmentCgroup.LauncherExit.Equal(*spec.expectedLauncherExit) ||
			spec.expectedHelperExit == nil || journal.ContainmentCgroup.HelperExit == nil || !journal.ContainmentCgroup.HelperExit.Equal(*spec.expectedHelperExit) {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf(spec.readHandoffErr, appErrorOr(err, "handoff or producer proofs are missing"))
		}
	} else if err != nil || journal.ContainmentCgroup == nil || journal.ContainmentHandoff == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf(spec.readHandoffErr, appErrorOr(err, "handoff is missing"))
	}
	return journal, journal.ContainmentCgroup.Clone(), nil
}

func bindRecoveredV2AnchorPreGateStopReceipt(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	grant platform.LinuxOwnerAnchorGrant,
	reaped platform.LinuxOwnerAnchorRunReapResult,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, error) {
	facts, err := linuxV2AnchorReapFactsForReservation(grant, reservation, reaped)
	if err != nil || !reservation.LauncherGrantPossible || reservation.Launcher == nil ||
		facts.gate != nil || facts.gateExit != nil || reaped.Stop.GateOutcome == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.Join(errors.New("anchor run-reap evidence is not the exact launcher-granted no-gate path"), err)
	}
	journal, reservation, err = persistRecoveredV2HelperExit(ctx, daemon, journal, reservation, facts.helperExit, callbacks)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, err
	}
	if facts.launcherExit == nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("anchor no-gate result lacks its exact launcher wait/reap proof")
	}
	journal, reservation, err = persistRecoveredV2LauncherExit(ctx, daemon, journal, reservation, *facts.launcherExit, callbacks)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist anchor no-gate launcher wait before receipt: %w", err)
	}
	receipt, err := linuxV2PreGateReceiptFromAnchorReap(grant, reservation, reaped, facts)
	if err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, err
	}
	if reservation.PreGateStopReceipt != nil {
		if !reservation.PreGateStopReceipt.Equal(receipt) {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("anchor no-gate receipt differs from the durable reservation")
		}
	} else if err := callbacks.RecordPreGateStopReceipt(reservation, receipt); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("persist anchor-observed authenticated no-gate receipt: %w", err)
	}
	latest, err := daemon.store.LoadJournal(journal.Key())
	if err != nil || !linuxV2JournalMatchesFence(latest, journal.Key(), grant.Fence) ||
		latest.ContainmentCgroup == nil || latest.ContainmentCgroup.PreGateStopReceipt == nil ||
		!latest.ContainmentCgroup.PreGateStopReceipt.Equal(receipt) || latest.PID != 0 || latest.HasProcessDetails() ||
		latest.ContainmentAuthority != nil || latest.ContainmentHandoff != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("read back exact anchor no-gate stop receipt: %w", appErrorOr(err, "reservation or receipt is missing"))
	}
	return latest, latest.ContainmentCgroup.Clone(), nil
}

func persistRecoveredV2LauncherExit(
	ctx context.Context,
	daemon *daemon,
	journal state.RunJournal,
	reservation state.LinuxCgroupReservation,
	proof authority.LinuxCgroupExitProof,
	callbacks execution.LinuxV2JournalCallbacks,
) (state.RunJournal, state.LinuxCgroupReservation, error) {
	if ctx == nil || daemon == nil || reservation.Helper == nil || reservation.Launcher == nil ||
		proof.Validate() != nil || !proof.ValidForOwnedDescendant(*reservation.Launcher, *reservation.Helper, reservation.Anchor, reservation.HelperExit) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("measured launcher exit does not match the exact durable helper/launcher identities")
	}
	if reservation.LauncherExit != nil {
		if !reservation.LauncherExit.Equal(proof) {
			return state.RunJournal{}, state.LinuxCgroupReservation{}, errors.New("measured launcher exit differs from the durable reservation")
		}
		return journal, reservation, nil
	}
	if err := callbacks.RecordLauncherExit(reservation, proof); err != nil {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("record exact recovered launcher wait: %w", err)
	}
	fence := linuxV2FenceFromJournal(journal)
	latest, err := daemon.store.LoadJournal(journal.Key())
	if err != nil || !linuxV2JournalMatchesFence(latest, journal.Key(), fence) || latest.ContainmentCgroup == nil ||
		latest.ContainmentCgroup.LauncherExit == nil || !latest.ContainmentCgroup.LauncherExit.Equal(proof) {
		return state.RunJournal{}, state.LinuxCgroupReservation{}, fmt.Errorf("read back exact recovered launcher wait: %w", appErrorOr(err, "reservation or proof is missing"))
	}
	return latest, latest.ContainmentCgroup.Clone(), nil
}

func linuxV2JournalOwner(journal state.RunJournal) (authority.SupervisorHandoff, *authority.Supervisor, *authority.StopReceipt, error) {
	if journal.ContainmentHandoff != nil && journal.ContainmentHandoff.Version == authority.SupervisorHandoffVersionV2 && journal.ContainmentAuthority == nil {
		handoff := journal.ContainmentHandoff.Clone()
		if handoff.StopReceipt == nil {
			return handoff, nil, nil, nil
		}
		receipt := *handoff.StopReceipt
		return handoff, nil, &receipt, nil
	}
	if journal.ContainmentAuthority == nil || journal.ContainmentAuthority.Version != authority.SupervisorVersionV2 || journal.ContainmentHandoff != nil {
		return authority.SupervisorHandoff{}, nil, nil, errors.New("Linux v2 journal has no exact handoff/authority owner")
	}
	supervisor := journal.ContainmentAuthority.Clone()
	var receipt *authority.StopReceipt
	if supervisor.StopReceipt != nil {
		copy := cloneLinuxV2StopReceipt(*supervisor.StopReceipt)
		receipt = &copy
		supervisor.StopReceipt = nil
	}
	handoff := linuxV2HandoffFromSupervisor(supervisor)
	return handoff, &supervisor, receipt, nil
}

func linuxV2HandoffFromSupervisor(value authority.Supervisor) authority.SupervisorHandoff {
	value = value.Clone()
	return authority.SupervisorHandoff{
		Version:     authority.SupervisorHandoffVersionV2,
		LaunchToken: value.LaunchToken, Secret: value.Secret, OwnerKind: value.OwnerKind, OwnerContext: value.OwnerContext,
		TargetPID: value.TargetPID, TargetIdentity: value.TargetIdentity, OwnerUID: value.OwnerUID, LauncherUID: value.LauncherUID,
		PipeToken: value.PipeToken, JobID: value.JobID, SupervisorPID: value.SupervisorPID, SupervisorIdentity: value.SupervisorIdentity,
		TargetBirthKind: value.TargetBirthKind, CgroupIdentity: value.CgroupIdentity,
		AnchorPID: value.AnchorPID, AnchorIdentity: value.AnchorIdentity, LauncherPID: value.LauncherPID,
		LauncherIdentity: value.LauncherIdentity, LauncherExit: value.LauncherExit, Mirror: value.Mirror,
		CreatorSessionID: value.CreatorSessionID,
	}
}

func linuxV2FenceFromJournal(journal state.RunJournal) protocol.Fence {
	return protocol.Fence{
		RuntimeID: journal.RuntimeID, RuntimeEpoch: journal.ClaimedRuntimeEpoch,
		Generation: journal.Generation, ClaimID: journal.ClaimID, LeaseToken: journal.LeaseToken,
	}
}

func linuxV2GrantFromJournal(key state.RunKey, fence protocol.Fence, reservation state.LinuxCgroupReservation) platform.LinuxOwnerAnchorGrant {
	var leaf authority.LinuxCgroupIdentity
	if reservation.LeafIdentity != nil {
		leaf = *reservation.LeafIdentity
	}
	return platform.LinuxOwnerAnchorGrant{
		ReservationVersion: state.LinuxCgroupReservationVersion,
		RunKey:             platform.LinuxOwnerAnchorRunKey{RunID: key.RunID, Generation: key.Generation}, Fence: fence,
		LaunchToken: reservation.LaunchToken, Secret: reservation.Secret, PipeToken: reservation.PipeToken,
		JobID: reservation.JobID, OwnerUID: reservation.OwnerUID, LauncherUID: reservation.LauncherUID,
		RecoveryEndpoint: reservation.RecoveryEndpoint, CreateStarted: reservation.CreateStarted,
		Anchor: reservation.Anchor, Parent: reservation.Parent, Leaf: leaf,
	}
}
