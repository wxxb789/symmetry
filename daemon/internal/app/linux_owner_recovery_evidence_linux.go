//go:build linux && amd64

package app

import (
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type linuxV2AnchorReapFacts struct {
	helperExit   authority.LinuxCgroupExitProof
	launcherExit *authority.LinuxCgroupExitProof
	gate         *authority.LinuxCgroupGateIdentity
	gateExit     *authority.LinuxCgroupExitProof
}

func sameLinuxV2NoPrepareEvidence(left, right *platform.LinuxOwnerHelperV2PreGateStopEvidence) bool {
	return left != nil && right != nil && left.Version == right.Version && left.RunKey == right.RunKey &&
		left.Fence == right.Fence && left.LaunchToken == right.LaunchToken &&
		left.Parent.Equal(right.Parent) && left.Leaf.Equal(right.Leaf) && left.Anchor.Equal(right.Anchor) &&
		left.Helper.Equal(right.Helper) && !left.PrepareAttempted && !right.PrepareAttempted &&
		left.AnchorStop != nil && right.AnchorStop != nil && sameLinuxOwnerAnchorStopObservation(*left.AnchorStop, *right.AnchorStop) &&
		left.Launcher == nil && right.Launcher == nil && left.LauncherExit == nil && right.LauncherExit == nil &&
		left.GateOutcome == nil && right.GateOutcome == nil && left.Proof == nil && right.Proof == nil &&
		left.NoProducerCanAct == right.NoProducerCanAct && left.PinnedLeafFD == right.PinnedLeafFD &&
		left.CgroupKillAcknowledged == right.CgroupKillAcknowledged && left.CgroupPopulatedZero == right.CgroupPopulatedZero &&
		left.NoMigrationObserved == right.NoMigrationObserved && left.DescendantsReaped == right.DescendantsReaped &&
		left.DescendantCount == right.DescendantCount && left.DescendantDigest == right.DescendantDigest
}

func sameLinuxOwnerAnchorStopObservation(left, right platform.LinuxOwnerAnchorStopEvidence) bool {
	return left.Version == right.Version && left.RunKey == right.RunKey && left.Fence == right.Fence &&
		left.LaunchToken == right.LaunchToken && left.Parent.Equal(right.Parent) && left.Leaf.Equal(right.Leaf) &&
		left.Anchor.Equal(right.Anchor) && left.Helper.Equal(right.Helper) &&
		left.ProducerFence != nil && right.ProducerFence != nil && left.ProducerFence.Equal(*right.ProducerFence) &&
		left.GateReleaseAuthorized == right.GateReleaseAuthorized &&
		left.PinnedLeafFD == right.PinnedLeafFD && left.KillAttempted == right.KillAttempted &&
		left.KillAcknowledged == right.KillAcknowledged && left.CgroupPopulatedZero == right.CgroupPopulatedZero &&
		left.NoMigrationObserved == right.NoMigrationObserved && left.ProducerFenced == right.ProducerFenced
}

func linuxV2AnchorReapFactsForReservation(
	grant platform.LinuxOwnerAnchorGrant,
	reservation state.LinuxCgroupReservation,
	reaped platform.LinuxOwnerAnchorRunReapResult,
) (linuxV2AnchorReapFacts, error) {
	if grant.Validate() != nil || reservation.Validate() != nil || reservation.Helper == nil ||
		reservation.LeafIdentity == nil || reservation.Mirror == nil ||
		grant.LaunchToken != reservation.LaunchToken || grant.Secret != reservation.Secret ||
		grant.PipeToken != reservation.PipeToken || grant.JobID != reservation.JobID ||
		grant.RecoveryEndpoint != reservation.RecoveryEndpoint || !grant.Parent.Equal(reservation.Parent) ||
		!grant.Leaf.Equal(*reservation.LeafIdentity) || !grant.Anchor.Equal(reservation.Anchor) ||
		grant.OwnerUID != reservation.OwnerUID || grant.LauncherUID != reservation.LauncherUID {
		return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap request differs from the exact durable reservation")
	}
	stop := reaped.Stop
	// WaitReapRun returns only after the platform client validates the sorted
	// process set and its digest. Bind that authenticated result to State here
	// without serializing and hashing the full set a second time.
	if stop.RunKey != grant.RunKey || stop.Fence != grant.Fence || stop.LaunchToken != grant.LaunchToken ||
		!stop.Parent.Equal(grant.Parent) || !stop.Leaf.Equal(grant.Leaf) ||
		!stop.Anchor.Equal(grant.Anchor) || !stop.Helper.Equal(*reservation.Helper) ||
		!stop.PinnedLeafFD || !stop.KillAttempted || !stop.KillAcknowledged || !stop.CgroupPopulatedZero ||
		!stop.NoMigrationObserved || !stop.ProducerFenced || !stop.DescendantsReaped ||
		stop.ReapCount != uint64(len(reaped.Processes)) || stop.HelperExit == nil ||
		!stop.HelperExit.ValidFor(*reservation.Helper, reservation.Anchor) ||
		reservation.HelperExit != nil && !reservation.HelperExit.Equal(*stop.HelperExit) {
		return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap helper exit differs from the exact durable reservation")
	}
	facts := linuxV2AnchorReapFacts{helperExit: stop.HelperExit.Clone()}
	if stop.Launcher != nil && (reservation.Launcher == nil || !stop.Launcher.Equal(*reservation.Launcher)) {
		return linuxV2AnchorReapFacts{}, errors.New("anchor stop evidence launcher differs from the durable reservation")
	}
	if stop.Gate != nil {
		if err := validateLinuxV2AnchorGate(*stop.Gate, reservation); err != nil {
			return linuxV2AnchorReapFacts{}, err
		}
		if reservation.Gate != nil && !reservation.Gate.Equal(*stop.Gate) {
			return linuxV2AnchorReapFacts{}, errors.New("anchor stop evidence gate differs from the durable reservation")
		}
		gate := *stop.Gate
		facts.gate = &gate
	}
	if stop.ProducerFence != nil {
		producer := stop.ProducerFence
		if reservation.Launcher != nil && producer.Launcher != nil && !producer.Launcher.Equal(*reservation.Launcher) ||
			reservation.LauncherExit != nil && producer.LauncherExit != nil && !reservation.LauncherExit.Equal(*producer.LauncherExit) ||
			reservation.Gate != nil && producer.Gate != nil && !reservation.Gate.Equal(*producer.Gate) {
			return linuxV2AnchorReapFacts{}, errors.New("anchor producer fence differs from the exact durable launcher or gate")
		}
		if producer.LauncherExit != nil {
			proof := producer.LauncherExit.Clone()
			facts.launcherExit = &proof
		}
	}
	if reservation.LauncherExit != nil {
		if facts.launcherExit != nil && !reservation.LauncherExit.Equal(*facts.launcherExit) {
			return linuxV2AnchorReapFacts{}, errors.New("anchor producer fence launcher wait differs from its durable receipt")
		}
		proof := reservation.LauncherExit.Clone()
		facts.launcherExit = &proof
	}
	if stop.GateOutcome != nil {
		if reservation.Launcher == nil || stop.Gate != nil ||
			stop.GateOutcome.ValidateFor(reservation.LaunchToken, *reservation.Launcher) != nil {
			return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap no-gate result differs from the exact launcher")
		}
	}
	if reservation.Gate != nil {
		if facts.gate != nil && !facts.gate.Equal(*reservation.Gate) {
			return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap gate differs from its durable binding")
		}
		gate := *reservation.Gate
		facts.gate = &gate
	}
	var launcherReap *authority.LinuxCgroupExitProof
	var gateReap *authority.LinuxCgroupExitProof
	for index := range reaped.Processes {
		process := &reaped.Processes[index]
		if reservation.Launcher != nil && process.Process.Equal(*reservation.Launcher) && process.ProcessRole != "launcher" {
			return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap set mislabeled the exact launcher")
		}
		if facts.gate != nil && process.Process.Equal(facts.gate.Process) &&
			process.ProcessRole != "gate" && process.ProcessRole != "native" {
			return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap set mislabeled the exact gate")
		}
		switch process.ProcessRole {
		case "launcher":
			if reservation.Launcher == nil || !process.Process.Equal(*reservation.Launcher) || launcherReap != nil {
				return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap set contains a launcher outside the exact reservation")
			}
			proof := process.ProcessExit.Clone()
			launcherReap = &proof
		case "gate", "native":
			if facts.gate == nil || !process.Process.Equal(facts.gate.Process) || gateReap != nil {
				return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap set contains a gate/native process outside the exact gate")
			}
			if process.ProcessRole == "native" && (!stop.GateReleaseAuthorized || stop.Gate == nil ||
				!stop.Gate.Equal(*facts.gate)) {
				return linuxV2AnchorReapFacts{}, errors.New("anchor native-process reap lacks the exact gate and release authorization")
			}
			proof := process.ProcessExit.Clone()
			gateReap = &proof
		case "descendant":
			if facts.gate != nil && process.Process.Equal(facts.gate.Process) {
				return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap set mislabeled the exact gate as a descendant")
			}
		}
	}
	if reservation.Launcher != nil {
		if launcherReap != nil {
			if !launcherReap.ValidForOwnedDescendant(*reservation.Launcher, *reservation.Helper, reservation.Anchor, &facts.helperExit) {
				return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap launcher exit differs from the exact producer")
			}
			if facts.launcherExit == nil {
				facts.launcherExit = launcherReap
			}
		}
		if facts.launcherExit == nil || !facts.launcherExit.ValidForOwnedDescendant(*reservation.Launcher, *reservation.Helper, reservation.Anchor, &facts.helperExit) {
			return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap result lacks the exact launcher wait needed for recovery")
		}
	} else if facts.launcherExit != nil || launcherReap != nil || facts.gate != nil || stop.GateOutcome != nil {
		return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap result invented a producer for a helper-only reservation")
	}
	if facts.gate != nil {
		if stop.GateOutcome != nil || gateReap == nil ||
			!gateReap.ValidForOwnedDescendant(facts.gate.Process, *reservation.Helper, reservation.Anchor, &facts.helperExit) {
			return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap result lacks the exact gate wait/reap proof")
		}
		facts.gateExit = gateReap
	} else if gateReap != nil {
		return linuxV2AnchorReapFacts{}, errors.New("anchor run-reap gate exit has no exact gate identity")
	}
	return facts, nil
}

func validateLinuxV2AnchorGate(gate authority.LinuxCgroupGateIdentity, reservation state.LinuxCgroupReservation) error {
	if gate.Validate() != nil || reservation.LeafIdentity == nil || gate.HostUID != reservation.OwnerUID ||
		gate.BirthKind != authority.LinuxCgroupTargetBirthTrustedAGate || !gate.BornInLeaf || !gate.TrustedImage ||
		!gate.Cgroup.Equal(*reservation.LeafIdentity) {
		return errors.New("anchor gate differs from the exact trusted A gate in the reserved leaf")
	}
	return nil
}

func linuxV2MirrorStopProofFromAnchorReap(
	reservation state.LinuxCgroupReservation,
	reaped platform.LinuxOwnerAnchorRunReapResult,
	facts linuxV2AnchorReapFacts,
) (authority.LinuxCgroupStopProof, error) {
	if reservation.Helper == nil || reservation.Launcher == nil || reservation.LauncherExit == nil ||
		reservation.Gate == nil || reservation.Mirror == nil || facts.gateExit == nil ||
		facts.helperExit.Validate() != nil || reaped.Stop.HelperExit == nil || !reaped.Stop.HelperExit.Equal(facts.helperExit) {
		return authority.LinuxCgroupStopProof{}, errors.New("anchor mirror stop lacks the exact gate, launcher, helper, or wait evidence")
	}
	helperExit := facts.helperExit.Clone()
	proof := authority.LinuxCgroupStopProof{
		Version: authority.LinuxCgroupIdentityVersion, Kind: authority.LinuxCgroupStopProofMirror,
		Issuer: *reservation.Mirror, Reaper: reservation.Anchor,
		PinnedLeafFD: reaped.Stop.PinnedLeafFD, CgroupKillAcknowledged: reaped.Stop.KillAcknowledged,
		CgroupPopulatedZero: reaped.Stop.CgroupPopulatedZero, NoMigrationObserved: reaped.Stop.NoMigrationObserved,
		ProducerFenced: reaped.Stop.ProducerFenced, DescendantsReaped: reaped.Stop.DescendantsReaped,
		LauncherExit: reservation.LauncherExit.Clone(), GateExit: facts.gateExit.Clone(),
		HelperExit: &helperExit,
	}
	handoff, err := linuxV2HandoffFromReservation(reservation)
	if err != nil {
		return authority.LinuxCgroupStopProof{}, err
	}
	handoff.SupervisorPID = reservation.Helper.PID
	handoff.SupervisorIdentity = reservation.Helper.Identity
	mirror := *reservation.Mirror
	handoff.Mirror = &mirror
	value, err := handoff.ToSupervisor()
	if err != nil {
		return authority.LinuxCgroupStopProof{}, fmt.Errorf("convert exact durable mirror handoff: %w", err)
	}
	if err := proof.ValidateFor(value); err != nil {
		return authority.LinuxCgroupStopProof{}, fmt.Errorf("validate exact anchor mirror stop proof: %w", err)
	}
	return proof, nil
}

// linuxV2AnchorReportsGateRelease is checked before accepting B/native evidence
// while the durable RunJournal has no committed v2 Authority. GateReleaseAuthorized
// is anchor state for the helper-death case where no helper ProducerFence survived.
func linuxV2AnchorReportsGateRelease(stop platform.LinuxOwnerAnchorStopEvidence) bool {
	return stop.GateReleaseAuthorized ||
		stop.ProducerFence != nil && (stop.ProducerFence.ReleaseAttempted || stop.ProducerFence.Released)
}

func linuxV2PreGateReceiptFromAnchorReap(
	grant platform.LinuxOwnerAnchorGrant,
	reservation state.LinuxCgroupReservation,
	reaped platform.LinuxOwnerAnchorRunReapResult,
	facts linuxV2AnchorReapFacts,
) (authority.LinuxCgroupPreGateStopReceipt, error) {
	stop := reaped.Stop
	if reservation.Helper == nil || reservation.Mirror == nil || reservation.Launcher == nil ||
		reservation.LauncherExit == nil || reservation.LeafIdentity == nil || reservation.Gate != nil ||
		!reservation.LauncherGrantPossible || stop.Gate != nil || stop.GateOutcome == nil ||
		facts.gate != nil || facts.gateExit != nil || facts.launcherExit == nil ||
		!facts.launcherExit.Equal(*reservation.LauncherExit) || facts.helperExit.Validate() != nil {
		return authority.LinuxCgroupPreGateStopReceipt{}, errors.New("anchor no-gate stop lacks the exact launcher MAC, helper, or reserved leaf")
	}
	if stop.Launcher != nil && !stop.Launcher.Equal(*reservation.Launcher) ||
		stop.GateOutcome.ValidateFor(reservation.LaunchToken, *reservation.Launcher) != nil {
		return authority.LinuxCgroupPreGateStopReceipt{}, errors.New("anchor no-gate stop differs from the exact launcher identity")
	}
	helperExit := facts.helperExit.Clone()
	proof := authority.LinuxCgroupPreGateStopProof{
		Version: authority.LinuxCgroupIdentityVersion, Kind: authority.LinuxCgroupStopProofMirror,
		Issuer: *reservation.Mirror, Reaper: reservation.Anchor,
		PinnedLeafFD: stop.PinnedLeafFD, CgroupKillAcknowledged: stop.KillAcknowledged,
		CgroupPopulatedZero: stop.CgroupPopulatedZero, NoMigrationObserved: stop.NoMigrationObserved,
		ProducerFenced: stop.ProducerFenced, DescendantsReaped: stop.DescendantsReaped,
		LauncherExit: reservation.LauncherExit.Clone(), HelperExit: &helperExit,
		GateOutcome: *stop.GateOutcome,
	}
	receipt := authority.LinuxCgroupPreGateStopReceipt{
		Version: authority.LinuxCgroupIdentityVersion, LaunchToken: reservation.LaunchToken,
		CgroupIdentity: *reservation.LeafIdentity, OwnerUID: reservation.OwnerUID, LauncherUID: reservation.LauncherUID,
		Anchor: reservation.Anchor, Helper: *reservation.Helper, Launcher: *reservation.Launcher,
		Mirror: *reservation.Mirror, Proof: proof,
	}
	if err := receipt.Validate(); err != nil {
		return authority.LinuxCgroupPreGateStopReceipt{}, fmt.Errorf("validate anchor mirror pre-gate receipt: %w", err)
	}
	if !receipt.ValidFor(
		grant.LaunchToken, grant.Leaf, grant.OwnerUID, grant.LauncherUID,
		grant.Anchor, *reservation.Helper, *reservation.Launcher, *reservation.Mirror,
		*reservation.LauncherExit, &facts.helperExit,
	) {
		return authority.LinuxCgroupPreGateStopReceipt{}, errors.New("anchor mirror pre-gate receipt differs from the exact reservation and helper wait")
	}
	return receipt, nil
}

func linuxV2HandoffFromReservation(reservation state.LinuxCgroupReservation) (authority.SupervisorHandoff, error) {
	if reservation.Validate() != nil || reservation.Helper == nil || reservation.Launcher == nil ||
		reservation.LauncherExit == nil || reservation.Gate == nil || reservation.LeafIdentity == nil {
		return authority.SupervisorHandoff{}, errors.New("Linux v2 reservation is incomplete for handoff reconstruction")
	}
	gate := reservation.Gate
	leaf := *reservation.LeafIdentity
	handoff := authority.SupervisorHandoff{
		Version: authority.SupervisorHandoffVersionV2, LaunchToken: reservation.LaunchToken, Secret: reservation.Secret,
		OwnerKind: authority.OwnerKindLinuxHelper, OwnerContext: reservation.RecoveryEndpoint,
		TargetPID: gate.Process.PID, TargetIdentity: gate.Process.Identity,
		OwnerUID: reservation.OwnerUID, LauncherUID: reservation.LauncherUID,
		PipeToken: reservation.PipeToken, JobID: reservation.JobID,
		TargetBirthKind: gate.BirthKind, CgroupIdentity: &leaf,
		AnchorPID: reservation.Anchor.PID, AnchorIdentity: reservation.Anchor.Identity,
		LauncherPID: reservation.Launcher.PID, LauncherIdentity: reservation.Launcher.Identity,
		LauncherExit: reservation.LauncherExit,
	}
	if err := handoff.Validate(); err != nil {
		return authority.SupervisorHandoff{}, fmt.Errorf("validate reconstructed v2 handoff: %w", err)
	}
	return handoff, nil
}

func linuxV2PreGateReceipt(
	reservation state.LinuxCgroupReservation,
	grant platform.LinuxOwnerAnchorGrant,
	helper authority.LinuxCgroupProcessIdentity,
	evidence platform.LinuxOwnerHelperV2StopEvidence,
) (authority.LinuxCgroupPreGateStopReceipt, error) {
	preGate := evidence.PreGate
	if preGate == nil || preGate.ValidateFor(grant, helper) != nil || !preGate.PrepareAttempted ||
		preGate.Launcher == nil || preGate.LauncherExit == nil || preGate.Proof == nil ||
		reservation.LeafIdentity == nil || !reservation.LauncherGrantPossible || reservation.Launcher == nil ||
		reservation.LauncherExit == nil || reservation.Helper == nil {
		return authority.LinuxCgroupPreGateStopReceipt{}, errors.New("no-gate evidence is not eligible for a launcher-granted pre-gate stop receipt")
	}
	if !preGate.Launcher.Equal(*reservation.Launcher) || !preGate.LauncherExit.Equal(*reservation.LauncherExit) ||
		preGate.Proof.GateOutcome.ValidateFor(reservation.LaunchToken, *reservation.Launcher) != nil {
		return authority.LinuxCgroupPreGateStopReceipt{}, errors.New("no-gate evidence differs from the exact durable launcher result")
	}
	receipt := authority.LinuxCgroupPreGateStopReceipt{
		Version: authority.LinuxCgroupIdentityVersion, LaunchToken: reservation.LaunchToken,
		CgroupIdentity: *reservation.LeafIdentity, OwnerUID: reservation.OwnerUID, LauncherUID: reservation.LauncherUID,
		Anchor: reservation.Anchor, Helper: helper, Launcher: *reservation.Launcher, Mirror: *reservation.Mirror,
		Proof: *preGate.Proof,
	}
	var helperExit *authority.LinuxCgroupExitProof
	if reservation.HelperExit != nil {
		copy := reservation.HelperExit.Clone()
		helperExit = &copy
	}
	if err := receipt.Validate(); err != nil {
		return authority.LinuxCgroupPreGateStopReceipt{}, fmt.Errorf("validate exact Linux pre-gate receipt from helper evidence: %w", err)
	}
	if !receipt.ValidFor(
		grant.LaunchToken, *reservation.LeafIdentity, reservation.OwnerUID, reservation.LauncherUID,
		reservation.Anchor, helper, *reservation.Launcher, *reservation.Mirror, *reservation.LauncherExit, helperExit,
	) {
		return authority.LinuxCgroupPreGateStopReceipt{}, errors.New("exact Linux pre-gate receipt differs from its State helper-exit binding")
	}
	return receipt, nil
}

func withoutLinuxV2PreGateReceipt(reservation state.LinuxCgroupReservation) state.LinuxCgroupReservation {
	copy := reservation.Clone()
	copy.PreGateStopReceipt = nil
	return copy
}

func linuxV2StopReceipt(value authority.Supervisor, proof authority.LinuxCgroupStopProof) authority.StopReceipt {
	return authority.StopReceipt{
		Version: authority.SupervisorVersionV2, Status: "stopped", OwnerKind: value.OwnerKind,
		OwnerContext: value.OwnerContext, TargetPID: value.TargetPID, TargetIdentity: value.TargetIdentity,
		OwnerUID: value.OwnerUID, LauncherUID: value.LauncherUID, PipeToken: value.PipeToken, JobID: value.JobID,
		SupervisorPID: value.SupervisorPID, SupervisorIdentity: value.SupervisorIdentity, ActiveProcesses: 0,
		TargetBirthKind: value.TargetBirthKind, CgroupIdentity: value.CgroupIdentity, LinuxProof: &proof,
	}
}
