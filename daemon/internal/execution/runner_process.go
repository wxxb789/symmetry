package execution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
)

func newProcessFromStarted(started *startedProcess, sink Sink, startedAt time.Time, stdin *os.File, persistStopReceipt func(int, string, authority.StopReceipt) error) *Process {
	if persistStopReceipt == nil && started != nil {
		persistStopReceipt = started.persistStopReceipt
	}
	var containmentAuthority *authority.Supervisor
	if started != nil && started.containmentAuthority != nil {
		authorityCopy := started.containmentAuthority.Clone()
		containmentAuthority = &authorityCopy
	}
	sinkContext, cancelSink := context.WithCancel(context.Background())
	process := &Process{
		PID:                                started.pid,
		Identity:                           started.identity,
		command:                            started.command,
		backend:                            started,
		sink:                               sink,
		containment:                        started.containment,
		containmentHandoff:                 cloneSupervisorHandoff(started.containmentHandoff),
		containmentHandoffCommitted:        started.containmentHandoffCommitted,
		containmentHandoffPrepareUnknown:   started.containmentHandoffPrepareUnknown,
		containmentHandoffBindUnknown:      started.containmentHandoffBindUnknown,
		containmentHandoffCommitUnknown:    started.containmentHandoffCommitUnknown,
		commitSupervisorHandoff:            started.commitSupervisorHandoff,
		recordSupervisorHandoffStopReceipt: started.recordSupervisorHandoffStopReceipt,
		clearSupervisorHandoff:             started.clearSupervisorHandoff,
		persistProcessWithAuthority:        started.persistProcessWithAuthority,
		persistAuthority:                   started.persistAuthority,
		containmentAuthority:               containmentAuthority,
		persistStopReceipt:                 persistStopReceipt,
		persistContainmentUnproven:         started.persistContainmentUnproven,
		containmentUnprovenCallback:        started.containmentUnprovenCallback,
		stopReceiptRequired:                started.stopReceiptRequired,
		containmentAuthorityUncertain:      started.containmentAuthorityUncertain,
		sinkContext:                        sinkContext,
		cancelSink:                         cancelSink,
		stdin:                              stdin,
		stdinWritePermit:                   make(chan struct{}, 1),
		events:                             make(chan Event, eventQueueCapacity),
		readersDone:                        make(chan struct{}),
		deliveryDone:                       make(chan struct{}),
		resultDone:                         make(chan struct{}),
		commandDone:                        make(chan struct{}),
		terminationDone:                    make(chan struct{}),
		outputStop:                         make(chan struct{}),
		result: Result{
			PID:       started.pid,
			StartedAt: startedAt,
		},
	}
	process.stdinWritePermit <- struct{}{}
	return process
}

func (process *Process) start(stdoutRead, stderrRead *os.File, ctx context.Context) {
	process.runContext = ctx
	process.outputReaderMutex.Lock()
	process.outputReaders = [2]*os.File{stdoutRead, stderrRead}
	process.outputReaderMutex.Unlock()
	process.readersLeft.Store(2)
	go process.readOutput(stdoutRead, Stdout)
	go process.readOutput(stderrRead, Stderr)
	go process.deliverOutput()
	go process.waitForCompletion()
	go process.terminateWhenContextCancels(ctx)
}

// WriteInput appends human input to the agent's standard input. Concurrent
// callers are serialized, preserving write order and avoiding interleaving.
func (process *Process) WriteInput(input []byte) error {
	return process.WriteInputContext(context.Background(), input)
}

