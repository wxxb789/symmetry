//go:build linux

package platform

import (
	"errors"
	"fmt"
	"os"
	"time"
)

type descendantScanEvent struct {
	Sequence    uint64
	Phase       string
	FailureKind string
}

type descendantScanObserver func(descendantScanEvent) error

func (group *processGroup) setDescendantScanObserver(observer descendantScanObserver) error {
	if group == nil || observer == nil {
		return errors.New("descendant scan observer is unavailable")
	}
	group.mutex.Lock()
	defer group.mutex.Unlock()
	if group.monitorDone != nil {
		return errors.New("descendant scan observer must be installed before the monitor starts")
	}
	group.descendantScanObserver = observer
	return nil
}

func (group *processGroup) pauseDescendantMonitoringUntilResume() error {
	if group == nil {
		return errors.New("process-group monitor is unavailable")
	}
	group.mutex.Lock()
	defer group.mutex.Unlock()
	if group.monitorDone != nil {
		return errors.New("descendant monitoring must be paused before startup")
	}
	group.pauseDescendantMonitoring = true
	return nil
}

func (group *processGroup) resumeDescendantMonitoring() error {
	if group == nil {
		return errors.New("process-group monitor is unavailable")
	}
	group.mutex.Lock()
	resume := group.monitorResume
	started := group.monitorDone != nil
	sealed := group.descendantScanSealed || group.monitorSealRequested
	group.mutex.Unlock()
	if sealed {
		return errors.New("descendant monitor is irreversibly sealed")
	}
	if !started || resume == nil {
		return errors.New("descendant monitor is not running")
	}
	group.monitorResumeOnce.Do(func() { close(resume) })
	return nil
}

func (group *processGroup) monitorReaders() (func(int) (linuxProcessStat, error), func(int) ([]int, error)) {
	group.mutex.Lock()
	defer group.mutex.Unlock()
	return group.monitorReadStat, group.monitorReadChildren
}

type descendantMonitorTerminalReason uint8

const (
	descendantMonitorTerminalNone descendantMonitorTerminalReason = iota
	descendantMonitorTerminalCleanLeaderAbsent
	descendantMonitorTerminalScanFailure
	descendantMonitorTerminalObservedEscape
	descendantMonitorTerminalOwnerStop
	descendantMonitorTerminalSealed
)

type descendantMonitorScanResult struct {
	leaderPresent   bool
	scanErr         error
	stopped         bool
	terminalReason  descendantMonitorTerminalReason
	pauseMonitoring bool
	sealMonitoring  bool
}

// endsMonitor reports whether a scan result ends the monitor goroutine. It
// must stay exactly the predicate monitorDescendants evaluates at each of its
// scan-result returns: waitForInitialDescendantScan joins monitorDone when the
// initial result satisfies it, so a disjunct here that the monitor's returns
// do not share (or the reverse) would either let the barrier return before the
// monitor's final writes or wait for a monitor that keeps running.
func (result descendantMonitorScanResult) endsMonitor() bool {
	return result.stopped || result.sealMonitoring || result.terminalReason == descendantMonitorTerminalScanFailure ||
		result.terminalReason == descendantMonitorTerminalObservedEscape
}

func (reason descendantMonitorTerminalReason) String() string {
	switch reason {
	case descendantMonitorTerminalCleanLeaderAbsent:
		return "leader_absent"
	case descendantMonitorTerminalScanFailure:
		return "scan_failure"
	case descendantMonitorTerminalObservedEscape:
		return "observed_escape"
	case descendantMonitorTerminalOwnerStop:
		return "owner_stop"
	case descendantMonitorTerminalSealed:
		return "sealed"
	default:
		return "none"
	}
}

// leaderVanishedDuringScan reports whether a scan failed only because the
// anchored leader was reaped between its stat read and its children read. That
// is the same observation as a leader absent when the scan starts. A present
// leader, an identity change, or any other read error remains a fail-closed
// scan failure.
func leaderVanishedDuringScan(pid int, anchor linuxProcessGroupAnchor, scanErr error, readStat func(int) (linuxProcessStat, error)) bool {
	if !errors.Is(scanErr, os.ErrNotExist) {
		return false
	}
	present, err := observeLinuxProcessGroupLeaderWithReader(pid, anchor, readStat)
	return err == nil && !present
}

