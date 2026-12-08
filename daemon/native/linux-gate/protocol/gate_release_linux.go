//go:build linux && amd64

package protocol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

// One guarded RELEASE: unknown send/ACK results are terminal and never resent,
// and the checkout-ready callback runs without gate.mu held.
func (gate *PreparedGate) Release(ctx context.Context, leafFD int, command NativeCommand, guard ReleaseGuard,
	onCheckoutReady func(context.Context, authority.LinuxCloneCheckoutReceipt) error) error {
	if gate == nil || ctx == nil {
		return errors.New("Linux owner release requires a prepared gate and context")
	}
	gate.mu.Lock()
	if gate.state != gatePrepared {
		gate.mu.Unlock()
		return ErrReleaseUsed
	}
	if err := command.Validate(); err != nil {
		gate.mu.Unlock()
		return err
	}
	if err := validateReleaseOwnerPipe(guard.OwnerPipe, command); err != nil {
		gate.mu.Unlock()
		return err
	}
	if command.Clone != nil && command.Reuse != nil {
		gate.mu.Unlock()
		return errors.New("Linux native command cannot carry both clone and reuse authority")
	}
	if (command.Clone != nil) != (onCheckoutReady != nil) {
		gate.mu.Unlock()
		return errors.New("Linux clone RELEASE requires exactly one checkout-ready callback")
	}
	var bootstrapImage *pinnedNativeImage
	if command.Clone != nil {
		image, bootstrapErr := verifyInstalledCloneBootstrap(gate.config)
		if bootstrapErr != nil {
			gate.mu.Unlock()
			return NewReleaseSubStepError(ReleaseSubStepCloneBootstrap, ReleaseArmBootstrapInstalled, 0,
				fmt.Errorf("verify fixed root-owned B clone bootstrap: %w", bootstrapErr))
		}
		bootstrapImage = image
	}
	if err := ctx.Err(); err != nil {
		_ = bootstrapImage.close()
		gate.mu.Unlock()
		return err
	}
	nativeImage, err := pinNativeImage(command.Path, gate.config)
	if err != nil {
		_ = bootstrapImage.close()
		gate.mu.Unlock()
		return NewReleaseSubStepError(ReleaseSubStepNativeImage, ReleaseArmNativeImagePin, 0,
			fmt.Errorf("pin A-approved native executable before RELEASE: %w", err))
	}
	imagePinsTransferred := false
	defer func() {
		if !imagePinsTransferred {
			_ = nativeImage.close()
			_ = bootstrapImage.close()
		}
	}()
	if err := gate.verifyIdentity(leafFD, true); err != nil {
		abortErr := gate.abortLocked()
		gate.mu.Unlock()
		return errors.Join(NewReleaseSubStepError(ReleaseSubStepGateAuthorize, ReleaseArmGateIdentity, 0,
			fmt.Errorf("%w: verify A gate before RELEASE: %v", ErrOutcomeUnknown, err)), abortErr)
	}
	deadlineNS, err := monotonicDeadlineNS(guard.LeaseDeadline)
	if err != nil {
		gate.mu.Unlock()
		return err
	}
	ownerPipeFD, err := unix.FcntlInt(guard.OwnerPipe.Fd(), unix.F_DUPFD_CLOEXEC, 10)
	if err != nil {
		gate.mu.Unlock()
		return fmt.Errorf("duplicate helper owner pipe for RELEASE: %w", err)
	}
	ownerPipe := os.NewFile(uintptr(ownerPipeFD), "linux-owner-release-guard")
	if ownerPipe == nil {
		_ = unix.Close(ownerPipeFD)
		gate.mu.Unlock()
		return errors.New("wrap duplicated helper owner pipe for RELEASE")
	}
	packet, err := encodeGuardedRelease(gate.token, command, deadlineNS)
	if err != nil {
		_ = ownerPipe.Close()
		gate.mu.Unlock()
		return err
	}
	if gate.release == nil || gate.execAck == nil {
		clear(packet)
		_ = ownerPipe.Close()
		gate.state = gateUnresolved
		abortErr := gate.abortLocked()
		gate.mu.Unlock()
		return errors.Join(fmt.Errorf("%w: release or exec-status channel is unavailable", ErrOutcomeUnknown), abortErr)
	}
	gate.nativeImage = nativeImage
	gate.bootstrapImage = bootstrapImage
	imagePinsTransferred = true
	gate.state = gateReleaseAttempted
	fd := int(gate.release.Fd())
	gate.releaseWaiting = true
	rights := []int{int(command.Stdin.Fd()), int(command.Stdout.Fd()), int(command.Stderr.Fd()), int(ownerPipe.Fd())}
	writeErr := sendPacketWithRights(fd, packet, rights)
	clear(packet)
	ownerCloseErr := ownerPipe.Close()
	clear(gate.token[:])
	closeErr := gate.closeReleaseLocked()
	if writeErr != nil || closeErr != nil || ownerCloseErr != nil {
		gate.releaseWaiting = false
		if gate.state == gateReleaseAttempted {
			gate.state = gateUnresolved
		}
		abortErr := gate.abortLocked()
		gate.mu.Unlock()
		return errors.Join(fmt.Errorf("%w: one-use RELEASE v2 send/close result is uncertain: %v",
			ErrOutcomeUnknown, errors.Join(writeErr, closeErr, ownerCloseErr)), abortErr)
	}
	gate.mu.Unlock()
	defer func() {
		gate.mu.Lock()
		gate.releaseWaiting = false
		gate.mu.Unlock()
	}()

	var status execStatus
	var waitErr error
	if command.Clone != nil {
		status, waitErr = gate.awaitCloneRelease(ctx, leafFD, command, guard, onCheckoutReady)
	} else {
		ackDeadline := time.Now().Add(execAckTimeout)
		if guard.LeaseDeadline.Before(ackDeadline) {
			ackDeadline = guard.LeaseDeadline
		}
		if err := waitForStatus(ctx, int(gate.execAck.Fd()), ackDeadline); err != nil {
			waitErr = fmt.Errorf("wait for close-on-exec result: %w", err)
		} else {
			status, waitErr = receiveExecStatus(ctx, int(gate.execAck.Fd()), ackDeadline)
		}
	}
	if waitErr != nil {
		abortErr := gate.Abort()
		return errors.Join(NewReleaseSubStepError(ReleaseSubStepNativeExec, ReleaseArmNativeAwaitResult, 0,
			fmt.Errorf("%w: await guarded native exec result: %w", ErrOutcomeUnknown, waitErr)), abortErr)
	}
	gate.mu.Lock()
	gate.releaseWaiting = false
	if gate.state != gateReleaseAttempted {
		gate.mu.Unlock()
		return fmt.Errorf("%w: RELEASE was aborted before its exec acknowledgement settled", ErrOutcomeUnknown)
	}
	if status.errno != 0 {
		gate.state = gateUnresolved
		gate.mu.Unlock()
		abortErr := gate.Abort()
		return errors.Join(NewReleaseSubStepError(ReleaseSubStepNativeExec, ReleaseArmNativeErrno, int(status.errno),
			fmt.Errorf("native exec failed after RELEASE: errno=%d", status.errno)), abortErr)
	}
	if !status.execAttempted {
		gate.state = gateUnresolved
		gate.mu.Unlock()
		abortErr := gate.Abort()
		return errors.Join(NewReleaseSubStepError(ReleaseSubStepNativeExec, ReleaseArmNativeNoAttempt, 0,
			fmt.Errorf("%w: gate closed exec-status FD without an exec attempt", ErrOutcomeUnknown)), abortErr)
	}
	if err := gate.verifyNativeImage(status.device, status.inode, gate.nativeImage); err != nil {
		gate.state = gateUnresolved
		gate.mu.Unlock()
		abortErr := gate.Abort()
		return errors.Join(NewReleaseSubStepError(ReleaseSubStepNativeExec, NativeExecVerifyArm(err), 0,
			fmt.Errorf("%w: verify same-PID native exec: %v", ErrOutcomeUnknown, err)), abortErr)
	}
	gate.state = gateReleased
	gate.released = true
	gate.mu.Unlock()
	return nil
}

