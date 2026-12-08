//go:build linux

// Package platform contains process-control primitives that differ by OS.
package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	containmentCloseDeadline             = 5 * time.Second
	containmentCloseProbeInterval        = 10 * time.Millisecond
	containmentDescendantMonitorInterval = 10 * time.Millisecond
	containmentDurableScanInterval       = 250 * time.Millisecond
)

var (
	probePIDFDGroupSupport   = checkPIDFDGroupSupport
	duplicatePIDFD           = duplicatePIDFDHandle
	readProcessIdentity      = ProcessIdentity
	sendPIDFDSignal          = unix.PidfdSendSignal
	closePIDFD               = unix.Close
	readLinuxProcessStat     = readLinuxProcessStatFile
	readLinuxProcessChildren = readLinuxProcessChildrenFile
)

// ErrLinuxDescendantContainmentUnproven means that the original process-group
// fence was not enough to prove every descendant stopped. Callers must retain
// the process marker and retry the identity-bound containment operation.
var ErrLinuxDescendantContainmentUnproven = errors.New("Linux descendant containment is unproven")

// Containment owns a launched process's platform-specific termination boundary.
type Containment interface {
	Terminate(force bool) error
	Close() error
}

// ConfigureHeadlessProcess is a no-op on Unix because child console windows
// are not created by the process-launch API used here.
func ConfigureHeadlessProcess(*exec.Cmd) error { return nil }

// ConfigureProcess verifies pidfd process-group signalling before making the
// launched process the leader of a new process group. Close additionally
// inspects the live descendant tree; descendants that create a session or move
// to another group remain unresolved because this authority cannot safely
// signal their subtree without a stronger kernel boundary.
func ConfigureProcess(command *exec.Cmd) error {
	if err := probePIDFDGroupSupport(); err != nil {
		return fmt.Errorf("pidfd process-group containment is unsupported: %w", err)
	}
	command.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	return nil
}

// AttachProcess retains a duplicate of the original process pidfd and captures
// identity and the process-group anchor while the caller still owns the
// unreaped process handle.
func AttachProcess(process *os.Process) (Containment, string, error) {
	return attachProcess(process, true)
}

// attachProcessWithoutMonitor captures the exact target fence without reading
// /proc. The Linux helper uses it while the target remains exec-stopped, then
// starts observation only after the daemon has durably acknowledged the first
// scan fence.
func attachProcessWithoutMonitor(process *os.Process) (Containment, string, error) {
	return attachProcess(process, false)
}

func attachProcess(process *os.Process, startMonitor bool) (Containment, string, error) {
	if process == nil || process.Pid <= 0 {
		return nil, "", errors.New("process handle is required for containment")
	}

	group := &processGroup{pid: process.Pid, fd: -1}
	var identity string
	var callbackErr error
	if err := process.WithHandle(func(handle uintptr) {
		fd, duplicateErr := duplicatePIDFD(handle)
		if duplicateErr != nil {
			callbackErr = fmt.Errorf("duplicate process pidfd: %w", duplicateErr)
			return
		}
		group.fd = fd

		var identityErr error
		identity, identityErr = readProcessIdentity(process.Pid)
		if identityErr != nil {
			callbackErr = fmt.Errorf("capture process creation identity: %w", identityErr)
			return
		}
		anchor, anchorErr := captureLinuxProcessGroupAnchor(process.Pid)
		if anchorErr != nil {
			callbackErr = fmt.Errorf("capture process group anchor: %w", anchorErr)
			return
		}
		group.anchor = anchor
		group.anchorCaptured = true
	}); err != nil {
		return nil, "", fmt.Errorf("borrow process handle for containment: %w", err)
	}
	if callbackErr != nil {
		if group.fd >= 0 {
			return group, identity, callbackErr
		}
		return nil, "", callbackErr
	}
	if !startMonitor {
		return group, identity, nil
	}
	group.startDescendantMonitor()
	if err := group.waitForInitialDescendantScan(time.Now().Add(containmentCloseDeadline)); err != nil {
		return group, identity, fmt.Errorf("initial descendant containment scan: %w", err)
	}
	return group, identity, nil
}

