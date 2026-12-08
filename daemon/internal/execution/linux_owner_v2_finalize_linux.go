//go:build linux && amd64

package execution

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"golang.org/x/sys/unix"
)

func (owner *linuxV2ProcessOwner) stopForTermination() error {
	ctx, cancel := context.WithTimeout(context.Background(), linuxV2StopTimeout)
	defer cancel()
	_, err := owner.stop(ctx)
	return err
}

func (owner *linuxV2ProcessOwner) stop(ctx context.Context) (*platform.LinuxOwnerHelperV2StopEvidence, error) {
	owner.stopMu.Lock()
	defer owner.stopMu.Unlock()
	if owner.stopEvidence != nil {
		copy := cloneLinuxV2StopEvidence(owner.stopEvidence)
		return &copy, nil
	}
	owner.mu.Lock()
	if owner.ownerReleased {
		owner.mu.Unlock()
		return nil, nil
	}
	owner.stopRequested = true
	helper := owner.helper
	owner.mu.Unlock()
	if helper == nil || helper.Control == nil {
		return nil, errors.New("Linux v2 owner helper identity/control is unavailable; retain reservation and workspace")
	}
	evidence, firstErr := helper.Control.Stop(ctx)
	if firstErr != nil {
		owner.captureWitnessDropStatus()
		var err error
		evidence, err = helper.Control.Stop(ctx)
		if err != nil {
			helperIdentity := authority.LinuxCgroupProcessIdentity{PID: helper.PID, Identity: helper.Identity}
			exited, pollErr := linuxV2PIDFDExited(helper.PIDFD)
			if pollErr == nil && exited {
				mirrorEvidence, mirrorErr := owner.stopAsMirror(ctx, helperIdentity)
				if mirrorErr == nil {
					owner.stopEvidence = &mirrorEvidence
					return owner.stopEvidence, nil
				}
				return nil, errors.Join(fmt.Errorf("Linux v2 helper Stop failed: %w", errors.Join(firstErr, err)),
					fmt.Errorf("exact anchor mirror takeover failed: %w", mirrorErr))
			}
			if pollErr != nil {
				return nil, errors.Join(fmt.Errorf("Linux v2 helper Stop failed: %w", errors.Join(firstErr, err)),
					fmt.Errorf("probe exact helper pidfd for takeover: %w", pollErr))
			}
			return nil, fmt.Errorf("Linux v2 helper could not prove the exact run leaf stopped: %w", errors.Join(firstErr, err))
		}
	}
	copy := cloneLinuxV2StopEvidence(&evidence)
	owner.stopEvidence = &copy
	return owner.stopEvidence, nil
}

