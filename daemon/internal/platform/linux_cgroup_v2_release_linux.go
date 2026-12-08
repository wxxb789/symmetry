//go:build linux

package platform

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

// LinuxCgroupV2RemovalAuthorization carries the exact owner record and the
// durable stop receipt read back by its journal owner. Exactly one of
// Supervisor and Handoff must be present. The platform validates their
// structural binding, but does not create or persist a receipt.
type LinuxCgroupV2RemovalAuthorization struct {
	Supervisor *authority.Supervisor
	Handoff    *authority.SupervisorHandoff
	Receipt    authority.StopReceipt
}

// LinuxCgroupV2PreGateRemovalAuthorization carries the exact persisted
// pre-gate receipt and per-run secret needed to verify the root launcher's
// authenticated never-cloned outcome. The caller must read both from the same
// durable RunJournal after its successful persistence barrier; this is not the
// no-target abort path and is usable only for the exact pinned leaf.
type LinuxCgroupV2PreGateRemovalAuthorization struct {
	Receipt               authority.LinuxCgroupPreGateStopReceipt
	Secret                string
	LauncherGrantPossible bool
}

// LinuxCgroupV2Release is an opaque capability showing that the platform
// verified exact receipt-backed leaf removal or receipt-backed absence under a
// still-pinned parent. Its private fields prevent callers outside this package
// from fabricating it; the zero value is unissued. Callers may snapshot the
// durable release proof only for the journal owner's exact CAS.
type LinuxCgroupV2Release struct {
	proof        authority.SupervisorHandoffReleaseProof
	preGateProof authority.LinuxCgroupPreGateReleaseProof
	kind         uint8
	issued       bool
}

const (
	linuxCgroupV2ReleaseKindOwner uint8 = iota + 1
	linuxCgroupV2ReleaseKindPreGate
)

// Snapshot returns a deep copy of the release proof and whether this value was
// issued by a successful pinned cgroup removal/absence operation. A zero value
// or malformed internal proof is never authorization.
func (release LinuxCgroupV2Release) Snapshot() (authority.SupervisorHandoffReleaseProof, bool) {
	if !release.issued || release.kind != linuxCgroupV2ReleaseKindOwner || release.proof.Validate() != nil {
		return authority.SupervisorHandoffReleaseProof{}, false
	}
	return release.proof.Clone(), true
}

// SnapshotPreGate returns the durable pre-gate removal proof only for the
// separately authorized never-cloned launcher outcome. A normal gate-bound
// release token cannot be consumed as a PID-zero reservation release.
func (release LinuxCgroupV2Release) SnapshotPreGate() (authority.LinuxCgroupPreGateReleaseProof, bool) {
	if !release.issued || release.kind != linuxCgroupV2ReleaseKindPreGate || release.preGateProof.Validate() != nil {
		return authority.LinuxCgroupPreGateReleaseProof{}, false
	}
	return release.preGateProof.Clone(), true
}

func issueLinuxCgroupV2Release(proof authority.SupervisorHandoffReleaseProof) (LinuxCgroupV2Release, error) {
	if err := proof.Validate(); err != nil {
		return LinuxCgroupV2Release{}, fmt.Errorf("verified Linux cgroup v2 removal produced invalid release proof: %w", err)
	}
	return LinuxCgroupV2Release{proof: proof.Clone(), kind: linuxCgroupV2ReleaseKindOwner, issued: true}, nil
}

func issueLinuxCgroupV2PreGateRelease(proof authority.LinuxCgroupPreGateReleaseProof) (LinuxCgroupV2Release, error) {
	if err := proof.Validate(); err != nil {
		return LinuxCgroupV2Release{}, fmt.Errorf("verified pre-gate cgroup removal produced invalid release proof: %w", err)
	}
	return LinuxCgroupV2Release{preGateProof: proof.Clone(), kind: linuxCgroupV2ReleaseKindPreGate, issued: true}, nil
}