func (group *processGroup) assertDescendantScanSealed() error {
	if err := group.assertDescendantScanSealedLocally(); err != nil {
		return err
	}
	group.mutex.Lock()
	observer := group.descendantScanObserver
	sequence := group.descendantScanSequence
	group.mutex.Unlock()
	if observer == nil {
		return nil
	}
	return observer(descendantScanEvent{Sequence: sequence, Phase: "assert_sealed"})
}

func (group *processGroup) assertDescendantScanSealedLocally() error {
	if group == nil {
		return fmt.Errorf("%w: descendant scan owner is unavailable", ErrLinuxDescendantContainmentUnproven)
	}
	group.mutex.Lock()
	sealed := group.descendantScanSealed && group.descendantScanCleanLocked()
	done := group.monitorDone
	group.mutex.Unlock()
	if done != nil && !channelClosedV2(done) {
		sealed = false
	}
	if !sealed {
		return fmt.Errorf("%w: no exact clean descendant scan seal is available", ErrLinuxDescendantContainmentUnproven)
	}
	return nil
}

func (group *processGroup) sealDescendantScan(seal func() (uint64, error)) error {
	if group == nil {
		return fmt.Errorf("%w: descendant scan owner is unavailable", ErrLinuxDescendantContainmentUnproven)
	}
	group.scanSealMutex.Lock()
	defer group.scanSealMutex.Unlock()
	group.mutex.Lock()
	alreadySealed := group.descendantScanSealed
	group.mutex.Unlock()
	if alreadySealed {
		return nil
	}
	sequence, err := seal()
	if err != nil || sequence == 0 {
		return err
	}
	group.mutex.Lock()
	afterSeal := group.afterDescendantScanSeal
	group.mutex.Unlock()
	if afterSeal != nil {
		afterSeal(sequence)
	}
	return nil
}

func (group *processGroup) sealDescendantScanAfterMonitorStop() error {
	return group.sealDescendantScan(func() (uint64, error) {
		group.mutex.Lock()
		sequence := group.descendantScanSequence
		observer := group.descendantScanObserver
		done := group.monitorDone
		clean := group.descendantScanCleanLocked()
		group.mutex.Unlock()
		if sequence == 0 {
			// Pre-resume aborts with no scan do not invent one or a stop receipt.
			return 0, nil
		}
		if done == nil || !channelClosedV2(done) {
			return 0, fmt.Errorf("%w: descendant monitor has not irreversibly stopped", ErrLinuxDescendantContainmentUnproven)
		}
		if !clean {
			return 0, fmt.Errorf("%w: final descendant scan is not clean", ErrLinuxDescendantContainmentUnproven)
		}
		group.mutex.Lock()
		group.descendantSealPending = true
		group.mutex.Unlock()
		if observer != nil {
			event := descendantScanEvent{Sequence: sequence, Phase: "seal"}
			if err := observer(event); err != nil {
				firstErr := err
				if retryErr := observer(event); retryErr != nil {
					return 0, errors.Join(fmt.Errorf("persist exact descendant scan seal: %w", firstErr), fmt.Errorf("replay descendant scan seal: %w", retryErr))
				}
			}
		}
		group.mutex.Lock()
		if group.descendantScanSequence != sequence || group.descendantScanCompletedSequence != sequence ||
			group.descendantScanInFlight || group.descendantScanLost || group.escapedDescendant != nil {
			group.mutex.Unlock()
			return 0, fmt.Errorf("%w: descendant scan changed before seal acknowledgement", ErrLinuxDescendantContainmentUnproven)
		}
		group.descendantScanSealed = true
		group.descendantSealPending = false
		group.recoverySealSequence = sequence
		group.mutex.Unlock()
		return sequence, nil
	})
}