func (owner *linuxV2ProcessOwner) stopAsMirror(ctx context.Context, helper authority.LinuxCgroupProcessIdentity) (platform.LinuxOwnerHelperV2StopEvidence, error) {
	if owner.leaf == nil || owner.gate == nil || owner.reservation.Launcher == nil || owner.reservation.LauncherExit == nil ||
		owner.reservation.Helper == nil || !owner.reservation.Helper.Equal(helper) || owner.anchor == nil ||
		owner.anchorID.Process.Validate() != nil || owner.reservation.Mirror == nil || owner.grant.Validate() != nil {
		return platform.LinuxOwnerHelperV2StopEvidence{}, errors.New("Linux v2 mirror lacks the exact helper, gate, launcher, leaf, or anchor")
	}
	owner.mu.Lock()
	releaseAttempted := owner.releaseAttempted
	owner.mu.Unlock()
	reaped, err := owner.anchor.WaitReapRun(ctx, owner.grant, helper)
	if err != nil {
		return platform.LinuxOwnerHelperV2StopEvidence{}, fmt.Errorf("anchor could not prove run-wide exact wait/reap after helper death: %w", err)
	}
	anchorStop := reaped.Stop.Clone()
	if err := anchorStop.ValidateFor(owner.grant, helper, owner.anchorID.Process, reaped.Processes, true); err != nil {
		return platform.LinuxOwnerHelperV2StopEvidence{}, fmt.Errorf("anchor run-wide result lacks exact physical-stop evidence: %w", err)
	}
	if anchorStop.HelperExit == nil {
		return platform.LinuxOwnerHelperV2StopEvidence{}, errors.New("anchor run-wide stop evidence lacks the exact helper wait/reap")
	}
	helperExit := *cloneLinuxV2Exit(anchorStop.HelperExit)
	if err := owner.leaf.WaitEmpty(ctx); err != nil {
		return platform.LinuxOwnerHelperV2StopEvidence{}, fmt.Errorf("mirror could not independently recheck the exact stopped cgroup leaf: %w", err)
	}
	var gateEvidence *platform.LinuxOwnerAnchorReapEvidence
	for index := range reaped.Processes {
		item := &reaped.Processes[index]
		if item.ProcessRole == "gate" || item.ProcessRole == "native" {
			if !linuxV2MirrorGateReapRoleAllowed(item.Process, owner.gate.Process, item.ProcessRole,
				releaseAttempted, anchorStop.GateReleaseAuthorized) {
				return platform.LinuxOwnerHelperV2StopEvidence{}, errors.New("anchor reaped a gate/native identity outside the exact same-PID release transition")
			}
			if gateEvidence != nil {
				return platform.LinuxOwnerHelperV2StopEvidence{}, errors.New("anchor returned duplicate gate reaping evidence")
			}
			gateEvidence = item
		}
	}
	var gateExit authority.LinuxCgroupExitProof
	if gateEvidence != nil {
		gateExit = gateEvidence.ProcessExit
	} else {
		owner.waitMu.Lock()
		if owner.waitResult != nil {
			gateExit = owner.waitResult.Proof
		}
		owner.waitMu.Unlock()
	}
	if gateExit.Validate() != nil || !gateExit.ValidForOwnedDescendant(owner.gate.Process, helper, owner.anchorID.Process, &helperExit) {
		return platform.LinuxOwnerHelperV2StopEvidence{}, errors.New("no exact helper-owned or anchor-adopted gate wait/reap proof exists for mirror receipt")
	}
	if owner.reservation.HelperExit == nil {
		if err := retryMutation(func() error {
			return owner.invocation.Callbacks.RecordHelperExit(owner.reservation.Clone(), helperExit)
		}); err != nil {
			return platform.LinuxOwnerHelperV2StopEvidence{}, fmt.Errorf("durably record anchor's exact helper wait before mirror receipt: %w", err)
		}
		copy := *cloneLinuxV2Exit(&helperExit)
		owner.reservation.HelperExit = &copy
	} else if !owner.reservation.HelperExit.Equal(helperExit) {
		return platform.LinuxOwnerHelperV2StopEvidence{}, errors.New("anchor helper wait differs from the exact durable helper exit")
	}
	launcherExit := *owner.reservation.LauncherExit
	helperExitCopy := *cloneLinuxV2Exit(&helperExit)
	proof := authority.LinuxCgroupStopProof{
		Version: authority.LinuxCgroupIdentityVersion, Kind: authority.LinuxCgroupStopProofMirror,
		Issuer: *owner.reservation.Mirror, Reaper: owner.anchorID.Process,
		PinnedLeafFD: anchorStop.PinnedLeafFD, CgroupKillAcknowledged: anchorStop.KillAcknowledged,
		CgroupPopulatedZero: anchorStop.CgroupPopulatedZero, NoMigrationObserved: anchorStop.NoMigrationObserved,
		ProducerFenced: anchorStop.ProducerFenced, DescendantsReaped: anchorStop.DescendantsReaped,
		LauncherExit: launcherExit, GateExit: gateExit, HelperExit: &helperExitCopy,
	}
	evidence := platform.LinuxOwnerHelperV2StopEvidence{
		Version: 1, RunKey: owner.grant.RunKey, Fence: owner.grant.Fence,
		LaunchToken: owner.grant.LaunchToken, Parent: owner.grant.Parent, Leaf: owner.grant.Leaf,
		Anchor: owner.grant.Anchor, Helper: helper, Launcher: *owner.reservation.Launcher,
		AnchorStop: &anchorStop, RunReapEvidence: reaped.Processes,
		Gate: *owner.gate, Proof: proof, DescendantCount: anchorStop.ReapCount,
		DescendantDigest: anchorStop.ReapDigest,
	}
	if err := evidence.ValidateMirrorFor(owner.grant, helper, *owner.reservation.Mirror, *owner.reservation.Launcher,
		launcherExit, *owner.gate); err != nil {
		return platform.LinuxOwnerHelperV2StopEvidence{}, fmt.Errorf("validate exact cgroup-v2 mirror physical-stop evidence: %w", err)
	}
	return evidence, nil
}