type processGroup struct {
	operationMutex    sync.Mutex
	scanSealMutex     sync.Mutex
	mutex             sync.Mutex
	pid               int
	fd                int
	anchor            linuxProcessGroupAnchor
	anchorCaptured    bool
	escapedDescendant *linuxProcessStat
	// descendantScanLost is irreversible for this authority: a later clean
	// scan cannot prove what escaped while observation was uncertain.
	descendantScanLost              bool
	descendantScanCompleted         bool
	descendantScanCompletedSequence uint64
	descendantScanInFlight          bool

	containmentUnprovenCallback          func() error
	containmentUnprovenCallbackAttempted bool
	containmentUnprovenPersisted         bool
	containmentUnprovenCallbackErr       error
	containmentUnprovenCallbackMutex     sync.Mutex

	monitorStop            chan struct{}
	monitorDone            chan struct{}
	monitorInitialScanDone chan struct{}
	monitorScanRequest     chan chan descendantMonitorScanResult
	monitorResume          chan struct{}
	// monitorTerminalReason is written only by the monitor goroutine, before
	// it closes monitorDone: it states how the monitor ended, never which
	// caller asked it to end.
	monitorTerminalReason        descendantMonitorTerminalReason
	initialScanResult            descendantMonitorScanResult
	initialScanComplete          bool
	monitorStopOnce              sync.Once
	monitorInitialScanDoneOnce   sync.Once
	monitorResumeOnce            sync.Once
	escapeObserved               chan struct{}
	escapeObservedOnce           sync.Once
	monitorReadStat              func(int) (linuxProcessStat, error)
	monitorReadChildren          func(int) ([]int, error)
	descendantScanObserver       descendantScanObserver
	descendantScanSequence       uint64
	afterCleanScan               func(uint64) bool
	sealAfterCleanScan           func(uint64) bool
	afterDescendantScanSeal      func(uint64)
	sealCleanScanForTesting      bool
	monitorSealRequested         bool
	descendantScanSealed         bool
	descendantSealPending        bool
	ownerLossSealPendingRecovery bool
	recoverySealSequence         uint64
	physicalStopProven           bool
	pauseDescendantMonitoring    bool
	closeCompleted               bool
	closeErr                     error
	ownerReleasePending          bool
	skipNextCloseSignal          bool
	skipNextDescendantScan       bool
}

var _ ContainmentCloseRetryer = (*processGroup)(nil)

// ContainmentCloseRetryable reports whether Close may safely repeat the
// identity-bound stop/proof attempt. A retained pidfd is the authority for
// every retry; once the operation reaches a final state, no retry is allowed.
func (group *processGroup) ContainmentCloseRetryable() bool {
	if group == nil {
		return false
	}
	group.mutex.Lock()
	defer group.mutex.Unlock()
	return group.anchorCaptured && group.fd >= 0 && !group.closeCompleted && !group.ownerReleasePending
}

// SetContainmentUnprovenCallback installs the durable uncertainty callback
// after the process marker is available. Observation may race that install, so
// an already observed escape or scan loss is delivered synchronously here.
// Callback failures remain fail-closed and are retried by Close.
func (group *processGroup) SetContainmentUnprovenCallback(callback func() error) error {
	if group == nil {
		return errors.New("process-group containment is unavailable")
	}
	group.mutex.Lock()
	group.containmentUnprovenCallback = callback
	observed := group.containmentUnprovenObservedLocked()
	if callback != nil && observed && !group.containmentUnprovenPersisted {
		group.containmentUnprovenCallbackAttempted = false
	}
	group.mutex.Unlock()
	if !observed || callback == nil {
		return nil
	}
	return group.persistContainmentUnproven(true)
}

func (group *processGroup) containmentUnprovenObservedLocked() bool {
	return group.descendantScanLost || group.escapedDescendant != nil
}