func (gate *PreparedGate) awaitCloneRelease(ctx context.Context, leafFD int, command NativeCommand,
	guard ReleaseGuard, onCheckoutReady func(context.Context, authority.LinuxCloneCheckoutReceipt) error) (execStatus, error) {
	if command.Clone == nil || onCheckoutReady == nil {
		return execStatus{}, errors.New("clone RELEASE lacks its grant or durable checkout callback")
	}
	if gate.bootstrapImage == nil {
		return execStatus{}, errors.New("clone RELEASE lacks A's pinned fixed bootstrap image")
	}
	deadline := time.Now().Add(cloneBootstrapTimeout)
	if guard.LeaseDeadline.Before(deadline) {
		deadline = guard.LeaseDeadline
	}
	device, inode, err := readCloneBootstrapExecAttempt(ctx, int(gate.execAck.Fd()), deadline)
	if err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneBootstrap, ReleaseArmBootstrapAttempt, 0,
			fmt.Errorf("receive same-PID B bootstrap attempt: %w", err))
	}
	if err := verifyExecAttemptImageIdentity(device, inode, gate.bootstrapImage.identity); err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneBootstrap, ReleaseArmBootstrapImage, 0,
			fmt.Errorf("B bootstrap attempt differs from the fixed root-owned image: %w", err))
	}
	receipt, err := readCloneCheckoutReady(ctx, int(gate.execAck.Fd()), deadline)
	if err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneCheckout, ReleaseArmCheckoutReceipt, 0,
			fmt.Errorf("receive B checkout-ready receipt: %w", err))
	}
	if err := validateCloneCheckoutReceipt(*command.Clone, receipt); err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneCheckout, ReleaseArmCheckoutReceiptMismatch, 0, err)
	}
	if err := gate.verifyNativeImage(device, inode, gate.bootstrapImage); err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneBootstrap, ReleaseArmBootstrapProcess, 0,
			fmt.Errorf("verify exact B bootstrap process: %w", err))
	}
	if err := gate.verifyBLeafMembership(leafFD); err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneBootstrap, ReleaseArmLeafMembership, 0, err)
	}
	if err := validateReleaseGuardLive(guard); err != nil {
		return execStatus{}, err
	}
	if err := ctx.Err(); err != nil {
		return execStatus{}, err
	}
	// The callback must perform the exact grant and target dev/inode CAS before
	// returning; B's receipt stays a progress claim without A's stop authority.
	if err := onCheckoutReady(ctx, receipt); err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneCheckout, ReleaseArmCheckoutCallback, 0,
			fmt.Errorf("durably record clone checkout-ready receipt: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return execStatus{}, err
	}
	if err := validateReleaseGuardLive(guard); err != nil {
		return execStatus{}, err
	}
	ack, err := EncodeCloneCheckoutReadyAck(receipt)
	if err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneCheckout, ReleaseArmCheckoutAckEncode, 0, err)
	}
	gate.mu.Lock()
	if gate.state != gateReleaseAttempted {
		gate.mu.Unlock()
		clear(ack)
		return execStatus{}, errors.New("clone RELEASE was aborted before checkout ACK")
	}
	if err := ctx.Err(); err != nil {
		gate.mu.Unlock()
		clear(ack)
		return execStatus{}, err
	}
	if err := validateReleaseGuardLive(guard); err != nil {
		gate.mu.Unlock()
		clear(ack)
		return execStatus{}, err
	}
	sendErr := sendCloneStatusPacket(int(gate.execAck.Fd()), ack)
	clear(ack)
	gate.mu.Unlock()
	if sendErr != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepCloneCheckout, ReleaseArmCheckoutAckSend, 0,
			fmt.Errorf("send durable checkout-ready ACK to bootstrap: %w", sendErr))
	}
	status, err := readCloneNativeExecResult(ctx, int(gate.execAck.Fd()), deadline)
	if err != nil {
		return execStatus{}, NewReleaseSubStepError(ReleaseSubStepNativeExec, ReleaseArmNativeCloneProof, 0,
			fmt.Errorf("receive same-PID native exec proof: %w", err))
	}
	return status, nil
}