func (group *processGroup) sealOwnerLossScanAfterStop() error {
	return group.sealDescendantScan(func() (uint64, error) {
		group.mutex.Lock()
		previousSequence := group.descendantScanCompletedSequence
		clean := group.ownerLossSealPendingRecovery && group.physicalStopProven && group.descendantScanCleanLocked()
		anchor := group.anchor
		done := group.monitorDone
		readStat := group.monitorReadStat
		if readStat == nil {
			readStat = readLinuxProcessStat
		}
		group.mutex.Unlock()
		if !clean {
			return 0, fmt.Errorf("%w: no clean helper scan is available for owner-loss stop", ErrLinuxDescendantContainmentUnproven)
		}
		if done == nil || !channelClosedV2(done) {
			return 0, fmt.Errorf("%w: helper descendant monitor has not joined", ErrLinuxDescendantContainmentUnproven)
		}
		if previousSequence == ^uint64(0) {
			return 0, fmt.Errorf("%w: descendant scan sequence exhausted", ErrLinuxDescendantContainmentUnproven)
		}
		present, err := observeLinuxProcessGroupLeaderWithReader(anchor.pid, anchor, readStat)
		if err != nil {
			return 0, fmt.Errorf("%w: final helper leader observation after owner loss: %w", ErrLinuxDescendantContainmentUnproven, err)
		}
		if present {
			return 0, fmt.Errorf("%w: helper target remained present after owner-loss stop", ErrLinuxDescendantContainmentUnproven)
		}
		sequence := previousSequence + 1
		group.mutex.Lock()
		if !group.ownerLossSealPendingRecovery || !group.physicalStopProven || group.descendantScanCompletedSequence != previousSequence ||
			group.descendantScanLost || group.escapedDescendant != nil || group.descendantScanInFlight {
			group.mutex.Unlock()
			return 0, fmt.Errorf("%w: helper scan changed before owner-loss seal", ErrLinuxDescendantContainmentUnproven)
		}
		group.descendantScanSequence = sequence
		group.descendantScanCompletedSequence = sequence
		group.descendantScanCompleted = true
		group.descendantScanSealed = true
		group.ownerLossSealPendingRecovery = false
		group.recoverySealSequence = sequence
		group.mutex.Unlock()
		return sequence, nil
	})
}

func (group *processGroup) descendantScanSealSequence() uint64 {
	if group == nil {
		return 0
	}
	group.mutex.Lock()
	defer group.mutex.Unlock()
	return group.recoverySealSequence
}

func (group *processGroup) startDescendantMonitor() {
	if group == nil || !group.anchorCaptured {
		return
	}
	group.mutex.Lock()
	if group.monitorDone != nil || group.descendantScanSealed {
		group.mutex.Unlock()
		return
	}
	group.monitorStop = make(chan struct{})
	group.monitorDone = make(chan struct{})
	group.monitorInitialScanDone = make(chan struct{})
	group.monitorScanRequest = make(chan chan descendantMonitorScanResult, 1)
	group.monitorResume = make(chan struct{})
	group.escapeObserved = make(chan struct{})
	if group.monitorReadStat == nil {
		group.monitorReadStat = readLinuxProcessStat
	}
	if group.monitorReadChildren == nil {
		group.monitorReadChildren = readLinuxProcessChildren
	}
	done := group.monitorDone
	sealForTest := group.sealCleanScanForTesting
	group.mutex.Unlock()
	go group.monitorDescendants()
	if sealForTest {
		go func() {
			<-done
			group.mutex.Lock()
			sealRequested := group.monitorSealRequested
			group.mutex.Unlock()
			if sealRequested {
				_ = group.sealDescendantScanAfterMonitorStop()
			}
		}()
	}
}

