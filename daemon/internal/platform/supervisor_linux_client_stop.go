//go:build linux

package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

func (supervisor *linuxSupervisor) Terminate(force bool) error {
	_ = force
	return supervisor.stop(linuxSupervisorOpStop)
}

func (supervisor *linuxSupervisor) Close() error {
	if supervisor == nil {
		return nil
	}
	supervisor.mu.Lock()
	if supervisor.closeErr != nil {
		err := supervisor.closeErr
		supervisor.mu.Unlock()
		return err
	}
	if supervisor.receipt != nil {
		supervisor.mu.Unlock()
		return nil
	}
	supervisor.mu.Unlock()
	return supervisor.stop(linuxSupervisorOpClose)
}

func (supervisor *linuxSupervisor) notifyContainmentUnproven() {
	supervisor.mu.Lock()
	callback := supervisor.containmentUnprovenCallback
	supervisor.mu.Unlock()
	if callback != nil {
		_ = callback()
	}
}

func (supervisor *linuxSupervisor) recordStopReceipt(receipt authority.StopReceipt, clearFinalProofPending bool) {
	supervisor.mu.Lock()
	supervisor.receipt = &receipt
	supervisor.authority.StopReceipt = &receipt
	supervisor.handoff.StopReceipt = &receipt
	supervisor.pidfd = -1
	if clearFinalProofPending {
		supervisor.finalProofPending = false
	}
	supervisor.mu.Unlock()
}

func (supervisor *linuxSupervisor) stop(operation string) error {
	if supervisor == nil {
		return ErrLinuxSupervisorHelperExited
	}
	supervisor.stopMu.Lock()
	defer supervisor.stopMu.Unlock()
	supervisor.mu.Lock()
	if supervisor.receipt != nil {
		supervisor.mu.Unlock()
		return nil
	}
	responseLossPending := supervisor.responseLossPending
	helperDead := channelClosedV2(supervisor.helperDone)
	supervisor.mu.Unlock()
	if helperDead {
		return supervisor.stopWithMirror()
	}
	if responseLossPending {
		return supervisor.recoverResponseLossStop()
	}
	response, err := supervisor.request(operation, 0, 0)
	if err != nil {
		if errors.Is(err, ErrLinuxSupervisorResponseLost) || errors.Is(err, errLinuxSupervisorControlWriteLost) {
			return supervisor.recoverResponseLossStop()
		}
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: %w", ErrLinuxSupervisorStopUnproven, err)
	}
	if response.Status != "stopped" || response.ActiveProcesses != 0 {
		return fmt.Errorf("%w: helper returned %q with %d active processes", ErrLinuxSupervisorStopUnproven, response.Status, response.ActiveProcesses)
	}
	if err := supervisor.verifyMirrorObservation(); err != nil {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: daemon mirror proof: %v", ErrLinuxSupervisorStopUnproven, err)
	}
	if err := supervisor.freezeMirrorObservation(); err != nil {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: freeze daemon mirror observation: %w", ErrLinuxSupervisorStopUnproven, err)
	}
	supervisor.recordStopReceipt(supervisor.receiptFromResponse(response), false)
	return nil
}