// WriteInputContext appends input while allowing a caller to cancel a blocked
// pipe write. A nil result means every byte was written. Once cancellation or
// a write failure interrupts an attempted write, the input transport is closed
// permanently so a later caller cannot mistake a partial request for success.
func (process *Process) WriteInputContext(ctx context.Context, input []byte) error {
	if ctx == nil {
		return errors.New("input context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write process input: %w", err)
	}
	if len(input) == 0 {
		return nil
	}

	select {
	case <-ctx.Done():
		return fmt.Errorf("write process input: %w", ctx.Err())
	case <-process.stdinWritePermit:
	}
	defer func() { process.stdinWritePermit <- struct{}{} }()

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write process input: %w", err)
	}
	process.stdinMutex.Lock()
	stdin := process.stdin
	process.stdinMutex.Unlock()
	if stdin == nil {
		return ErrInputClosed
	}

	cancellationDone := make(chan struct{})
	cancelled := false
	stopCancellation := context.AfterFunc(ctx, func() {
		cancelled = true
		_ = process.closeInputFile(stdin)
		close(cancellationDone)
	})

	writeErr := writeAll(stdin, input)
	if !stopCancellation() {
		<-cancellationDone
	}
	if cancelled {
		return fmt.Errorf("write process input cancelled; standard input is closed: %w", errors.Join(ctx.Err(), ErrInputClosed))
	}
	if writeErr != nil {
		_ = process.closeInputFile(stdin)
		return fmt.Errorf("write process input interrupted; standard input is closed: %w", errors.Join(writeErr, ErrInputClosed))
	}
	return nil
}

// CloseInput sends EOF to the agent while allowing its remaining stdout and
// stderr output to drain. It is safe to call more than once.
func (process *Process) CloseInput() error {
	process.stdinMutex.Lock()
	stdin := process.stdin
	process.stdin = nil
	process.stdinMutex.Unlock()
	if stdin == nil {
		return nil
	}
	err := stdin.Close()
	if err != nil {
		return fmt.Errorf("close process input: %w", err)
	}
	return nil
}

// closeInputFile closes stdin only when it is still the process's active
// transport. This lets a cancellation race safely with CloseInput.
func (process *Process) closeInputFile(stdin *os.File) error {
	process.stdinMutex.Lock()
	if process.stdin != stdin {
		process.stdinMutex.Unlock()
		return nil
	}
	process.stdin = nil
	process.stdinMutex.Unlock()
	return stdin.Close()
}

func writeAll(stdin *os.File, input []byte) error {
	for len(input) > 0 {
		written, err := stdin.Write(input)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		input = input[written:]
	}
	return nil
}

// Wait waits for process exit, pipe draining, and queued sink delivery. If a
// Linux v2 cgroup stop remains unproven, it cancels delivery and returns an
// unresolved, output-truncated result instead of waiting on inherited pipe
// writers. The underlying command is waited exactly once regardless of how
// many callers use Wait concurrently.
func (process *Process) Wait() Result {
	<-process.resultDone
	process.errorMutex.Lock()
	result := process.result
	if process.containmentError != nil {
		result.ContainmentError = process.containmentError
	} else {
		result.ContainmentError = process.containmentTransientError
	}
	process.errorMutex.Unlock()
	return result
}

// ResultDone returns the completion barrier that closes after the process
// result has been finalized. A nil receiver returns a nil channel.
func (process *Process) ResultDone() <-chan struct{} {
	if process == nil {
		return nil
	}
	return process.resultDone
}

// ProcessDetails returns the restart-safe identity recorded when this process
// was started. Both values remain stable for the Process lifetime.
func (process *Process) ProcessDetails() (int, string) {
	if process == nil {
		return 0, ""
	}
	return process.PID, process.Identity
}

// DuplicateLinuxV2Peer returns a caller-owned pidfd without reopening a
// numeric PID. The launch owner serializes duplication with its own Close.
// It fails closed with errors.ErrUnsupported when the parked gate's namespace
// identity cannot be independently verified.
func (process *Process) DuplicateLinuxV2Peer() (*LinuxV2Peer, error) {
	if process == nil || process.backend == nil {
		return nil, errors.ErrUnsupported
	}
	backend := process.backend
	backend.peerMutex.Lock()
	defer backend.peerMutex.Unlock()
	if backend.duplicateLinuxV2Peer == nil {
		return nil, errors.ErrUnsupported
	}
	peer, err := backend.duplicateLinuxV2Peer()
	if err != nil {
		return nil, err
	}
	if peer == nil || peer.PIDFD == nil || peer.PID != process.PID || peer.Identity != process.Identity ||
		peer.UserNamespace.Device == 0 || peer.UserNamespace.Inode == 0 {
		if peer != nil {
			_ = peer.Close()
		}
		return nil, errors.New("Linux v2 process peer identity is unavailable")
	}
	return peer, nil
}

