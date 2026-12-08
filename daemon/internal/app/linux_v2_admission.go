package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func (daemon *daemon) linuxV2LaunchPhasePendingFor(key state.RunKey) bool {
	if daemon == nil {
		return false
	}
	daemon.linuxV2LaunchPhaseMu.Lock()
	pending := daemon.linuxV2LaunchPhaseOwner != (state.RunKey{}) && daemon.linuxV2LaunchPhaseOwner != key
	daemon.linuxV2LaunchPhaseMu.Unlock()
	return pending
}

// acquireLinuxV2LaunchPhase serializes only the pre-RELEASE launch phase for
// new native runs; waiters keep their Control claims and stop before their
// local lease safety margin.
func (daemon *daemon) acquireLinuxV2LaunchPhase(ctx context.Context, key state.RunKey, claim protocol.ClaimResponse) (func(), error) {
	if daemon == nil || ctx == nil || key.RunID == "" || key.Generation <= 0 {
		return nil, errors.New("Linux v2 launch phase requires a context and exact RunKey")
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := daemon.linuxV2ClaimLeaseRemaining(key, claim)
		if remaining <= leaseSafetyMargin {
			return nil, errLeaseDeadlineReached
		}

		daemon.linuxV2LaunchPhaseMu.Lock()
		if daemon.linuxV2LaunchPhaseOwner == (state.RunKey{}) {
			done := make(chan struct{})
			daemon.linuxV2LaunchPhaseOwner = key
			daemon.linuxV2LaunchPhaseDone = done
			daemon.linuxV2LaunchPhaseMu.Unlock()

			var releaseOnce sync.Once
			return func() {
				releaseOnce.Do(func() {
					daemon.linuxV2LaunchPhaseMu.Lock()
					if daemon.linuxV2LaunchPhaseOwner == key && daemon.linuxV2LaunchPhaseDone == done {
						daemon.linuxV2LaunchPhaseOwner = state.RunKey{}
						daemon.linuxV2LaunchPhaseDone = nil
						close(done)
					}
					daemon.linuxV2LaunchPhaseMu.Unlock()
				})
			}, nil
		}
		if daemon.linuxV2LaunchPhaseOwner == key {
			daemon.linuxV2LaunchPhaseMu.Unlock()
			return nil, errors.New("RunKey already owns the Linux v2 launch phase")
		}
		done := daemon.linuxV2LaunchPhaseDone
		daemon.linuxV2LaunchPhaseMu.Unlock()
		if done == nil {
			return nil, errors.New("Linux v2 launch phase owner has no completion signal")
		}

		timer := daemon.timer(remaining - leaseSafetyMargin)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-done:
			timer.Stop()
		case <-timer.Chan():
			timer.Stop()
			return nil, errLeaseDeadlineReached
		}
	}
}