// LinuxCgroupV2AbortAuthorization is the caller's independent pre-effect
// fencing evidence for removing a reserved leaf before any launcher grant.
// Its booleans are caller attestations; this primitive additionally verifies
// the live pinned cgroup identity, emptiness and actual rmdir outcome.
type LinuxCgroupV2AbortAuthorization struct {
	LaunchToken          string
	OwnerUID             uint32
	ReservedLeafIdentity authority.LinuxCgroupIdentity
	CreateStarted        bool
	// LauncherGrantPossible is copied from the exact durable reservation
	// readback after its persistence barrier; it is not inferred locally.
	LauncherGrantPossible bool
	Anchor                authority.LinuxCgroupProcessIdentity
	// Mirror is copied from the same exact reservation readback, including the
	// initial pre-mkdir anchor/mirror binding.
	Mirror             authority.LinuxCgroupProcessIdentity
	HelperWasCreated   bool
	Helper             authority.LinuxCgroupProcessIdentity
	HelperExit         *authority.LinuxCgroupExitProof
	LauncherWasCreated bool
	Launcher           authority.LinuxCgroupProcessIdentity
	LauncherExit       *authority.LinuxCgroupExitProof
	CreatorFenced      bool
	NoProducerCanAct   bool
}

func (parent *LinuxCgroupV2Parent) verifyAbsentLeafUnderParent(ctx context.Context, identity authority.LinuxCgroupIdentity) error {
	parent.mu.RLock()
	defer parent.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if parent.fd < 0 {
		return ErrLinuxCgroupV2Unresolved
	}
	if err := parent.verifyPinnedParent(); err != nil {
		return err
	}
	return ensureLinuxCgroupNameAbsent(parent.fd, identity.LeafName, identity.Parent.MountID, identity.Parent.Device)
}

// CompleteRemovalAfterStopReceipt completes an already-authorized removal
// when the leaf FD was lost after a durable exact stop receipt. It acts only
// on the still-pinned delegated parent and requires the reserved name to be
// absent there. It cannot reopen, kill, or remove a leaf or mint a receipt;
// without the exact receipt and continuous parent pin it fails closed.
func (parent *LinuxCgroupV2Parent) CompleteRemovalAfterStopReceipt(ctx context.Context, identity authority.LinuxCgroupIdentity, authorization LinuxCgroupV2RemovalAuthorization) (LinuxCgroupV2Release, error) {
	if ctx == nil {
		return LinuxCgroupV2Release{}, errors.New("Linux cgroup v2 absence completion requires a context")
	}
	if parent == nil || identity.Validate() != nil || !identity.Parent.Equal(parent.identity) {
		return LinuxCgroupV2Release{}, ErrLinuxCgroupV2Unresolved
	}
	authorization = cloneLinuxCgroupV2RemovalAuthorization(authorization)
	if _, err := validateLinuxCgroupRemovalAuthorization(identity, parent.ownerUID, authorization); err != nil {
		return LinuxCgroupV2Release{}, err
	}
	if err := parent.verifyAbsentLeafUnderParent(ctx, identity); err != nil {
		return LinuxCgroupV2Release{}, err
	}
	proof, err := linuxCgroupReleaseProof(authorization, authority.LinuxCgroupLeafAbsentAfterReceipt)
	if err != nil {
		return LinuxCgroupV2Release{}, err
	}
	return issueLinuxCgroupV2Release(proof)
}

// CompletePreGateRemovalAfterReceipt completes an already-authorized pre-gate
// removal when the leaf FD was lost after the durable receipt. It acts only on
// the still-pinned parent and requires the exact reserved name to be absent.
// The authenticated launcher outcome and physical-stop proof are revalidated;
// absence alone never creates a release.
func (parent *LinuxCgroupV2Parent) CompletePreGateRemovalAfterReceipt(ctx context.Context, identity authority.LinuxCgroupIdentity, authorization LinuxCgroupV2PreGateRemovalAuthorization) (LinuxCgroupV2Release, error) {
	if ctx == nil {
		return LinuxCgroupV2Release{}, errors.New("Linux cgroup pre-gate absence completion requires a context")
	}
	if parent == nil || identity.Validate() != nil || !identity.Parent.Equal(parent.identity) {
		return LinuxCgroupV2Release{}, ErrLinuxCgroupV2Unresolved
	}
	authorization = cloneLinuxCgroupV2PreGateRemovalAuthorization(authorization)
	if err := validateLinuxCgroupV2PreGateRemovalAuthorization(identity, parent.ownerUID, authorization); err != nil {
		return LinuxCgroupV2Release{}, err
	}
	if err := parent.verifyAbsentLeafUnderParent(ctx, identity); err != nil {
		return LinuxCgroupV2Release{}, err
	}
	proof, err := linuxCgroupV2PreGateReleaseProof(authorization.Receipt, authority.LinuxCgroupLeafAbsentAfterReceipt)
	if err != nil {
		return LinuxCgroupV2Release{}, err
	}
	return issueLinuxCgroupV2PreGateRelease(proof)
}

