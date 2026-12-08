package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

// taskResultReasonError keeps a canonical terminal reason through local
// preflight failures without asking string matching to recover domain state.
type taskResultReasonError struct {
	reason protocol.TaskResultReason
	cause  error
}

func (err *taskResultReasonError) Error() string { return err.cause.Error() }

func (err *taskResultReasonError) Unwrap() error { return err.cause }

func taskResultFailure(reason protocol.TaskResultReason, cause error) error {
	if cause == nil {
		cause = errors.New(string(reason))
	}
	return &taskResultReasonError{reason: reason, cause: cause}
}

func taskResultFailureReason(cause error) (protocol.TaskResultReason, bool) {
	var typed *taskResultReasonError
	if errors.As(cause, &typed) {
		return typed.reason, true
	}
	return "", false
}

// App-owned host boundary for new Linux Pi/OpenCode executions: Preflight is read-only and must
// succeed before workspace or provider-bridge effects; BuildInvocation binds the Store callbacks.
type linuxV2NativeOwner interface {
	Preflight(context.Context, config.Config, harness.Kind, config.AgentProfile, bool) ([]string, error)
	BuildInvocation(context.Context, state.RunKey, protocol.Fence, execution.Invocation, execution.LinuxV2JournalCallbacks) (execution.Invocation, error)
	Close() error
}

type linuxV2NativeOwnerPiGroup interface {
	trustedPiProviderExtensionGroupID() uint32
}

func setTrustedPiProviderExtensionGroup(value *config.Config, owner linuxV2NativeOwner) error {
	if value == nil || owner == nil || value.Runtime.HarnessKind != config.RuntimeHarnessPi {
		return errors.New("trusted Linux Pi owner is unavailable")
	}
	groupOwner, ok := owner.(linuxV2NativeOwnerPiGroup)
	if !ok || groupOwner.trustedPiProviderExtensionGroupID() == 0 {
		return errors.New("Linux Pi owner has no trusted installed B primary group")
	}
	groupID := groupOwner.trustedPiProviderExtensionGroupID()
	if value.PiProviderExtensionGroupID != groupID {
		value.PiProviderExtensionGroupID = groupID
	}
	return nil
}

func validatePiProviderExtensionGroupID(value config.Config, trustedBGroup uint32) error {
	if trustedBGroup == 0 || value.PiProviderExtensionGroupID != trustedBGroup {
		return errors.New("trusted fixed-B primary group is unavailable")
	}
	return nil
}

type linuxV2NativeOwnerFactory func(config.Config) (linuxV2NativeOwner, error)

var defaultLinuxV2NativeOwnerFactory linuxV2NativeOwnerFactory = func(config.Config) (linuxV2NativeOwner, error) {
	return nil, errors.New("Linux v2 native owner is supported only on Linux amd64")
}

type runningRun struct {
	runLifecycle
	// inputMu serializes stdin delivery with input-related lifecycle mutations.
	// Never wait for it while holding daemon.mu.
	inputMu sync.Mutex
	// Serializes one RunKey's A-owned seed preparation with its exact pre-checkout abort;
	// owned by the active run, not a second durable workspace lock.
	linuxCloneOperationMu sync.Mutex
	// Serializes one native session Close with the durable session and process-marker evidence
	// that proves its result; never acquired while daemon.mu is held.
	nativeCloseMu         sync.Mutex
	process               Process
	nativeSession         harness.Session
	goalSession           *state.GoalSessionKey
	goalAdmission         *protocol.Admission
	linuxClone            *linuxCloneRun
	goalUsage             *harness.Usage
	goalUsageAt           time.Time
	goalCachedInputTokens int64
	goalUsageHasCached    bool
	goalUsageObservation  *state.NativeUsageObservation
	nativeDeadline        time.Time
	prepared              workspace.Prepared
	output                *agentOutput
	startFailure          error
	cleanupBlocked        bool
	// Native completion is retained locally until accounting is durably queued.
	nativeFinalResult    *harness.TaskResult
	nativeFinalWaitErr   error
	nativeFinalCloseErr  error
	nativeFinalAdmission *protocol.Admission
	nativeFinalUsage     *protocol.Usage
	outputDropWarned     bool
	stopExecution        context.CancelCauseFunc
	localLeaseDeadlineAt time.Time
	leaseSequence        uint64
}

