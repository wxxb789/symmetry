package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/platform"
)

type startRun struct {
	runner     Runner
	ctx        context.Context
	invocation Invocation
	writes     RecorderFuncs
	program    string
	startedAt  time.Time
	pipes      *startPipes

	started          *startedProcess
	attachFailureErr error
	markerPersisted  *atomic.Bool
}

func (run *startRun) launchStarted(command *exec.Cmd, linuxV2Requested bool) (*Process, error) {
	invocation := run.invocation
	if linuxV2Requested && run.runner.launchProcess == nil {
		run.pipes.Close()
		return nil, errors.New("Linux v2 process launcher is unavailable; direct process fallback is forbidden")
	}
	var err error
	if run.runner.launchProcess != nil {
		run.started, err = run.runner.launchProcess(run.ctx, command, invocation, run.pipes.stdinRead, run.pipes.stdoutWrite, run.pipes.stderrWrite)
		if run.started != nil && run.started.closeLinuxV2Containment == nil {
			configureStartedHandoff(run.started, run.writes)
		}
		if err != nil && (!errors.Is(err, errNativeProcessLauncherUnavailable) || linuxV2Requested) {
			if run.started == nil {
				run.pipes.Close()
				return nil, fmt.Errorf("start %q: %w", invocation.Program, err)
			}
			return run.fail(fmt.Errorf("start %q: %w", invocation.Program, err), err)
		}
		if err == nil && run.started == nil {
			run.pipes.Close()
			return nil, fmt.Errorf("start %q: native launcher returned no process", invocation.Program)
		}
	}
	if run.started == nil {
		if linuxV2Requested {
			run.pipes.Close()
			return nil, errors.New("Linux v2 process launch did not produce an owned process; direct process fallback is forbidden")
		}
		if err := command.Start(); err != nil {
			run.pipes.Close()
			return nil, fmt.Errorf("start %q: %w", invocation.Program, err)
		}
		containment, identity, attachErr := run.runner.attach(command.Process)
		run.started = legacyStartedProcess(command, containment, identity)
		if attachErr != nil {
			wrappedErr := fmt.Errorf("contain process tree for %q: %w", run.program, attachErr)
			if !canPersistRetainedAttachFailure(containment, identity) {
				return run.fail(wrappedErr, wrappedErr)
			}
			// A retained, retryable containment owner has enough identity and
			// authority to enter the normal persistence fence before cleanup. This
			// is required for Linux initial-scan failures, where Close must retain
			// an unresolved owner for restart recovery.
			run.attachFailureErr = wrappedErr
		}
	}
	return nil, nil
}

func (run *startRun) fail(startErr, containmentErr error) (*Process, error) {
	return cleanupFailedStartStarted(
		run.started,
		run.pipes.stdinRead,
		run.pipes.stdinWrite,
		run.pipes.stdoutRead,
		run.pipes.stdoutWrite,
		run.pipes.stderrRead,
		run.pipes.stderrWrite,
		run.startedAt,
		startErr,
		containmentErr,
	)
}

func (run *startRun) persist() (*Process, error) {
	started := run.started
	containment := started.containment
	started.persistContainmentUnproven = run.writes.PersistContainmentUnproven
	provider, hasAuthorityProvider := containment.(platform.ContainmentAuthorityProvider)
	if err := installContainmentUnprovenCallback(started, run.markerPersisted); err != nil {
		return run.fail(fmt.Errorf("install containment uncertainty observer: %w", err), nil)
	}
	authorityCapable := hasAuthorityProvider
	if capability, ok := containment.(platform.ContainmentAuthorityCapability); ok && !capability.ContainmentAuthorityAvailable() {
		authorityCapable = false
	}
	if started.containmentHandoff != nil {
		if process, err := run.commitHandoff(); process != nil || err != nil {
			return process, err
		}
	} else if authorityCapable && run.writes.PersistProcessWithAuthority != nil {
		if process, err := run.persistAtomicAuthority(provider); process != nil || err != nil {
			return process, err
		}
	} else {
		if process, err := run.persistLegacyIdentity(provider, authorityCapable); process != nil || err != nil {
			return process, err
		}
	}
	if run.markerPersisted.Load() {
		if err := installContainmentUnprovenCallback(started, run.markerPersisted); err != nil {
			return run.fail(fmt.Errorf("persist containment uncertainty: %w", err), nil)
		}
	}
	if capability, ok := containment.(platform.ContainmentAuthorityCapability); ok && !capability.ContainmentAuthorityAvailable() {
		// A legacy/noop containment owner has no independently releasable
		// authority. Its local Close still proves the owned tree stopped, but it
		// cannot produce the durable supervisor receipt used by the real helper.
		// Do not turn the absence of that optional authority into a process
		// failure when the daemon supplies the receipt callback unconditionally.
		started.persistStopReceipt = nil
		started.stopReceiptRequired = false
	}
	if run.attachFailureErr != nil {
		return run.fail(run.attachFailureErr, run.attachFailureErr)
	}
	return nil, nil
}