func (group *processGroup) descendantScanCleanLocked() bool {
	return group.descendantScanSequence > 0 &&
		group.descendantScanSequence == group.descendantScanCompletedSequence &&
		!group.descendantScanInFlight &&
		group.descendantScanCompleted &&
		!group.descendantScanLost &&
		group.escapedDescendant == nil
}

func (group *processGroup) descendantObservationUnproven() bool {
	if group == nil {
		return true
	}
	group.mutex.Lock()
	unproven := group.containmentUnprovenObservedLocked()
	group.mutex.Unlock()
	return unproven
}

func (group *processGroup) markContainmentUnproven(scanLost bool) {
	group.mutex.Lock()
	if group.closeCompleted {
		group.mutex.Unlock()
		return
	}
	if scanLost {
		group.descendantScanLost = true
	}
	observed := group.containmentUnprovenObservedLocked()
	group.mutex.Unlock()
	if observed {
		// The monitor must not spin on a failed durable write. Close retries the
		// same callback while retaining the process-group authority.
		_ = group.persistContainmentUnproven(false)
	}
}

// recordEscapedDescendant retains one identity sample. Any escape makes this
// authority permanently unproven, so additional samples cannot change cleanup.
func (group *processGroup) recordEscapedDescendant(discovered []linuxProcessStat) bool {
	if group == nil || len(discovered) == 0 {
		return false
	}
	group.mutex.Lock()
	defer group.mutex.Unlock()
	if group.closeCompleted || group.escapedDescendant != nil {
		return false
	}
	group.escapedDescendant = retainFirstLinuxEscapedDescendant(nil, discovered)
	if group.escapeObserved != nil {
		group.escapeObservedOnce.Do(func() { close(group.escapeObserved) })
	}
	return true
}

func (group *processGroup) persistContainmentUnproven(force bool) error {
	group.containmentUnprovenCallbackMutex.Lock()
	defer group.containmentUnprovenCallbackMutex.Unlock()

	group.mutex.Lock()
	if !group.containmentUnprovenObservedLocked() || group.containmentUnprovenPersisted {
		group.mutex.Unlock()
		return nil
	}
	if !force && group.containmentUnprovenCallbackAttempted {
		err := group.containmentUnprovenCallbackErr
		group.mutex.Unlock()
		return err
	}
	callback := group.containmentUnprovenCallback
	if callback == nil {
		group.mutex.Unlock()
		return nil
	}
	group.containmentUnprovenCallbackAttempted = true
	group.mutex.Unlock()

	err := callback()
	group.mutex.Lock()
	if err == nil {
		group.containmentUnprovenPersisted = true
		group.containmentUnprovenCallbackErr = nil
	} else {
		group.containmentUnprovenCallbackErr = err
	}
	group.mutex.Unlock()
	return err
}

func (group *processGroup) closeContainmentUnproven(cause error) error {
	persistErr := group.persistContainmentUnproven(true)
	result := fmt.Errorf("%w: descendant observation was uncertain", ErrLinuxDescendantContainmentUnproven)
	if cause != nil {
		result = errors.Join(result, cause)
	}
	if persistErr != nil {
		result = errors.Join(result, fmt.Errorf("persist containment uncertainty: %w", persistErr))
	}
	return result
}

func (group *processGroup) Terminate(force bool) error {
	group.operationMutex.Lock()
	defer group.operationMutex.Unlock()

	group.mutex.Lock()
	defer group.mutex.Unlock()
	if group.closeCompleted || group.ownerReleasePending {
		return group.closeErr
	}
	err := group.terminateLocked(force)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}

func (group *processGroup) terminateLocked(force bool) error {
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	return group.signalLocked(unix.Signal(signal))
}

func (group *processGroup) signalLocked(signal unix.Signal) error {
	if group.fd < 0 {
		return fmt.Errorf("%w: retained pidfd is unavailable", errors.ErrUnsupported)
	}
	return sendPIDFDSignal(group.fd, signal, nil, unix.PIDFD_SIGNAL_PROCESS_GROUP)
}

