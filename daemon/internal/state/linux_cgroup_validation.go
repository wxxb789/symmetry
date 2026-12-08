package state

import (
	"errors"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
)

func (value LinuxCgroupReservation) Validate() error {
	if err := value.validateBaseIdentity(); err != nil {
		return err
	}
	if err := value.validateLeafIdentity(); err != nil {
		return err
	}
	if err := value.validateHelperIdentity(); err != nil {
		return err
	}
	if err := value.validateLauncher(); err != nil {
		return err
	}
	if err := value.validateGate(); err != nil {
		return err
	}
	if err := value.validateHelperExitProof(); err != nil {
		return err
	}
	if err := value.validateMirrorAliases(); err != nil {
		return err
	}
	if err := value.validateProofs(); err != nil {
		return err
	}
	if err := value.validateCreationOrder(); err != nil {
		return err
	}
	return nil
}

func (value LinuxCgroupReservation) validateBaseIdentity() error {
	if value.Version != LinuxCgroupReservationVersion || !validStateLowerHex(value.LaunchToken, authority.TokenBytes*2) ||
		!validStateLowerHex(value.Secret, authority.SecretBytes*2) || !validStateLowerHex(value.PipeToken, authority.TokenBytes*2) ||
		!validStateLowerHex(value.JobID, authority.TokenBytes*2) || !validRequiredString(value.RecoveryEndpoint, 4096) ||
		value.OwnerUID == 0 || value.LauncherUID != 0 || strings.IndexByte(value.RecoveryEndpoint, 0) >= 0 || value.Parent.Validate() != nil ||
		!validStateLowerHex(value.LeafName, authority.TokenBytes*2) || value.Anchor.Validate() != nil ||
		value.Mirror == nil || value.Mirror.Validate() != nil {
		return errors.New("Linux cgroup reservation is invalid")
	}
	return nil
}

func (value LinuxCgroupReservation) validateLeafIdentity() error {
	if value.LeafIdentity != nil {
		if !value.CreateStarted || value.LeafIdentity.Validate() != nil ||
			!value.LeafIdentity.Parent.Equal(value.Parent) || value.LeafIdentity.LeafName != value.LeafName {
			return errors.New("Linux cgroup reservation leaf identity is invalid")
		}
	}
	return nil
}

func (value LinuxCgroupReservation) validateHelperIdentity() error {
	if value.Helper != nil && (value.LeafIdentity == nil || value.Helper.Validate() != nil) {
		return errors.New("Linux cgroup helper identity is invalid")
	}
	if value.Helper != nil && value.Helper.Equal(value.Anchor) {
		return errors.New("Linux cgroup helper aliases the anchor process")
	}
	return nil
}

func (value LinuxCgroupReservation) validateLauncher() error {
	if value.Launcher != nil && (value.Helper == nil || value.Launcher.Validate() != nil) {
		return errors.New("Linux cgroup launcher identity is invalid")
	}
	if value.LauncherGrantPossible && value.Launcher == nil {
		return errors.New("Linux cgroup launcher grant has no bound launcher")
	}
	if value.Launcher != nil && (value.Launcher.Equal(value.Anchor) || value.Launcher.Equal(*value.Helper)) {
		return errors.New("Linux cgroup launcher aliases another producer")
	}
	if value.LauncherExit != nil && (value.Launcher == nil ||
		value.Helper == nil || !value.LauncherExit.ValidForOwnedDescendant(*value.Launcher, *value.Helper, value.Anchor, value.HelperExit)) {
		return errors.New("Linux cgroup launcher exit proof is invalid")
	}
	return nil
}

func (value LinuxCgroupReservation) validateGate() error {
	if value.Gate != nil && (!value.LauncherGrantPossible || value.LauncherExit == nil || value.LeafIdentity == nil ||
		value.Gate.Validate() != nil || value.Gate.HostUID != value.OwnerUID || !value.Gate.Cgroup.Equal(*value.LeafIdentity)) {
		return errors.New("Linux cgroup gate identity is invalid")
	}
	if value.Gate != nil && (value.Gate.Process.Equal(value.Anchor) || value.Gate.Process.Equal(*value.Helper) ||
		value.Gate.Process.Equal(*value.Launcher)) {
		return errors.New("Linux cgroup gate aliases another producer")
	}
	return nil
}