func (run *startRun) commitHandoff() (*Process, error) {
	started := run.started
	run.bindStopReceiptPersistence()
	commitAt := run.startedAt
	if !started.containmentHandoffStartedAt.IsZero() {
		commitAt = started.containmentHandoffStartedAt
	}
	if err := run.runner.commitStartedHandoff(started, commitAt); err != nil {
		return run.fail(fmt.Errorf("commit supervisor handoff: %w", err), nil)
	}
	if err := run.runner.waitForCommitResumeBarrier(run.ctx, started); err != nil {
		return run.fail(fmt.Errorf("wait for commit/resume barrier: %w", err), nil)
	}
	run.markerPersisted.Store(true)
	if started.closeLinuxV2Containment == nil {
		if value, err := started.containmentHandoff.ToSupervisor(); err == nil {
			cloned := value.Clone()
			started.containmentAuthority = &cloned
		}
	}
	return nil, nil
}

func (run *startRun) persistAtomicAuthority(provider platform.ContainmentAuthorityProvider) (*Process, error) {
	started := run.started
	value := provider.ContainmentAuthority()
	run.bindStopReceiptPersistence()
	if value == nil {
		const message = "containment authority is unavailable after process launch"
		started.containmentAuthorityUncertain = true
		return run.fail(errors.New(message), errors.New(message))
	}
	// Freeze the post-authority cleanup contract before the callback: it may return
	// an error after its durable rename, and both outcomes must stay retryable.
	cloned := value.Clone()
	started.containmentAuthorityUncertain = true
	started.containmentAuthority = &cloned
	started.persistProcessWithAuthority = run.writes.PersistProcessWithAuthority
	callbackAuthority := cloned.Clone()
	if persistErr := run.writes.PersistProcessWithAuthority(started.pid, started.identity, &callbackAuthority); persistErr != nil {
		return run.fail(fmt.Errorf("persist process and containment authority: %w", persistErr), nil)
	}
	started.containmentAuthorityUncertain = false
	run.markerPersisted.Store(true)
	return nil, nil
}

func (run *startRun) persistLegacyIdentity(provider platform.ContainmentAuthorityProvider, authorityCapable bool) (*Process, error) {
	started := run.started
	if run.writes.PersistProcess != nil {
		if persistErr := run.writes.PersistProcess(started.pid, started.identity); persistErr != nil {
			return run.fail(fmt.Errorf("persist process identity: %w", persistErr), nil)
		}
		run.markerPersisted.Store(true)
	}
	run.bindStopReceiptPersistence()
	if authorityCapable && run.writes.PersistProcessAuthority != nil {
		value := provider.ContainmentAuthority()
		// Freeze the cleanup contract before the legacy callback: it may error after its
		// atomic rename, and either outcome must keep the receipt/release fence.
		started.containmentAuthorityUncertain = true
		if value == nil {
			const message = "containment authority is unavailable after process marker persistence"
			return run.fail(errors.New(message), errors.New(message))
		}
		authorityCopy := value.Clone()
		started.persistAuthority = run.writes.PersistProcessAuthority
		started.containmentAuthority = &authorityCopy
		callbackAuthority := authorityCopy.Clone()
		if persistErr := run.writes.PersistProcessAuthority(started.pid, started.identity, &callbackAuthority); persistErr != nil {
			return run.fail(fmt.Errorf("persist process containment authority: %w", persistErr), nil)
		}
		started.containmentAuthorityUncertain = false
		run.markerPersisted.Store(true)
	}
	return nil, nil
}

func (run *startRun) bindStopReceiptPersistence() {
	_, hasStopReceiptProvider := run.started.containment.(platform.ContainmentStopReceiptProvider)
	_, hasAuthorityProvider := run.started.containment.(platform.ContainmentAuthorityProvider)
	if hasStopReceiptProvider || hasAuthorityProvider {
		run.started.persistStopReceipt = run.writes.PersistContainmentStopReceipt
		run.started.stopReceiptRequired = run.writes.PersistContainmentStopReceipt != nil
	}
}