// Close kills the owned process group, then waits for a pidfd group signal-0
// probe to return ESRCH while the original leader fence remains valid. A nil
// probe result is only a bounded observation; it is never converted to proof.
// Stop/proof failures retain an anchored pidfd for a bounded caller retry.
func (group *processGroup) Close() error {
	return group.closeUntil(containmentDeadline(context.Background()))
}

func (group *processGroup) closePreparedAbort(deadline time.Time) error {
	if group == nil {
		return errors.New("prepared target containment is unavailable")
	}
	group.operationMutex.Lock()
	defer group.operationMutex.Unlock()

	group.mutex.Lock()
	if group.closeCompleted {
		err := group.closeErr
		group.mutex.Unlock()
		return err
	}
	if group.ownerReleasePending || !group.anchorCaptured || group.fd < 0 {
		group.mutex.Unlock()
		return errors.New("prepared target process-group authority is unavailable")
	}
	signalErr := group.terminateLocked(true)
	group.mutex.Unlock()
	if signalErr != nil && !errors.Is(signalErr, unix.ESRCH) {
		return fmt.Errorf("terminate prepared target process group: %w", signalErr)
	}
	if err := group.stopDescendantMonitor(deadline); err != nil {
		return err
	}
	if err := waitForProcessGroupExit(context.Background(), group.pid, deadline, func() error {
		group.mutex.Lock()
		defer group.mutex.Unlock()
		return group.probeGroupExitLocked(context.Background(), deadline, true)
	}); err != nil {
		return fmt.Errorf("prove prepared target process group absent: %w", err)
	}
	group.mutex.Lock()
	group.physicalStopProven = true
	group.closeCompleted = true
	group.closeErr = group.releasePIDFDLocked()
	err := group.closeErr
	group.mutex.Unlock()
	return err
}