// waitForInitialDescendantScan prevents the caller from reaping the process
// before the monitor has observed the first process-tree state. Tests and
// explicit recovery owners may continue to start the monitor asynchronously;
// the launch boundary alone must wait for this barrier.
func (group *processGroup) waitForInitialDescendantScan(deadline time.Time) error {
	if group == nil || group.monitorInitialScanDone == nil {
		return fmt.Errorf("%w: initial descendant scan is unavailable", ErrLinuxDescendantContainmentUnproven)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("%w: initial descendant scan deadline elapsed", ErrLinuxDescendantContainmentUnproven)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-group.monitorInitialScanDone:
	case <-timer.C:
		return fmt.Errorf("%w: initial descendant scan did not complete before deadline", ErrLinuxDescendantContainmentUnproven)
	}
	group.mutex.Lock()
	initialResult := group.initialScanResult
	uncertain := group.containmentUnprovenObservedLocked()
	complete := group.initialScanComplete
	group.mutex.Unlock()
	if !complete {
		return fmt.Errorf("%w: initial descendant scan did not publish a result", ErrLinuxDescendantContainmentUnproven)
	}
	if initialResult.endsMonitor() && group.monitorDone != nil {
		// An initial scan that ends the monitor (a clean leader-absent
		// proof, a scan failure, an observed escape or a seal) must be
		// joined before this barrier returns success: the monitor's
		// deferred completion write and its close(monitorDone) happen
		// after it signals the initial scan, so the scan result alone
		// does not order those writes before the caller's reads. On
		// deadline expiry the join returns the containment error
		// instead, unless the monitor has already exited — the recheck
		// below joins it.
		select {
		case <-group.monitorDone:
		case <-timer.C:
			// The timer may have expired while the initial scan
			// wait was completing; a monitor that has exited since
			// must still be joined instead of being reported as a
			// deadline failure.
			select {
			case <-group.monitorDone:
			default:
				return fmt.Errorf("%w: initial descendant monitor did not stop before deadline", ErrLinuxDescendantContainmentUnproven)
			}
		}
	}
	if initialResult.scanErr != nil {
		return initialResult.scanErr
	}
	if uncertain {
		return fmt.Errorf("%w: initial descendant scan observed unresolved containment", ErrLinuxDescendantContainmentUnproven)
	}
	return nil
}

// recordDescendantMonitorTerminalReason publishes the first reason the monitor
// terminated for. Every writer runs inside the monitor goroutine and writes
// before monitorDone closes, so a reader that has observed monitorDone reads a
// terminal reason that can no longer change.
func (group *processGroup) recordDescendantMonitorTerminalReason(reason descendantMonitorTerminalReason) descendantMonitorTerminalReason {
	group.mutex.Lock()
	defer group.mutex.Unlock()
	if group.monitorTerminalReason == descendantMonitorTerminalNone {
		group.monitorTerminalReason = reason
	}
	return group.monitorTerminalReason
}

func (group *processGroup) descendantMonitorTerminalResult() (descendantMonitorScanResult, error) {
	group.mutex.Lock()
	reason := group.monitorTerminalReason
	group.mutex.Unlock()
	result := descendantMonitorScanResult{stopped: true, terminalReason: reason}
	if reason == descendantMonitorTerminalCleanLeaderAbsent {
		return result, nil
	}
	if reason == descendantMonitorTerminalSealed {
		return result, fmt.Errorf("%w: descendant monitor is irreversibly sealed", ErrLinuxDescendantContainmentUnproven)
	}
	if reason == descendantMonitorTerminalNone {
		return result, fmt.Errorf("%w: descendant monitor exited before final scan", ErrLinuxDescendantContainmentUnproven)
	}
	return result, fmt.Errorf("%w: descendant monitor terminated before final scan (%s)", ErrLinuxDescendantContainmentUnproven, reason)
}

func (group *processGroup) cleanDescendantTerminalProof(result descendantMonitorScanResult) (bool, string) {
	group.mutex.Lock()
	defer group.mutex.Unlock()
	if result.terminalReason == descendantMonitorTerminalCleanLeaderAbsent &&
		group.descendantScanCompleted &&
		!group.descendantScanLost &&
		group.escapedDescendant == nil {
		return true, ""
	}
	return false, fmt.Sprintf(
		"terminal_reason=%s scan_completed=%t scan_lost=%t observed_escape=%t",
		result.terminalReason,
		group.descendantScanCompleted,
		group.descendantScanLost,
		group.escapedDescendant != nil,
	)
}

