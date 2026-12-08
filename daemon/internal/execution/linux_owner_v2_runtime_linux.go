//go:build linux && amd64

package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

func (owner *linuxV2ProcessOwner) renewLease(ctx context.Context, deadline time.Duration, sequence uint64) error {
	if ctx == nil || deadline <= 0 || sequence == 0 {
		return errors.New("Linux v2 helper lease requires a context, positive deadline, and sequence")
	}
	owner.mu.Lock()
	if !owner.helperCommitAck || owner.helper == nil || owner.helper.Control == nil ||
		(!owner.leaseAck && sequence != 1) || (owner.leaseAck && sequence != owner.leaseSequence+1) ||
		owner.stopRequested || owner.leaseRenewalInFlight || owner.leaseRenewalUncertain {
		owner.mu.Unlock()
		return errors.New("Linux v2 helper lease sequence is not the exact next resolved committed live-run renewal")
	}
	helper := owner.helper.Control
	helperIdentity := authority.LinuxCgroupProcessIdentity{PID: owner.helper.PID, Identity: owner.helper.Identity}
	leaseAckedOnEntry := owner.leaseAck
	done := make(chan struct{})
	owner.leaseRenewalInFlight = true
	owner.leaseRenewalSequence = sequence
	owner.leaseRenewalDone = done
	owner.mu.Unlock()
	if err := retryMutation(func() error { return helper.RenewLease(ctx, deadline, sequence) }); err != nil {
		statusContext, cancel := context.WithTimeout(ctx, linuxV2AdmissionStatusTimeout)
		status, statusErr := helper.Status(statusContext)
		cancel()
		acknowledged := false
		if statusErr == nil {
			owner.mu.Lock()
			grant := owner.grant
			owner.mu.Unlock()
			acknowledged = linuxV2LeaseAckStatusMatches(status, grant, helperIdentity, sequence)
			_ = status.Close()
		}
		finishErr := owner.finishLeaseRenewal(done, sequence, acknowledged)
		if acknowledged && finishErr == nil {
			return nil
		}
		owner.captureWitnessDropStatus()
		if statusErr == nil && !acknowledged {
			statusErr = errors.New("fresh helper Status did not confirm the exact renewed lease sequence")
		}
		return errors.Join(fmt.Errorf("Linux v2 helper lease renewal response is unresolved: %w", err), statusErr, finishErr)
	}
	if err := owner.finishLeaseRenewal(done, sequence, true); err != nil {
		return fmt.Errorf("record acknowledged Linux v2 helper lease sequence: %w", err)
	}
	if sequence == 1 && owner.invocation.Callbacks.DropAckAfter != nil {
		if err := owner.invocation.Callbacks.DropAckAfter(LinuxV2AckStageLeaseArmed, leaseAckedOnEntry); err != nil {
			owner.captureWitnessDropStatus()
			return fmt.Errorf("initial Linux v2 lease ACK response was lost after helper acceptance: %w", err)
		}
	}
	return nil
}

func linuxV2LeaseAckStatusMatches(
	status platform.LinuxOwnerHelperV2Status,
	grant platform.LinuxOwnerAnchorGrant,
	helper authority.LinuxCgroupProcessIdentity,
	sequence uint64,
) bool {
	return status.RunKey == grant.RunKey && status.Fence == grant.Fence && status.Helper.Equal(helper) &&
		status.LeaseSequence == sequence && linuxV2LeaseStatusCanReconcile(status)
}

func linuxV2LeaseStatusCanReconcile(status platform.LinuxOwnerHelperV2Status) bool {
	return status.State == "active" && status.CommitAcknowledged && status.LeaseLive &&
		!status.OwnerLost && !status.StopRequested && !status.StopAttempted && !status.ReleaseInFlight &&
		status.ReleaseAttempted == status.Released && status.StopEvidence == nil && status.Exit == nil && status.ErrorCode == ""
}

func (owner *linuxV2ProcessOwner) finishLeaseRenewal(done chan struct{}, sequence uint64, acknowledged bool) error {
	owner.mu.Lock()
	if done == nil || owner.leaseRenewalDone != done || !owner.leaseRenewalInFlight || owner.leaseRenewalSequence != sequence {
		owner.mu.Unlock()
		return errors.New("Linux v2 helper lease renewal ownership changed before settlement")
	}
	owner.leaseRenewalInFlight = false
	owner.leaseRenewalDone = nil
	if acknowledged {
		owner.leaseAck = true
		owner.leaseSequence = sequence
		owner.leaseRenewalUncertain = false
		owner.leaseRenewalSequence = 0
	} else {
		owner.leaseRenewalUncertain = true
	}
	owner.mu.Unlock()
	close(done)
	return nil
}