type linuxCloneRun struct {
	mu                sync.Mutex
	workspace         linuxV2CloneWorkspace
	grant             authority.LinuxCloneGrant
	prepared          workspace.Prepared
	checkout          *authority.LinuxCloneCheckoutReceipt
	taskResult        *protocol.TaskResult
	promotionIntent   *authority.LinuxClonePromotionIntent
	promotion         *authority.LinuxClonePromotionReceipt
	promotionEligible bool
}

func requiresLinuxV2NativeOwner(kind harness.Kind) bool {
	return runtime.GOOS == "linux" && (kind == harness.KindPi || kind == harness.KindOpenCode)
}

func linuxV2RecoveryEndpoint(stateDir string, key state.RunKey) (string, error) {
	if stateDir == "" || !filepath.IsAbs(stateDir) || filepath.Clean(stateDir) != stateDir || key.RunID == "" || key.Generation <= 0 {
		return "", errors.New("Linux v2 recovery endpoint inputs are invalid")
	}
	identity := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", key.RunID, key.Generation)))
	path := filepath.Join(stateDir, "owner-"+hex.EncodeToString(identity[:])+".sock")
	if len(path) >= 100 {
		return "", errors.New("StateDir is too long for the private Linux v2 helper recovery endpoint")
	}
	return path, nil
}

func (daemon *daemon) prepareLinuxV2NativeOwner(ctx context.Context, key state.RunKey, fence protocol.Fence, kind harness.Kind, profile config.AgentProfile, providerAccess bool) (linuxV2NativeOwner, []string, error) {
	if _, err := linuxV2RecoveryEndpoint(daemon.config.StateDir, key); err != nil {
		return nil, nil, fmt.Errorf("Linux v2 native owner recovery endpoint preflight: %w", err)
	}
	if err := daemon.checkLinuxV2NativeAdmission(ctx, key, fence); err != nil {
		return nil, nil, fmt.Errorf("Linux v2 native owner admission is blocked by unresolved RunJournal ownership: %w", err)
	}
	daemon.linuxV2OwnerInitMu.Lock()
	owner := daemon.linuxV2Owner
	if owner == nil {
		factory := daemon.options.linuxV2NativeOwnerFactory
		if factory == nil {
			factory = defaultLinuxV2NativeOwnerFactory
		}
		created, err := factory(daemon.config)
		if err != nil {
			daemon.linuxV2OwnerInitMu.Unlock()
			return nil, nil, fmt.Errorf("initialize Linux v2 native owner: %w", err)
		}
		if created == nil {
			daemon.linuxV2OwnerInitMu.Unlock()
			return nil, nil, errors.New("initialize Linux v2 native owner: constructor returned nil")
		}
		daemon.linuxV2Owner = created
		owner = created
	}
	if kind == harness.KindPi {
		// This runtime-only value comes from the owner built from the strict root-installed A/B
		// config; JSON and ambient environment can never select it. Same lock before preflight.
		if err := setTrustedPiProviderExtensionGroup(&daemon.config, owner); err != nil {
			daemon.linuxV2OwnerInitMu.Unlock()
			return nil, nil, errors.Join(err, owner.Close())
		}
	}
	daemon.linuxV2OwnerInitMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	environment, err := owner.Preflight(ctx, daemon.config, kind, profile, providerAccess)
	if err != nil {
		return nil, nil, fmt.Errorf("Linux v2 native owner preflight: %w", err)
	}
	return owner, environment, nil
}

func (daemon *daemon) checkLinuxV2NativeAdmissionBeforeClaim(ctx context.Context) error {
	return daemon.withLinuxV2NativeAdmission(ctx, state.RunKey{}, func(liveOwners map[state.RunKey]protocol.Fence) error {
		return daemon.store.CheckLinuxV2NativeAdmissionBeforeClaim(daemon.now(), liveOwners)
	})
}

func (daemon *daemon) checkLinuxV2NativeAdmission(ctx context.Context, key state.RunKey, fence protocol.Fence) error {
	return daemon.withLinuxV2NativeAdmission(ctx, key, func(liveOwners map[state.RunKey]protocol.Fence) error {
		return daemon.store.CheckLinuxV2NativeAdmission(key, fence, daemon.now(), liveOwners)
	})
}

func (daemon *daemon) bindLinuxCloneReuse(ctx context.Context, key state.RunKey, fence protocol.Fence, grant authority.LinuxCloneReuseGrant) error {
	if daemon == nil || daemon.store == nil {
		return errors.New("Linux clone reuse requires the App Store")
	}
	return daemon.withLinuxV2NativeAdmission(ctx, key, func(liveOwners map[state.RunKey]protocol.Fence) error {
		_, err := daemon.store.BindLinuxCloneReuse(key, fence, grant, liveOwners)
		return err
	})
}