func (value LinuxCgroupReservation) validateHelperExitProof() error {
	if value.HelperExit != nil && (value.Helper == nil || !value.HelperExit.ValidFor(*value.Helper, value.Anchor)) {
		return errors.New("Linux cgroup helper exit proof is invalid")
	}
	return nil
}

func (value LinuxCgroupReservation) validateMirrorAliases() error {
	if value.Mirror.Equal(value.Anchor) || (value.Helper != nil && value.Mirror.Equal(*value.Helper)) ||
		(value.Launcher != nil && value.Mirror.Equal(*value.Launcher)) || (value.Gate != nil && value.Mirror.Equal(value.Gate.Process)) {
		return errors.New("Linux cgroup mirror aliases another producer")
	}
	return nil
}

func (value LinuxCgroupReservation) validateProofs() error {
	if value.AbortProof != nil && !linuxCgroupReservationAbortMatches(value, *value.AbortProof) {
		return errors.New("Linux cgroup reservation abort proof is invalid")
	}
	if value.PreGateStopReceipt != nil && !linuxCgroupPreGateReceiptMatchesReservation(value, *value.PreGateStopReceipt) {
		return errors.New("Linux pre-gate cgroup stop receipt is invalid")
	}
	if value.AbortProof != nil && value.PreGateStopReceipt != nil {
		return errors.New("Linux cgroup reservation cannot have both abort and physical-stop proof")
	}
	if value.AbortProof != nil && (value.HelperExit != nil && value.AbortProof.HelperExit == nil ||
		value.LauncherExit != nil && value.AbortProof.LauncherExit == nil) {
		return errors.New("Linux cgroup aborted reservation lost producer-exit evidence")
	}
	return nil
}

func (value LinuxCgroupReservation) validateCreationOrder() error {
	if !value.CreateStarted && (value.LeafIdentity != nil || value.Helper != nil || value.Launcher != nil ||
		value.LauncherExit != nil || value.Gate != nil || value.HelperExit != nil ||
		value.AbortProof != nil && value.AbortProof.LeafDisposition != authority.LinuxCgroupAbortLeafNeverCreated) {
		return errors.New("Linux cgroup reservation has effects before creation intent")
	}
	return nil
}

func (value LinuxCgroupReservation) ValidateWithoutPreGateReceipt() error {
	cloned := value.Clone()
	cloned.PreGateStopReceipt = nil
	return cloned.Validate()
}

func (value LinuxCgroupReservation) Clone() LinuxCgroupReservation {
	cloned := value
	if value.LeafIdentity != nil {
		leaf := *value.LeafIdentity
		cloned.LeafIdentity = &leaf
	}
	if value.Helper != nil {
		helper := *value.Helper
		cloned.Helper = &helper
	}
	if value.Launcher != nil {
		launcher := *value.Launcher
		cloned.Launcher = &launcher
	}
	if value.LauncherExit != nil {
		proof := *value.LauncherExit
		cloned.LauncherExit = &proof
	}
	if value.Gate != nil {
		gate := *value.Gate
		cloned.Gate = &gate
	}
	if value.HelperExit != nil {
		proof := *value.HelperExit
		cloned.HelperExit = &proof
	}
	if value.Mirror != nil {
		mirror := *value.Mirror
		cloned.Mirror = &mirror
	}
	if value.AbortProof != nil {
		proof := value.AbortProof.Clone()
		cloned.AbortProof = &proof
	}
	if value.PreGateStopReceipt != nil {
		receipt := value.PreGateStopReceipt.Clone()
		cloned.PreGateStopReceipt = &receipt
	}
	return cloned
}