func validateCloneCheckoutReceipt(grant authority.LinuxCloneGrant, receipt authority.LinuxCloneCheckoutReceipt) error {
	if err := receipt.Validate(); err != nil {
		return fmt.Errorf("invalid B checkout-ready receipt: %w", err)
	}
	intent, seed := grant.Intent, grant.Seed
	if receipt.Version != intent.Version || receipt.RunID != intent.RunID || receipt.Generation != intent.Generation ||
		receipt.BindingKey != intent.BindingKey || receipt.ResourceID != intent.ResourceID || receipt.Target != intent.Target ||
		receipt.Nonce != intent.Nonce || receipt.SeedDigest != seed.Digest || receipt.BaseCommit != intent.BaseCommit {
		return errors.New("B checkout-ready receipt differs from the exact RunJournal clone grant")
	}
	return nil
}

func validateReleaseGuardLive(guard ReleaseGuard) error {
	if guard.OwnerPipe == nil || guard.LeaseDeadline.IsZero() || time.Until(guard.LeaseDeadline) <= 0 {
		return errors.New("RELEASE owner or acknowledged lease guard is no longer live")
	}
	fd := int(guard.OwnerPipe.Fd())
	if fd < 0 {
		return errors.New("RELEASE owner pipe closed before native execution")
	}
	pollFDs := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN | unix.POLLHUP | unix.POLLERR}}
	for {
		count, err := unix.Poll(pollFDs, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("poll live RELEASE owner pipe: %w", err)
		}
		if count != 0 || pollFDs[0].Revents != 0 {
			return errors.New("RELEASE owner pipe signaled before native execution")
		}
		return nil
	}
}