func (daemon *daemon) abortLinuxCloneReuseBeforeNativeStart(ctx context.Context, key state.RunKey, fence protocol.Fence, grant authority.LinuxCloneReuseGrant) error {
	if daemon == nil || daemon.store == nil {
		return errors.New("Linux clone reuse abort requires the App Store")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	_, err := daemon.store.AbortLinuxCloneReuseBeforeNativeStart(key, fence, grant)
	return err
}

// withLinuxV2NativeAdmission keeps App admission snapshots ordered with the
// Store CAS while never holding daemon.mu across status RPCs or State access.
func (daemon *daemon) withLinuxV2NativeAdmission(
	ctx context.Context,
	excludedKey state.RunKey,
	apply func(map[state.RunKey]protocol.Fence) error,
) error {
	if daemon == nil || daemon.store == nil || apply == nil {
		return errors.New("Linux v2 admission requires the App Store and check")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	boundedContext, cancel := context.WithTimeout(ctx, linuxV2AdmissionSnapshotTimeout)
	defer cancel()
	ctx = boundedContext
	if err := ctx.Err(); err != nil {
		return err
	}
	daemon.linuxV2AdmissionMu.Lock()
	defer daemon.linuxV2AdmissionMu.Unlock()
	if excludedKey != (state.RunKey{}) {
		if err := daemon.checkLinuxV2TargetAdmission(excludedKey); err != nil {
			return err
		}
	}
	liveOwners, err := daemon.linuxV2LiveOwnerFences(ctx, excludedKey)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if excludedKey != (state.RunKey{}) {
		if err := daemon.checkLinuxV2TargetAdmission(excludedKey); err != nil {
			return err
		}
	}
	return apply(liveOwners)
}

func nativeTerminalOwnedBy(active *runningRun, ownerClaim uint64) bool {
	return active != nil && active.nativeTerminalOwner && active.nativeTerminalOwnerClaim == ownerClaim
}

func (daemon *daemon) reserveNativeTerminalClaim(key state.RunKey, expected *runningRun) (uint64, bool) {
	now := daemon.localNow()
	daemon.mu.Lock()
	active := daemon.running[key]
	if expected == nil || active != expected || expected.nativeTerminalOwner || expected.cancelled || expected.terminal || expected.terminalizing != 0 ||
		(!expected.localLeaseDeadlineAt.IsZero() && !now.Before(expected.localLeaseDeadlineAt)) {
		daemon.mu.Unlock()
		return 0, false
	}
	ownerClaim, renewCancel := expected.reserveSettlementOwner()
	daemon.mu.Unlock()
	if renewCancel != nil {
		renewCancel()
	}
	return ownerClaim, true
}

// Linearizes a completed native turn with lease expiry: once WaitTurn returns terminal
// evidence, elapsed wall time alone cannot let an unclaimed watchdog replace it.
func (daemon *daemon) reserveNativeObservedTerminalClaim(key state.RunKey, expected *runningRun) (uint64, bool) {
	daemon.eventReceiptMu.Lock()
	daemon.mu.Lock()
	active := daemon.running[key]
	if expected == nil || active != expected || expected.nativeTerminalOwner || expected.cancelled || expected.terminal || expected.terminalizing != 0 {
		daemon.mu.Unlock()
		daemon.eventReceiptMu.Unlock()
		return 0, false
	}
	ownerClaim, renewCancel := expected.claimObservedSettlementOwner()
	daemon.mu.Unlock()
	daemon.eventReceiptMu.Unlock()
	if renewCancel != nil {
		renewCancel()
	}
	return ownerClaim, true
}

// Owns Adapter.Start through the returned StartTurn result: cancellation and lease expiry may
// cancel the launch context while this bit is set, but may not settle an unpublished session.
func (daemon *daemon) beginNativeStart(key state.RunKey) bool {
	now := daemon.localNow()
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	// Focused admission tests may call startGoalAdmission without a runningRun;
	// production assignment paths always install one.
	if active == nil {
		return true
	}
	if active.nativeStartInFlight || active.cancelled || active.stale || active.terminal || active.terminalizing != 0 ||
		(!active.localLeaseDeadlineAt.IsZero() && !now.Before(active.localLeaseDeadlineAt)) {
		return false
	}
	active.beginNativeStartPublication()
	return true
}

// Makes the adapter result visible without releasing start ownership: the caller releases it
// only after cancellation, lease loss, or StartTurn has settled.
func (daemon *daemon) publishNativeStartResult(key state.RunKey, session harness.Session, sessionKey state.GoalSessionKey, admission protocol.Admission, prepared workspace.Prepared) {
	if isNilHarnessSession(session) {
		session = nil
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active == nil || session == nil {
		return
	}
	active.publishNativeStartResult(session, sessionKey, admission, prepared)
}

func (daemon *daemon) finishNativeStartPublication(key state.RunKey) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if active := daemon.running[key]; active != nil {
		active.endNativeStartPublication()
	}
}

// Lets terminal or usage evidence durably observed during StartTurn keep settlement ownership
// after the lease watchdog fires: only a TaskResult may replace the stale lease outcome.
func (daemon *daemon) transferNativeStartTerminal(key state.RunKey, expected *runningRun, session harness.Session) bool {
	daemon.eventReceiptMu.Lock()
	defer daemon.eventReceiptMu.Unlock()
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active != expected || active.nativeSession != session || !active.nativeStartInFlight || active.nativeTerminalOwner || active.terminal || active.terminalizing != 0 {
		return false
	}
	terminalObserved := active.nativeStartTerminalObserved
	usageObserved := active.goalUsageObservation != nil || active.goalUsage != nil
	if !terminalObserved && !usageObserved {
		return false
	}
	active.transferNativeStartTerminal(terminalObserved)
	active.claimStartedSettlementOwner()
	return true
}

func (daemon *daemon) nativeStartTerminalOwnerClaim(key state.RunKey, expected *runningRun) (uint64, bool) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.running[key] != expected || expected == nil || !expected.nativeStartTerminalOwner || !nativeTerminalOwnedBy(expected, expected.nativeTerminalOwnerClaim) {
		return 0, false
	}
	return expected.nativeTerminalOwnerClaim, true
}

// releaseNativeTerminalOwner is idempotent because terminal delivery, stale
// recovery, and run release can converge on the same native completion.
func (daemon *daemon) releaseNativeTerminalOwner(key state.RunKey, expected *runningRun, ownerClaim uint64) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active != expected || !nativeTerminalOwnedBy(active, ownerClaim) {
		return
	}
	active.releaseSettlementOwner()
}