func (value LinuxCgroupReservation) Equal(other LinuxCgroupReservation) bool {
	return value.Version == other.Version && value.LaunchToken == other.LaunchToken && value.Secret == other.Secret &&
		value.PipeToken == other.PipeToken && value.JobID == other.JobID && value.RecoveryEndpoint == other.RecoveryEndpoint &&
		value.OwnerUID == other.OwnerUID && value.LauncherUID == other.LauncherUID &&
		value.Parent.Equal(other.Parent) && value.LeafName == other.LeafName && value.CreateStarted == other.CreateStarted &&
		value.LauncherGrantPossible == other.LauncherGrantPossible &&
		equalAuthorityPtr(value.LeafIdentity, other.LeafIdentity) &&
		value.Anchor.Equal(other.Anchor) && equalAuthorityPtr(value.Helper, other.Helper) &&
		equalAuthorityPtr(value.Launcher, other.Launcher) && equalAuthorityPtr(value.LauncherExit, other.LauncherExit) &&
		equalAuthorityPtr(value.Gate, other.Gate) && equalAuthorityPtr(value.HelperExit, other.HelperExit) &&
		equalAuthorityPtr(value.Mirror, other.Mirror) && equalAuthorityPtr(value.AbortProof, other.AbortProof) &&
		equalAuthorityPtr(value.PreGateStopReceipt, other.PreGateStopReceipt)
}

type equalValue[T any] interface {
	Equal(T) bool
}

func equalAuthorityPtr[T equalValue[T]](left, right *T) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return (*left).Equal(*right)
}

func validStateLowerHex(value string, length int) bool {
	return len(value) == length && value == strings.ToLower(value) && validHex(value)
}