// stopDescendantMonitor asks the monitor to stop and waits for it to publish
// the reason it terminated for. The monitor owns that write (see
// monitorDescendants), so this request only decides the recorded outcome when
// the monitor had not reached a terminal observation of its own: a leader
// proven absent after a clean descendant scan keeps that proof even when the
// stop request arrives while the scan that observed it is still finishing.
func (group *processGroup) stopDescendantMonitor(deadline time.Time) error {
	if group == nil || group.monitorStop == nil {
		return nil
	}
	group.monitorStopOnce.Do(func() { close(group.monitorStop) })
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("%w: descendant monitor stop deadline elapsed", ErrLinuxDescendantContainmentUnproven)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-group.monitorDone:
		return nil
	case <-timer.C:
		// The timer may have expired while the monitor was exiting; a
		// monitor that has exited since must still be joined instead of
		// being reported as a deadline failure.
		select {
		case <-group.monitorDone:
			return nil
		default:
			return fmt.Errorf("%w: descendant monitor did not stop before deadline", ErrLinuxDescendantContainmentUnproven)
		}
	}
}

func (group *processGroup) prepareDescendantMonitorForOwnerLoss(deadline time.Time) error {
	if group == nil {
		return fmt.Errorf("%w: process-group owner is unavailable", ErrLinuxDescendantContainmentUnproven)
	}
	monitorErr := group.stopDescendantMonitor(deadline)
	group.mutex.Lock()
	clean := group.descendantScanCleanLocked()
	sealed := group.descendantScanSealed
	if clean {
		group.skipNextDescendantScan = true
		group.ownerLossSealPendingRecovery = !sealed
	} else {
		group.descendantScanLost = true
	}
	group.mutex.Unlock()
	if monitorErr != nil {
		return monitorErr
	}
	if !clean {
		return fmt.Errorf("%w: owner loss interrupted descendant observation", ErrLinuxDescendantContainmentUnproven)
	}
	return nil
}

func (group *processGroup) signalInitialScanComplete() {
	if group == nil || group.monitorInitialScanDone == nil {
		return
	}
	group.monitorInitialScanDoneOnce.Do(func() { close(group.monitorInitialScanDone) })
}