func (group *processGroup) closeUntil(deadline time.Time) error {
	group.operationMutex.Lock()
	defer group.operationMutex.Unlock()

	group.mutex.Lock()
	if group.closeCompleted || group.ownerReleasePending {
		err := group.closeErr
		group.mutex.Unlock()
		return err
	}
	alreadyUnproven := group.descendantScanLost
	monitorPresent := group.monitorStop != nil
	anchorCaptured := group.anchorCaptured
	skipInitialSignal := group.skipNextCloseSignal
	skipFinalDescendantScan := group.skipNextDescendantScan || group.descendantScanSealed ||
		group.descendantSealPending || group.monitorSealRequested
	group.skipNextCloseSignal = false
	group.skipNextDescendantScan = false
	group.mutex.Unlock()

	if alreadyUnproven {
		return group.forceStopUnprovenClose(deadline, nil)
	}

	group.mutex.Lock()
	if group.descendantScanLost {
		group.mutex.Unlock()
		return group.forceStopUnprovenClose(deadline, nil)
	}
	group.mutex.Unlock()

	var stopErr error
	initialLeaderPresent := false
	if anchorCaptured {
		var leaderErr error
		initialLeaderPresent, leaderErr = observeLinuxProcessGroupLeader(group.pid, group.anchor)
		if leaderErr != nil {
			return group.forceStopUnprovenClose(deadline, leaderErr)
		}
		if !initialLeaderPresent && monitorPresent && !channelClosedV2(group.monitorDone) {
			// The leader may disappear just before the monitor publishes its
			// terminal result. Wait for that bounded result instead of turning a
			// still-provable teardown into sticky uncertainty.
			if finalScanErr := group.requestFinalDescendantProof(deadline, true); finalScanErr != nil {
				return group.forceStopUnprovenClose(deadline, finalScanErr)
			}
		}
	}

	var initialSignalErr error
	if !skipInitialSignal {
		group.mutex.Lock()
		initialSignalErr = group.terminateLocked(true)
		group.mutex.Unlock()
	}
	if initialSignalErr != nil && !errors.Is(initialSignalErr, unix.ESRCH) {
		stopErr = fmt.Errorf("terminate process group %d during containment close: %w", group.pid, initialSignalErr)
	} else if anchorCaptured {
		// Keep the monitor active through SIGKILL and group readback. The final
		// scan request is issued only after this readback succeeds, so an escape
		// observed during the wait cannot be hidden by an earlier scan.
		stopErr = waitForProcessGroupExit(context.Background(), group.pid, deadline, func() error {
			group.mutex.Lock()
			defer group.mutex.Unlock()
			return group.probeGroupExitLocked(context.Background(), deadline, initialLeaderPresent)
		})
		if stopErr == nil {
			group.mutex.Lock()
			group.physicalStopProven = true
			group.mutex.Unlock()
		}
		if stopErr == nil && monitorPresent && !skipFinalDescendantScan {
			// The request is serviced by the monitor itself, so a blocked reader
			// remains bounded by deadline without creating an unowned scan
			// goroutine.
			if finalScanErr := group.requestFinalDescendantProof(deadline, false); finalScanErr != nil {
				group.mutex.Lock()
				group.descendantScanLost = true
				group.mutex.Unlock()
				stopErr = finalScanErr
			}
		}
		if stopErr == nil && !monitorPresent {
			// The proof scan follows the kill and the group-exit readback. A
			// scan before SIGKILL leaves an escape window between observation
			// and termination.
			postKillLeaderPresent, leaderErr := observeLinuxProcessGroupLeader(group.pid, group.anchor)
			if leaderErr != nil {
				stopErr = leaderErr
			} else if postKillLeaderPresent {
				escaped, scanErr := captureLinuxEscapedDescendants(group.pid, group.anchor)
				if scanErr != nil {
					group.recordEscapedDescendant(escaped)
					group.mutex.Lock()
					group.descendantScanLost = true
					group.mutex.Unlock()
					stopErr = scanErr
				} else {
					group.mutex.Lock()
					group.descendantScanCompleted = true
					group.escapedDescendant = retainFirstLinuxEscapedDescendant(group.escapedDescendant, escaped)
					group.mutex.Unlock()
				}
			}
		}
	} else {
		stopErr = errors.New("process group leader anchor is unavailable")
	}

	// Do not stop the monitor until the kill, group readback, and post-kill
	// scan have all completed. A stop timeout transfers no ownership and keeps
	// the process marker retryable.
	monitorErr := group.stopDescendantMonitor(deadline)
	if monitorErr != nil {
		group.mutex.Lock()
		group.descendantScanLost = true
		group.mutex.Unlock()
		if stopErr == nil {
			stopErr = monitorErr
		} else {
			stopErr = errors.Join(stopErr, monitorErr)
		}
	}

	group.mutex.Lock()
	retainAuthority := stopErr != nil && group.anchorCaptured && group.fd >= 0
	uncertain := group.descendantScanLost
	escapedErr := group.rejectEscapedDescendants()
	if uncertain {
		group.mutex.Unlock()
		return group.closeContainmentUnproven(stopErr)
	}
	if retainAuthority {
		group.mutex.Unlock()
		return stopErr
	}
	if escapedErr != nil {
		// A process outside the original group cannot be safely signalled by
		// this authority. Keep the original marker unresolved; a later retry
		// cannot prove descendants that may have been created after the scan.
		group.mutex.Unlock()
		return group.closeContainmentUnproven(errors.Join(stopErr, escapedErr))
	}
	group.mutex.Unlock()
	if stopErr == nil {
		group.mutex.Lock()
		ownerLossSealPendingRecovery := group.ownerLossSealPendingRecovery
		group.mutex.Unlock()
		var sealErr error
		if ownerLossSealPendingRecovery {
			sealErr = group.sealOwnerLossScanAfterStop()
		} else {
			sealErr = group.sealDescendantScanAfterMonitorStop()
		}
		if sealErr != nil {
			return fmt.Errorf("%w: seal final descendant scan: %w", ErrLinuxDescendantContainmentUnproven, sealErr)
		}
	}
	group.mutex.Lock()

	// No anchor is unsafe to retry. A proven stop is final as well, and the
	// pidfd close result is part of that final outcome; close(2) is never
	// replayed.
	group.closeCompleted = true
	group.closeErr = errors.Join(stopErr, group.releasePIDFDLocked())
	err := group.closeErr
	group.mutex.Unlock()
	return err
}