func cloneStateCgroupIdentity(value *authority.LinuxCgroupIdentity) *authority.LinuxCgroupIdentity {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneStateStopProof(value *authority.LinuxCgroupStopProof) *authority.LinuxCgroupStopProof {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.LauncherExit.HelperExit = cloneJournalExitProof(value.LauncherExit.HelperExit)
	cloned.GateExit.HelperExit = cloneJournalExitProof(value.GateExit.HelperExit)
	cloned.HelperExit = cloneJournalExitProof(value.HelperExit)
	return &cloned
}

func cloneJournalExitProof(value *authority.LinuxCgroupExitProof) *authority.LinuxCgroupExitProof {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.HelperExit = cloneJournalExitProof(value.HelperExit)
	return &cloned
}

func linuxCgroupReservationMatchesHandoff(reservation LinuxCgroupReservation, handoff authority.SupervisorHandoff, requireBound bool) bool {
	if reservation.Validate() != nil || reservation.PreGateStopReceipt != nil || handoff.Version != authority.SupervisorHandoffVersionV2 ||
		reservation.LeafIdentity == nil || reservation.Helper == nil || reservation.LauncherExit == nil || reservation.Gate == nil ||
		!reservation.LauncherGrantPossible ||
		handoff.LaunchToken != reservation.LaunchToken || handoff.Secret != reservation.Secret ||
		handoff.PipeToken != reservation.PipeToken || handoff.JobID != reservation.JobID ||
		handoff.OwnerKind != authority.OwnerKindLinuxHelper || handoff.OwnerContext != reservation.RecoveryEndpoint ||
		handoff.OwnerUID != reservation.OwnerUID || handoff.LauncherUID != reservation.LauncherUID ||
		handoff.TargetBirthKind != reservation.Gate.BirthKind || handoff.TargetPID != reservation.Gate.Process.PID ||
		handoff.TargetIdentity != reservation.Gate.Process.Identity || handoff.CgroupIdentity == nil ||
		!handoff.CgroupIdentity.Equal(*reservation.LeafIdentity) || handoff.AnchorPID != reservation.Anchor.PID ||
		handoff.AnchorIdentity != reservation.Anchor.Identity || handoff.LauncherPID != reservation.Launcher.PID ||
		handoff.LauncherIdentity != reservation.Launcher.Identity || handoff.LauncherExit == nil ||
		!handoff.LauncherExit.Equal(*reservation.LauncherExit) {
		return false
	}
	if handoff.SupervisorPID == 0 {
		return !requireBound && handoff.SupervisorIdentity == "" && handoff.Mirror == nil && reservation.Mirror != nil
	}
	return requireBound && handoff.SupervisorPID == reservation.Helper.PID &&
		handoff.SupervisorIdentity == reservation.Helper.Identity && reservation.Mirror != nil &&
		equalAuthorityPtr(handoff.Mirror, reservation.Mirror)
}

func linuxCgroupReservationMatchesAuthority(reservation LinuxCgroupReservation, value authority.Supervisor) bool {
	return reservation.Validate() == nil && reservation.AbortProof == nil && reservation.PreGateStopReceipt == nil &&
		reservation.LauncherGrantPossible && value.Version == authority.SupervisorVersionV2 &&
		reservation.LeafIdentity != nil && reservation.Helper != nil && reservation.Launcher != nil &&
		reservation.LauncherExit != nil && reservation.Gate != nil && reservation.Mirror != nil &&
		value.LaunchToken == reservation.LaunchToken && value.Secret == reservation.Secret &&
		value.PipeToken == reservation.PipeToken && value.JobID == reservation.JobID &&
		value.OwnerKind == authority.OwnerKindLinuxHelper && value.OwnerContext == reservation.RecoveryEndpoint &&
		value.OwnerUID == reservation.OwnerUID && value.LauncherUID == reservation.LauncherUID &&
		value.TargetBirthKind == reservation.Gate.BirthKind && value.TargetPID == reservation.Gate.Process.PID &&
		value.TargetIdentity == reservation.Gate.Process.Identity && value.CgroupIdentity != nil &&
		value.CgroupIdentity.Equal(*reservation.LeafIdentity) && value.AnchorPID == reservation.Anchor.PID &&
		value.AnchorIdentity == reservation.Anchor.Identity && value.LauncherPID == reservation.Launcher.PID &&
		value.LauncherIdentity == reservation.Launcher.Identity && value.LauncherExit != nil &&
		value.LauncherExit.Equal(*reservation.LauncherExit) && value.SupervisorPID == reservation.Helper.PID &&
		value.SupervisorIdentity == reservation.Helper.Identity && equalAuthorityPtr(value.Mirror, reservation.Mirror)
}

func linuxCgroupReceiptMatchesReservation(reservation LinuxCgroupReservation, receipt authority.StopReceipt) bool {
	if reservation.Validate() != nil || reservation.AbortProof != nil || reservation.PreGateStopReceipt != nil ||
		!reservation.LauncherGrantPossible || reservation.LeafIdentity == nil || reservation.Helper == nil ||
		reservation.Launcher == nil || reservation.LauncherExit == nil || reservation.Gate == nil || reservation.Mirror == nil {
		return false
	}
	value := authority.Supervisor{
		Version:            authority.SupervisorVersionV2,
		Secret:             reservation.Secret,
		LaunchToken:        reservation.LaunchToken,
		OwnerKind:          authority.OwnerKindLinuxHelper,
		OwnerContext:       reservation.RecoveryEndpoint,
		TargetPID:          reservation.Gate.Process.PID,
		TargetIdentity:     reservation.Gate.Process.Identity,
		OwnerUID:           reservation.OwnerUID,
		LauncherUID:        reservation.LauncherUID,
		PipeToken:          reservation.PipeToken,
		JobID:              reservation.JobID,
		SupervisorPID:      reservation.Helper.PID,
		SupervisorIdentity: reservation.Helper.Identity,
		TargetBirthKind:    reservation.Gate.BirthKind,
		CgroupIdentity:     reservation.LeafIdentity,
		AnchorPID:          reservation.Anchor.PID,
		AnchorIdentity:     reservation.Anchor.Identity,
		LauncherPID:        reservation.Launcher.PID,
		LauncherIdentity:   reservation.Launcher.Identity,
		LauncherExit:       reservation.LauncherExit,
		Mirror:             reservation.Mirror,
	}
	if value.Validate() != nil || !receipt.ValidFor(value) || receipt.LinuxProof == nil {
		return false
	}
	if receipt.LinuxProof.Kind == authority.LinuxCgroupStopProofMirror {
		return reservation.HelperExit != nil && receipt.LinuxProof.HelperExit != nil &&
			receipt.LinuxProof.HelperExit.Equal(*reservation.HelperExit)
	}
	return receipt.LinuxProof.Kind == authority.LinuxCgroupStopProofHelper && reservation.HelperExit == nil
}

func linuxCgroupReservationAbortMatches(reservation LinuxCgroupReservation, proof authority.LinuxCgroupReservationAbortProof) bool {
	if reservation.Version != LinuxCgroupReservationVersion || proof.Validate() != nil || reservation.LauncherGrantPossible ||
		!proof.ValidFor(reservation.LaunchToken, reservation.Parent, reservation.LeafName, reservation.CreateStarted,
			reservation.OwnerUID, reservation.Anchor, *reservation.Mirror, reservation.Helper, reservation.Launcher) ||
		reservation.AbortProof != nil && !reservation.AbortProof.Equal(proof) ||
		reservation.Gate != nil || reservation.PreGateStopReceipt != nil {
		return false
	}
	switch proof.LeafDisposition {
	case authority.LinuxCgroupAbortLeafNeverCreated:
		return reservation.LeafIdentity == nil && reservation.Helper == nil && reservation.HelperExit == nil &&
			reservation.Launcher == nil && reservation.LauncherExit == nil && proof.LeafIdentity == nil &&
			proof.LauncherExit == nil && !proof.LauncherGrantPossible
	case authority.LinuxCgroupAbortLeafRemovedEmpty, authority.LinuxCgroupAbortLeafAbsentAfterRmdir:
		if reservation.LeafIdentity == nil || proof.LeafIdentity == nil || !reservation.LeafIdentity.Equal(*proof.LeafIdentity) ||
			!proof.LeafEmpty || !proof.LeafAbsent || proof.LauncherGrantPossible {
			return false
		}
		if reservation.Launcher == nil {
			if reservation.LauncherExit != nil || proof.LauncherExit != nil {
				return false
			}
		} else if reservation.LauncherExit == nil || proof.LauncherExit == nil ||
			!reservation.LauncherExit.Equal(*proof.LauncherExit) ||
			!proof.LauncherExit.ValidForOwnedDescendant(*reservation.Launcher, *reservation.Helper, reservation.Anchor, reservation.HelperExit) {
			return false
		}
		if reservation.Helper == nil {
			return reservation.HelperExit == nil && proof.HelperExit == nil
		}
		return reservation.HelperExit != nil && proof.HelperExit != nil &&
			reservation.HelperExit.Equal(*proof.HelperExit) &&
			proof.HelperExit.ValidFor(*reservation.Helper, reservation.Anchor)
	default:
		return false
	}
}

func linuxCgroupPreGateReceiptMatchesReservation(reservation LinuxCgroupReservation, receipt authority.LinuxCgroupPreGateStopReceipt) bool {
	return reservation.Version == LinuxCgroupReservationVersion && reservation.ValidateWithoutPreGateReceipt() == nil &&
		reservation.CreateStarted && reservation.LauncherGrantPossible && reservation.LeafIdentity != nil &&
		reservation.Helper != nil && reservation.Launcher != nil && reservation.LauncherExit != nil &&
		reservation.Mirror != nil && reservation.Gate == nil && reservation.AbortProof == nil &&
		(reservation.PreGateStopReceipt == nil || reservation.PreGateStopReceipt.Equal(receipt)) &&
		receipt.ValidFor(reservation.LaunchToken, *reservation.LeafIdentity, reservation.OwnerUID, reservation.LauncherUID,
			reservation.Anchor, *reservation.Helper, *reservation.Launcher, *reservation.Mirror, *reservation.LauncherExit, reservation.HelperExit)
}