// removePinnedLeafAfterReceipt verifies live leaf pins, empties nested cgroups,
// removes the leaf directory, and returns whether rmdir returned an error before
// absence readback succeeded.
func (leaf *LinuxCgroupV2Leaf) removePinnedLeafAfterReceipt(ctx context.Context, unknownLabel string) (bool, error) {
	leaf.mu.RLock()
	defer leaf.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := leaf.verifyLive(); err != nil {
		return false, err
	}
	if err := leaf.waitEmptyLocked(ctx); err != nil {
		return false, err
	}
	if err := removeLinuxCgroupChildren(ctx, leaf.leafFD, leaf.identity.Parent.MountID, leaf.identity.Parent.Device, leaf.ownerUID); err != nil {
		return false, err
	}
	if err := leaf.verifyLive(); err != nil {
		return false, err
	}
	if err := requireLinuxCgroupNameAt(leaf.parentFD, leaf.identity.LeafName, linuxCgroupV2StatForIdentity(leaf.identity, leaf.identity.Parent.MountID)); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	rmdirErr := unix.Unlinkat(leaf.parentFD, leaf.identity.LeafName, unix.AT_REMOVEDIR)
	if err := ensureLinuxCgroupNameAbsent(leaf.parentFD, leaf.identity.LeafName, leaf.identity.Parent.MountID, leaf.identity.Parent.Device); err != nil {
		if rmdirErr != nil {
			return false, fmt.Errorf("%w: %s: rmdir=%v readback=%v", ErrLinuxCgroupV2Unresolved, unknownLabel, rmdirErr, err)
		}
		return false, err
	}
	return rmdirErr != nil, nil
}

// RemoveAfterStopReceipt removes only the exact empty leaf and its nested
// cgroups after validating a caller-supplied durable v2 stop receipt. It
// returns an opaque release capability only after measured removal (or exact
// receipt-backed absent-after-unknown-rmdir readback). It never creates a
// StopReceipt or exposes an unissued release proof.
func (leaf *LinuxCgroupV2Leaf) RemoveAfterStopReceipt(ctx context.Context, authorization LinuxCgroupV2RemovalAuthorization) (LinuxCgroupV2Release, error) {
	if ctx == nil {
		return LinuxCgroupV2Release{}, errors.New("Linux cgroup v2 removal requires a context")
	}
	if leaf == nil {
		return LinuxCgroupV2Release{}, ErrLinuxCgroupV2Unresolved
	}
	authorization = cloneLinuxCgroupV2RemovalAuthorization(authorization)
	disposition, err := validateLinuxCgroupRemovalAuthorization(leaf.identity, leaf.ownerUID, authorization)
	if err != nil {
		return LinuxCgroupV2Release{}, err
	}
	rmdirUnknown, err := leaf.removePinnedLeafAfterReceipt(ctx, "cgroup subtree removal outcome is unknown")
	if err != nil {
		return LinuxCgroupV2Release{}, err
	}
	if rmdirUnknown {
		disposition = authority.LinuxCgroupLeafAbsentAfterReceipt
	}
	proof, err := linuxCgroupReleaseProof(authorization, disposition)
	if err != nil {
		return LinuxCgroupV2Release{}, err
	}
	return issueLinuxCgroupV2Release(proof)
}

