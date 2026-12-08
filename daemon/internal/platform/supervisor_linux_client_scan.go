//go:build linux

package platform

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
)

func (supervisor *linuxSupervisor) startScanEventServer(connection *net.UnixConn, prepare func(authority.SupervisorHandoff) error) error {
	if supervisor == nil || connection == nil || prepare == nil {
		return errors.New("Linux supervisor scan event server dependencies are incomplete")
	}
	done := make(chan struct{})
	supervisor.mu.Lock()
	if (supervisor.scanConn != nil && supervisor.scanConn != connection) || supervisor.scanEventsDone != nil {
		supervisor.mu.Unlock()
		return errors.New("Linux supervisor scan event server is already running")
	}
	supervisor.scanConn = connection
	supervisor.scanEventsDone = done
	supervisor.scanPrepare = prepare
	supervisor.mu.Unlock()
	go supervisor.serveScanEvents(connection, done, prepare)
	return nil
}

func (supervisor *linuxSupervisor) serveScanEvents(connection *net.UnixConn, done chan struct{}, prepare func(authority.SupervisorHandoff) error) {
	defer close(done)
	reader := bufio.NewReader(connection)
	for {
		var request linuxSupervisorScanRequest
		if err := readLinuxSupervisorFrame(reader, &request); err != nil {
			return
		}
		response := linuxSupervisorScanResponse{
			Version: request.Version, Operation: request.Operation, Status: "rejected",
			LaunchToken: request.LaunchToken, OwnerKind: request.OwnerKind, OwnerContext: request.OwnerContext,
			TargetPID: request.TargetPID, TargetIdentity: request.TargetIdentity,
			SupervisorPID: request.SupervisorPID, SupervisorIdentity: request.SupervisorIdentity,
			PipeToken: request.PipeToken, JobID: request.JobID, MirrorIdentity: request.MirrorIdentity, Owner: request.Owner,
			Sequence: request.Sequence, Phase: request.Phase,
		}
		if err := supervisor.persistHelperScanRequest(request, prepare); err != nil {
			response.Error = err.Error()
		} else {
			response.Status = "acknowledged"
		}
		if err := connection.SetWriteDeadline(time.Now().Add(linuxSupervisorTimeout)); err != nil {
			return
		}
		writeErr := writeLinuxSupervisorFrame(connection, response)
		_ = connection.SetWriteDeadline(time.Time{})
		if writeErr != nil {
			return
		}
	}
}

func (supervisor *linuxSupervisor) persistHelperScanRequest(request linuxSupervisorScanRequest, prepare func(authority.SupervisorHandoff) error) error {
	if supervisor == nil {
		return errors.New("Linux supervisor is unavailable")
	}
	supervisor.mu.Lock()
	value := supervisor.authority.Clone()
	handoff := supervisor.handoff.Clone()
	expectedMirrorIdentity := supervisor.mirrorIdentity
	supervisor.mu.Unlock()
	if request.Version != linuxSupervisorProtocolVersion || request.Operation != linuxSupervisorOpScan ||
		request.OwnerKind != value.OwnerKind || request.OwnerContext != value.OwnerContext ||
		request.LaunchToken != value.LaunchToken || request.TargetPID != value.TargetPID || request.TargetIdentity != value.TargetIdentity ||
		request.SupervisorPID != value.SupervisorPID || request.SupervisorIdentity != value.SupervisorIdentity ||
		request.PipeToken != value.PipeToken || request.JobID != value.JobID || request.MirrorIdentity != expectedMirrorIdentity ||
		request.Owner != authority.SupervisorScanOwnerHelper || request.Sequence == 0 {
		return errors.New("Linux supervisor scan observation identity mismatch")
	}
	handoff.SupervisorPID = 0
	handoff.SupervisorIdentity = ""
	handoff.ScanUpdate = &authority.SupervisorScanUpdate{
		SupervisorPID: request.SupervisorPID, SupervisorIdentity: request.SupervisorIdentity,
		MirrorIdentity: request.MirrorIdentity,
		Owner:          request.Owner, Sequence: request.Sequence, Phase: request.Phase, FailureKind: request.FailureKind,
	}
	if err := handoff.Validate(); err != nil {
		return fmt.Errorf("validate Linux supervisor scan observation: %w", err)
	}
	return callLinuxSupervisorPrepare(prepare, handoff)
}