func (gate *PreparedGate) verifyBLeafMembership(leafFD int) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.state != gateReleaseAttempted {
		return errors.New("clone RELEASE was aborted before checkout ACK")
	}
	if err := gate.verifyIdentity(leafFD, false); err != nil {
		return fmt.Errorf("verify exact gate leaf identity after checkout: %w", err)
	}
	return nil
}

func (gate *PreparedGate) verifyNativeImage(device, inode uint64, expected *pinnedNativeImage) error {
	if expected == nil {
		return errors.New("A-pinned approved native image is unavailable")
	}
	if err := verifyExecAttemptImageIdentity(device, inode, expected.identity); err != nil {
		return err
	}
	if gate.pidfd == nil {
		return NativeExecProcessSide(errors.New("native process pidfd is unavailable"))
	}
	if err := unix.PidfdSendSignal(int(gate.pidfd.Fd()), 0, nil, 0); err != nil {
		return NativeExecProcessSide(fmt.Errorf("native process exited before exec readback: %w", err))
	}
	if err := expected.verifyCurrent(gate.config); err != nil {
		return err
	}
	startTime, err := readProcessStartTime(gate.identity.PID)
	if err != nil || startTime != gate.identity.StartTime {
		return NativeExecProcessSide(fmt.Errorf("native PID/start identity changed: start=%d err=%v", startTime, err))
	}
	status, err := readProcessStatus(gate.identity.PID)
	if err != nil {
		return NativeExecProcessSide(err)
	}
	if status.uids != [4]uint32{gate.config.BUID, gate.config.BUID, gate.config.BUID, gate.config.BUID} ||
		status.gids != [4]uint32{gate.config.BGID, gate.config.BGID, gate.config.BGID, gate.config.BGID} || len(status.groups) != 0 ||
		status.noNewPrivs != 1 || status.capEff != 0 || status.capPrm != 0 || status.capInh != 0 || status.capBnd != 0 || status.capAmb != 0 {
		return NativeExecProcessSide(fmt.Errorf("native exec credentials or privilege state differ: uid=%v gid=%v groups=%v nnp=%d caps=%x/%x/%x/%x/%x",
			status.uids, status.gids, status.groups, status.noNewPrivs, status.capEff, status.capPrm, status.capInh, status.capBnd, status.capAmb))
	}
	actual, err := os.Stat(fmt.Sprintf("/proc/%d/exe", gate.identity.PID))
	if err != nil {
		return fmt.Errorf("stat exact native image: %w", err)
	}
	actualStat, actualOK := actual.Sys().(*syscall.Stat_t)
	if !actualOK || uint64(actualStat.Dev) != expected.identity.Device || actualStat.Ino != expected.identity.Inode {
		return errors.New("same-PID /proc executable readback differs from A-pinned approved image")
	}
	namespace, err := readUserNamespace(gate.identity.PID)
	if err != nil || namespace.device != gate.identity.UserNSDevice || namespace.inode != gate.identity.UserNSInode {
		return NativeExecProcessSide(fmt.Errorf("native user namespace changed across exec: dev=%d ino=%d err=%v",
			namespace.device, namespace.inode, err))
	}
	bootID, err := readBootID()
	if err != nil || bootID != gate.identity.BootID {
		return NativeExecProcessSide(fmt.Errorf("native boot identity changed across exec: got=%q err=%v", bootID, err))
	}
	return nil
}