// RemoveAfterPreGateStopReceipt removes the exact empty run leaf and nested
// cgroups only after an exact durable pre-gate receipt. It independently
// verifies the root launcher's HMAC-authenticated never-cloned outcome against
// the per-run secret, rechecks recursive emptiness and same-object pins, then
// returns a pre-gate-only opaque release token after rmdir/receipt-backed
// absence readback. LauncherGrantPossible remains true; this never invokes the
// no-target abort path.
func (leaf *LinuxCgroupV2Leaf) RemoveAfterPreGateStopReceipt(ctx context.Context, authorization LinuxCgroupV2PreGateRemovalAuthorization) (LinuxCgroupV2Release, error) {
	if ctx == nil {
		return LinuxCgroupV2Release{}, errors.New("Linux cgroup pre-gate removal requires a context")
	}
	if leaf == nil {
		return LinuxCgroupV2Release{}, ErrLinuxCgroupV2Unresolved
	}
	authorization = cloneLinuxCgroupV2PreGateRemovalAuthorization(authorization)
	if err := validateLinuxCgroupV2PreGateRemovalAuthorization(leaf.identity, leaf.ownerUID, authorization); err != nil {
		return LinuxCgroupV2Release{}, err
	}
	rmdirUnknown, err := leaf.removePinnedLeafAfterReceipt(ctx, "pre-gate leaf rmdir outcome is unknown")
	if err != nil {
		return LinuxCgroupV2Release{}, err
	}
	disposition := authority.LinuxCgroupLeafRemoved
	if rmdirUnknown {
		disposition = authority.LinuxCgroupLeafAbsentAfterReceipt
	}
	proof, err := linuxCgroupV2PreGateReleaseProof(authorization.Receipt, disposition)
	if err != nil {
		return LinuxCgroupV2Release{}, err
	}
	return issueLinuxCgroupV2PreGateRelease(proof)
}