// withLinuxV2EffectReadyTarget rechecks the exact current claim immediately
// before an A-owned Git effect without holding any daemon lock during effect.
func (daemon *daemon) withLinuxV2EffectReadyTarget(ctx context.Context, key state.RunKey, fence protocol.Fence, effect func() error) error {
	if daemon == nil || daemon.store == nil || ctx == nil || effect == nil {
		return errors.New("Linux v2 effect boundary requires a context and effect")
	}
	if daemon.recoveryOnly {
		return errors.New("containment-only recovery cannot create a Linux clone promotion ref")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := daemon.checkLinuxV2NativeAdmission(ctx, key, fence); err != nil {
		return fmt.Errorf("recheck exact Linux v2 target lease before A-owned effect: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return effect()
}

// linuxV2RunEligibleLocked reports whether active has an active, non-terminal,
// non-cancelled claim with no pending failure or close-retry state.
// Callers must hold daemon.mu.
func linuxV2RunEligibleLocked(active *runningRun) bool {
	return active != nil && active.claimed && !active.cancelled && !active.stale &&
		active.cancelCommandID == "" && active.nativeCancelCommandID == "" && !active.nativeCancelTerminalObserved &&
		active.nativeCancelTerminateErr == nil && !active.nativeStartTerminalObserved && !active.nativeStartLeaseExpired &&
		!active.terminal && active.terminalizing == 0 && !active.leaseRenewalClosed &&
		!active.nativeUsageRenewalBlocked && !active.processExited && active.processStopWitness == nil &&
		active.processFinalizeOwner == nil && !active.nativeCloseRetryRequired && !active.nativeCloseRetrying &&
		active.startFailure == nil
}

// linuxV2LiveOwnerEligibleLocked reports whether active is a live native owner
// eligible for admission-snapshot verification. Callers must hold daemon.mu.
func linuxV2LiveOwnerEligibleLocked(active *runningRun, localNow time.Time) bool {
	return linuxV2RunEligibleLocked(active) && !isNilHarnessSession(active.nativeSession) &&
		!active.localLeaseDeadlineAt.IsZero() && localNow.Add(leaseSafetyMargin).Before(active.localLeaseDeadlineAt)
}

// checkLinuxV2TargetAdmission rejects local cancellation, shutdown, terminal
// ownership, and an expired local claim before an exact Store check or effect
// CAS without carrying daemon.mu into State.
func (daemon *daemon) checkLinuxV2TargetAdmission(key state.RunKey) error {
	if key.RunID == "" || key.Generation <= 0 {
		return errors.New("Linux v2 target admission requires an exact RunKey")
	}
	now := daemon.localNow()
	daemon.mu.Lock()
	active := daemon.running[key]
	if active == nil {
		daemon.mu.Unlock()
		return errors.New("Linux v2 target RunKey is no longer owned by this App")
	}
	deadline := active.localLeaseDeadlineAt
	blocked := !linuxV2RunEligibleLocked(active) || active.nativeTerminalOwner || active.nativeStartTerminalOwner
	daemon.mu.Unlock()
	if blocked {
		return errors.New("Linux v2 target RunKey is cancelled, stale, terminalizing, or otherwise unavailable")
	}
	if deadline.IsZero() || !now.Add(leaseSafetyMargin).Before(deadline) {
		return fmt.Errorf("Linux v2 target local lease is expired or within its safety margin: %w", errLeaseDeadlineReached)
	}
	return nil
}

// linuxV2LiveOwnerFences includes only exact process owners still owned by this
// App whose local lease is unexpired and whose helper independently proves its
// pidfds, lease ACK, commit, and completed RELEASE.
func (daemon *daemon) linuxV2LiveOwnerFences(ctx context.Context, excludedKey state.RunKey) (map[state.RunKey]protocol.Fence, error) {
	type candidate struct {
		key     state.RunKey
		active  *runningRun
		process Process
		session harness.Session
	}
	candidates := make([]candidate, 0)
	localNow := daemon.localNow()
	daemon.mu.Lock()
	for key, active := range daemon.running {
		if key == excludedKey || !linuxV2LiveOwnerEligibleLocked(active, localNow) {
			continue
		}
		candidates = append(candidates, candidate{
			key: key, active: active, process: active.process, session: active.nativeSession,
		})
	}
	daemon.mu.Unlock()

	liveOwners := make(map[state.RunKey]protocol.Fence, len(candidates))
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		journal, err := daemon.store.LoadJournal(candidate.key)
		if err != nil {
			return nil, fmt.Errorf("read in-memory Linux v2 owner journal %s/%d: %w", candidate.key.RunID, candidate.key.Generation, err)
		}
		if journal.RuntimeID != daemon.runtimeID || journal.ClaimedRuntimeEpoch != daemon.runtimeEpoch ||
			journal.ContainmentAuthority == nil || journal.ContainmentAuthority.Version != authority.SupervisorVersionV2 ||
			journal.ContainmentAuthority.OwnerKind != authority.OwnerKindLinuxHelper || journal.ContainmentAuthority.StopReceipt != nil ||
			journal.ContainmentHandoff != nil || journal.ContainmentCgroup == nil || journal.ContainmentCgroup.Helper == nil ||
			journal.ContainmentCgroup.Gate == nil || !journal.ContainmentCgroup.LauncherGrantPossible ||
			journal.ContainmentCgroup.AbortProof != nil || journal.ContainmentCgroup.PreGateStopReceipt != nil ||
			journal.ContainmentCgroupReleaseProof != nil || journal.ContainmentCgroupPreGateReleaseProof != nil ||
			journal.ContainmentUnproven || journal.TerminalState != "" || journal.TerminalVerdict != "" ||
			journal.NativeUsageRecoveryRequired || journal.LinuxCloneAbortPending || journal.LinuxCloneAbortProof != nil ||
			journal.LinuxCloneCleanupPending || journal.LinuxCloneCleanupIntent != nil ||
			journal.LinuxCloneTargetRemovalProof != nil || journal.LinuxCloneCleanupProof != nil || journal.LeaseToken == "" ||
			!journal.LeaseExpiresAt.After(daemon.now().Add(leaseSafetyMargin)) || !journal.HasProcessDetails() {
			return nil, fmt.Errorf("in-memory Linux v2 owner %s/%d does not match an active committed Journal", candidate.key.RunID, candidate.key.Generation)
		}
		switch journal.LocalState {
		case "claimed", "running", "paused", "waiting_for_input":
		default:
			return nil, fmt.Errorf("in-memory Linux v2 owner %s/%d is not in an active lease state", candidate.key.RunID, candidate.key.Generation)
		}
		pid, identity, err := linuxV2AdmissionTargetDetails(candidate.process, candidate.session)
		if err != nil || pid != journal.PID || identity != journal.ProcessIdentity ||
			pid != journal.ContainmentAuthority.TargetPID || identity != journal.ContainmentAuthority.TargetIdentity {
			return nil, errors.Join(fmt.Errorf("in-memory Linux v2 owner %s/%d differs from its exact Journal target", candidate.key.RunID, candidate.key.Generation), err)
		}
		liveStatusReader, ok := candidate.process.(linuxV2AdmissionStatusReader)
		if !ok && !isNilHarnessSession(candidate.session) {
			liveStatusReader, ok = candidate.session.(linuxV2AdmissionStatusReader)
		}
		if !ok {
			return nil, fmt.Errorf("in-memory Linux v2 owner %s/%d has no production liveness status API", candidate.key.RunID, candidate.key.Generation)
		}
		statusContext, cancel := context.WithTimeout(ctx, linuxV2AdmissionStatusTimeout)
		status, statusErr := liveStatusReader.LinuxV2LiveOwnerStatus(statusContext)
		cancel()
		if statusErr != nil {
			return nil, fmt.Errorf("verify in-memory Linux v2 owner %s/%d liveness: %w", candidate.key.RunID, candidate.key.Generation, statusErr)
		}
		helper := *journal.ContainmentCgroup.Helper
		if status.RunKey != candidate.key || status.Fence != journal.Fence() ||
			!status.Target.Equal(authority.LinuxCgroupProcessIdentity{PID: pid, Identity: identity}) ||
			!status.Helper.Equal(helper) || status.Helper.Validate() != nil || status.Target.Validate() != nil ||
			status.Helper.PID != journal.ContainmentAuthority.SupervisorPID ||
			status.Helper.Identity != journal.ContainmentAuthority.SupervisorIdentity ||
			!status.HelperPIDFDLive || !status.TargetPIDFDLive || status.LeaseSequence == 0 || !status.LeaseLive ||
			status.OwnerLost || !status.CommitAcknowledged || status.StopRequested || status.StopAttempted ||
			!status.ReleaseAttempted || !status.ReleaseSucceeded || status.ReleaseInFlight || status.ReleaseUncertain || status.Terminal {
			return nil, fmt.Errorf("in-memory Linux v2 owner %s/%d is not a proven live committed-and-released owner", candidate.key.RunID, candidate.key.Generation)
		}

		currentLocalNow := daemon.localNow()
		daemon.mu.Lock()
		current := daemon.running[candidate.key]
		stillActive := current == candidate.active && linuxV2LiveOwnerEligibleLocked(current, currentLocalNow)
		currentProcess := Process(nil)
		currentSession := harness.Session(nil)
		if stillActive {
			currentProcess = current.process
			currentSession = current.nativeSession
		}
		daemon.mu.Unlock()
		if !stillActive || isNilProcess(currentProcess) && isNilHarnessSession(currentSession) {
			return nil, fmt.Errorf("in-memory Linux v2 owner %s/%d changed during admission snapshot", candidate.key.RunID, candidate.key.Generation)
		}
		currentPID, currentIdentity, currentErr := linuxV2AdmissionTargetDetails(currentProcess, currentSession)
		if currentErr != nil || currentPID != pid || currentIdentity != identity {
			return nil, errors.Join(fmt.Errorf("in-memory Linux v2 owner %s/%d changed its process identity during admission snapshot", candidate.key.RunID, candidate.key.Generation), currentErr)
		}
		liveOwners[candidate.key] = journal.Fence()
	}
	return liveOwners, nil
}

func (daemon *daemon) confirmLinuxV2LiveRelease(ctx context.Context, key state.RunKey, fence protocol.Fence) error {
	if key.RunID == "" || key.Generation <= 0 || fence.Generation != key.Generation {
		return errors.New("Linux v2 RELEASE confirmation requires the exact RunKey fence")
	}
	return daemon.withLinuxV2NativeAdmission(ctx, state.RunKey{}, func(liveOwners map[state.RunKey]protocol.Fence) error {
		if observed, ok := liveOwners[key]; !ok || observed != fence {
			return errors.New("returned Linux v2 native session has no exact live lease-ACKed RELEASE proof")
		}
		return nil
	})
}

func linuxV2AdmissionTargetDetails(process Process, session harness.Session) (int, string, error) {
	if !isNilProcess(process) {
		return processDetails(process)
	}
	staged, ok := session.(harness.StagedSession)
	if !ok || isNilHarnessSession(session) {
		return 0, "", errors.New("live Linux v2 native session does not expose its process identity")
	}
	pid, identity := staged.ProcessDetails()
	if pid <= 0 || strings.TrimSpace(identity) == "" {
		return 0, "", errors.New("live Linux v2 native session identity is incomplete")
	}
	return pid, identity, nil
}

// mergeEnvironmentOverrides removes ambient values for every explicitly
// trusted key before appending the root-config-derived B environment so an
// allowlisted A HOME/XDG entry never competes with B's fixed paths.
func mergeEnvironmentOverrides(environment, overrides []string) ([]string, error) {
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, entry := range overrides {
		key, _, found := strings.Cut(entry, "=")
		if !found || key == "" || strings.ContainsRune(entry, '\x00') {
			return nil, errors.New("trusted native environment override is invalid")
		}
		if _, dup := overrideKeys[key]; dup {
			return nil, fmt.Errorf("trusted native environment overrides duplicate %q", key)
		}
		overrideKeys[key] = struct{}{}
	}
	merged := make([]string, 0, len(environment)+len(overrides))
	for _, entry := range environment {
		key, _, found := strings.Cut(entry, "=")
		if !found {
			return nil, errors.New("native environment entry is invalid")
		}
		if _, replaced := overrideKeys[key]; !replaced {
			merged = append(merged, entry)
		}
	}
	return append(merged, overrides...), nil
}