func (group *processGroup) requestFinalDescendantProof(deadline time.Time, requireCleanRegardlessOfLeader bool) error {
	result, err := group.requestDescendantMonitorScan(deadline)
	if err != nil {
		return err
	}
	if result.scanErr != nil {
		return result.scanErr
	}
	if requireCleanRegardlessOfLeader || !result.leaderPresent {
		cleanTerminal, proofDetails := group.cleanDescendantTerminalProof(result)
		if !cleanTerminal {
			return fmt.Errorf("%w: leader disappeared without a clean descendant terminal proof (%s)", ErrLinuxDescendantContainmentUnproven, proofDetails)
		}
	}
	return nil
}

func (group *processGroup) forceStopUnprovenClose(deadline time.Time, cause error) error {
	group.mutex.Lock()
	var stopErr error
	// A force stop cannot repair lost observation, but remaining original-group
	// members still receive a pidfd-bound SIGKILL before uncertainty is kept.
	if !group.anchorCaptured || group.fd < 0 {
		stopErr = errors.New("original process-group authority is unavailable")
	} else if err := group.terminateLocked(true); err != nil && !errors.Is(err, unix.ESRCH) {
		stopErr = fmt.Errorf("terminate process group %d during unresolved containment close: %w", group.pid, err)
	}
	group.mutex.Unlock()

	return group.finishUnprovenClose(deadline, errors.Join(cause, stopErr))
}

func (group *processGroup) finishUnprovenClose(deadline time.Time, cause error) error {
	monitorErr := group.stopDescendantMonitor(deadline)
	group.mutex.Lock()
	group.descendantScanLost = true
	group.mutex.Unlock()
	if monitorErr != nil {
		cause = errors.Join(cause, monitorErr)
	}
	return group.closeContainmentUnproven(cause)
}

func (group *processGroup) probeGroupExitLocked(ctx context.Context, deadline time.Time, previousLeaderPresent bool) error {
	return probeLinuxProcessGroupExit(ctx, deadline, group.pid, group.anchor, previousLeaderPresent, group.signalLocked)
}

func (group *processGroup) rejectEscapedDescendants() error {
	if group.escapedDescendant == nil {
		return nil
	}
	// Once an escape has been observed, this process-group authority cannot
	// prove the escaped subtree's descendants were also stopped. Keep the
	// marker unresolved even if the recorded process itself disappears.
	return fmt.Errorf("%w: descendant escaped original process group %d", ErrLinuxDescendantContainmentUnproven, group.anchor.pgrp)
}

func retainFirstLinuxEscapedDescendant(existing *linuxProcessStat, discovered []linuxProcessStat) *linuxProcessStat {
	if existing != nil || len(discovered) == 0 {
		return existing
	}
	sample := discovered[0]
	return &sample
}

func (group *processGroup) releasePIDFDLocked() error {
	if group.fd < 0 {
		return nil
	}
	fd := group.fd
	group.fd = -1
	if err := closePIDFD(fd); err != nil {
		return fmt.Errorf("close retained process pidfd: %w", err)
	}
	return nil
}

func duplicatePIDFDHandle(handle uintptr) (int, error) {
	return unix.FcntlInt(handle, unix.F_DUPFD_CLOEXEC, 0)
}