// The normal response pipe may have been closed after the helper applied the request, so later
// Terminate/Close retries must retain this typed recovery boundary instead of degrading to helper-exited.
func (supervisor *linuxSupervisor) recoverResponseLossStop() error {
	if supervisor == nil {
		return ErrLinuxSupervisorHelperExited
	}
	value := supervisor.ContainmentAuthority()
	if value == nil {
		return fmt.Errorf("%w: Linux supervisor authority is unavailable", ErrLinuxSupervisorStopUnproven)
	}
	// Keep response-loss sticky even after recovery succeeds: the normal response pipe is permanently
	// untrustworthy and must never be used by a later lifecycle operation.
	supervisor.requestMu.Lock()
	supervisor.closeControlAfterResponseLossRequestLocked()
	supervisor.requestMu.Unlock()
	deadline := time.Now().Add(containmentCloseDeadline)
	freezeUnproven := func(err error) error {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("response-loss mirror freeze: %w", err)
	}
	var lastErr error
	for {
		if channelClosedV2(supervisor.helperDone) {
			return supervisor.stopWithMirror()
		}
		receipt, sequence, source, err := stopPersistedLinuxSupervisor(*value)
		// The helper may die while the recovery endpoint is contacted. A receipt reconstructed from
		// endpoint absence is not a healthy-helper stop response; re-enter mirror takeover for exact proof.
		if source == linuxSupervisorStopReceiptFromAbsenceProof || channelClosedV2(supervisor.helperDone) {
			return supervisor.stopWithMirror()
		}
		retry := false
		if err == nil {
			if !receipt.ValidFor(*value) {
				lastErr = errors.New("response-loss recovery returned invalid stop receipt")
			} else if mirrorErr := supervisor.verifyMirrorObservation(); mirrorErr != nil {
				supervisor.notifyContainmentUnproven()
				lastErr = fmt.Errorf("response-loss mirror proof: %w", mirrorErr)
			} else if mirrorErr := supervisor.sealMirrorObservation(); mirrorErr != nil {
				lastErr = freezeUnproven(mirrorErr)
			} else if mirrorErr := supervisor.recordRecoveryScanSeal(sequence); mirrorErr != nil {
				lastErr = freezeUnproven(mirrorErr)
			} else if mirrorErr := supervisor.assertDurableScanStateSealed(); mirrorErr != nil {
				lastErr = freezeUnproven(mirrorErr)
			} else {
				supervisor.recordStopReceipt(receipt, false)
				return nil
			}
		} else {
			lastErr = err
			retry = linuxSupervisorRecoveryRetryable(err)
		}
		if !retry {
			break
		}
		if !sleepUntilContainmentProbe(deadline) {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("response-loss recovery deadline expired")
	}
	return errors.Join(ErrLinuxSupervisorStopUnproven, ErrLinuxSupervisorResponseLost, lastErr)
}

func (supervisor *linuxSupervisor) stopWithMirror() error {
	supervisor.mu.Lock()
	mirror := supervisor.mirror
	pid := supervisor.authority.TargetPID
	identity := supervisor.authority.TargetIdentity
	supervisor.mu.Unlock()
	deadline := containmentDeadline(context.Background())
	if err := supervisor.waitForExactHelperDeath(deadline); err != nil {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: helper death fence: %w", ErrLinuxSupervisorStopUnproven, err)
	}
	if mirror == nil {
		return ErrLinuxSupervisorStopUnproven
	}
	if err := mirror.Terminate(true); err != nil && !errors.Is(err, unix.ESRCH) {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: mirror signal: %w", ErrLinuxSupervisorStopUnproven, err)
	}
	mirror.mutex.Lock()
	mirror.skipNextCloseSignal = true
	mirror.mutex.Unlock()
	if mirror.anchorCaptured && mirror.anchor.pgrp > 0 {
		if err := reapLinuxProcessGroupChildren(mirror.anchor, deadline); err != nil {
			supervisor.notifyContainmentUnproven()
			return fmt.Errorf("%w: mirror reap: %w", ErrLinuxSupervisorStopUnproven, err)
		}
	}
	if err := mirror.closeUntil(deadline); err != nil {
		mirror.mutex.Lock()
		mirrorFD := mirror.fd
		mirror.mutex.Unlock()
		supervisor.mu.Lock()
		supervisor.pidfd = mirrorFD
		supervisor.mu.Unlock()
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: mirror stop and descendant proof: %v", ErrLinuxSupervisorStopUnproven, err)
	}
	supervisor.restoreMirrorScanBarrier()
	supervisor.mu.Lock()
	supervisor.pidfd = -1
	supervisor.finalProofPending = true
	supervisor.mu.Unlock()
	if err := proveLinuxSupervisorGroupAbsentWithRetry(context.Background(), pid, identity, deadline); err != nil {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: mirror proof: %v", ErrLinuxSupervisorStopUnproven, err)
	}
	if err := supervisor.waitForScanEvents(deadline); err != nil {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: helper scan observations did not drain: %w", ErrLinuxSupervisorStopUnproven, err)
	}
	if err := supervisor.closeScanTransport(deadline); err != nil {
		return fmt.Errorf("%w: close drained helper scan channel: %w", ErrLinuxSupervisorStopUnproven, err)
	}
	if err := supervisor.assertDurableScanStateSealed(); err != nil {
		supervisor.notifyContainmentUnproven()
		return fmt.Errorf("%w: mirror takeover scan seals: %w", ErrLinuxSupervisorStopUnproven, err)
	}
	supervisor.recordStopReceipt(supervisor.receiptFromResponse(linuxSupervisorResponse{Status: "stopped", ActiveProcesses: 0}), true)
	return nil
}

// A closed wait channel or a failed control write alone is not enough to authorize mirror takeover.
func (supervisor *linuxSupervisor) waitForExactHelperDeath(deadline time.Time) error {
	if supervisor == nil || supervisor.helperDone == nil {
		return errors.New("Linux supervisor helper wait is unavailable")
	}
	if supervisor.authority.SupervisorPID <= 0 || supervisor.authority.SupervisorIdentity == "" {
		return errors.New("Linux supervisor helper identity is unavailable")
	}
	if !channelClosedV2(supervisor.helperDone) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("wait for exact Linux supervisor helper exit: %w", context.DeadlineExceeded)
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-supervisor.helperDone:
		case <-timer.C:
			return fmt.Errorf("wait for exact Linux supervisor helper exit: %w", context.DeadlineExceeded)
		}
	}
	actualIdentity, err := linuxSupervisorProcessIdentity(supervisor.authority.SupervisorPID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read exact Linux supervisor helper identity after wait: %w", err)
	}
	if actualIdentity != supervisor.authority.SupervisorIdentity {
		return fmt.Errorf("Linux supervisor helper identity mismatch after wait: got %q, want %q", actualIdentity, supervisor.authority.SupervisorIdentity)
	}
	return fmt.Errorf("exact Linux supervisor helper %d remains alive after wait", supervisor.authority.SupervisorPID)
}