func (group *processGroup) monitorDescendants() {
	defer func() {
		group.mutex.Lock()
		group.initialScanComplete = true
		group.mutex.Unlock()
		group.signalInitialScanComplete()
		close(group.monitorDone)
	}()
	scan := func() descendantMonitorScanResult {
		group.mutex.Lock()
		sequence := group.descendantScanSequence + 1
		observer := group.descendantScanObserver
		group.descendantScanInFlight = true
		group.mutex.Unlock()

		persist := func(phase, failureKind string) error {
			if observer == nil {
				return nil
			}
			return observer(descendantScanEvent{Sequence: sequence, Phase: phase, FailureKind: failureKind})
		}
		recordUnproven := func(kind string, reason descendantMonitorTerminalReason, scanLost bool) error {
			persistErr := persist("unproven", kind)
			group.mutex.Lock()
			if scanLost {
				group.descendantScanLost = true
			}
			group.mutex.Unlock()
			group.recordDescendantMonitorTerminalReason(reason)
			group.markContainmentUnproven(scanLost)
			group.mutex.Lock()
			group.descendantScanInFlight = false
			group.mutex.Unlock()
			return persistErr
		}
		fail := func(kind string, cause error, reason descendantMonitorTerminalReason) descendantMonitorScanResult {
			persistErr := recordUnproven(kind, reason, true)
			if persistErr != nil {
				cause = errors.Join(cause, fmt.Errorf("persist descendant scan uncertainty: %w", persistErr))
			}
			if cause == nil {
				cause = ErrLinuxDescendantContainmentUnproven
			}
			return descendantMonitorScanResult{scanErr: cause, terminalReason: reason}
		}
		complete := func() (string, error, bool, bool) {
			if err := persist("clean", ""); err != nil {
				return "clean_ack_failure", fmt.Errorf("persist clean descendant scan: %w", err), false, false
			}
			if err := persist("retire", ""); err != nil {
				return "clean_retire_ack_failure", fmt.Errorf("retire clean descendant scan fence: %w", err), false, false
			}
			group.mutex.Lock()
			group.descendantScanSequence = sequence
			group.descendantScanCompletedSequence = sequence
			group.descendantScanInFlight = false
			afterCleanScan := group.afterCleanScan
			sealAfterCleanScan := group.sealAfterCleanScan
			if !group.closeCompleted {
				group.descendantScanCompleted = true
			}
			group.mutex.Unlock()
			pause := afterCleanScan != nil && afterCleanScan(sequence)
			seal := sealAfterCleanScan != nil && sealAfterCleanScan(sequence)
			if seal {
				group.mutex.Lock()
				group.monitorSealRequested = true
				group.mutex.Unlock()
				group.recordDescendantMonitorTerminalReason(descendantMonitorTerminalSealed)
			}
			return "", nil, pause, seal
		}
		completeLeaderAbsent := func() descendantMonitorScanResult {
			group.mutex.Lock()
			uncertain := !group.descendantScanCompleted || group.containmentUnprovenObservedLocked()
			group.mutex.Unlock()
			if uncertain {
				cause := fmt.Errorf("%w: leader disappeared before a complete descendant scan", ErrLinuxDescendantContainmentUnproven)
				return fail("leader_absent_before_clean_scan", cause, descendantMonitorTerminalScanFailure)
			}
			failureKind, err, pause, seal := complete()
			if err != nil {
				return fail(failureKind, err, descendantMonitorTerminalScanFailure)
			}
			reason := group.recordDescendantMonitorTerminalReason(descendantMonitorTerminalCleanLeaderAbsent)
			return descendantMonitorScanResult{stopped: true, terminalReason: reason, pauseMonitoring: pause, sealMonitoring: seal}
		}
		if sequence == 0 {
			return fail("scan_sequence_exhausted", errors.New("descendant scan sequence exhausted"), descendantMonitorTerminalScanFailure)
		}
		if err := persist("begin", ""); err != nil {
			return fail("pre_scan_ack_failure", fmt.Errorf("persist descendant scan fence: %w", err), descendantMonitorTerminalScanFailure)
		}
		group.mutex.Lock()
		group.descendantScanSequence = sequence
		group.mutex.Unlock()

		readStat, readChildren := group.monitorReaders()
		present, err := observeLinuxProcessGroupLeaderWithReader(group.pid, group.anchor, readStat)
		if err != nil {
			return fail("leader_stat_failure", err, descendantMonitorTerminalScanFailure)
		}
		if !present {
			return completeLeaderAbsent()
		}
		escaped, scanErr := captureLinuxEscapedDescendantsWithReaders(group.pid, group.anchor, readStat, readChildren)
		if scanErr != nil {
			if group.recordEscapedDescendant(escaped) {
				cause := fmt.Errorf("%w: descendant escaped during an incomplete scan: %v", ErrLinuxDescendantContainmentUnproven, scanErr)
				return fail("observed_escape", cause, descendantMonitorTerminalObservedEscape)
			}
			if leaderVanishedDuringScan(group.pid, group.anchor, scanErr, readStat) {
				return completeLeaderAbsent()
			}
			return fail("descendant_scan_failure", scanErr, descendantMonitorTerminalScanFailure)
		}
		if group.recordEscapedDescendant(escaped) {
			reason := group.recordDescendantMonitorTerminalReason(descendantMonitorTerminalObservedEscape)
			if err := recordUnproven("observed_escape", reason, false); err != nil {
				return descendantMonitorScanResult{leaderPresent: true, scanErr: fmt.Errorf("%w: persist observed escape: %w", ErrLinuxDescendantContainmentUnproven, err), terminalReason: reason}
			}
			return descendantMonitorScanResult{leaderPresent: true, terminalReason: reason}
		}
		failureKind, err, pause, seal := complete()
		if err != nil {
			return fail(failureKind, err, descendantMonitorTerminalScanFailure)
		}
		return descendantMonitorScanResult{leaderPresent: true, pauseMonitoring: pause, sealMonitoring: seal}
	}
	initial := scan()
	group.mutex.Lock()
	group.initialScanResult = initial
	group.initialScanComplete = true
	group.mutex.Unlock()
	group.signalInitialScanComplete()
	if initial.endsMonitor() {
		return
	}
	group.mutex.Lock()
	periodicEnabled := !group.pauseDescendantMonitoring
	periodicInterval := containmentDescendantMonitorInterval
	if group.descendantScanObserver != nil {
		periodicInterval = containmentDurableScanInterval
	}
	resumeChannel := (<-chan struct{})(nil)
	if !periodicEnabled {
		resumeChannel = group.monitorResume
	}
	group.mutex.Unlock()
	var ticker *time.Ticker
	var tickerChannel <-chan time.Time
	if periodicEnabled {
		ticker = time.NewTicker(periodicInterval)
		tickerChannel = ticker.C
	}
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	pausePeriodic := func() {
		if ticker != nil {
			ticker.Stop()
			ticker = nil
		}
		tickerChannel = nil
		periodicEnabled = false
		resumeChannel = nil
	}
	for {
		select {
		case <-group.monitorStop:
			// The monitor records the reason for its own exit, before the
			// deferred close of monitorDone publishes it. A scan outcome the
			// monitor already reached (a leader proven absent after a clean
			// descendant scan) is therefore never replaced by the timing of
			// the stop request: the first writer wins, and only the monitor
			// writes this field.
			group.recordDescendantMonitorTerminalReason(descendantMonitorTerminalOwnerStop)
			return
		case resultChannel := <-group.monitorScanRequest:
			result := scan()
			resultChannel <- result
			if result.endsMonitor() {
				return
			}
			if result.pauseMonitoring {
				pausePeriodic()
			}
		case <-resumeChannel:
			periodicEnabled = true
			resumeChannel = nil
			ticker = time.NewTicker(periodicInterval)
			tickerChannel = ticker.C
		case <-tickerChannel:
			if !periodicEnabled {
				continue
			}
			result := scan()
			if result.endsMonitor() {
				return
			}
			if result.pauseMonitoring {
				pausePeriodic()
			}
		}
	}
}