func (run *startRun) armInitialLease() (*Process, error) {
	started := run.started
	initialLeaseDeadline, initialLeaseRequested, deadlineErr := run.runner.initialLeaseDeadline(run.invocation)
	if deadlineErr != nil {
		return run.fail(deadlineErr, nil)
	}
	if !initialLeaseRequested {
		return nil, nil
	}
	if started.renewLinuxV2Lease != nil {
		if run.invocation.InitialLeaseSequence == 0 {
			return run.fail(errors.New("initial containment lease sequence is missing"), nil)
		}
		if err := started.renewLinuxV2Lease(run.ctx, initialLeaseDeadline, run.invocation.InitialLeaseSequence); err != nil {
			return run.fail(fmt.Errorf("arm initial Linux v2 containment lease: %w", err), nil)
		}
		if err := run.runner.waitForLeaseArmedResumeBarrier(run.ctx, started); err != nil {
			return run.fail(fmt.Errorf("wait for lease-armed/resume barrier: %w", err), nil)
		}
	} else if renewer, ok := started.containment.(platform.ContainmentLeaseRenewer); ok && renewer.LeaseRenewalAvailable() {
		if run.invocation.InitialLeaseSequence == 0 {
			return run.fail(errors.New("initial containment lease sequence is missing"), nil)
		}
		if err := renewer.RenewLease(initialLeaseDeadline, run.invocation.InitialLeaseSequence); err != nil {
			return run.fail(fmt.Errorf("arm initial containment lease: %w", err), nil)
		}
		if err := run.runner.waitForLeaseArmedResumeBarrier(run.ctx, started); err != nil {
			return run.fail(fmt.Errorf("wait for lease-armed/resume barrier: %w", err), nil)
		}
	}
	return nil, nil
}

func (run *startRun) resumeTarget() (*Process, error) {
	if run.started.resume == nil {
		return nil, nil
	}
	if err := run.ctx.Err(); err != nil {
		return run.fail(fmt.Errorf("execution context cancelled before process resume: %w", err), nil)
	}
	if err := run.started.resume(); err != nil {
		return run.fail(fmt.Errorf("resume process %q: %w", run.program, err), nil)
	}
	return nil, nil
}

func (run *startRun) deliverInitialInput(sink Sink) (*Process, error) {
	// These ends belong only to the child after launch. Closing them here is
	// essential: otherwise the readers would never observe EOF.
	run.pipes.closeChildEnds()

	process := newProcessFromStarted(run.started, sink, run.startedAt, run.pipes.stdinWrite, nil)
	process.outputDrainTimeout = run.runner.outputDrainTimeout
	process.start(run.pipes.stdoutRead, run.pipes.stderrRead, run.ctx)

	if len(run.invocation.InitialInput) > 0 {
		if err := process.WriteInputContext(run.ctx, run.invocation.InitialInput); err != nil {
			return cleanupAfterInputSetupFailure(process, fmt.Errorf("write initial input: %w", err), "initial input")
		}
	}
	if run.invocation.CloseInputAfterInitial {
		if err := process.CloseInput(); err != nil {
			return cleanupAfterInputSetupFailure(process, fmt.Errorf("close initial input: %w", err), "initial input close")
		}
	}
	return process, nil
}

func configureStartedHandoff(started *startedProcess, writes RecorderFuncs) {
	if started == nil || started.containmentHandoff == nil {
		return
	}
	if started.commitSupervisorHandoff == nil {
		started.commitSupervisorHandoff = writes.CommitSupervisorHandoff
	}
	if started.recordSupervisorHandoffStopReceipt == nil {
		started.recordSupervisorHandoffStopReceipt = writes.RecordSupervisorHandoffStopReceipt
	}
	if started.clearSupervisorHandoff == nil {
		started.clearSupervisorHandoff = writes.ClearSupervisorHandoff
	}
}

// commitStartedHandoff is the only transition that permits a suspended target
// to resume. A callback error is unknown, so the exact same handoff and launch
// timestamp are retried once; unresolved state remains owned for recovery.
func (runner Runner) commitStartedHandoff(started *startedProcess, startedAt time.Time) error {
	if started == nil || started.containmentHandoff == nil {
		return nil
	}
	expected := started.containmentHandoff.Clone()
	started.containmentHandoffCommitUnknown = true
	callback := started.commitSupervisorHandoff
	if callback == nil {
		return errors.New("supervisor handoff commit callback is required; atomic process persistence cannot substitute for commit")
	}
	firstErr := callback(expected.Clone(), startedAt)
	if firstErr != nil {
		if retryErr := callback(expected.Clone(), startedAt); retryErr != nil {
			return errors.Join(firstErr, retryErr)
		}
	}
	started.containmentHandoffCommitUnknown = false
	started.containmentHandoffCommitted = true
	return nil
}