// LinuxV2WitnessDropStatus reads the exact helper's authenticated test-witness
// observation without exposing its Control client to App. A nil/legacy owner
// or an unavailable/malformed helper status is an error, never an empty result.
func (process *Process) LinuxV2WitnessDropStatus(ctx context.Context) (LinuxV2WitnessDropStatus, error) {
	if ctx == nil {
		return LinuxV2WitnessDropStatus{}, errors.New("Linux v2 witness status context is nil")
	}
	if process == nil || process.backend == nil {
		return LinuxV2WitnessDropStatus{}, errors.ErrUnsupported
	}
	backend := process.backend
	backend.peerMutex.Lock()
	defer backend.peerMutex.Unlock()
	if backend.linuxV2WitnessDropStatus == nil {
		return LinuxV2WitnessDropStatus{}, errors.ErrUnsupported
	}
	status, err := backend.linuxV2WitnessDropStatus(ctx)
	if err != nil {
		return LinuxV2WitnessDropStatus{}, err
	}
	validOperation := status.Operation == "stop" || status.Operation == "ack-stop-receipt" || status.Operation == "launcher-ready"
	if status.RunKey.RunID == "" || status.RunKey.Generation <= 0 || status.Fence.Generation != status.RunKey.Generation ||
		status.Helper.Validate() != nil || status.Observed && !validOperation || !status.Observed && status.Operation != "" {
		return LinuxV2WitnessDropStatus{}, errors.New("Linux v2 helper witness status is incomplete or ambiguous")
	}
	return status, nil
}

// LinuxV2LiveOwnerStatus obtains a fresh authenticated helper Status snapshot
// for this process's exact Linux v2 run. The result contains only identities
// and liveness/lease facts; no PIDFD or helper control handle escapes.
func (process *Process) LinuxV2LiveOwnerStatus(ctx context.Context) (LinuxV2LiveOwnerStatus, error) {
	if ctx == nil {
		return LinuxV2LiveOwnerStatus{}, errors.New("Linux v2 live-owner status context is nil")
	}
	if process == nil || process.backend == nil {
		return LinuxV2LiveOwnerStatus{}, errors.ErrUnsupported
	}
	backend := process.backend
	// Do not acquire peerMutex here: its Mutex.Lock is not context-aware. The
	// owner callback duplicates its own PIDFD under the owner lock and bounds
	// the authenticated Status request with ctx.
	if backend.linuxV2LiveOwnerStatus == nil {
		return LinuxV2LiveOwnerStatus{}, errors.ErrUnsupported
	}
	status, err := backend.linuxV2LiveOwnerStatus(ctx)
	if err != nil {
		return LinuxV2LiveOwnerStatus{}, err
	}
	if status.RunKey.RunID == "" || status.RunKey.Generation <= 0 || status.Fence.Generation != status.RunKey.Generation ||
		status.Helper.Validate() != nil || status.Target.Validate() != nil {
		return LinuxV2LiveOwnerStatus{}, errors.New("Linux v2 live-owner Status lacks exact run/fence process identity")
	}
	pid, identity := process.ProcessDetails()
	if status.Target.PID != pid || status.Target.Identity != identity {
		return LinuxV2LiveOwnerStatus{}, errors.New("Linux v2 live-owner target differs from the Process identity")
	}
	return status, nil
}

// LeaseRenewalAvailable reports whether the process has an independent local
// containment watchdog. Unsupported and legacy containment remains usable
// without this optional capability.
func (process *Process) LeaseRenewalAvailable() bool {
	if process == nil || process.containment == nil {
		return false
	}
	renewer, ok := process.containment.(platform.ContainmentLeaseRenewer)
	return ok && renewer.LeaseRenewalAvailable()
}