// RemoveEmptyReservationAfterAbort is the pre-effect counterpart to
// RemoveAfterStopReceipt. It is intentionally unavailable once a launcher
// grant could have been issued. It requires a bound live FD, a started
// reservation, independent creator/producer fencing and exact helper wait
// evidence where applicable. Nested child cgroups are rejected here; their
// removal is reserved for a receipt-authorized stop.
func (leaf *LinuxCgroupV2Leaf) RemoveEmptyReservationAfterAbort(ctx context.Context, authorization LinuxCgroupV2AbortAuthorization) (authority.LinuxCgroupReservationAbortProof, error) {
	if ctx == nil {
		return authority.LinuxCgroupReservationAbortProof{}, errors.New("Linux cgroup v2 abort removal requires a context")
	}
	if authorization.HelperExit != nil {
		proof := *authorization.HelperExit
		authorization.HelperExit = &proof
	}
	if authorization.LauncherExit != nil {
		proof := *authorization.LauncherExit
		authorization.LauncherExit = &proof
	}
	if leaf == nil || authorization.OwnerUID == 0 || authorization.OwnerUID != leaf.ownerUID ||
		authorization.ReservedLeafIdentity.Validate() != nil || !authorization.ReservedLeafIdentity.Equal(leaf.identity) ||
		!authorization.CreateStarted || authorization.LauncherGrantPossible || !authorization.CreatorFenced ||
		!authorization.NoProducerCanAct || authorization.Anchor.Validate() != nil || authorization.Mirror.Validate() != nil ||
		!validLinuxCgroupLeafName(authorization.LaunchToken) ||
		authorization.HelperWasCreated != (authorization.HelperExit != nil) ||
		authorization.LauncherWasCreated != (authorization.LauncherExit != nil) ||
		authorization.LauncherWasCreated && !authorization.HelperWasCreated ||
		authorization.HelperWasCreated && authorization.Helper.Validate() != nil ||
		!authorization.HelperWasCreated && authorization.Helper != (authority.LinuxCgroupProcessIdentity{}) ||
		authorization.LauncherWasCreated && authorization.Launcher.Validate() != nil ||
		!authorization.LauncherWasCreated && authorization.Launcher != (authority.LinuxCgroupProcessIdentity{}) ||
		authorization.Mirror.Equal(authorization.Anchor) || authorization.HelperWasCreated && authorization.Mirror.Equal(authorization.Helper) ||
		authorization.LauncherWasCreated && authorization.Mirror.Equal(authorization.Launcher) ||
		authorization.HelperExit != nil && !authorization.HelperExit.ValidFor(authorization.Helper, authorization.Anchor) ||
		authorization.LauncherExit != nil && !authorization.LauncherExit.ValidForOwnedDescendant(authorization.Launcher, authorization.Helper, authorization.Anchor, authorization.HelperExit) {
		return authority.LinuxCgroupReservationAbortProof{}, errors.New("pre-effect Linux cgroup v2 removal lacks exact creator fencing")
	}
	leaf.mu.RLock()
	defer leaf.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return authority.LinuxCgroupReservationAbortProof{}, err
	}
	if err := leaf.verifyLive(); err != nil {
		return authority.LinuxCgroupReservationAbortProof{}, err
	}
	if err := leaf.waitEmptyLocked(ctx); err != nil {
		return authority.LinuxCgroupReservationAbortProof{}, err
	}
	hasChildren, err := linuxCgroupHasChildDirectories(leaf.leafFD)
	if err != nil {
		return authority.LinuxCgroupReservationAbortProof{}, fmt.Errorf("%w: inspect pre-effect leaf children: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	if hasChildren {
		return authority.LinuxCgroupReservationAbortProof{}, fmt.Errorf("%w: pre-effect leaf still contains nested cgroups", ErrLinuxCgroupV2Unresolved)
	}
	if err := leaf.verifyLive(); err != nil {
		return authority.LinuxCgroupReservationAbortProof{}, err
	}
	if err := requireLinuxCgroupNameAt(leaf.parentFD, leaf.identity.LeafName, linuxCgroupV2StatForIdentity(leaf.identity, leaf.identity.Parent.MountID)); err != nil {
		return authority.LinuxCgroupReservationAbortProof{}, err
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxCgroupReservationAbortProof{}, err
	}
	rmdirErr := unix.Unlinkat(leaf.parentFD, leaf.identity.LeafName, unix.AT_REMOVEDIR)
	if err := ensureLinuxCgroupNameAbsent(leaf.parentFD, leaf.identity.LeafName, leaf.identity.Parent.MountID, leaf.identity.Parent.Device); err != nil {
		if rmdirErr != nil {
			return authority.LinuxCgroupReservationAbortProof{}, fmt.Errorf("%w: pre-effect rmdir outcome is unknown: rmdir=%v readback=%v", ErrLinuxCgroupV2Unresolved, rmdirErr, err)
		}
		return authority.LinuxCgroupReservationAbortProof{}, err
	}
	disposition := authority.LinuxCgroupAbortLeafRemovedEmpty
	unknown := rmdirErr != nil
	if unknown {
		disposition = authority.LinuxCgroupAbortLeafAbsentAfterRmdir
	}
	var helper, launcher *authority.LinuxCgroupProcessIdentity
	if authorization.HelperWasCreated {
		copy := authorization.Helper
		helper = &copy
	}
	if authorization.LauncherWasCreated {
		copy := authorization.Launcher
		launcher = &copy
	}
	proof := authority.LinuxCgroupReservationAbortProof{
		Version: authority.LinuxCgroupAbortProofVersion, LaunchToken: authorization.LaunchToken,
		Parent: leaf.identity.Parent, LeafName: leaf.identity.LeafName, CreateStarted: true,
		LauncherGrantPossible: false, LeafIdentity: &leaf.identity, LeafDisposition: disposition,
		OwnerUID: authorization.OwnerUID, Anchor: authorization.Anchor, Mirror: authorization.Mirror,
		Witness: authorization.Anchor,
		Helper:  helper, Launcher: launcher,
		HelperExit: authorization.HelperExit, LauncherExit: authorization.LauncherExit,
		CreatorFenced: true, NoProducerCanAct: true, ParentUnchanged: true, LeafEmpty: true,
		LeafAbsent: true, RmdirSucceeded: rmdirErr == nil, RmdirOutcomeUnknown: unknown,
	}
	if !proof.ValidFor(authorization.LaunchToken, leaf.identity.Parent, leaf.identity.LeafName, true,
		authorization.OwnerUID, authorization.Anchor, authorization.Mirror, helper, launcher) {
		return authority.LinuxCgroupReservationAbortProof{}, errors.New("constructed pre-effect abort proof does not match its reservation")
	}
	return proof, nil
}