// waitForCommitResumeBarrier is an opt-in crash-witness seam. It is disabled
// unless both marker paths are supplied, and it never changes the ordinary
// production lifecycle. The reached marker is created only after durable
// commit; lease arming and target resume remain behind the release marker.
func (runner Runner) waitForCommitResumeBarrier(ctx context.Context, started *startedProcess) error {
	return runner.waitForResumeBarrier(
		ctx,
		started,
		"commit/resume",
		commitResumeBarrierReachedEnvironment,
		commitResumeBarrierReleaseEnvironment,
		false,
	)
}

// waitForLeaseArmedResumeBarrier is an opt-in crash-witness seam after the
// helper accepted the initial lease and before the suspended target resumes.
func (runner Runner) waitForLeaseArmedResumeBarrier(ctx context.Context, started *startedProcess) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	return runner.waitForResumeBarrier(
		ctx,
		started,
		"lease-armed/resume",
		leaseArmedResumeBarrierReachedEnvironment,
		leaseArmedResumeBarrierReleaseEnvironment,
		true,
	)
}

func (runner Runner) waitForResumeBarrier(ctx context.Context, started *startedProcess, phase, reachedEnvironment, releaseEnvironment string, leaseArmed bool) error {
	if os.Getenv(resumeBarrierWitnessGateEnvironment) != "1" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s barrier cancelled: %w", phase, err)
	}
	reachedPath, reachedConfigured := os.LookupEnv(reachedEnvironment)
	releasePath, releaseConfigured := os.LookupEnv(releaseEnvironment)
	if !reachedConfigured && !releaseConfigured {
		return nil
	}
	if reachedConfigured != releaseConfigured {
		return fmt.Errorf("%s barrier requires both %s and %s", phase, reachedEnvironment, releaseEnvironment)
	}
	reachedPath = strings.TrimSpace(reachedPath)
	releasePath = strings.TrimSpace(releasePath)
	if reachedPath == "" || releasePath == "" {
		return fmt.Errorf("%s barrier marker paths must not be empty", phase)
	}
	if filepath.Clean(reachedPath) == filepath.Clean(releasePath) {
		return fmt.Errorf("%s barrier marker paths must be distinct", phase)
	}
	if err := assertResumeBarrierPathAbsent(reachedPath); err != nil {
		return fmt.Errorf("validate reached marker %q: %w", reachedPath, err)
	}
	if err := assertResumeBarrierPathAbsent(releasePath); err != nil {
		return fmt.Errorf("validate release marker %q: %w", releasePath, err)
	}

	marker := fmt.Sprintf(
		"pid=%d\ntarget_pid=%d\ntime=%s\nlease_armed=%t\n",
		os.Getpid(),
		resumeBarrierTargetPID(started),
		time.Now().UTC().Format(time.RFC3339Nano),
		leaseArmed,
	)
	if err := publishResumeBarrierMarker(reachedPath, []byte(marker)); err != nil {
		return fmt.Errorf("publish reached marker %q: %w", reachedPath, err)
	}

	deadline := time.NewTimer(resumeBarrierTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(resumeBarrierPollInterval)
	defer poll.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s barrier cancelled: %w", phase, err)
		}
		if err := resumeBarrierReleaseState(releasePath); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("observe %s barrier release marker %q: %w", phase, releasePath, err)
		}
		select {
		case <-deadline.C:
			return fmt.Errorf("%s barrier release marker %q did not appear within %s", phase, releasePath, resumeBarrierTimeout)
		case <-ctx.Done():
			return fmt.Errorf("%s barrier cancelled: %w", phase, ctx.Err())
		case <-poll.C:
		}
	}
}

func resumeBarrierReleaseState(path string) error {
	_, err := os.Lstat(path)
	return err
}

func resumeBarrierTargetPID(started *startedProcess) int {
	if started == nil || started.containmentHandoff == nil {
		return 0
	}
	return started.containmentHandoff.TargetPID
}

var errInitialLeaseDeadlineExpired = errors.New("initial containment lease deadline has elapsed")

func (runner Runner) currentTime() time.Time {
	if runner.now != nil {
		return runner.now()
	}
	return time.Now()
}

func (runner Runner) initialLeaseDeadline(invocation Invocation) (time.Duration, bool, error) {
	if !invocation.InitialLeaseDeadlineAt.IsZero() {
		remaining := invocation.InitialLeaseDeadlineAt.Sub(runner.currentTime())
		if remaining <= 0 {
			return 0, true, errInitialLeaseDeadlineExpired
		}
		return remaining, true, nil
	}
	if invocation.InitialLeaseDeadline > 0 {
		return invocation.InitialLeaseDeadline, true, nil
	}
	return 0, false, nil
}