func checkPIDFDGroupSupport() error {
	process, err := os.FindProcess(os.Getpid())
	if err != nil {
		return fmt.Errorf("find current process: %w", err)
	}
	defer process.Release()
	var probeErr error
	if err := process.WithHandle(func(handle uintptr) {
		probeErr = unix.PidfdSendSignal(int(handle), 0, nil, unix.PIDFD_SIGNAL_PROCESS_GROUP)
	}); err != nil {
		return err
	}
	// A process that is not itself a group leader has no PIDTYPE_PGID target,
	// so a supported group-signalling kernel returns ESRCH for this side-effect-
	// free probe. EINVAL remains the unsupported-flag failure.
	if errors.Is(probeErr, unix.ESRCH) {
		return nil
	}
	return probeErr
}

// TerminateProcessGroup terminates a process group only after the expected
// identity matches while the supplied process's pidfd is borrowed. It never
// falls back to a numeric PID or PGID lookup.
func TerminateProcessGroup(ctx context.Context, process *os.Process, expectedIdentity string) error {
	if ctx == nil {
		return errors.New("termination context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if process == nil || process.Pid <= 0 || expectedIdentity == "" {
		return errors.New("process handle and expected identity are required for process-group termination")
	}

	var terminationErr error
	if err := process.WithHandle(func(handle uintptr) {
		actualIdentity, identityErr := readProcessIdentity(process.Pid)
		if identityErr != nil {
			terminationErr = fmt.Errorf("read process identity before group termination: %w", identityErr)
			return
		}
		if actualIdentity != expectedIdentity {
			terminationErr = fmt.Errorf("process identity mismatch before group termination: got %q, want %q", actualIdentity, expectedIdentity)
			return
		}
		anchor, anchorErr := captureLinuxProcessGroupAnchor(process.Pid)
		if anchorErr != nil {
			terminationErr = fmt.Errorf("capture process group anchor before group termination: %w", anchorErr)
			return
		}
		terminationErr = terminatePIDFDProcessGroup(ctx, int(handle), process.Pid, anchor)
	}); err != nil {
		return fmt.Errorf("borrow process handle for group termination: %w", err)
	}
	return terminationErr
}

// TerminatePersistedProcessGroup applies the same descendant-aware containment
// boundary used by a live process to a marker recovered after daemon restart.
// A missing leader is not a stop proof: the original group may be gone while a
// descendant escaped before the daemon observed it.
func TerminatePersistedProcessGroup(ctx context.Context, process *os.Process, expectedIdentity string) (resultErr error) {
	if ctx == nil {
		return errors.New("termination context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if process == nil || process.Pid <= 0 || expectedIdentity == "" {
		return errors.New("process handle and expected identity are required for persisted process-group termination")
	}
	actualIdentity, err := readProcessIdentity(process.Pid)
	if err != nil {
		return fmt.Errorf("read persisted process identity before group termination: %w", err)
	}
	if actualIdentity != expectedIdentity {
		return fmt.Errorf("process identity mismatch before persisted group termination: got %q, want %q", actualIdentity, expectedIdentity)
	}
	containment, _, err := AttachProcess(process)
	if err != nil {
		resultErr = fmt.Errorf("attach persisted process containment: %w", err)
		if group, ok := containment.(*processGroup); ok {
			group.mutex.Lock()
			canTerminate := group.anchorCaptured && group.fd >= 0
			group.mutex.Unlock()
			if canTerminate {
				if terminateErr := group.Terminate(true); terminateErr != nil && !errors.Is(terminateErr, unix.ESRCH) {
					resultErr = errors.Join(resultErr, fmt.Errorf("terminate partial persisted process group: %w", terminateErr))
				}
				if closeErr := group.Close(); closeErr != nil {
					resultErr = errors.Join(resultErr, fmt.Errorf("close partial persisted process containment: %w", closeErr))
				}
			}
		}
		if containment != nil {
			if releaseErr := releaseProcessGroupOwner(containment); releaseErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("release partial persisted containment: %w", releaseErr))
			}
		}
		return resultErr
	}
	defer func() {
		closeErr := releaseProcessGroupOwner(containment)
		if closeErr == nil {
			return
		}
		if resultErr == nil {
			resultErr = fmt.Errorf("release persisted process containment: %w", closeErr)
			return
		}
		resultErr = errors.Join(resultErr, fmt.Errorf("release persisted process containment: %w", closeErr))
	}()
	if err := containment.Terminate(true); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("terminate persisted process group: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if group, ok := containment.(*processGroup); ok {
		if err := group.closeUntil(containmentDeadline(ctx)); err != nil {
			return fmt.Errorf("prove persisted process-group stop: %w", err)
		}
		return nil
	}
	if err := containment.Close(); err != nil {
		return fmt.Errorf("close persisted process containment: %w", err)
	}
	return nil
}