func (group *processGroup) requestDescendantMonitorScan(deadline time.Time) (descendantMonitorScanResult, error) {
	if group == nil || group.monitorStop == nil || group.monitorDone == nil || group.monitorScanRequest == nil {
		return descendantMonitorScanResult{}, fmt.Errorf("%w: descendant monitor is unavailable", ErrLinuxDescendantContainmentUnproven)
	}
	group.mutex.Lock()
	sealed := group.descendantScanSealed || group.monitorSealRequested
	group.mutex.Unlock()
	if sealed {
		return descendantMonitorScanResult{}, fmt.Errorf("%w: descendant monitor is irreversibly sealed", ErrLinuxDescendantContainmentUnproven)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return descendantMonitorScanResult{}, fmt.Errorf("%w: descendant monitor final scan deadline elapsed", ErrLinuxDescendantContainmentUnproven)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	resultChannel := make(chan descendantMonitorScanResult, 1)
	select {
	case group.monitorScanRequest <- resultChannel:
	case <-group.monitorDone:
		return group.descendantMonitorTerminalResult()
	case <-timer.C:
		return descendantMonitorScanResult{}, fmt.Errorf("%w: descendant monitor final scan request timed out", ErrLinuxDescendantContainmentUnproven)
	}
	select {
	case result := <-resultChannel:
		return result, nil
	case <-group.monitorDone:
		select {
		case result := <-resultChannel:
			return result, nil
		default:
			return group.descendantMonitorTerminalResult()
		}
	case <-timer.C:
		return descendantMonitorScanResult{}, fmt.Errorf("%w: descendant monitor final scan timed out", ErrLinuxDescendantContainmentUnproven)
	}
}