func (supervisor *linuxSupervisor) persistMirrorScanEvent(event descendantScanEvent) error {
	if supervisor == nil {
		return errors.New("Linux supervisor is unavailable")
	}
	supervisor.mu.Lock()
	handoff := supervisor.handoff.Clone()
	prepare := supervisor.scanPrepare
	helperPID := supervisor.authority.SupervisorPID
	helperIdentity := supervisor.authority.SupervisorIdentity
	mirrorIdentity := supervisor.mirrorIdentity
	supervisor.mu.Unlock()
	if prepare == nil {
		return errors.New("Linux supervisor scan persistence callback is unavailable")
	}
	handoff.SupervisorPID = 0
	handoff.SupervisorIdentity = ""
	handoff.ScanUpdate = &authority.SupervisorScanUpdate{
		SupervisorPID: helperPID, SupervisorIdentity: helperIdentity,
		MirrorIdentity: mirrorIdentity,
		Owner:          authority.SupervisorScanOwnerMirror, Sequence: event.Sequence,
		Phase: event.Phase, FailureKind: event.FailureKind,
	}
	if err := handoff.Validate(); err != nil {
		return fmt.Errorf("validate Linux mirror scan update: %w", err)
	}
	return callLinuxSupervisorPrepare(prepare, handoff)
}

func (supervisor *linuxSupervisor) assertDurableScanState(requireSealed bool, phase, detail string) error {
	if supervisor == nil {
		return errors.New("Linux supervisor is unavailable")
	}
	supervisor.mu.Lock()
	mirror := supervisor.mirror
	supervisor.mu.Unlock()
	if mirror == nil {
		return fmt.Errorf("%w: daemon mirror is unavailable", ErrLinuxSupervisorStopUnproven)
	}
	mirror.mutex.Lock()
	sequence := mirror.descendantScanSequence
	ok := mirror.descendantScanCleanLocked() && (!requireSealed || mirror.descendantScanSealed)
	mirror.mutex.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrLinuxSupervisorStopUnproven, detail)
	}
	return supervisor.persistMirrorScanEvent(descendantScanEvent{Sequence: sequence, Phase: phase})
}

func (supervisor *linuxSupervisor) assertDurableScanStateClean() error {
	return supervisor.assertDurableScanState(false, authority.SupervisorScanPhaseAssertClean, "daemon mirror has no clean scan sequence")
}

func (supervisor *linuxSupervisor) assertDurableScanStateSealed() error {
	return supervisor.assertDurableScanState(true, authority.SupervisorScanPhaseAssertAllSealed, "daemon mirror has no exact clean scan seal")
}

func (supervisor *linuxSupervisor) waitForScanEvents(deadline time.Time) error {
	if supervisor == nil {
		return errors.New("Linux supervisor is unavailable")
	}
	supervisor.mu.Lock()
	done := supervisor.scanEventsDone
	supervisor.mu.Unlock()
	if done == nil {
		return nil
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("wait for Linux supervisor scan events: %w", context.DeadlineExceeded)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("wait for Linux supervisor scan events: %w", context.DeadlineExceeded)
	}
}

func (supervisor *linuxSupervisor) closeScanTransport(deadline time.Time) error {
	if supervisor == nil {
		return nil
	}
	supervisor.mu.Lock()
	connection := supervisor.scanConn
	supervisor.scanConn = nil
	supervisor.mu.Unlock()
	if connection != nil {
		_ = connection.Close()
	}
	return supervisor.waitForScanEvents(deadline)
}

func (supervisor *linuxSupervisor) restoreMirrorScanBarrier() {
	if supervisor == nil {
		return
	}
	supervisor.mu.Lock()
	restore := supervisor.mirrorScanBarrierRestore
	supervisor.mirrorScanBarrierRestore = nil
	supervisor.mu.Unlock()
	if restore != nil {
		restore()
	}
}

func (supervisor *linuxSupervisor) verifyMirrorObservation() error {
	if supervisor == nil || supervisor.mirror == nil {
		return nil
	}
	mirror := supervisor.mirror
	deadline := time.Now().Add(containmentCloseDeadline)
	if mirror.monitorDone != nil && !channelClosedV2(mirror.monitorDone) {
		result, err := mirror.requestDescendantMonitorScan(deadline)
		if err != nil {
			return err
		}
		if result.scanErr != nil {
			return result.scanErr
		}
	}
	mirror.mutex.Lock()
	lost := mirror.containmentUnprovenObservedLocked()
	completed := mirror.descendantScanCompleted
	sequence := mirror.descendantScanSequence
	completedSequence := mirror.descendantScanCompletedSequence
	inFlight := mirror.descendantScanInFlight
	mirror.mutex.Unlock()
	if lost {
		return fmt.Errorf("%w: mirror observed descendant escape or scan loss", ErrLinuxDescendantContainmentUnproven)
	}
	if !completed || sequence == 0 || sequence != completedSequence || inFlight {
		return fmt.Errorf("%w: mirror has no completed descendant observation", ErrLinuxDescendantContainmentUnproven)
	}
	return supervisor.assertDurableScanStateClean()
}