// releaseProcessGroupOwner retires a temporary recovery containment owner
// without converting an unproven stop into success. If the monitor cannot stop
// within the bounded release window, ownership transfers to a one-shot retire
// goroutine that waits for monitorDone before releasing the pidfd.
func releaseProcessGroupOwner(containment Containment) error {
	if containment == nil {
		return nil
	}
	if group, ok := containment.(*processGroup); ok {
		group.operationMutex.Lock()
		defer group.operationMutex.Unlock()

		monitorErr := group.stopDescendantMonitor(time.Now().Add(containmentCloseDeadline))
		group.mutex.Lock()
		if monitorErr != nil {
			// Keep the duplicate pidfd and the monitor-owned group alive when
			// shutdown is not proven. Marking this owner complete here would
			// abandon both the retry authority and the monitor goroutine.
			group.descendantScanLost = true
			group.closeCompleted = false
			group.closeErr = errors.Join(group.closeErr, monitorErr)
			if !group.ownerReleasePending {
				group.ownerReleasePending = true
				go group.retireProcessGroupOwner()
			}
			group.mutex.Unlock()
			return monitorErr
		}
		releaseErr := group.releasePIDFDLocked()
		group.ownerReleasePending = false
		group.closeCompleted = true
		group.closeErr = errors.Join(group.closeErr, monitorErr, releaseErr)
		group.mutex.Unlock()
		return errors.Join(monitorErr, releaseErr)
	}
	return containment.Close()
}

func (group *processGroup) retireProcessGroupOwner() {
	if group == nil || group.monitorDone == nil {
		return
	}
	<-group.monitorDone

	group.operationMutex.Lock()
	defer group.operationMutex.Unlock()
	group.mutex.Lock()
	if !group.ownerReleasePending {
		group.mutex.Unlock()
		return
	}
	releaseErr := group.releasePIDFDLocked()
	group.ownerReleasePending = false
	group.closeCompleted = true
	group.closeErr = errors.Join(group.closeErr, releaseErr)
	group.mutex.Unlock()
}

func terminatePIDFDProcessGroup(ctx context.Context, fd, pid int, anchor linuxProcessGroupAnchor) error {
	deadline := containmentDeadline(ctx)
	initialLeaderPresent, leaderErr := observeLinuxProcessGroupLeader(pid, anchor)
	if leaderErr != nil {
		return leaderErr
	}
	initialSignalErr := sendPIDFDSignal(fd, unix.SIGKILL, nil, unix.PIDFD_SIGNAL_PROCESS_GROUP)
	if initialSignalErr != nil && !errors.Is(initialSignalErr, unix.ESRCH) {
		return fmt.Errorf("terminate process group %d: %w", pid, initialSignalErr)
	}
	signal := func(signal unix.Signal) error {
		return sendPIDFDSignal(fd, signal, nil, unix.PIDFD_SIGNAL_PROCESS_GROUP)
	}
	return waitForProcessGroupExit(ctx, pid, deadline, func() error {
		return probeLinuxProcessGroupExit(ctx, deadline, pid, anchor, initialLeaderPresent, signal)
	})
}

func containmentDeadline(ctx context.Context) time.Time {
	deadline := time.Now().Add(containmentCloseDeadline)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		return contextDeadline
	}
	return deadline
}