func (supervisor *linuxSupervisor) receiptFromResponse(response linuxSupervisorResponse) authority.StopReceipt {
	return authority.StopReceipt{Version: authority.SupervisorVersion, Status: "stopped", OwnerKind: supervisor.authority.OwnerKind, OwnerContext: supervisor.authority.OwnerContext, TargetPID: supervisor.authority.TargetPID, TargetIdentity: supervisor.authority.TargetIdentity, PipeToken: supervisor.authority.PipeToken, JobID: supervisor.authority.JobID, SupervisorPID: supervisor.authority.SupervisorPID, SupervisorIdentity: supervisor.authority.SupervisorIdentity, ActiveProcesses: response.ActiveProcesses}
}

func (supervisor *linuxSupervisor) ReleaseContainment() error {
	if supervisor == nil {
		return nil
	}
	supervisor.mu.Lock()
	if supervisor.released {
		supervisor.mu.Unlock()
		return nil
	}
	if supervisor.receipt == nil {
		supervisor.mu.Unlock()
		return ErrLinuxSupervisorStopUnproven
	}
	helperDead := channelClosedV2(supervisor.helperDone)
	mirror := supervisor.mirror
	responseTransportLost := supervisor.responseTransportLost || supervisor.responseLossPending
	supervisor.mu.Unlock()
	if responseTransportLost {
		supervisor.requestMu.Lock()
		supervisor.closeControlAfterResponseLossRequestLocked()
		supervisor.requestMu.Unlock()
		return supervisor.releaseThroughRecovery(mirror)
	}
	if helperDead {
		return supervisor.releaseAfterHelperDeath(mirror)
	}
	response, err := supervisor.request(linuxSupervisorOpRelease, 0, 0)
	if err != nil {
		if errors.Is(err, ErrLinuxSupervisorResponseLost) || errors.Is(err, errLinuxSupervisorControlWriteLost) {
			if barrierErr := supervisor.waitForLinuxSupervisorReleaseResponseLossBarrier(); barrierErr != nil {
				return barrierErr
			}
			return supervisor.releaseThroughRecovery(mirror)
		}
		if channelClosedV2(supervisor.helperDone) {
			return supervisor.releaseAfterHelperDeath(mirror)
		}
		return fmt.Errorf("release Linux supervisor helper: %w", err)
	}
	if response.Status != "released" {
		return fmt.Errorf("release Linux supervisor helper returned %q", response.Status)
	}
	return supervisor.finalizeReleasedContainment(mirror)
}