func (supervisor *linuxSupervisor) freezeMirrorObservation() error {
	if err := supervisor.sealMirrorObservation(); err != nil {
		return err
	}
	return supervisor.assertDurableScanStateSealed()
}

func (supervisor *linuxSupervisor) sealMirrorObservation() error {
	if supervisor == nil {
		return errors.New("Linux supervisor is unavailable")
	}
	supervisor.mu.Lock()
	mirror := supervisor.mirror
	supervisor.mu.Unlock()
	if mirror == nil {
		return fmt.Errorf("%w: daemon mirror is unavailable", ErrLinuxDescendantContainmentUnproven)
	}
	if mirror.monitorStop != nil && !channelClosedV2(mirror.monitorDone) {
		if err := mirror.stopDescendantMonitor(time.Now().Add(containmentCloseDeadline)); err != nil {
			return err
		}
	}
	supervisor.restoreMirrorScanBarrier()
	if err := mirror.sealDescendantScanAfterMonitorStop(); err != nil {
		return err
	}
	return mirror.assertDescendantScanSealedLocally()
}

// An absent write keeps the base fail-closed path: the all-sealed assertion refuses.
func (supervisor *linuxSupervisor) recordRecoveryScanSeal(sequence uint64) error {
	if supervisor == nil {
		return errors.New("Linux supervisor is unavailable")
	}
	if supervisor.recoveryScanSealWrite == nil {
		return nil
	}
	return supervisor.recoveryScanSealWrite(*supervisor.ContainmentAuthority(), sequence)
}

// Lets the explicitly gated lease-armed pre-resume witness record a durable mirror seal after its
// first lease acknowledgement; all other launch and renewal paths are unchanged.
func (supervisor *linuxSupervisor) sealInitialMirrorScanForWitness(sequence uint64) error {
	injection, enabled := linuxSupervisorScanFailureInjectionFromEnv()
	if !enabled || strings.TrimSpace(linuxSupervisorWitnessConfigFromEnv().leaseArmedBarrierReachedPath) == "" ||
		sequence != 1 || !injection.sealAfterClean || injection.sealOwner != authority.SupervisorScanOwnerMirror {
		return nil
	}
	supervisor.mu.Lock()
	if !supervisor.committed || supervisor.resumed || supervisor.mirrorSealWitnessScanTriggered {
		supervisor.mu.Unlock()
		return nil
	}
	supervisor.mirrorSealWitnessScanTriggered = true
	mirror := supervisor.mirror
	supervisor.mu.Unlock()
	if mirror == nil {
		return fmt.Errorf("%w: pre-resume mirror witness scan is unavailable", ErrLinuxDescendantContainmentUnproven)
	}
	deadline := time.Now().Add(containmentCloseDeadline)
	result, err := mirror.requestDescendantMonitorScan(deadline)
	if err != nil {
		return fmt.Errorf("request pre-resume Linux mirror witness scan: %w", err)
	}
	if result.scanErr != nil {
		return fmt.Errorf("pre-resume Linux mirror witness scan: %w", result.scanErr)
	}
	if !result.leaderPresent || result.stopped {
		return fmt.Errorf("%w: pre-resume Linux mirror witness scan did not observe the stopped target", ErrLinuxDescendantContainmentUnproven)
	}
	mirror.mutex.Lock()
	done := mirror.monitorDone
	mirror.mutex.Unlock()
	remaining := time.Until(deadline)
	if done == nil || remaining <= 0 {
		return fmt.Errorf("%w: pre-resume Linux mirror seal did not stop its monitor", ErrLinuxDescendantContainmentUnproven)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		return fmt.Errorf("%w: wait for pre-resume Linux mirror seal: %w", ErrLinuxDescendantContainmentUnproven, context.DeadlineExceeded)
	}
	if err := mirror.sealDescendantScanAfterMonitorStop(); err != nil {
		return fmt.Errorf("seal pre-resume Linux mirror witness scan: %w", err)
	}
	if err := mirror.assertDescendantScanSealedLocally(); err != nil {
		return fmt.Errorf("verify pre-resume Linux mirror witness seal: %w", err)
	}
	return nil
}