// cleanupAfterInputSetupFailure retains the post-start Process even when the
// bounded termination completes, because PersistProcess may already have
// committed a marker that its caller must compare-and-clear.
func cleanupAfterInputSetupFailure(process *Process, inputErr error, operation string) (*Process, error) {
	terminationContext, cancel := context.WithTimeout(context.Background(), defaultTerminationGrace)
	terminationErr := process.Terminate(terminationContext, 0)
	cancel()
	if terminationErr != nil {
		return process, errors.Join(inputErr, fmt.Errorf("terminate after %s failure: %w", operation, terminationErr))
	}
	return process, inputErr
}

func (runner Runner) configure(command *exec.Cmd) error {
	if runner.configureProcess != nil {
		return runner.configureProcess(command)
	}
	return platform.ConfigureProcess(command)
}

func (runner Runner) attach(process *os.Process) (platform.Containment, string, error) {
	if runner.attachProcess != nil {
		return runner.attachProcess(process)
	}
	return platform.AttachProcess(process)
}

// canPersistRetainedAttachFailure recognizes the narrow partial-attachment
// contract that is safe to journal before cleanup. A non-empty identity alone
// is insufficient: the retained owner must expose both the uncertainty
// observer and a retryable containment authority, which excludes identity or
// process-group-anchor capture failures.
func canPersistRetainedAttachFailure(containment platform.Containment, identity string) bool {
	if containment == nil || identity == "" {
		return false
	}
	if _, ok := containment.(containmentUnprovenCallbackSetter); !ok {
		return false
	}
	retryer, ok := containment.(platform.ContainmentCloseRetryer)
	return ok && retryer.ContainmentCloseRetryable()
}

func installContainmentUnprovenCallback(started *startedProcess, markerReady *atomic.Bool) error {
	if started == nil || started.containment == nil || started.persistContainmentUnproven == nil {
		return nil
	}
	setter, ok := started.containment.(containmentUnprovenCallbackSetter)
	if !ok {
		return nil
	}
	var mutex sync.Mutex
	persisted := false
	callback := func() error {
		mutex.Lock()
		defer mutex.Unlock()
		if persisted {
			return nil
		}
		if markerReady != nil && !markerReady.Load() {
			return errContainmentMarkerPending
		}
		if err := started.persistContainmentUnproven(started.pid, started.identity); err != nil {
			return err
		}
		persisted = true
		return nil
	}
	started.containmentUnprovenCallback = callback
	if err := setter.SetContainmentUnprovenCallback(callback); err != nil && !errors.Is(err, errContainmentMarkerPending) {
		return err
	}
	return nil
}

func legacyStartedProcess(command *exec.Cmd, containment platform.Containment, identity string) *startedProcess {
	return &startedProcess{
		command:     command,
		pid:         command.Process.Pid,
		identity:    identity,
		containment: containment,
		wait: func() (int, error) {
			err := command.Wait()
			code := -1
			if command.ProcessState != nil {
				code = command.ProcessState.ExitCode()
			}
			return code, err
		},
		kill: command.Process.Kill,
	}
}

// cleanupFailedStartStarted hands physical cleanup to Process so an
// indeterminate shutdown keeps its original process handle and is still reaped
// by one owner.
func cleanupFailedStartStarted(
	started *startedProcess,
	stdinRead, stdinWrite, stdoutRead, stdoutWrite, stderrRead, stderrWrite *os.File,
	startedAt time.Time,
	startErr error,
	containmentErr error,
) (*Process, error) {
	// Do not expose pre-persistence output to the caller's sink. The cleanup
	// Process still drains the pipes and owns the child wait.
	closeFiles(stdinRead, stdoutWrite, stderrWrite)
	var process *Process
	cleanupSink := SinkFunc(func(_ context.Context, event Event) error {
		if len(event.Data) > 0 && process != nil {
			process.recordOutputTruncated()
		}
		return nil
	})
	process = newProcessFromStarted(
		started,
		cleanupSink,
		startedAt,
		stdinWrite,
		nil,
	)
	process.recordContainmentError(containmentErr)
	process.start(stdoutRead, stderrRead, context.Background())

	cleanupContext, cancel := context.WithTimeout(context.Background(), defaultTerminationGrace+time.Second)
	terminationErr := process.Terminate(cleanupContext, 0)
	cancel()
	return process, errors.Join(startErr, terminationErr)
}