func (supervisor *linuxSupervisor) detachReleasedResourcesLocked() (fd int, ownerWrite, controlWrite, responseRead, statusRead *os.File, alreadyReleased bool) {
	if supervisor.released {
		return -1, nil, nil, nil, nil, true
	}
	fd = supervisor.pidfd
	supervisor.pidfd = -1
	supervisor.released = true
	supervisor.closed = true
	ownerWrite, controlWrite, responseRead, statusRead = supervisor.ownerWrite, supervisor.controlWrite, supervisor.responseRead, supervisor.statusRead
	supervisor.ownerWrite, supervisor.controlWrite, supervisor.responseRead, supervisor.statusRead = nil, nil, nil, nil
	return fd, ownerWrite, controlWrite, responseRead, statusRead, false
}

func (supervisor *linuxSupervisor) finalizeReleasedContainment(mirror *processGroup) error {
	if supervisor == nil {
		return nil
	}
	if err := supervisor.closeScanTransport(time.Now().Add(containmentCloseDeadline)); err != nil {
		return fmt.Errorf("close Linux supervisor scan channel: %w", err)
	}
	if mirror != nil {
		if err := releaseProcessGroupOwner(mirror); err != nil {
			return fmt.Errorf("release Linux supervisor mirror: %w", err)
		}
	}
	supervisor.mu.Lock()
	fd, ownerWrite, controlWrite, responseRead, statusRead, alreadyReleased := supervisor.detachReleasedResourcesLocked()
	supervisor.mu.Unlock()
	if alreadyReleased {
		return nil
	}
	if mirror == nil && fd >= 0 {
		_ = unix.Close(fd)
	}
	closeLinuxSupervisorFilesV2(ownerWrite, controlWrite, responseRead, statusRead)
	return nil
}

func (supervisor *linuxSupervisor) releaseThroughRecovery(mirror *processGroup) error {
	if supervisor == nil {
		return nil
	}
	value := supervisor.ContainmentAuthority()
	if value == nil || value.StopReceipt == nil || !value.StopReceipt.ValidFor(*value) {
		return ErrLinuxSupervisorStopUnproven
	}
	deadline := time.Now().Add(containmentCloseDeadline)
	var lastErr error
	for {
		err := ReleasePersistedLinuxSupervisor(*value)
		if err == nil {
			return supervisor.finalizeReleasedContainment(mirror)
		}
		lastErr = err
		if !linuxSupervisorRecoveryRetryable(err) {
			break
		}
		if !sleepUntilContainmentProbe(deadline) {
			break
		}
	}
	return fmt.Errorf("release Linux supervisor through recovery endpoint: %w", lastErr)
}

func linuxSupervisorRecoveryRetryable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF)
}

// The only local release path: a durable receipt proves the target tree stopped, and the helperDone
// fence proves the exact helper exited, so no request may be sent over its dead pipes.
func (supervisor *linuxSupervisor) releaseAfterHelperDeath(mirror *processGroup) error {
	if supervisor == nil || !channelClosedV2(supervisor.helperDone) {
		return ErrLinuxSupervisorHelperExited
	}
	if actual, err := ProcessIdentity(supervisor.authority.SupervisorPID); err == nil {
		return fmt.Errorf("release Linux supervisor helper: exact helper is still alive as %q", actual)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("release Linux supervisor helper: prove exact helper exit: %w", err)
	}
	deadline := time.Now().Add(containmentCloseDeadline)
	if err := supervisor.waitForScanEvents(deadline); err != nil {
		return fmt.Errorf("release Linux supervisor with undrained scan events: %w", err)
	}
	if err := provePersistedLinuxSupervisorRelease(supervisor.authority); err != nil {
		return fmt.Errorf("release Linux supervisor physical proof: %w", err)
	}
	if mirror != nil {
		if err := releaseProcessGroupOwner(mirror); err != nil {
			return fmt.Errorf("release Linux supervisor mirror after helper death: %w", err)
		}
	}
	if err := supervisor.closeScanTransport(deadline); err != nil {
		return fmt.Errorf("close Linux supervisor scan channel after helper death: %w", err)
	}
	supervisor.mu.Lock()
	fd, ownerWrite, controlWrite, responseRead, statusRead, alreadyReleased := supervisor.detachReleasedResourcesLocked()
	supervisor.mu.Unlock()
	if alreadyReleased {
		return nil
	}
	if mirror == nil && fd >= 0 {
		_ = unix.Close(fd)
	}
	closeLinuxSupervisorFilesV2(ownerWrite, controlWrite, responseRead, statusRead)
	return nil
}