// RenewLease arms the independent containment watchdog with a relative local
// deadline. The caller owns the monotonic sequence for this process authority.
func (process *Process) RenewLease(deadline time.Duration, sequence uint64) error {
	if process == nil || process.containment == nil {
		return fmt.Errorf("%w: process containment lease is unavailable", errors.ErrUnsupported)
	}
	renewer, ok := process.containment.(platform.ContainmentLeaseRenewer)
	if !ok || !renewer.LeaseRenewalAvailable() {
		return fmt.Errorf("%w: process containment lease is unavailable", errors.ErrUnsupported)
	}
	return renewer.RenewLease(deadline, sequence)
}

// Terminate requests graceful process-tree termination, waits grace, then
// forcefully stops the remaining tree. Multiple callers share one operation;
// the first grace duration wins and all calls are otherwise idempotent.
func (process *Process) Terminate(ctx context.Context, grace time.Duration) error {
	if ctx == nil {
		return errors.New("termination context must not be nil")
	}
	process.terminationMutex.Lock()
	if !process.terminationStart {
		if process.cloneFinalizationStarted {
			done := process.cloneFinalizationDone
			process.terminationMutex.Unlock()
			return process.waitForCloneFinalization(ctx, done)
		}
		select {
		case <-process.resultDone:
			if process.backend != nil && process.backend.deferLinuxV2FinalizeUntilOutputDrain && process.backend.closeLinuxV2Containment != nil {
				// An unproven early stop publishes the process result before any
				// release attempt. Run that exact-owner retry asynchronously so this
				// caller's context still bounds Terminate while the owner remains
				// available for recovery.
				done := make(chan struct{})
				process.cloneFinalizationStarted = true
				process.cloneFinalizationDone = done
				process.terminationMutex.Unlock()
				go func() { _ = process.closeContainmentAttempt(done) }()
				return process.waitForCloneFinalization(ctx, done)
			}
			process.terminationMutex.Unlock()
			return process.closeContainmentAttempt(nil)
		default:
		}
		process.terminationStart = true
		process.terminated = true
		if process.backend != nil && process.backend.recordLinuxV2CloneOutcome != nil {
			process.backend.recordLinuxV2CloneOutcome(LinuxCloneRunOutcome{
				ExitCode: -1, Terminated: true,
				RunContextCancelled: process.runContext != nil && process.runContext.Err() != nil,
			})
		}
		process.stopOutputDelivery()
		// Closing stdin is part of termination, not post-exit cleanup. An
		// interactive child may be blocked in a read, and waiting for its exit
		// before closing this transport would make the termination barrier
		// circular when platform containment is delayed or unavailable.
		_ = process.CloseInput()
		go process.terminateTree(grace)
	}
	done := process.terminationDone
	process.terminationMutex.Unlock()

	select {
	case <-done:
		process.terminationMutex.Lock()
		terminationError := process.terminationError
		process.terminationMutex.Unlock()
		return errors.Join(terminationError, process.containmentFailure())
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (process *Process) waitForCloneFinalization(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return errors.New("Linux v2 clone finalizer has no completion signal")
	}
	select {
	case <-done:
		process.errorMutex.Lock()
		containmentError := process.containmentError
		process.errorMutex.Unlock()
		process.terminationMutex.Lock()
		terminationError := process.terminationError
		process.terminationMutex.Unlock()
		return errors.Join(containmentError, terminationError)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FinalizeContainment retries only the durable receipt/release phase after the
// process result is already final. It never waits for the child and never
// reissues physical termination. Callers that have not observed resultDone get
// an immediate error rather than creating an unbounded cleanup wait.
func (process *Process) FinalizeContainment() error {
	if process == nil {
		return errors.New("process is nil")
	}
	select {
	case <-process.resultDone:
		return process.closeContainmentAttempt(nil)
	default:
		return errors.New("process result is not complete")
	}
}

func (process *Process) readOutput(reader *os.File, stream Stream) {
	defer func() {
		if process.readersLeft.Add(-1) == 0 {
			close(process.readersDone)
		}
	}()
	defer reader.Close()

	buffer := make([]byte, readChunkSize)
	for {
		count, err := reader.Read(buffer)
		if count > 0 && !process.enqueue(stream, buffer[:count]) {
			return
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) && !process.outputDrainAbandoned.Load() {
			process.recordOutputError(fmt.Errorf("read %s: %w", stream, err))
		}
		return
	}
}

func (process *Process) enqueue(stream Stream, data []byte) bool {
	select {
	case <-process.outputStop:
		if len(data) > 0 {
			process.recordOutputTruncated()
		}
		return false
	default:
	}

	process.eventMutex.Lock()
	if process.eventsClosed {
		process.eventMutex.Unlock()
		if len(data) > 0 {
			process.recordOutputTruncated()
		}
		return false
	}
	event := Event{
		Stream:   stream,
		Sequence: process.nextSequence + 1,
		At:       time.Now().UTC(),
		Data:     append([]byte(nil), data...),
	}
	select {
	case process.events <- event:
		process.nextSequence++
		process.eventMutex.Unlock()
		if process.outputDeliveryStopped() {
			if len(data) > 0 {
				process.recordOutputTruncated()
			}
			return false
		}
		return true
	case <-process.outputStop:
		process.eventMutex.Unlock()
		if len(data) > 0 {
			process.recordOutputTruncated()
		}
		return false
	}
}

func (process *Process) closeEvents() {
	process.eventMutex.Lock()
	if !process.eventsClosed {
		process.eventsClosed = true
		close(process.events)
	}
	process.eventMutex.Unlock()
}

func (process *Process) deliverOutput() {
	defer close(process.deliveryDone)
	for {
		var event Event
		select {
		case <-process.outputStop:
			process.discardQueuedOutput()
			return
		case next, ok := <-process.events:
			if !ok {
				return
			}
			event = next
		}
		if process.outputDeliveryStopped() {
			if len(event.Data) > 0 {
				process.recordOutputTruncated()
			}
			continue
		}
		if err := process.sink.Handle(process.sinkContext, event); err != nil {
			if process.outputDeliveryStopped() {
				if len(event.Data) > 0 {
					process.recordOutputTruncated()
				}
			} else {
				process.recordSinkError(err)
			}
		}
	}
}

func (process *Process) discardQueuedOutput() {
	for {
		select {
		case event, ok := <-process.events:
			if !ok {
				return
			}
			if len(event.Data) > 0 {
				process.recordOutputTruncated()
			}
		default:
			return
		}
	}
}

func (process *Process) waitForCompletion() {
	exitCode := -1
	var waitError error
	if process.backend == nil || process.backend.wait == nil {
		waitError = errors.New("process wait backend is unavailable")
	} else {
		exitCode, waitError = process.backend.wait()
	}
	close(process.commandDone)
	_ = process.CloseInput()

	deferLinuxV2Finalization := process.backend != nil && process.backend.deferLinuxV2FinalizeUntilOutputDrain
	if deferLinuxV2Finalization {
		// A clone run must stop its cgroup promptly, but App's final-result sink
		// supplies the proposed commit needed for promotion. Keep the release and
		// Store clear for after output delivery; this stop phase issues no receipt
		// or release capability by itself.
		var stopErr error
		if process.backend.stopLinuxV2BeforeOutputDrain == nil {
			stopErr = errors.New("Linux v2 clone cgroup stop hook is unavailable")
		} else {
			stopErr = process.backend.stopLinuxV2BeforeOutputDrain()
		}
		if stopErr != nil {
			process.recordContainmentTransientError(fmt.Errorf("stop Linux v2 clone cgroup before output drain: %w", stopErr))
			process.abandonOutputDrain()
			process.waitForOutputShutdown(linuxV2OutputCloseWait)
			process.publishResult(exitCode, waitError)
			return
		}
	} else if !process.terminationRequested() {
		process.closeContainmentAttempt(nil)
	}

	if deferLinuxV2Finalization {
		drainTimeout := process.outputDrainTimeout
		if drainTimeout <= 0 {
			drainTimeout = linuxV2OutputDrainTimeout
		}
		if !process.waitForOutputDrain(drainTimeout) {
			process.abandonOutputDrain()
			process.waitForOutputShutdown(linuxV2OutputCloseWait)
		}
	} else {
		<-process.readersDone
		process.closeEvents()
		<-process.deliveryDone
	}
	process.cancelSink()
	if deferLinuxV2Finalization && process.backend.recordLinuxV2CloneOutcome != nil {
		process.backend.recordLinuxV2CloneOutcome(process.linuxCloneRunOutcome(exitCode, waitError))
	}
	if process.terminationRequested() || deferLinuxV2Finalization {
		process.closeContainmentAttempt(nil)
	}
	if process.backend != nil && process.backend.close != nil {
		process.backend.peerMutex.Lock()
		closeErr := process.backend.close()
		process.backend.duplicateLinuxV2Peer = nil
		process.backend.peerMutex.Unlock()
		if err := closeErr; err != nil {
			// The containment receipt/release boundary is independent from local
			// process-handle cleanup. Keep this failure observable without
			// misreporting a successfully proven containment stop.
			process.recordTerminationError(fmt.Errorf("close started process: %w", err))
		}
	}

	process.publishResult(exitCode, waitError)
}

func (process *Process) waitForOutputDrain(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-process.readersDone:
		process.closeEvents()
	case <-timer.C:
		return false
	}
	select {
	case <-process.deliveryDone:
		return true
	case <-timer.C:
		return false
	}
}

func (process *Process) abandonOutputDrain() {
	process.outputDrainAbandoned.Store(true)
	process.stopOutputDelivery()
	// The sink and readers are no longer part of the process-result barrier
	// after a bounded drain. Keep containment authority independent of these
	// Runner-owned pipe ends and never close the exact cgroup/helper owner here.
	process.recordOutputTruncated()
	process.closeOutputReaders()
	process.closeEvents()
}

func (process *Process) closeOutputReaders() {
	process.outputReaderMutex.Lock()
	readers := process.outputReaders
	process.outputReaders = [2]*os.File{}
	process.outputReaderMutex.Unlock()
	for _, reader := range readers {
		if reader != nil {
			_ = reader.Close()
		}
	}
}

func (process *Process) waitForOutputShutdown(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	readersDone := process.readersDone
	deliveryDone := process.deliveryDone
	for readersDone != nil || deliveryDone != nil {
		select {
		case <-readersDone:
			readersDone = nil
		case <-deliveryDone:
			deliveryDone = nil
		case <-timer.C:
			return false
		}
	}
	return true
}

func (process *Process) publishResult(exitCode int, waitError error) {
	// Keep the termination mutex through result publication. Terminate uses the
	// same lock to decide whether it owns the transition, so a caller cannot
	// start termination after this snapshot but before the published result.
	process.terminationMutex.Lock()
	terminated := process.terminated
	terminationError := process.terminationError
	process.errorMutex.Lock()
	process.result.ExitCode = exitCode
	process.result.FinishedAt = time.Now().UTC()
	process.result.Terminated = terminated
	process.result.WaitError = waitError
	process.result.SinkError = process.sinkError
	process.result.OutputError = process.outputError
	process.result.OutputTruncated = process.outputTruncated
	process.result.TerminationError = terminationError
	process.result.ContainmentError = process.containmentError
	if process.result.ContainmentError == nil {
		process.result.ContainmentError = process.containmentTransientError
	}
	process.errorMutex.Unlock()
	close(process.resultDone)
	process.terminationMutex.Unlock()
}

func (process *Process) terminateWhenContextCancels(ctx context.Context) {
	select {
	case <-ctx.Done():
		terminationContext, cancel := context.WithTimeout(context.Background(), defaultTerminationGrace+time.Second)
		_ = process.Terminate(terminationContext, defaultTerminationGrace)
		cancel()
	case <-process.resultDone:
	}
}

func (process *Process) terminateTree(grace time.Duration) {
	defer close(process.terminationDone)
	var softTerminationError error
	if process.containment != nil {
		softTerminationError = process.containment.Terminate(false)
		if softTerminationError != nil && !isUnsupportedOnly(softTerminationError) {
			process.recordTerminationError(softTerminationError)
		}
	}

	if grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-process.resultDone:
			return
		case <-timer.C:
		}
	} else {
		select {
		case <-process.resultDone:
			return
		default:
		}
	}

	if process.containment == nil {
		if err := process.killProcess(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			process.recordTerminationError(err)
			return
		}
		<-process.resultDone
		return
	}

	if err := process.containment.Terminate(true); err != nil {
		// Record the containment failure before the root kill. The kill unblocks
		// command.Wait, so waitForCompletion can publish its result snapshot while
		// this goroutine is still between the kill and the record; recording
		// first keeps the published result from omitting the failure.
		process.recordTerminationError(err)
		// Containment is responsible for descendants, but it must not be the
		// sole termination mechanism for the root process. Otherwise a failed
		// job/task-kill leaves command.Wait blocked forever after a failed
		// initial-input cleanup path.
		killErr := process.killProcess()
		if !errors.Is(killErr, os.ErrProcessDone) && killErr != nil {
			process.recordTerminationError(killErr)
		}
		return
	}
	<-process.resultDone
}