func validateLinuxCgroupRemovalAuthorization(identity authority.LinuxCgroupIdentity, ownerUID uint32, authorization LinuxCgroupV2RemovalAuthorization) (string, error) {
	if (authorization.Supervisor == nil) == (authorization.Handoff == nil) {
		return "", errors.New("cgroup removal requires exactly one durable owner record")
	}
	if authorization.Supervisor != nil {
		owner := authorization.Supervisor
		if owner.Validate() != nil || owner.OwnerUID != ownerUID || owner.LauncherUID != 0 || owner.StopReceipt == nil || !owner.StopReceipt.Equal(authorization.Receipt) ||
			!authorization.Receipt.ValidFor(*owner) || owner.CgroupIdentity == nil || !owner.CgroupIdentity.Equal(identity) {
			return "", errors.New("cgroup removal stop receipt does not match committed owner and leaf")
		}
		return authority.LinuxCgroupLeafRemoved, nil
	}
	owner := authorization.Handoff
	if owner.Validate() != nil || owner.OwnerUID != ownerUID || owner.LauncherUID != 0 || owner.StopReceipt == nil || !owner.StopReceipt.Equal(authorization.Receipt) ||
		!authorization.Receipt.ValidForHandoff(*owner) || owner.CgroupIdentity == nil || !owner.CgroupIdentity.Equal(identity) {
		return "", errors.New("cgroup removal stop receipt does not match pending owner and leaf")
	}
	return authority.LinuxCgroupLeafRemoved, nil
}

func cloneLinuxCgroupV2RemovalAuthorization(authorization LinuxCgroupV2RemovalAuthorization) LinuxCgroupV2RemovalAuthorization {
	if authorization.Supervisor != nil {
		owner := authorization.Supervisor.Clone()
		authorization.Supervisor = &owner
	}
	if authorization.Handoff != nil {
		owner := authorization.Handoff.Clone()
		authorization.Handoff = &owner
	}
	authorization.Receipt = cloneLinuxCgroupStopReceipt(authorization.Receipt)
	return authorization
}

func cloneLinuxCgroupV2PreGateRemovalAuthorization(authorization LinuxCgroupV2PreGateRemovalAuthorization) LinuxCgroupV2PreGateRemovalAuthorization {
	authorization.Receipt = authorization.Receipt.Clone()
	return authorization
}

func validateLinuxCgroupV2PreGateRemovalAuthorization(identity authority.LinuxCgroupIdentity, ownerUID uint32, authorization LinuxCgroupV2PreGateRemovalAuthorization) error {
	receipt := authorization.Receipt
	if !authorization.LauncherGrantPossible || receipt.Validate() != nil ||
		!receipt.CgroupIdentity.Equal(identity) || receipt.OwnerUID != ownerUID || receipt.LauncherUID != 0 {
		return errors.New("pre-gate cgroup receipt does not match the exact granted leaf and owner")
	}
	if err := verifyLinuxCgroupGateProductionAuthenticator(authorization.Secret, receipt.Proof.GateOutcome); err != nil {
		return fmt.Errorf("verify authenticated no-gate launcher outcome: %w", err)
	}
	return nil
}

func verifyLinuxCgroupGateProductionAuthenticator(secret string, result authority.LinuxCgroupGateProductionResult) error {
	return linuxgate.VerifyGateNeverProducedAuthenticator(secret, result)
}

func linuxCgroupV2PreGateReleaseProof(receipt authority.LinuxCgroupPreGateStopReceipt, disposition string) (authority.LinuxCgroupPreGateReleaseProof, error) {
	proof := authority.LinuxCgroupPreGateReleaseProof{
		Version: authority.LinuxCgroupIdentityVersion, Receipt: receipt.Clone(), LeafDisposition: disposition,
	}
	if err := proof.Validate(); err != nil {
		return authority.LinuxCgroupPreGateReleaseProof{}, fmt.Errorf("platform constructed invalid pre-gate release proof: %w", err)
	}
	return proof, nil
}

func cloneLinuxCgroupStopReceipt(receipt authority.StopReceipt) authority.StopReceipt {
	receipt.CgroupIdentity = cloneOptionalValue(receipt.CgroupIdentity)
	if receipt.LinuxProof != nil {
		proof := *receipt.LinuxProof
		proof.HelperExit = cloneOptionalValue(proof.HelperExit)
		receipt.LinuxProof = &proof
	}
	return receipt
}