func linuxV2MirrorGateReapRoleAllowed(
	process authority.LinuxCgroupProcessIdentity,
	expected authority.LinuxCgroupProcessIdentity,
	role string,
	releaseAttempted bool,
	gateReleaseAuthorized bool,
) bool {
	if !process.Equal(expected) {
		return false
	}
	switch role {
	case "gate":
		// A failed RELEASE attempt may still leave the original A gate to reap.
		return true
	case "native":
		// The same PID is native only after both caller attempt and anchor auth.
		return releaseAttempted && gateReleaseAuthorized
	default:
		return false
	}
}

func linuxV2PIDFDExited(pidfd *os.File) (bool, error) {
	if pidfd == nil {
		return false, errors.New("exact helper pidfd is unavailable")
	}
	poll := []unix.PollFd{{Fd: int32(pidfd.Fd()), Events: unix.POLLIN}}
	for {
		poll[0].Revents = 0
		n, err := unix.Poll(poll, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		return n > 0 && poll[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0, nil
	}
}

func (owner *linuxV2ProcessOwner) finalize() error {
	ctx, cancel := context.WithTimeout(context.Background(), linuxV2StopTimeout)
	defer cancel()
	if owner.gate == nil {
		if owner.noGateOutcome != nil {
			return owner.finalizePreGate(ctx)
		}
		owner.mu.Lock()
		helperStarted := owner.helperStartAttempted
		helperAvailable := owner.helper != nil && owner.helper.Control != nil
		owner.mu.Unlock()
		if helperStarted && helperAvailable {
			evidence, err := owner.stop(ctx)
			if err != nil {
				return err
			}
			if evidence.PreGate != nil && !evidence.PreGate.PrepareAttempted {
				return owner.finalizeNoPrepareAbort(ctx, evidence)
			}
			return errors.New("Linux v2 root launcher outcome is not authenticated as never-created; retain reservation and pinned owner")
		}
		if owner.canAbortWithoutProducer() {
			return owner.abortBeforeProducer(ctx)
		}
		return errors.New("Linux v2 producer or gate outcome is unresolved; retain journal, cgroup pins, and workspace")
	}
	if err := owner.ensureGateHandoff(); err != nil {
		return err
	}
	if err := owner.ensureCommitReadback(); err != nil {
		return err
	}
	evidence, err := owner.stop(ctx)
	if err != nil {
		return err
	}
	if evidence.PreGate != nil {
		return errors.New("Linux v2 helper reported a pre-gate stop for a durably gate-bound RunJournal")
	}
	owner.mu.Lock()
	handoff := cloneSupervisorHandoff(owner.handoff)
	receiptAcked := owner.stopReceiptAcked
	normalRelease := owner.normalRelease
	clearDone := owner.clearDone
	helperReleased := owner.helperReleased
	anchorRetired := owner.anchorRetired
	owner.mu.Unlock()
	if handoff == nil || evidence.Proof.ValidateFor(owner.supervisorForProof(evidence.Proof.LauncherExit)) != nil {
		return errors.New("Linux v2 stop proof does not match the exact bound handoff")
	}
	// Unreachable from CI: a valid bound handoff already determines the measured proof.
	baseHandoff := handoff.Clone()
	var receipt *authority.StopReceipt
	receiptPersisted := baseHandoff.StopReceipt != nil
	if receiptPersisted {
		copy := *baseHandoff.StopReceipt
		receipt = &copy
		baseHandoff.StopReceipt = nil
	}
	candidate := linuxV2StopReceipt(baseHandoff, evidence.Proof)
	if receipt != nil && !receipt.Equal(candidate) {
		return errors.New("local Linux v2 stop receipt conflicts with the cached physical-stop evidence")
	}
	if receipt == nil {
		receipt = &candidate
	}
	if !receipt.ValidForHandoff(baseHandoff) {
		return errors.New("Linux v2 helper stop evidence did not produce an exact authority receipt")
	}
	mirrorStop := evidence.Proof.Kind == authority.LinuxCgroupStopProofMirror
	return owner.runClosePipeline(&linuxV2CloseGateSteps{
		owner: owner, ctx: ctx, handoff: *handoff, baseHandoff: baseHandoff,
		receipt: *receipt, receiptPersisted: receiptPersisted, mirrorStop: mirrorStop,
		receiptAcked: receiptAcked, release: normalRelease, clearDone: clearDone,
		helperReleased: helperReleased, anchorRetired: anchorRetired,
	})
}

type linuxV2HelperControl interface {
	AcknowledgeStopReceipt(ctx context.Context, receipt authority.StopReceipt) error
	ReleaseAfterClear(ctx context.Context, proof authority.SupervisorHandoffReleaseProof) error
	AcknowledgePreGateStopReceipt(ctx context.Context, receipt authority.LinuxCgroupPreGateStopReceipt) error
	ReleaseAfterPreGateClear(ctx context.Context, proof authority.LinuxCgroupPreGateReleaseProof) error
}

// Only the capability snapshots are doubled: no native helper, cgroup leaf or
// anchor can exist in a CI process, and the issued/valid guards still run.
type linuxV2CloseSeams struct {
	helperControl          linuxV2HelperControl
	ownerReleaseSnapshot   func(platform.LinuxCgroupV2Release) (authority.SupervisorHandoffReleaseProof, bool)
	preGateReleaseSnapshot func(platform.LinuxCgroupV2Release) (authority.LinuxCgroupPreGateReleaseProof, bool)
}

func (owner *linuxV2ProcessOwner) helperControl() linuxV2HelperControl {
	if owner.closeSeams.helperControl != nil {
		return owner.closeSeams.helperControl
	}
	if owner.helper == nil {
		return nil
	}
	return owner.helper.Control
}

func (owner *linuxV2ProcessOwner) ownerReleaseProof(release platform.LinuxCgroupV2Release) (authority.SupervisorHandoffReleaseProof, bool) {
	if owner.closeSeams.ownerReleaseSnapshot != nil {
		return owner.closeSeams.ownerReleaseSnapshot(release)
	}
	return release.Snapshot()
}

type linuxV2CloseSteps interface {
	persistReceipt() error
	acknowledgeReceipt() error
	removeLeaf() error
	claimRelease() error
	promoteClone() error
	clearJournal() error
	releaseHelper() error
	retireAnchor() error
	settle() error
	claimsCapabilityAfterClear() bool
}

func (owner *linuxV2ProcessOwner) runClosePipeline(steps linuxV2CloseSteps) error {
	if err := steps.persistReceipt(); err != nil {
		return err
	}
	if err := steps.acknowledgeReceipt(); err != nil {
		return err
	}
	if err := steps.removeLeaf(); err != nil {
		return err
	}
	if !steps.claimsCapabilityAfterClear() {
		if err := steps.claimRelease(); err != nil {
			return err
		}
	}
	if err := steps.promoteClone(); err != nil {
		return err
	}
	if err := steps.clearJournal(); err != nil {
		return err
	}
	if steps.claimsCapabilityAfterClear() {
		if err := steps.claimRelease(); err != nil {
			return err
		}
	}
	if err := steps.releaseHelper(); err != nil {
		return err
	}
	if err := steps.retireAnchor(); err != nil {
		return err
	}
	return steps.settle()
}

type linuxV2CloseGateSteps struct {
	owner *linuxV2ProcessOwner
	ctx   context.Context

	// baseHandoff clears the cached receipt: the durable write must carry the freshly measured evidence.
	handoff          authority.SupervisorHandoff
	baseHandoff      authority.SupervisorHandoff
	receipt          authority.StopReceipt
	receiptPersisted bool
	mirrorStop       bool

	release      *platform.LinuxCgroupV2Release
	releaseProof authority.SupervisorHandoffReleaseProof

	receiptAcked   bool
	clearDone      bool
	helperReleased bool
	anchorRetired  bool
}

func (steps *linuxV2CloseGateSteps) claimsCapabilityAfterClear() bool { return false }

func (steps *linuxV2CloseGateSteps) persistReceipt() error {
	if !steps.receiptPersisted {
		if err := retryMutation(func() error {
			return steps.owner.invocation.Callbacks.RecordStopReceipt(steps.baseHandoff.Clone(), cloneLinuxV2StopReceiptValue(steps.receipt))
		}); err != nil {
			return fmt.Errorf("persist exact Linux v2 physical-stop receipt: %w", err)
		}
		handoffWithReceipt := steps.baseHandoff.Clone()
		receiptCopy := steps.receipt
		handoffWithReceipt.StopReceipt = &receiptCopy
		steps.owner.mu.Lock()
		steps.owner.handoff = &handoffWithReceipt
		steps.owner.mu.Unlock()
		steps.handoff = handoffWithReceipt
		return nil
	}
	steps.handoff.StopReceipt = &steps.receipt
	return nil
}

func (steps *linuxV2CloseGateSteps) acknowledgeReceipt() error {
	if steps.mirrorStop || steps.receiptAcked {
		return nil
	}
	return steps.owner.acknowledgeHelperReceipt(
		func() error { return steps.owner.helperControl().AcknowledgeStopReceipt(steps.ctx, steps.receipt) },
		"acknowledge durable Linux v2 stop receipt before release",
		&steps.owner.stopReceiptAcked,
	)
}

func (steps *linuxV2CloseGateSteps) removeLeaf() error {
	if steps.release != nil {
		return nil
	}
	release, err := steps.owner.removeAfterReceipt(steps.ctx, steps.handoff, steps.receipt)
	if err != nil {
		return err
	}
	steps.release = &release
	steps.owner.mu.Lock()
	steps.owner.normalRelease = steps.release
	steps.owner.mu.Unlock()
	return nil
}

func (steps *linuxV2CloseGateSteps) claimRelease() error {
	releaseProof, issued := steps.owner.ownerReleaseProof(*steps.release)
	if !issued || !releaseProof.ValidFor(steps.handoff) {
		return errors.New("Linux v2 platform release capability does not match the durable receipt")
	}
	steps.releaseProof = releaseProof
	return nil
}

func (steps *linuxV2CloseGateSteps) promoteClone() error {
	return steps.owner.promoteCloneAfterStop(steps.ctx, steps.receipt, *steps.release)
}

func (steps *linuxV2CloseGateSteps) clearJournal() error {
	if steps.clearDone {
		return nil
	}
	if err := steps.owner.clearAfterReceipt(steps.handoff, *steps.release); err != nil {
		return err
	}
	steps.owner.mu.Lock()
	steps.owner.clearDone = true
	steps.owner.mu.Unlock()
	return nil
}

func (steps *linuxV2CloseGateSteps) releaseHelper() error {
	if steps.mirrorStop || steps.helperReleased {
		return nil
	}
	retired, err := steps.owner.releaseHelperWithAnchorFallback(
		func() error { return steps.owner.helperControl().ReleaseAfterClear(steps.ctx, steps.releaseProof) },
		func() error { return steps.owner.retireAnchorRun(steps.ctx, steps.handoff, steps.releaseProof) },
		"release Linux v2 helper only after opaque Store clear",
		"read back exact anchor retirement after lost helper release ACK",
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

func (owner *linuxV2ProcessOwner) acknowledgeHelperReceipt(ack func() error, errPrefix string, ackedField *bool) error {
	var firstAckError error
	ackErr := retryMutation(func() error {
		err := ack()
		if err != nil && firstAckError == nil {
			firstAckError = err
		}
		return err
	})
	if firstAckError != nil {
		owner.captureWitnessDropStatus()
	}
	if ackErr != nil {
		return fmt.Errorf("%s: %w", errPrefix, ackErr)
	}
	owner.mu.Lock()
	*ackedField = true
	owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) releaseHelperWithAnchorFallback(
	release func() error,
	retire func() error,
	releaseErrPrefix string,
	retireErrPrefix string,
) (anchorRetired bool, err error) {
	if releaseErr := retryMutation(release); releaseErr != nil {
		// A lost helper response is resolved only by the anchor's exact
		// receipt-bound retirement readback; no release is retried through a
		// replacement helper or numeric PID.
		if retireErr := retire(); retireErr != nil {
			return false, errors.Join(fmt.Errorf("%s: %w", releaseErrPrefix, releaseErr),
				fmt.Errorf("%s: %w", retireErrPrefix, retireErr))
		}
		owner.mu.Lock()
		owner.helperReleased = true
		owner.anchorRetired = true
		owner.mu.Unlock()
		return true, nil
	}
	owner.mu.Lock()
	owner.helperReleased = true
	owner.mu.Unlock()
	return false, nil
}

func (steps *linuxV2CloseGateSteps) retireAnchor() error {
	if steps.anchorRetired {
		return nil
	}
	if err := steps.owner.retireAnchorRun(steps.ctx, steps.handoff, steps.releaseProof); err != nil {
		return err
	}
	steps.owner.mu.Lock()
	steps.owner.anchorRetired = true
	steps.owner.mu.Unlock()
	return nil
}

func (steps *linuxV2CloseGateSteps) settle() error {
	steps.owner.mu.Lock()
	steps.owner.ownerReleased = true
	steps.owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) ensureGateHandoff() error {
	owner.mu.Lock()
	gate := cloneLinuxV2Gate(owner.gate)
	launcherExit := cloneLinuxV2Exit(owner.launcherExit)
	gateBound := owner.gateBound
	owner.mu.Unlock()
	if gate == nil || launcherExit == nil {
		return errors.New("Linux v2 gate or exact launcher wait proof is missing")
	}
	if !gateBound {
		if err := owner.bindGate(); err != nil {
			return fmt.Errorf("replay exact Linux v2 gate bind before stop receipt: %w", err)
		}
	}
	owner.mu.Lock()
	handoffBound := owner.handoffBound
	owner.mu.Unlock()
	if !handoffBound {
		if err := owner.bindHandoff(); err != nil {
			return fmt.Errorf("replay exact Linux v2 handoff bind before stop receipt: %w", err)
		}
	}
	return nil
}

func (owner *linuxV2ProcessOwner) ensureCommitReadback() error {
	owner.mu.Lock()
	tried := owner.handoffCommitTried
	committed := owner.journalCommitted
	handoff := cloneSupervisorHandoff(owner.handoff)
	gate := cloneLinuxV2Gate(owner.gate)
	owner.mu.Unlock()
	if !tried || committed {
		return nil
	}
	if handoff == nil || gate == nil {
		return errors.New("Linux v2 handoff commit outcome is unknown without the exact gate and handoff")
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.CommitHandoff(handoff.Clone(), gate.ObservedAt)
	}); err != nil {
		return fmt.Errorf("replay exact Linux v2 handoff commit after unknown acknowledgement: %w", err)
	}
	owner.mu.Lock()
	owner.journalCommitted = true
	owner.mu.Unlock()
	return nil
}

func (owner *linuxV2ProcessOwner) supervisorForProof(launcherExit authority.LinuxCgroupExitProof) authority.Supervisor {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.handoff == nil {
		return authority.Supervisor{}
	}
	value, err := owner.handoff.ToSupervisor()
	if err != nil {
		return authority.Supervisor{}
	}
	if value.LauncherExit == nil || !value.LauncherExit.Equal(launcherExit) {
		return authority.Supervisor{}
	}
	return value
}

func (owner *linuxV2ProcessOwner) removeAfterReceipt(ctx context.Context, handoff authority.SupervisorHandoff, receipt authority.StopReceipt) (platform.LinuxCgroupV2Release, error) {
	authorization := platform.LinuxCgroupV2RemovalAuthorization{Handoff: &handoff, Receipt: receipt}
	release, err := owner.leaf.RemoveAfterStopReceipt(ctx, authorization)
	if err == nil {
		return release, nil
	}
	completed, completeErr := owner.parent.CompleteRemovalAfterStopReceipt(ctx, *handoff.CgroupIdentity, authorization)
	if completeErr == nil {
		return completed, nil
	}
	return platform.LinuxCgroupV2Release{}, errors.Join(fmt.Errorf("remove exact receipt-authorized Linux v2 leaf: %w", err), fmt.Errorf("complete only receipt-backed pinned-parent absence: %w", completeErr))
}

func (owner *linuxV2ProcessOwner) clearAfterReceipt(handoff authority.SupervisorHandoff, release platform.LinuxCgroupV2Release) error {
	owner.mu.Lock()
	committed := owner.journalCommitted
	owner.mu.Unlock()
	if committed {
		if err := retryMutation(func() error {
			return owner.invocation.Callbacks.ClearProcessDetailsV2(handoff.TargetPID, handoff.TargetIdentity, release)
		}); err != nil {
			return fmt.Errorf("clear committed Linux v2 process with opaque leaf release: %w", err)
		}
		return nil
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.ClearHandoffV2(handoff, release)
	}); err != nil {
		return fmt.Errorf("clear pending Linux v2 handoff with opaque leaf release: %w", err)
	}
	return nil
}

func (owner *linuxV2ProcessOwner) retireAnchorRun(ctx context.Context, handoff authority.SupervisorHandoff, proof authority.SupervisorHandoffReleaseProof) error {
	// The anchor owns an independent helper/leaf pin. It may retire only after
	// State has durably cleared the exact receipt-bound RunJournal entry.
	helper := authority.LinuxCgroupProcessIdentity{PID: handoff.SupervisorPID, Identity: handoff.SupervisorIdentity}
	if err := retryMutation(func() error { return owner.anchor.RetireHelper(ctx, owner.grant, helper, proof) }); err != nil {
		return fmt.Errorf("retire exact cleared Linux v2 anchor run: %w", err)
	}
	return nil
}

func (owner *linuxV2ProcessOwner) closeAfterClear() error {
	owner.mu.Lock()
	if !owner.ownerReleased || !owner.clearDone {
		owner.mu.Unlock()
		return errors.New("Linux v2 exact owner and all independent pins remain retained until receipt, removal, Store clear, and helper release")
	}
	helper := owner.helper
	prepared := owner.prepared
	failure := owner.prepareFailure
	leaf := owner.leaf
	owner.helper, owner.prepared, owner.prepareFailure, owner.leaf = nil, nil, nil, nil
	owner.mu.Unlock()
	var closeErr error
	if helper != nil {
		closeErr = errors.Join(closeErr, helper.Close())
	}
	if prepared != nil {
		closeErr = errors.Join(closeErr, prepared.Close())
	}
	if failure != nil {
		closeErr = errors.Join(closeErr, failure.Close())
	}
	if leaf != nil {
		closeErr = errors.Join(closeErr, leaf.Close())
	}
	return closeErr
}

func linuxV2StopReceipt(handoff authority.SupervisorHandoff, proof authority.LinuxCgroupStopProof) authority.StopReceipt {
	leaf := cloneLinuxV2Cgroup(&handoff.CgroupIdentity)
	copyProof := proof
	copyProof.LauncherExit = *cloneLinuxV2Exit(&proof.LauncherExit)
	copyProof.GateExit = *cloneLinuxV2Exit(&proof.GateExit)
	copyProof.HelperExit = cloneLinuxV2Exit(proof.HelperExit)
	return authority.StopReceipt{
		Version: authority.SupervisorVersionV2, Status: "stopped",
		OwnerKind: handoff.OwnerKind, OwnerContext: handoff.OwnerContext,
		TargetPID: handoff.TargetPID, TargetIdentity: handoff.TargetIdentity,
		OwnerUID: handoff.OwnerUID, LauncherUID: handoff.LauncherUID,
		PipeToken: handoff.PipeToken, JobID: handoff.JobID,
		SupervisorPID: handoff.SupervisorPID, SupervisorIdentity: handoff.SupervisorIdentity,
		ActiveProcesses: 0, TargetBirthKind: handoff.TargetBirthKind,
		CgroupIdentity: leaf, LinuxProof: &copyProof,
	}
}

func cloneLinuxV2Gate(value *authority.LinuxCgroupGateIdentity) *authority.LinuxCgroupGateIdentity {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneLinuxV2Exit(value *authority.LinuxCgroupExitProof) *authority.LinuxCgroupExitProof {
	if value == nil {
		return nil
	}
	copy := *value
	copy.HelperExit = cloneLinuxV2Exit(value.HelperExit)
	return &copy
}

func cloneLinuxV2Cgroup(value **authority.LinuxCgroupIdentity) *authority.LinuxCgroupIdentity {
	if value == nil || *value == nil {
		return nil
	}
	copy := **value
	return &copy
}

func cloneLinuxV2StopReceiptValue(value authority.StopReceipt) authority.StopReceipt {
	cloned := value
	if value.CgroupIdentity != nil {
		identity := *value.CgroupIdentity
		cloned.CgroupIdentity = &identity
	}
	if value.LinuxProof != nil {
		proof := *value.LinuxProof
		proof.LauncherExit = *cloneLinuxV2Exit(&value.LinuxProof.LauncherExit)
		proof.GateExit = *cloneLinuxV2Exit(&value.LinuxProof.GateExit)
		proof.HelperExit = cloneLinuxV2Exit(value.LinuxProof.HelperExit)
		cloned.LinuxProof = &proof
	}
	return cloned
}

func cloneLinuxV2StopEvidence(value *platform.LinuxOwnerHelperV2StopEvidence) platform.LinuxOwnerHelperV2StopEvidence {
	if value == nil {
		return platform.LinuxOwnerHelperV2StopEvidence{}
	}
	copy := *value
	copy.Proof.LauncherExit = *cloneLinuxV2Exit(&value.Proof.LauncherExit)
	copy.Proof.GateExit = *cloneLinuxV2Exit(&value.Proof.GateExit)
	copy.Proof.HelperExit = cloneLinuxV2Exit(value.Proof.HelperExit)
	if value.AnchorStop != nil {
		anchorStop := value.AnchorStop.Clone()
		copy.AnchorStop = &anchorStop
	}
	if value.RunReapEvidence != nil {
		copy.RunReapEvidence = append([]platform.LinuxOwnerAnchorReapEvidence(nil), value.RunReapEvidence...)
		for index := range copy.RunReapEvidence {
			copy.RunReapEvidence[index].HelperExit = *cloneLinuxV2Exit(&value.RunReapEvidence[index].HelperExit)
			copy.RunReapEvidence[index].ProcessExit = *cloneLinuxV2Exit(&value.RunReapEvidence[index].ProcessExit)
		}
	}
	if value.PreGate != nil {
		preGate := *value.PreGate
		if value.PreGate.AnchorStop != nil {
			anchorStop := value.PreGate.AnchorStop.Clone()
			preGate.AnchorStop = &anchorStop
		}
		preGate.Launcher = cloneLinuxV2Process(&value.PreGate.Launcher)
		preGate.LauncherExit = cloneLinuxV2Exit(value.PreGate.LauncherExit)
		preGate.Proof = cloneLinuxV2PreGateProof(value.PreGate.Proof)
		copy.PreGate = &preGate
	}
	return copy
}

func cloneLinuxV2PreGateProof(value *authority.LinuxCgroupPreGateStopProof) *authority.LinuxCgroupPreGateStopProof {
	if value == nil {
		return nil
	}
	copy := *value
	copy.LauncherExit = *cloneLinuxV2Exit(&value.LauncherExit)
	copy.HelperExit = cloneLinuxV2Exit(value.HelperExit)
	return &copy
}

func cloneLinuxV2Process(value **authority.LinuxCgroupProcessIdentity) *authority.LinuxCgroupProcessIdentity {
	if value == nil || *value == nil {
		return nil
	}
	copy := **value
	return &copy
}