func (process *Process) killProcess() error {
	if process == nil {
		return errors.New("process is nil")
	}
	if process.backend != nil && process.backend.kill != nil {
		return process.backend.kill()
	}
	if process.command == nil || process.command.Process == nil {
		return errors.New("process kill backend is unavailable")
	}
	return process.command.Process.Kill()
}

func isUnsupportedOnly(err error) bool {
	if err == nil {
		return false
	}
	type multiUnwrapper interface{ Unwrap() []error }
	if wrapped, ok := err.(multiUnwrapper); ok {
		wrappedErrors := wrapped.Unwrap()
		return len(wrappedErrors) == 1 && isUnsupportedOnly(wrappedErrors[0])
	}
	type singleUnwrapper interface{ Unwrap() error }
	if wrapped, ok := err.(singleUnwrapper); ok {
		return isUnsupportedOnly(wrapped.Unwrap())
	}
	return errors.Is(err, errors.ErrUnsupported)
}

func (process *Process) stopOutputDelivery() {
	process.outputStopOnce.Do(func() {
		close(process.outputStop)
		process.cancelSink()
	})
}

func (process *Process) outputDeliveryStopped() bool {
	select {
	case <-process.outputStop:
		return true
	default:
		return false
	}
}

func (process *Process) terminationRequested() bool {
	process.terminationMutex.Lock()
	defer process.terminationMutex.Unlock()
	return process.terminationStart
}