func cloneOptionalValue[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func linuxCgroupReleaseProof(authorization LinuxCgroupV2RemovalAuthorization, disposition string) (authority.SupervisorHandoffReleaseProof, error) {
	var cgroup *authority.LinuxCgroupIdentity
	var launcherExit *authority.LinuxCgroupExitProof
	var mirror *authority.LinuxCgroupProcessIdentity
	var creatorSessionID *uint32
	var ownerUID, launcherUID uint32
	var launchToken, ownerKind, ownerContext string
	var targetPID, supervisorPID, anchorPID, launcherPID int
	var targetIdentity, supervisorIdentity, targetBirthKind, anchorIdentity, launcherIdentity, pipeToken, jobID string
	var receipt authority.StopReceipt
	if owner := authorization.Supervisor; owner != nil {
		launchToken, ownerKind, ownerContext = owner.LaunchToken, owner.OwnerKind, owner.OwnerContext
		targetPID, targetIdentity, ownerUID, launcherUID = owner.TargetPID, owner.TargetIdentity, owner.OwnerUID, owner.LauncherUID
		pipeToken, jobID, supervisorPID, supervisorIdentity = owner.PipeToken, owner.JobID, owner.SupervisorPID, owner.SupervisorIdentity
		targetBirthKind, cgroup = owner.TargetBirthKind, owner.CgroupIdentity
		anchorPID, anchorIdentity, launcherPID, launcherIdentity = owner.AnchorPID, owner.AnchorIdentity, owner.LauncherPID, owner.LauncherIdentity
		launcherExit, mirror, creatorSessionID = owner.LauncherExit, owner.Mirror, owner.CreatorSessionID
		receipt = *owner.StopReceipt
	} else {
		owner := authorization.Handoff
		launchToken, ownerKind, ownerContext = owner.LaunchToken, owner.OwnerKind, owner.OwnerContext
		targetPID, targetIdentity, ownerUID, launcherUID = owner.TargetPID, owner.TargetIdentity, owner.OwnerUID, owner.LauncherUID
		pipeToken, jobID, supervisorPID, supervisorIdentity = owner.PipeToken, owner.JobID, owner.SupervisorPID, owner.SupervisorIdentity
		targetBirthKind, cgroup = owner.TargetBirthKind, owner.CgroupIdentity
		anchorPID, anchorIdentity, launcherPID, launcherIdentity = owner.AnchorPID, owner.AnchorIdentity, owner.LauncherPID, owner.LauncherIdentity
		launcherExit, mirror, creatorSessionID = owner.LauncherExit, owner.Mirror, owner.CreatorSessionID
		receipt = *owner.StopReceipt
	}
	receipt = cloneLinuxCgroupStopReceipt(receipt)
	proof := authority.SupervisorHandoffReleaseProof{
		Version: authority.SupervisorHandoffVersionV2, Status: "released", LaunchToken: launchToken, OwnerKind: ownerKind, OwnerContext: ownerContext,
		TargetPID: targetPID, TargetIdentity: targetIdentity, OwnerUID: ownerUID, LauncherUID: launcherUID,
		PipeToken: pipeToken, JobID: jobID, SupervisorPID: supervisorPID, SupervisorIdentity: supervisorIdentity,
		TargetBirthKind: targetBirthKind, CgroupIdentity: cloneOptionalValue(cgroup), AnchorPID: anchorPID, AnchorIdentity: anchorIdentity,
		LauncherPID: launcherPID, LauncherIdentity: launcherIdentity, LauncherExit: cloneOptionalValue(launcherExit), Mirror: cloneOptionalValue(mirror),
		LeafDisposition: disposition, StopReceipt: &receipt, CreatorSessionID: cloneOptionalValue(creatorSessionID),
	}
	if err := proof.Validate(); err != nil {
		return authority.SupervisorHandoffReleaseProof{}, fmt.Errorf("platform constructed invalid v2 release proof: %w", err)
	}
	if authorization.Supervisor != nil {
		if !proof.ValidForSupervisor(*authorization.Supervisor) {
			return authority.SupervisorHandoffReleaseProof{}, errors.New("constructed cgroup release proof does not match owner")
		}
	} else if !proof.ValidFor(*authorization.Handoff) {
		return authority.SupervisorHandoffReleaseProof{}, errors.New("constructed cgroup release proof does not match handoff")
	}
	return proof, nil
}