func (supervisor *linuxSupervisor) AbortContainment() error {
	if supervisor == nil {
		return nil
	}
	supervisor.mu.Lock()
	precommit := !supervisor.committed && !supervisor.resumed
	released := supervisor.released
	supervisor.mu.Unlock()
	if released {
		return nil
	}
	if precommit {
		return supervisor.abortPreparedContainment()
	}
	if err := supervisor.stop(linuxSupervisorOpAbort); err != nil {
		return err
	}
	return supervisor.ReleaseContainment()
}

func (supervisor *linuxSupervisor) abortPreparedContainment() error {
	if supervisor == nil {
		return nil
	}
	supervisor.stopMu.Lock()
	defer supervisor.stopMu.Unlock()
	response, err := supervisor.request(linuxSupervisorOpAbort, 0, 0)
	if err != nil {
		return fmt.Errorf("abort prepared Linux supervisor: %w", err)
	}
	if response.Status != "aborted" || response.ActiveProcesses != 0 {
		return fmt.Errorf("abort prepared Linux supervisor returned %q with %d active processes", response.Status, response.ActiveProcesses)
	}
	deadline := time.Now().Add(containmentCloseDeadline)
	if supervisor.helperDone != nil {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("wait for aborted Linux supervisor helper: %w", context.DeadlineExceeded)
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-supervisor.helperDone:
		case <-timer.C:
			return fmt.Errorf("wait for aborted Linux supervisor helper: %w", context.DeadlineExceeded)
		}
	}
	if err := supervisor.waitForScanEvents(deadline); err != nil {
		return fmt.Errorf("drain prepared Linux supervisor scan events: %w", err)
	}
	supervisor.mu.Lock()
	mirror := supervisor.mirror
	handoff := supervisor.handoff.Clone()
	supervisor.mu.Unlock()
	if mirror != nil {
		if err := mirror.closePreparedAbort(deadline); err != nil {
			return fmt.Errorf("stop prepared Linux supervisor mirror: %w", err)
		}
	}
	if err := waitForLinuxSupervisorAbortAbsence(handoff); err != nil {
		return err
	}
	if err := supervisor.closeScanTransport(deadline); err != nil {
		return fmt.Errorf("close prepared Linux supervisor scan transport: %w", err)
	}
	supervisor.restoreMirrorScanBarrier()

	supervisor.mu.Lock()
	fd, ownerWrite, controlWrite, responseRead, statusRead, alreadyReleased := supervisor.detachReleasedResourcesLocked()
	supervisor.mu.Unlock()
	if alreadyReleased {
		return nil
	}
	var closeErr error
	// closePreparedAbort already released the mirror-owned pidfd when mirror != nil.
	if fd >= 0 && mirror == nil {
		closeErr = unix.Close(fd)
	}
	closeLinuxSupervisorFilesV2(ownerWrite, controlWrite, responseRead, statusRead)
	if closeErr != nil {
		return fmt.Errorf("close prepared Linux supervisor pidfd: %w", closeErr)
	}
	return nil
}

func sleepUntilContainmentProbe(deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	if remaining > containmentCloseProbeInterval {
		remaining = containmentCloseProbeInterval
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	<-timer.C
	return true
}