func (process *Process) linuxCloneRunOutcome(exitCode int, waitError error) LinuxCloneRunOutcome {
	process.errorMutex.Lock()
	sinkError := process.sinkError
	outputError := process.outputError
	outputTruncated := process.outputTruncated
	containmentError := process.containmentError
	process.errorMutex.Unlock()
	process.terminationMutex.Lock()
	terminated := process.terminationStart || process.terminated
	terminationError := process.terminationError
	process.terminationMutex.Unlock()
	contextCancelled := process.runContext != nil && process.runContext.Err() != nil
	return LinuxCloneRunOutcome{
		ExitCode: exitCode, WaitError: waitError, Terminated: terminated,
		RunContextCancelled: contextCancelled, TerminationError: terminationError,
		SinkError: sinkError, OutputError: outputError, OutputTruncated: outputTruncated,
		PriorContainmentError: containmentError,
	}
}

func (process *Process) recordSinkError(err error) {
	process.errorMutex.Lock()
	defer process.errorMutex.Unlock()
	if process.sinkError == nil {
		process.sinkError = err
	}
}

func (process *Process) recordOutputError(err error) {
	process.errorMutex.Lock()
	defer process.errorMutex.Unlock()
	if process.outputError == nil {
		process.outputError = err
	}
}

func (process *Process) recordOutputTruncated() {
	if process == nil {
		return
	}
	process.errorMutex.Lock()
	process.outputTruncated = true
	process.errorMutex.Unlock()
}

func (process *Process) recordTerminationError(err error) {
	if err == nil {
		return
	}
	process.terminationMutex.Lock()
	defer process.terminationMutex.Unlock()
	process.terminationError = errors.Join(process.terminationError, err)
}