func (daemon *daemon) finalizeConclusiveNativeTerminalOwner(key state.RunKey, expected *runningRun, ownerClaim uint64) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active != expected || !nativeTerminalOwnedBy(active, ownerClaim) {
		return
	}
	active.finalizeConclusiveSettlement()
}

func processDetails(process Process) (int, string, error) {
	if isNilProcess(process) {
		return 0, "", errors.New("process does not expose a persistent identity")
	}
	pid, identity := process.ProcessDetails()
	if pid > 0 && identity != "" {
		return pid, identity, nil
	}
	return 0, "", errors.New("process does not expose a persistent identity")
}

func (daemon *daemon) processDetailsAlreadyRecorded(key state.RunKey, pid int, identity string) (bool, error) {
	if daemon.store == nil {
		return false, nil
	}
	journal, err := daemon.store.LoadJournal(key)
	if state.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return journal.PID == pid && journal.ProcessIdentity == identity && !journal.StartedAt.IsZero(), nil
}

func isNilInterfaceValue(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func isNilProcess(process Process) bool { return isNilInterfaceValue(process) }

func isNilHarnessSession(session harness.Session) bool { return isNilInterfaceValue(session) }

// Intentionally separate from legacy initialInput: a native harness receives the broker
// capability out of band, never through a persisted prompt or process environment.
func goalProviderAccess(profile config.AgentProfile, access *protocol.ProviderAccess) (*protocol.ProviderAccess, error) {
	if access == nil {
		return nil, nil
	}
	if !profile.ProviderAccess {
		return nil, errors.New("agent profile does not allow provider access")
	}
	copy := *access
	copy.Grants = make([]protocol.ProviderGrant, len(access.Grants))
	for index, grant := range access.Grants {
		copy.Grants[index] = grant
		copy.Grants[index].Operations = append([]string(nil), grant.Operations...)
	}
	return &copy, nil
}

func (daemon *daemon) runningRun(key state.RunKey) *runningRun {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	return daemon.running[key]
}

func (daemon *daemon) liveNativeUsageSettlementOwns(key state.RunKey) bool {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active == nil || (!active.nativeUsageRetryPending && !active.nativeUsageRetryInFlight && !active.nativeUsageRetryExhausted) {
		return false
	}
	return nativeTerminalOwnedBy(active, active.nativeUsageRetryOwnerClaim)
}

func (daemon *daemon) writeInputBounded(ctx context.Context, active *runningRun, process Process, input []byte) error {
	writeContext, cancelWrite := context.WithCancel(ctx)
	result := make(chan error, 1)
	go func() {
		result <- process.WriteInputContext(writeContext, input)
	}()
	// The writer goroutine has exactly one owner: this call. Every return joins
	// it after cancelling the write context, and the runner's WriteInputContext
	// closes the stdin write end on cancellation, so a pipe-blocked write
	// unwinds instead of outliving the timeout or the caller's context.
	join := func(err error) error {
		cancelWrite()
		<-result
		return err
	}
	timer := daemon.timer(inputWriteTimeout)
	defer timer.Stop()
	select {
	case err := <-result:
		cancelWrite()
		return err
	case <-ctx.Done():
		cancelWrite()
		if err := <-result; err != nil {
			return ctx.Err()
		}
		// The caller's cancellation raced a completed write; the bytes were
		// delivered, so the input must not be reported as failed.
		return nil
	case <-timer.Chan():
		var stopExecution context.CancelCauseFunc
		var key state.RunKey
		daemon.mu.Lock()
		stopExecution = active.stopExecution
		for candidate, current := range daemon.running {
			if current == active {
				key = candidate
				break
			}
		}
		daemon.mu.Unlock()
		if daemon.log != nil {
			daemon.log.Warn("input_write_timeout", "run_id", key.RunID, "generation", key.Generation, "bytes", len(input))
		}
		if stopExecution != nil {
			stopExecution(errInputWriteTimeout)
		}
		return join(errInputWriteTimeout)
	}
}

func (daemon *daemon) recordGenericProcessExit(key state.RunKey, expected *runningRun, process Process, pid int, identity string, stopped bool) bool {
	daemon.mu.Lock()
	if daemon.running[key] != expected || expected.process != process {
		daemon.mu.Unlock()
		return false
	}
	if expected.markProcessExited(process) {
		delete(daemon.cleanupRetry, key)
	}
	if expected.recordProcessStop(process, pid, identity, stopped) {
		delete(daemon.cleanupRetry, key)
	}
	daemon.mu.Unlock()
	if !stopped {
		daemon.retainUnknownGoalLaunchWorkspace(key)
	}
	return true
}

// Restores usual exit cleanup for a Process exposed with a Start error; deliberately outside
// workers, and its marker was saved before this watcher so recovery can stop the unresolved child.
func (daemon *daemon) watchFailedStartProcess(ctx, finalizationContext context.Context, key state.RunKey, process Process) {
	completion, ok := process.(processResultCompletion)
	if !ok {
		// A custom Process without a completion witness cannot be waited without creating an
		// unowned goroutine; its persisted identity stays as the recovery authority.
		return
	}
	resultDone := completion.ResultDone()
	if resultDone == nil {
		return
	}
	finish := func() {
		result := process.Wait()
		daemon.waitForRunResultWithContext(finalizationContext, key, &result)
	}
	select {
	case <-ctx.Done():
		select {
		case <-resultDone:
			finish()
		case <-finalizationContext.Done():
		}
	case <-resultDone:
		finish()
	}
}

func (daemon *daemon) stopAll() {
	daemon.mu.Lock()
	processes := make([]Process, 0, len(daemon.running))
	for _, run := range daemon.running {
		run.markCancelled()
		if run.cancel != nil {
			run.cancel()
		}
		if run.process != nil {
			processes = append(processes, run.process)
		}
	}
	daemon.mu.Unlock()
	// Failed Ready-barrier cleanup has no worker waiting on the native session.
	// Give it one bounded in-process retry before the store becomes unavailable.
	daemon.retryBlockedNativeSessionCloses()
	for _, process := range processes {
		daemon.terminateProcessBounded(process, 0)
	}
}

// Makes shutdown independent of a Process that fails to honour its cancellation context; the
// runner still owns physical reaping, and the persisted marker remains for recovery.
func (daemon *daemon) terminateProcessBounded(process Process, grace time.Duration) {
	if process == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTerminateLimit)
	defer cancel()
	done := make(chan struct{}, 1)
	go func() {
		_ = process.Terminate(ctx, grace)
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