func (owner *linuxV2ProcessOwner) waitForLeaseRenewal(ctx context.Context) error {
	for {
		if err := lockLinuxV2OwnerStatusContext(ctx, owner); err != nil {
			return err
		}
		if !owner.leaseRenewalInFlight {
			owner.mu.Unlock()
			return nil
		}
		done := owner.leaseRenewalDone
		owner.mu.Unlock()
		if done == nil {
			return errors.New("Linux v2 lease renewal has no completion signal")
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type linuxV2HelperStatusReader interface {
	Status(context.Context) (platform.LinuxOwnerHelperV2Status, error)
}

// linuxV2ReadHelperStatusWithPIDFD rejects a Status reply if the exact helper
// exited while the authenticated RPC was in flight.
func linuxV2ReadHelperStatusWithPIDFD(
	ctx context.Context,
	helperPIDFD *os.File,
	reader linuxV2HelperStatusReader,
) (platform.LinuxOwnerHelperV2Status, error) {
	if ctx == nil || helperPIDFD == nil || reader == nil {
		return platform.LinuxOwnerHelperV2Status{}, errors.New("Linux v2 helper Status pidfd fence is incomplete")
	}
	exited, err := linuxV2PIDFDExited(helperPIDFD)
	if err != nil {
		return platform.LinuxOwnerHelperV2Status{}, err
	}
	if exited {
		return platform.LinuxOwnerHelperV2Status{}, errors.New("exact Linux v2 helper pidfd exited before Status")
	}
	status, err := reader.Status(ctx)
	if err != nil {
		return platform.LinuxOwnerHelperV2Status{}, err
	}
	exited, err = linuxV2PIDFDExited(helperPIDFD)
	if err != nil || exited {
		_ = status.Close()
		if err != nil {
			return platform.LinuxOwnerHelperV2Status{}, fmt.Errorf("recheck exact helper pidfd after Status: %w", err)
		}
		return platform.LinuxOwnerHelperV2Status{}, errors.New("exact Linux v2 helper exited during Status")
	}
	return status, nil
}

func (owner *linuxV2ProcessOwner) readLiveOwnerHelperStatus(
	ctx context.Context,
	control *platform.LinuxOwnerHelperV2Client,
	helperPIDFD *os.File,
	grant platform.LinuxOwnerAnchorGrant,
	helper authority.LinuxCgroupProcessIdentity,
) (platform.LinuxOwnerHelperV2Status, error) {
	for {
		if err := owner.waitForLeaseRenewal(ctx); err != nil {
			return platform.LinuxOwnerHelperV2Status{}, err
		}
		status, err := linuxV2ReadHelperStatusWithPIDFD(ctx, helperPIDFD, control)
		if err != nil {
			return platform.LinuxOwnerHelperV2Status{}, fmt.Errorf("read exact live-owner helper Status: %w", err)
		}
		if status.RunKey != grant.RunKey || status.Fence != grant.Fence || !status.Helper.Equal(helper) {
			_ = status.Close()
			return platform.LinuxOwnerHelperV2Status{}, errors.New("live-owner helper Status changed its exact RunKey, fence, or identity")
		}
		if err := lockLinuxV2OwnerStatusContext(ctx, owner); err != nil {
			_ = status.Close()
			return platform.LinuxOwnerHelperV2Status{}, err
		}
		currentHelper := owner.helper
		if currentHelper == nil || currentHelper.Control != control || currentHelper.PID != helper.PID || currentHelper.Identity != helper.Identity {
			owner.mu.Unlock()
			_ = status.Close()
			return platform.LinuxOwnerHelperV2Status{}, errors.New("live-owner helper changed during Status readback")
		}
		if owner.leaseRenewalInFlight {
			done := owner.leaseRenewalDone
			owner.mu.Unlock()
			_ = status.Close()
			if done == nil {
				return platform.LinuxOwnerHelperV2Status{}, errors.New("in-flight lease renewal has no completion signal")
			}
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return platform.LinuxOwnerHelperV2Status{}, ctx.Err()
			}
		}
		if owner.stopRequested || owner.ownerReleased {
			owner.mu.Unlock()
			return status, nil
		}
		leaseAck := owner.leaseAck
		leaseSequence := owner.leaseSequence
		uncertain := owner.leaseRenewalUncertain
		pendingSequence := owner.leaseRenewalSequence
		if uncertain {
			if pendingSequence > 0 && status.LeaseSequence == pendingSequence && linuxV2LeaseStatusCanReconcile(status) {
				owner.leaseAck = true
				owner.leaseSequence = pendingSequence
				owner.leaseRenewalUncertain = false
				owner.leaseRenewalSequence = 0
				owner.mu.Unlock()
				return status, nil
			}
			if leaseAck && status.LeaseSequence == leaseSequence && linuxV2LeaseStatusCanReconcile(status) {
				owner.mu.Unlock()
				_ = status.Close()
				if err := waitLinuxV2AdmissionStatusRetry(ctx); err != nil {
					return platform.LinuxOwnerHelperV2Status{}, fmt.Errorf("lease renewal readback remained unresolved: %w", err)
				}
				continue
			}
			owner.mu.Unlock()
			_ = status.Close()
			return platform.LinuxOwnerHelperV2Status{}, errors.New("fresh helper Status did not reconcile the exact in-flight lease sequence")
		}
		if leaseAck && status.LeaseSequence < leaseSequence {
			owner.mu.Unlock()
			_ = status.Close()
			if err := waitLinuxV2AdmissionStatusRetry(ctx); err != nil {
				return platform.LinuxOwnerHelperV2Status{}, fmt.Errorf("helper Status remained behind the last acknowledged lease sequence: %w", err)
			}
			continue
		}
		if status.LeaseSequence != leaseSequence {
			owner.mu.Unlock()
			_ = status.Close()
			return platform.LinuxOwnerHelperV2Status{}, errors.New("helper Status lease sequence differs from the last acknowledged owner sequence")
		}
		owner.mu.Unlock()
		return status, nil
	}
}

func waitLinuxV2AdmissionStatusRetry(ctx context.Context) error {
	timer := time.NewTimer(25 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (owner *linuxV2ProcessOwner) release(ctx context.Context, native linuxgate.NativeCommand) error {
	owner.mu.Lock()
	if owner.invocation == nil || owner.leaf == nil || !owner.releaseReadyLocked() {
		owner.mu.Unlock()
		return errors.New("Linux v2 RELEASE requires durable commit, helper commit ACK, initial lease ACK, and an unused gate")
	}
	if err := owner.leaf.VerifyKillControl(); err != nil {
		owner.mu.Unlock()
		return fmt.Errorf("verify exact Linux v2 leaf before RELEASE: %w", err)
	}
	releaseAckedOnEntry := owner.releaseSucceeded
	helper := owner.helper.Control
	checkNativeAdmission := owner.invocation.Callbacks.CheckNativeAdmission
	var onCheckoutReady func(context.Context, authority.LinuxCloneCheckoutReceipt) error
	if owner.cloneGrant != nil {
		onCheckoutReady = owner.recordLinuxCloneCheckoutReady
	}
	owner.mu.Unlock()
	if err := owner.releaseAfterAdmission(ctx, native, helper, onCheckoutReady, checkNativeAdmission); err != nil {
		owner.mu.Lock()
		releaseAttempted := owner.releaseAttempted
		owner.mu.Unlock()
		if releaseAttempted {
			owner.captureWitnessDropStatus()
			return fmt.Errorf("one-use Linux v2 RELEASE result is unresolved: %w", err)
		}
		return err
	}
	owner.mu.Lock()
	owner.releaseSucceeded = true
	owner.mu.Unlock()
	if owner.invocation.Callbacks.DropAckAfter != nil {
		if err := owner.invocation.Callbacks.DropAckAfter(LinuxV2AckStageNativeRelease, releaseAckedOnEntry); err != nil {
			owner.captureWitnessDropStatus()
			return fmt.Errorf("Linux v2 native RELEASE ACK response was lost after helper acceptance: %w", err)
		}
	}
	return nil
}

func (owner *linuxV2ProcessOwner) releaseReadyLocked() bool {
	return owner != nil && owner.handoffCommitTried && owner.journalCommitted && owner.helperCommitAck && owner.leaseAck &&
		!owner.leaseRenewalInFlight && !owner.leaseRenewalUncertain && !owner.releaseAttempted &&
		!owner.stopRequested && !owner.ownerReleased && owner.helper != nil && owner.helper.Control != nil
}

func (owner *linuxV2ProcessOwner) releaseAfterAdmission(
	ctx context.Context,
	native linuxgate.NativeCommand,
	helper linuxV2NativeReleaser,
	onCheckoutReady func(context.Context, authority.LinuxCloneCheckoutReceipt) error,
	checkNativeAdmission func() error,
) error {
	if ctx == nil || helper == nil || checkNativeAdmission == nil {
		return errors.New("Linux v2 native release is missing its context, helper, or App admission check")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	owner.mu.Lock()
	if !owner.releaseReadyLocked() {
		owner.mu.Unlock()
		return errors.New("Linux v2 release authority is not ready before the App admission check")
	}
	owner.mu.Unlock()
	if err := checkNativeAdmission(); err != nil {
		return fmt.Errorf("recheck cross-RunKey native admission before Linux v2 RELEASE: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	owner.mu.Lock()
	if !owner.releaseReadyLocked() {
		owner.mu.Unlock()
		return errors.New("Linux v2 release authority changed during the App admission check")
	}
	owner.releaseAttempted = true
	owner.mu.Unlock()
	// The daemon sends only the command and three Runner pipes. The helper
	// supplies its own retained read-only owner pipe and the exact monotonic
	// cutoff from the acknowledged lease to PreparedGate.Release; execution must
	// never synthesize either guard value.
	return helper.Release(ctx, native, onCheckoutReady)
}

func (owner *linuxV2ProcessOwner) wait() (int, error) {
	owner.mu.Lock()
	if !owner.releaseAttempted || owner.helper == nil || owner.helper.Control == nil {
		owner.mu.Unlock()
		return -1, errors.New("Linux v2 gate did not receive a proven one-use RELEASE")
	}
	helper := owner.helper.Control
	owner.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result, err := helper.Wait(ctx)
	if err != nil {
		return -1, fmt.Errorf("wait for exact helper-reaped Linux v2 process: %w", err)
	}
	if result.Process.Validate() != nil || result.Proof.Validate() != nil ||
		!result.Process.Equal(authority.LinuxCgroupProcessIdentity{PID: owner.processPID(), Identity: owner.processIdentity()}) ||
		!result.Proof.ValidForOwnedDescendant(result.Process,
			authority.LinuxCgroupProcessIdentity{PID: owner.helper.PID, Identity: owner.helper.Identity},
			owner.anchorID.Process, nil) || result.Exited && result.Signal != 0 || !result.Exited && result.Signal == 0 {
		return -1, errors.New("Linux v2 helper wait result does not prove exact gate exit and reap")
	}
	owner.waitMu.Lock()
	waitCopy := result
	owner.waitResult = &waitCopy
	owner.waitMu.Unlock()
	if result.Signal != 0 {
		return -1, linuxV2ExitStatusError(result)
	}
	return result.ExitCode, linuxV2ExitStatusError(result)
}

func (owner *linuxV2ProcessOwner) processPID() int {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.gate == nil {
		return 0
	}
	return owner.gate.Process.PID
}

func (owner *linuxV2ProcessOwner) processIdentity() string {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.gate == nil {
		return ""
	}
	return owner.gate.Process.Identity
}

func linuxV2ExitStatusError(result platform.LinuxOwnerHelperV2Exit) error {
	if result.Exited && result.Signal != 0 || !result.Exited && result.Signal == 0 {
		return errors.New("Linux v2 helper returned an inconsistent exact wait status")
	}
	if !result.Exited {
		if result.CoreDumped {
			return fmt.Errorf("Linux v2 native process terminated by signal %d and dumped core", result.Signal)
		}
		return fmt.Errorf("Linux v2 native process terminated by signal %d", result.Signal)
	}
	if result.ExitCode < 0 || result.ExitCode > 255 {
		return errors.New("Linux v2 helper returned an invalid native exit code")
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("Linux v2 native process exited with status %d", result.ExitCode)
	}
	return nil
}

func (owner *linuxV2ProcessOwner) duplicatePeer() (*LinuxV2Peer, error) {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	// rootUserNamespaceVerified is set only for a successful parked-gate
	// Prepare result, whose helper compared A's nsfs observation with the
	// authenticated root launcher's nsfs identity. Do not turn a merely nonzero
	// procfs namespace inode into native peer authority.
	prepared := owner.prepared
	gate := owner.gate
	reservationGate := owner.reservation.Gate
	if !owner.rootUserNamespaceVerified || !owner.releaseSucceeded || !owner.helperCommitAck || !owner.leaseAck ||
		owner.stopRequested || owner.ownerReleased || !owner.gateBound || !owner.handoffBound ||
		prepared == nil || prepared.PIDFD == nil || gate == nil || reservationGate == nil ||
		prepared.Gate.Validate() != nil || !prepared.Gate.Equal(*gate) || !reservationGate.Equal(*gate) ||
		gate.Process.Validate() != nil || prepared.UserNamespace.Device == 0 || prepared.UserNamespace.Inode == 0 ||
		prepared.UserNamespace != owner.verifiedUserNamespace {
		return nil, errors.ErrUnsupported
	}
	pidfd, err := unix.FcntlInt(prepared.PIDFD.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate root-cross-checked Linux v2 gate pidfd: %w", err)
	}
	file := os.NewFile(uintptr(pidfd), "linux-v2-gate-pidfd")
	if file == nil {
		_ = unix.Close(pidfd)
		return nil, errors.New("duplicate Linux v2 gate pidfd could not be wrapped as an owned file")
	}
	return &LinuxV2Peer{
		PID: gate.Process.PID, Identity: gate.Process.Identity,
		UserNamespace: owner.verifiedUserNamespace, PIDFD: file,
	}, nil
}

func (owner *linuxV2ProcessOwner) witnessDropStatus(ctx context.Context) (LinuxV2WitnessDropStatus, error) {
	if ctx == nil {
		return LinuxV2WitnessDropStatus{}, errors.New("Linux v2 helper witness status context is nil")
	}
	owner.mu.Lock()
	if owner.observedWitnessDrop != nil {
		cached := *owner.observedWitnessDrop
		owner.mu.Unlock()
		return cached, nil
	}
	helper := owner.helper
	grant := owner.grant
	var expectedHelper *authority.LinuxCgroupProcessIdentity
	if owner.reservation.Helper != nil {
		copy := *owner.reservation.Helper
		expectedHelper = &copy
	}
	owner.mu.Unlock()
	if helper == nil || helper.Control == nil || grant.Validate() != nil || expectedHelper == nil ||
		!expectedHelper.Equal(authority.LinuxCgroupProcessIdentity{PID: helper.PID, Identity: helper.Identity}) {
		return LinuxV2WitnessDropStatus{}, errors.ErrUnsupported
	}
	status, err := helper.Control.Status(ctx)
	if err != nil {
		return LinuxV2WitnessDropStatus{}, fmt.Errorf("read exact helper ACK-loss witness status: %w", err)
	}
	defer status.Close()
	if status.RunKey.RunID != grant.RunKey.RunID || status.RunKey.Generation != grant.RunKey.Generation ||
		status.Fence != grant.Fence || !status.Helper.Equal(*expectedHelper) {
		return LinuxV2WitnessDropStatus{}, errors.New("Linux owner helper witness status changed its exact RunKey, fence, or helper")
	}
	validOperation := status.WitnessDropOperation == "stop" || status.WitnessDropOperation == "ack-stop-receipt" ||
		status.WitnessDropOperation == "launcher-ready"
	if status.WitnessDropObserved && !validOperation || !status.WitnessDropObserved && status.WitnessDropOperation != "" {
		return LinuxV2WitnessDropStatus{}, errors.New("Linux owner helper returned an invalid ACK-loss witness operation")
	}
	result := LinuxV2WitnessDropStatus{
		RunKey: state.RunKey{RunID: status.RunKey.RunID, Generation: status.RunKey.Generation},
		Fence:  status.Fence, Helper: status.Helper,
		Observed: status.WitnessDropObserved, Operation: status.WitnessDropOperation,
	}
	if result.Observed {
		owner.mu.Lock()
		if owner.observedWitnessDrop == nil {
			copy := result
			owner.observedWitnessDrop = &copy
		} else if owner.observedWitnessDrop.RunKey != result.RunKey || owner.observedWitnessDrop.Fence != result.Fence ||
			!owner.observedWitnessDrop.Helper.Equal(result.Helper) ||
			owner.observedWitnessDrop.Operation != result.Operation {
			owner.mu.Unlock()
			return LinuxV2WitnessDropStatus{}, errors.New("Linux helper witness status changed its exact run operation")
		}
		owner.mu.Unlock()
	}
	return result, nil
}

func (owner *linuxV2ProcessOwner) liveOwnerStatus(ctx context.Context) (LinuxV2LiveOwnerStatus, error) {
	if owner == nil || ctx == nil {
		return LinuxV2LiveOwnerStatus{}, errors.New("Linux v2 live-owner status context is incomplete")
	}
	statusContext, cancel := context.WithTimeout(ctx, linuxV2AdmissionStatusTimeout)
	defer cancel()

	if err := lockLinuxV2OwnerStatusContext(statusContext, owner); err != nil {
		return LinuxV2LiveOwnerStatus{}, fmt.Errorf("lock exact Linux v2 owner status: %w", err)
	}
	helper := owner.helper
	if helper == nil || helper.Control == nil || helper.PIDFD == nil || owner.grant.Validate() != nil ||
		owner.reservation.Helper == nil {
		owner.mu.Unlock()
		return LinuxV2LiveOwnerStatus{}, errors.ErrUnsupported
	}
	helperIdentity := authority.LinuxCgroupProcessIdentity{PID: helper.PID, Identity: helper.Identity}
	if helperIdentity.Validate() != nil || !owner.reservation.Helper.Equal(helperIdentity) {
		owner.mu.Unlock()
		return LinuxV2LiveOwnerStatus{}, errors.New("Linux v2 live-owner helper differs from the exact reservation")
	}
	helperFD, err := unix.FcntlInt(helper.PIDFD.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		owner.mu.Unlock()
		return LinuxV2LiveOwnerStatus{}, fmt.Errorf("duplicate exact Linux owner helper pidfd: %w", err)
	}
	helperPIDFD := os.NewFile(uintptr(helperFD), "linux-v2-helper-live-owner-pidfd")
	if helperPIDFD == nil {
		_ = unix.Close(helperFD)
		owner.mu.Unlock()
		return LinuxV2LiveOwnerStatus{}, errors.New("wrap duplicated Linux owner helper pidfd")
	}
	helperControl := helper.Control
	grant := owner.grant
	expectedGate := cloneLinuxV2Gate(owner.gate)
	reservationGate := cloneLinuxV2Gate(owner.reservation.Gate)
	expectedUserNamespace := owner.verifiedUserNamespace
	rootUserNamespaceVerified := owner.rootUserNamespaceVerified
	owner.mu.Unlock()
	defer helperPIDFD.Close()
	var status platform.LinuxOwnerHelperV2Status
	statusOpen := false
	defer func() {
		if statusOpen {
			_ = status.Close()
		}
	}()
	for {
		var err error
		status, err = owner.readLiveOwnerHelperStatus(statusContext, helperControl, helperPIDFD, grant, helperIdentity)
		if err != nil {
			return LinuxV2LiveOwnerStatus{}, err
		}
		statusOpen = true
		if expectedGate == nil || reservationGate == nil || status.Gate == nil || status.Gate.Validate() != nil ||
			!status.Gate.Equal(*expectedGate) || !status.Gate.Equal(*reservationGate) || !rootUserNamespaceVerified ||
			status.UserNamespace == nil || *status.UserNamespace != expectedUserNamespace {
			return LinuxV2LiveOwnerStatus{}, errors.New("Linux owner helper Status differs from the exact gate or authenticated user namespace")
		}

		if err := lockLinuxV2OwnerStatusContext(statusContext, owner); err != nil {
			return LinuxV2LiveOwnerStatus{}, fmt.Errorf("recheck exact Linux v2 owner status: %w", err)
		}
		currentHelper := owner.helper
		if currentHelper == nil || currentHelper.Control != helperControl || currentHelper.PID != helperIdentity.PID ||
			currentHelper.Identity != helperIdentity.Identity {
			owner.mu.Unlock()
			return LinuxV2LiveOwnerStatus{}, errors.New("Linux owner helper changed while reading live-owner Status")
		}
		if owner.leaseRenewalInFlight || owner.leaseRenewalUncertain ||
			owner.leaseAck && status.LeaseSequence < owner.leaseSequence {
			done := owner.leaseRenewalDone
			inFlight := owner.leaseRenewalInFlight
			owner.mu.Unlock()
			_ = status.Close()
			statusOpen = false
			if inFlight {
				if done == nil {
					return LinuxV2LiveOwnerStatus{}, errors.New("in-flight lease renewal has no completion signal")
				}
				select {
				case <-done:
				case <-statusContext.Done():
					return LinuxV2LiveOwnerStatus{}, statusContext.Err()
				}
			} else if err := waitLinuxV2AdmissionStatusRetry(statusContext); err != nil {
				return LinuxV2LiveOwnerStatus{}, fmt.Errorf("lease Status did not settle at the last acknowledged sequence: %w", err)
			}
			continue
		}
		leaseAck := owner.leaseAck
		leaseSequence := owner.leaseSequence
		if status.LeaseSequence != leaseSequence {
			owner.mu.Unlock()
			return LinuxV2LiveOwnerStatus{}, errors.New("helper Status lease sequence differs from the last acknowledged owner sequence")
		}
		stopRequested := owner.stopRequested
		localReleaseAttempted := owner.releaseAttempted
		localReleaseSucceeded := owner.releaseSucceeded
		ownerReleased := owner.ownerReleased
		owner.mu.Unlock()

		targetExited := true
		if status.PIDFD != nil {
			targetExited, err = linuxV2PIDFDExited(status.PIDFD)
			if err != nil {
				return LinuxV2LiveOwnerStatus{}, fmt.Errorf("probe exact Linux owner target pidfd: %w", err)
			}
		}
		helperExitedAfterStatus, err := linuxV2PIDFDExited(helperPIDFD)
		if err != nil {
			return LinuxV2LiveOwnerStatus{}, fmt.Errorf("recheck exact Linux owner helper pidfd after Status: %w", err)
		}
		releaseUncertain := status.ReleaseInFlight || status.ReleaseAttempted && !status.Released ||
			localReleaseAttempted && !status.ReleaseAttempted || localReleaseSucceeded && !status.Released
		terminal := status.State == "stopped" || status.State == "recovery_only" || status.Exit != nil ||
			status.StopEvidence != nil || status.ErrorCode != "" || ownerReleased
		return LinuxV2LiveOwnerStatus{
			RunKey: state.RunKey{RunID: status.RunKey.RunID, Generation: status.RunKey.Generation},
			Fence:  status.Fence, Helper: status.Helper, Target: status.Gate.Process,
			HelperPIDFDLive: !helperExitedAfterStatus, TargetPIDFDLive: status.PIDFD != nil && !targetExited,
			LeaseSequence: leaseSequence,
			LeaseLive:     leaseAck && leaseSequence > 0 && status.LeaseLive && status.LeaseSequence == leaseSequence,
			OwnerLost:     status.OwnerLost || status.State == "recovery_only", CommitAcknowledged: status.CommitAcknowledged,
			StopRequested:    stopRequested || status.StopRequested,
			StopAttempted:    status.StopAttempted,
			ReleaseAttempted: status.ReleaseAttempted,
			ReleaseSucceeded: status.Released,
			ReleaseInFlight:  status.ReleaseInFlight, ReleaseUncertain: releaseUncertain, Terminal: terminal,
		}, nil
	}
}

func lockLinuxV2OwnerStatusContext(ctx context.Context, owner *linuxV2ProcessOwner) error {
	if ctx == nil || owner == nil {
		return errors.New("Linux v2 owner status lock is incomplete")
	}
	for !owner.mu.TryLock() {
		if err := ctx.Err(); err != nil {
			return err
		}
		time.Sleep(time.Millisecond)
	}
	if err := ctx.Err(); err != nil {
		owner.mu.Unlock()
		return err
	}
	return nil
}

func (owner *linuxV2ProcessOwner) captureWitnessDropStatus() {
	ctx, cancel := context.WithTimeout(context.Background(), linuxV2WitnessStatusTimeout)
	defer cancel()
	_, _ = owner.witnessDropStatus(ctx)
}
