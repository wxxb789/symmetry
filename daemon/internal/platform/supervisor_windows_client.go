//go:build windows

package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/windows"
)

func (err *SupervisorOwnerLostError) Error() string {
	if err == nil {
		return "supervisor owner was lost"
	}
	if err.Err == nil {
		return fmt.Sprintf("supervisor owner was lost during %s; recovery is required", err.Stage)
	}
	return fmt.Sprintf("supervisor owner was lost during %s; recovery is required: %v", err.Stage, err.Err)
}

func (err *SupervisorOwnerLostError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

// Owner loss is intentionally false for pre-auth transport errors.
func IsSupervisorOwnerLost(err error) bool {
	var ownerLost *SupervisorOwnerLostError
	return errors.As(err, &ownerLost)
}

// Supervisor metadata is deliberately not encoded in this field; the typed authority is
// persisted beside it in the local journal.
func TargetProcessIdentity(value string) (string, bool) {
	if _, _, err := parseWindowsProcessIdentity(value); err != nil {
		return "", false
	}
	return value, true
}

func supervisorBootstrapForEndpoint(endpoint containmentSupervisorEndpoint, jobHandle uint64) containmentSupervisorBootstrap {
	return containmentSupervisorBootstrap{
		Version:            containmentSupervisorProtocol,
		JobHandle:          jobHandle,
		JobName:            endpoint.JobName,
		LaunchToken:        endpoint.LaunchToken,
		TargetPID:          endpoint.TargetPID,
		TargetIdentity:     endpoint.TargetIdentity,
		SupervisorPID:      endpoint.SupervisorPID,
		SupervisorIdentity: endpoint.SupervisorIdentity,
		PipeToken:          endpoint.Token,
		JobID:              endpoint.JobID,
		Secret:             endpoint.Secret,
	}
}

func supervisorStopReceiptFromResponse(response containmentSupervisorResponse, status string) authority.StopReceipt {
	return authority.StopReceipt{
		Version:            authority.SupervisorVersion,
		Status:             status,
		TargetPID:          response.TargetPID,
		TargetIdentity:     response.TargetIdentity,
		PipeToken:          response.Token,
		JobID:              response.JobID,
		SupervisorPID:      response.SupervisorPID,
		SupervisorIdentity: response.SupervisorIdentity,
		ActiveProcesses:    response.ActiveProcesses,
	}
}

// The secret-bearing bootstrap is written only after the server PID and creation identity have
// been checked and the caller's durable CAS bind has succeeded.
func bootstrapContainmentSupervisor(ctx context.Context, endpoint containmentSupervisorEndpoint, handoff authority.SupervisorHandoff, bind func(authority.SupervisorHandoff, int, string) error) error {
	if ctx == nil {
		return errors.New("durable containment bootstrap context is nil")
	}
	if err := handoff.Validate(); err != nil {
		return err
	}
	if endpoint.LaunchToken != handoff.LaunchToken || endpoint.Token != handoff.PipeToken || endpoint.JobID != handoff.JobID {
		return errors.New("durable containment bootstrap endpoint does not match handoff")
	}
	deadline := time.Now().Add(containmentSupervisorConnect)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("durable containment bootstrap cancelled: %w", err)
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = context.DeadlineExceeded
			}
			return fmt.Errorf("durable containment bootstrap connection timeout: %w", lastErr)
		}
		pipe, err := openContainmentSupervisorEndpointPipe(endpoint.PipeName)
		if err != nil {
			lastErr = err
			if !retryableSupervisorPipeError(err) {
				return fmt.Errorf("open durable containment bootstrap pipe: %w", err)
			}
			if waitErr := waitForContainmentSupervisorRetry(ctx, deadline); waitErr != nil {
				if errors.Is(waitErr, context.DeadlineExceeded) {
					continue
				}
				return fmt.Errorf("durable containment bootstrap cancelled: %w", waitErr)
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			_ = pipe.Close()
			return fmt.Errorf("durable containment bootstrap cancelled: %w", err)
		}
		serverPID := uint32(0)
		if err := withContainmentSupervisorPipeHandle(pipe, func(handle windows.Handle) error {
			return getContainmentSupervisorServerPID(handle, &serverPID)
		}); err != nil {
			_ = pipe.Close()
			return fmt.Errorf("read durable containment bootstrap pipe owner: %w", err)
		}
		if endpoint.SupervisorPID != 0 && int(serverPID) != endpoint.SupervisorPID {
			_ = pipe.Close()
			return fmt.Errorf("durable containment bootstrap pipe owner PID %d does not match %d", serverPID, endpoint.SupervisorPID)
		}
		serverIdentity, err := readSupervisorProcessIdentity(int(serverPID))
		if err != nil {
			_ = pipe.Close()
			return fmt.Errorf("read durable containment bootstrap pipe owner identity: %w", err)
		}
		if endpoint.SupervisorIdentity != "" && serverIdentity != endpoint.SupervisorIdentity {
			_ = pipe.Close()
			return errors.New("durable containment bootstrap pipe owner identity mismatch")
		}
		if endpoint.SupervisorPID == 0 {
			endpoint.SupervisorPID = int(serverPID)
			endpoint.SupervisorIdentity = serverIdentity
		}
		bound := handoff.Clone()
		if bound.SupervisorPID != 0 || bound.SupervisorIdentity != "" {
			if bound.SupervisorPID != int(serverPID) || bound.SupervisorIdentity != serverIdentity {
				_ = pipe.Close()
				return errors.New("durable containment bootstrap helper identity mismatch")
			}
		} else {
			if bind == nil {
				_ = pipe.Close()
				return errors.New("durable containment bootstrap bind callback is required")
			}
			if err := bind(bound.Clone(), int(serverPID), serverIdentity); err != nil {
				_ = pipe.Close()
				return fmt.Errorf("bind durable containment supervisor identity: %w", err)
			}
			bound.SupervisorPID = int(serverPID)
			bound.SupervisorIdentity = serverIdentity
		}
		if err := ctx.Err(); err != nil {
			_ = pipe.Close()
			return fmt.Errorf("durable containment bootstrap cancelled: %w", err)
		}
		bootstrap := supervisorBootstrapForEndpoint(endpoint, 0)
		if err := writeContainmentSupervisorBootstrapContext(ctx, pipe, bootstrap, deadline); err != nil {
			_ = pipe.Close()
			return fmt.Errorf("send durable containment supervisor bootstrap: %w", err)
		}
		if err := ctx.Err(); err != nil {
			_ = pipe.Close()
			return fmt.Errorf("durable containment bootstrap cancelled: %w", err)
		}
		line, err := readContainmentSupervisorLineContext(ctx, pipe, deadline)
		_ = pipe.Close()
		if err != nil {
			return fmt.Errorf("read durable containment supervisor hello: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("durable containment bootstrap cancelled: %w", err)
		}
		var response containmentSupervisorResponse
		if err := decodeSupervisorJSON(line, &response); err != nil {
			return fmt.Errorf("decode durable containment supervisor hello: %w", err)
		}
		if err := validateSupervisorResponse(endpoint, "hello", response); err != nil {
			return fmt.Errorf("validate durable containment supervisor hello: %w", err)
		}
		if response.Status != "ready" || response.ActiveProcesses == 0 {
			return errors.New("durable containment supervisor hello did not prove an active Job")
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("durable containment bootstrap cancelled: %w", err)
		}
		return nil
	}
}

type supervisorLaunchChannels struct {
	bootstrapRead  *os.File
	bootstrapWrite *os.File
	ownerRead      *os.File
	ownerWrite     *os.File
}

func openSupervisorLaunchChannels(job syscall.Handle, label, jobLabel string) (*supervisorLaunchChannels, error) {
	bootstrapRead, bootstrapWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create %s bootstrap channel: %w", label, err)
	}
	ownerRead, ownerWrite, err := os.Pipe()
	if err != nil {
		_ = bootstrapRead.Close()
		_ = bootstrapWrite.Close()
		return nil, fmt.Errorf("create %s owner channel: %w", label, err)
	}
	channels := &supervisorLaunchChannels{
		bootstrapRead:  bootstrapRead,
		bootstrapWrite: bootstrapWrite,
		ownerRead:      ownerRead,
		ownerWrite:     ownerWrite,
	}
	if err := setContainmentHandleInformation(syscall.Handle(bootstrapRead.Fd()), syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
		channels.closeAll()
		return nil, fmt.Errorf("make %s bootstrap handle inheritable: %w", label, err)
	}
	if err := setContainmentHandleInformation(syscall.Handle(ownerRead.Fd()), syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
		channels.closeAll()
		return nil, fmt.Errorf("make %s owner handle inheritable: %w", label, err)
	}
	if err := setContainmentHandleInformation(syscall.Handle(ownerWrite.Fd()), syscall.HANDLE_FLAG_INHERIT, 0); err != nil {
		channels.closeAll()
		return nil, fmt.Errorf("make %s owner writer non-inheritable: %w", label, err)
	}
	if err := setContainmentHandleInformation(job, syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
		channels.closeAll()
		return nil, fmt.Errorf("make %s Job handle inheritable: %w", jobLabel, err)
	}
	return channels, nil
}

func (channels *supervisorLaunchChannels) closeAll() {
	if channels == nil {
		return
	}
	_ = channels.bootstrapRead.Close()
	_ = channels.bootstrapWrite.Close()
	_ = channels.ownerRead.Close()
	_ = channels.ownerWrite.Close()
}

func (channels *supervisorLaunchChannels) closeParentWrites() {
	if channels == nil {
		return
	}
	_ = channels.bootstrapWrite.Close()
	_ = channels.ownerWrite.Close()
}

func startSupervisorHelperCommand(job syscall.Handle, channels *supervisorLaunchChannels, label string, extraArgs ...string) (*exec.Cmd, error) {
	args := make([]string, 0, 5+len(extraArgs))
	args = append(args, "-containment-supervisor")
	args = append(args, extraArgs...)
	args = append(args,
		"-bootstrap-handle", strconv.FormatUint(uint64(channels.bootstrapRead.Fd()), 10),
		"-owner-handle", strconv.FormatUint(uint64(channels.ownerRead.Fd()), 10),
	)
	command := exec.Command(os.Args[0], args...)
	if err := ConfigureHeadlessProcess(command); err != nil {
		channels.closeAll()
		return nil, fmt.Errorf("configure %s: %w", label, err)
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.HideWindow = true
	command.SysProcAttr.AdditionalInheritedHandles = []syscall.Handle{
		job,
		syscall.Handle(channels.bootstrapRead.Fd()),
		syscall.Handle(channels.ownerRead.Fd()),
	}
	if err := startContainmentSupervisor(command); err != nil {
		channels.closeAll()
		return nil, fmt.Errorf("start %s: %w", label, err)
	}
	_ = channels.bootstrapRead.Close()
	_ = channels.ownerRead.Close()
	return command, nil
}

func launchContainmentSupervisorProcess(job syscall.Handle, targetPID int, targetIdentity string) (containmentSupervisorLease, string, error) {
	if job == 0 || targetPID <= 0 || strings.TrimSpace(targetIdentity) == "" {
		return nil, "", errors.New("containment supervisor requires a Job handle and process identity")
	}
	endpoint, err := newContainmentSupervisorEndpoint(targetPID, targetIdentity)
	if err != nil {
		return nil, "", err
	}
	channels, err := openSupervisorLaunchChannels(job, "containment supervisor", "containment")
	if err != nil {
		return nil, "", err
	}
	clearInheritance := true
	defer func() {
		if clearInheritance {
			_ = setContainmentHandleInformation(job, syscall.HANDLE_FLAG_INHERIT, 0)
		}
	}()

	command, err := startSupervisorHelperCommand(job, channels, "containment supervisor")
	if err != nil {
		return nil, "", err
	}
	waiter := newSupervisorProcessWait(command.Process)
	endpoint.SupervisorPID = command.Process.Pid
	partialLease := &processContainmentSupervisorLease{endpoint: endpoint, waiter: waiter, ownerWrite: channels.ownerWrite}
	if err := setContainmentHandleInformation(job, syscall.HANDLE_FLAG_INHERIT, 0); err != nil {
		channels.closeParentWrites()
		return newPartialContainmentSupervisorLease(partialLease), targetIdentity, fmt.Errorf("clear containment Job inheritance: %w", err)
	}
	clearInheritance = false

	endpoint.SupervisorIdentity, err = readSupervisorProcessIdentity(endpoint.SupervisorPID)
	if err != nil {
		channels.closeParentWrites()
		partialLease.endpoint = endpoint
		return newPartialContainmentSupervisorLease(partialLease), targetIdentity, fmt.Errorf("capture containment supervisor identity: %w", err)
	}
	endpoint.Secret, err = generateContainmentSupervisorSecret()
	if err != nil {
		channels.closeParentWrites()
		partialLease.endpoint = endpoint
		return newPartialContainmentSupervisorLease(partialLease), targetIdentity, fmt.Errorf("generate containment supervisor authority: %w", err)
	}
	bootstrap := supervisorBootstrapForEndpoint(endpoint, uint64(job))
	if err := writeContainmentSupervisorBootstrap(channels.bootstrapWrite, bootstrap, time.Now().Add(containmentSupervisorConnect)); err != nil {
		channels.closeParentWrites()
		partialLease.endpoint = endpoint
		return newPartialContainmentSupervisorLease(partialLease), targetIdentity, fmt.Errorf("send containment supervisor bootstrap: %w", err)
	}
	_ = channels.bootstrapWrite.Close()
	partialLease.endpoint = endpoint
	lease := partialLease
	deadline := time.Now().Add(containmentSupervisorConnect)
	response, err := requestContainmentSupervisor(endpoint, "hello", deadline)
	if err != nil {
		partialLease.closeOwnerWriterLocked()
		_ = waiter.killAndWait(time.Now().Add(containmentSupervisorConnect))
		return nil, "", fmt.Errorf("connect containment supervisor: %w", err)
	}
	if err := validateSupervisorResponse(endpoint, "hello", response); err != nil {
		partialLease.closeOwnerWriterLocked()
		_ = waiter.killAndWait(time.Now().Add(containmentSupervisorConnect))
		return nil, "", fmt.Errorf("validate containment supervisor handshake: %w", err)
	}
	if response.Status != "ready" || response.SupervisorPID <= 0 || response.SupervisorIdentity == "" {
		partialLease.closeOwnerWriterLocked()
		_ = waiter.killAndWait(time.Now().Add(containmentSupervisorConnect))
		return nil, "", errors.New("containment supervisor returned an incomplete handshake")
	}
	if response.SupervisorPID != endpoint.SupervisorPID || response.SupervisorIdentity != endpoint.SupervisorIdentity {
		partialLease.closeOwnerWriterLocked()
		_ = waiter.killAndWait(time.Now().Add(containmentSupervisorConnect))
		return nil, "", errors.New("containment supervisor identity mismatch")
	}
	lease.endpoint = endpoint
	return lease, targetIdentity, nil
}

// Records the immutable handoff before starting the helper and binds identity only after
// same-connection pipe validation; the caller must commit authority and arm its initial lease before Resume.
func AttachSuspendedProcessWithHandoff(ctx context.Context, process *SuspendedProcess, callbacks SupervisorHandoffCallbacks) (Containment, authority.SupervisorHandoff, string, error) {
	if ctx == nil {
		return nil, authority.SupervisorHandoff{}, "", errors.New("suspended process context is nil")
	}
	if process == nil {
		return nil, authority.SupervisorHandoff{}, "", errors.New("suspended process is required")
	}
	if callbacks.Prepare == nil {
		return nil, authority.SupervisorHandoff{}, "", errors.New("supervisor handoff prepare callback is required")
	}
	if callbacks.Bind == nil {
		return nil, authority.SupervisorHandoff{}, "", errors.New("supervisor handoff bind callback is required")
	}

	process.mu.Lock()
	if process.closed {
		process.mu.Unlock()
		return nil, authority.SupervisorHandoff{}, "", errors.New("suspended process is already closed")
	}
	if process.closing {
		process.mu.Unlock()
		return nil, authority.SupervisorHandoff{}, "", errors.New("suspended process is closing")
	}
	job := process.job
	jobID := process.jobID
	processHandle := process.process
	targetPID := int(process.pid)
	process.mu.Unlock()
	if job == 0 || processHandle == 0 || targetPID <= 0 || !validContainmentToken(jobID) {
		return nil, authority.SupervisorHandoff{}, "", errors.New("suspended process durable handles are incomplete")
	}

	targetIdentity, err := readProcessIdentityFromHandle(targetPID, syscall.Handle(processHandle))
	if err != nil {
		return nil, authority.SupervisorHandoff{}, "", fmt.Errorf("capture suspended process creation identity: %w", err)
	}
	handoff, err := NewSupervisorHandoff(targetPID, targetIdentity, jobID)
	if err != nil {
		return nil, authority.SupervisorHandoff{}, targetIdentity, err
	}
	// Durable fence: no helper process is created before this callback returns successfully.
	if err := callbacks.Prepare(handoff.Clone()); err != nil {
		return nil, handoff, targetIdentity, fmt.Errorf("prepare supervisor handoff: %w", err)
	}

	supervisor, bound, helperIdentity, launchErr := launchContainmentSupervisorProcessWithHandoff(ctx, syscall.Handle(job), handoff, callbacks.Bind)
	if supervisor == nil && launchErr != nil {
		return nil, bound, targetIdentity, launchErr
	}
	contained := &jobContainment{handle: syscall.Handle(job), jobID: jobID, supervisor: supervisor}
	process.mu.Lock()
	if process.closed || process.closing || process.job != job || process.jobID != jobID {
		process.mu.Unlock()
		_ = contained.Close()
		return nil, bound, targetIdentity, errors.New("suspended process changed during durable containment attachment")
	}
	process.job = 0
	process.jobID = ""
	process.mu.Unlock()
	if launchErr != nil {
		return contained, bound, helperIdentity, fmt.Errorf("start durable containment supervisor: %w", launchErr)
	}
	return contained, bound, helperIdentity, nil
}

func AttachSuspendedProcessWithSupervisorHandoff(ctx context.Context, process *SuspendedProcess, callbacks SupervisorHandoffCallbacks) (Containment, authority.SupervisorHandoff, string, error) {
	return AttachSuspendedProcessWithHandoff(ctx, process, callbacks)
}

func launchContainmentSupervisorProcessWithHandoff(ctx context.Context, job syscall.Handle, handoff authority.SupervisorHandoff, bind func(authority.SupervisorHandoff, int, string) error) (containmentSupervisorLease, authority.SupervisorHandoff, string, error) {
	if ctx == nil {
		return nil, handoff, "", errors.New("durable containment supervisor context is nil")
	}
	if job == 0 {
		return nil, handoff, "", errors.New("durable containment supervisor requires a Job handle")
	}
	if err := handoff.Validate(); err != nil {
		return nil, handoff, "", err
	}
	if handoff.SupervisorPID != 0 || handoff.SupervisorIdentity != "" {
		return nil, handoff, "", errors.New("durable containment supervisor handoff already has helper identity")
	}

	channels, err := openSupervisorLaunchChannels(job, "durable containment", "durable containment")
	if err != nil {
		return nil, handoff, "", err
	}
	clearJobInheritance := true
	defer func() {
		if clearJobInheritance {
			_ = setContainmentHandleInformation(job, syscall.HANDLE_FLAG_INHERIT, 0)
		}
	}()

	command, err := startSupervisorHelperCommand(job, channels, "durable containment supervisor",
		"-durable",
		"-job-handle", strconv.FormatUint(uint64(job), 10),
		"-target-pid", strconv.Itoa(handoff.TargetPID),
		"-target-identity", handoff.TargetIdentity,
		"-pipe-token", handoff.PipeToken,
		"-job-id", handoff.JobID,
		"-job-name", containmentJobName(handoff.JobID),
		"-launch-token", handoff.LaunchToken,
	)
	if err != nil {
		return nil, handoff, "", err
	}
	waiter := newSupervisorProcessWait(command.Process)
	partial := &processContainmentSupervisorLease{
		endpoint: containmentSupervisorEndpoint{
			LaunchToken:    handoff.LaunchToken,
			TargetPID:      handoff.TargetPID,
			TargetIdentity: handoff.TargetIdentity,
			PipeName:       containmentSupervisorPipePrefix + handoff.PipeToken,
			Token:          handoff.PipeToken,
			JobID:          handoff.JobID,
			JobName:        containmentJobName(handoff.JobID),
			Secret:         handoff.Secret,
		},
		waiter:     waiter,
		ownerWrite: channels.ownerWrite,
	}
	if err := setContainmentHandleInformation(job, syscall.HANDLE_FLAG_INHERIT, 0); err != nil {
		channels.closeParentWrites()
		partial.ownerWrite = nil
		return newPartialContainmentSupervisorLease(partial), handoff, "", fmt.Errorf("clear durable containment Job inheritance: %w", err)
	}
	clearJobInheritance = false

	helperIdentity, err := readSupervisorProcessIdentity(command.Process.Pid)
	if err != nil {
		channels.closeParentWrites()
		return newPartialContainmentSupervisorLease(partial), handoff, "", fmt.Errorf("capture durable containment supervisor identity: %w", err)
	}
	bound := handoff.Clone()
	bound.SupervisorPID = command.Process.Pid
	bound.SupervisorIdentity = helperIdentity
	endpoint, err := containmentEndpointForHandoff(bound)
	if err != nil {
		return newPartialContainmentSupervisorLease(partial), bound, helperIdentity, err
	}
	partial.endpoint = endpoint
	if err := ctx.Err(); err != nil {
		channels.closeParentWrites()
		return newPartialContainmentSupervisorLease(partial), handoff, "", fmt.Errorf("durable containment bootstrap cancelled: %w", err)
	}
	if bind == nil {
		channels.closeParentWrites()
		return newPartialContainmentSupervisorLease(partial), handoff, "", errors.New("durable containment supervisor bind callback is required")
	}
	// The inherited anonymous bootstrap channel is the pre-authentication boundary: its peer is the
	// exact helper child, so no same-user process can race a public named pipe before Bind completes.
	if err := bind(handoff.Clone(), command.Process.Pid, helperIdentity); err != nil {
		channels.closeParentWrites()
		bound.SupervisorPID = command.Process.Pid
		bound.SupervisorIdentity = helperIdentity
		return partial, bound, helperIdentity, fmt.Errorf("bind durable containment supervisor identity: %w", err)
	}
	bound.SupervisorPID = command.Process.Pid
	bound.SupervisorIdentity = helperIdentity
	endpoint, err = containmentEndpointForHandoff(bound)
	if err != nil {
		channels.closeParentWrites()
		return partial, bound, helperIdentity, err
	}
	partial.endpoint = endpoint
	bootstrap := supervisorBootstrapForEndpoint(endpoint, 0)
	if err := writeContainmentSupervisorBootstrapContext(ctx, channels.bootstrapWrite, bootstrap, time.Now().Add(containmentSupervisorConnect)); err != nil {
		channels.closeParentWrites()
		return partial, bound, helperIdentity, fmt.Errorf("send durable containment supervisor bootstrap: %w", err)
	}
	_ = channels.bootstrapWrite.Close()
	deadline := time.Now().Add(containmentSupervisorConnect)
	if markerPath := os.Getenv("SYMMETRY_PREAUTHORITY_WRONG_SECRET_MARKER"); markerPath != "" {
		if err := runContainmentSupervisorWrongSecretFirstClient(endpoint, syscall.Handle(job), markerPath, deadline); err != nil {
			_ = channels.ownerWrite.Close()
			return partial, bound, helperIdentity, fmt.Errorf("run wrong-secret first-client witness: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		_ = channels.ownerWrite.Close()
		return partial, bound, helperIdentity, fmt.Errorf("durable containment bootstrap cancelled: %w", err)
	}
	response, err := requestContainmentSupervisor(endpoint, "hello", deadline)
	if err != nil {
		partial.closeOwnerWriterLocked()
		_ = waiter.killAndWait(time.Now().Add(containmentSupervisorConnect))
		return partial, bound, helperIdentity, fmt.Errorf("connect durable containment supervisor: %w", err)
	}
	if err := validateSupervisorResponse(endpoint, "hello", response); err != nil {
		partial.closeOwnerWriterLocked()
		_ = waiter.killAndWait(time.Now().Add(containmentSupervisorConnect))
		return partial, bound, helperIdentity, fmt.Errorf("validate durable containment supervisor handshake: %w", err)
	}
	if response.Status != "ready" || response.ActiveProcesses == 0 {
		partial.closeOwnerWriterLocked()
		_ = waiter.killAndWait(time.Now().Add(containmentSupervisorConnect))
		return partial, bound, helperIdentity, errors.New("durable containment supervisor returned an incomplete handshake")
	}
	lease := &processContainmentSupervisorLease{endpoint: endpoint, waiter: waiter, ownerWrite: channels.ownerWrite}
	return lease, bound, helperIdentity, nil
}

type supervisorProcessWait struct {
	process *os.Process
	once    sync.Once
	done    chan error
}

func newSupervisorProcessWait(process *os.Process) *supervisorProcessWait {
	return &supervisorProcessWait{process: process, done: make(chan error, 1)}
}

func (waiter *supervisorProcessWait) ensureStarted() {
	if waiter == nil || waiter.process == nil {
		return
	}
	waiter.once.Do(func() {
		go func() {
			_, err := waiter.process.Wait()
			waiter.done <- err
		}()
	})
}

func (waiter *supervisorProcessWait) wait(deadline time.Time) error {
	if waiter == nil || waiter.process == nil {
		return errors.New("containment supervisor process is missing")
	}
	waiter.ensureStarted()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return errors.New("containment supervisor wait deadline expired")
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case err := <-waiter.done:
		return err
	case <-timer.C:
		return errors.New("containment supervisor did not exit before deadline")
	}
}

func (waiter *supervisorProcessWait) killAndWait(deadline time.Time) error {
	if waiter == nil || waiter.process == nil {
		return nil
	}
	waiter.ensureStarted()
	killErr := waiter.process.Kill()
	waitErr := waiter.wait(deadline)
	if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		if waitErr == nil {
			return nil
		}
		return errors.Join(killErr, waitErr)
	}
	return waitErr
}

func requestContainmentSupervisorPipe(endpoint containmentSupervisorEndpoint, operation string, deadline time.Time) (containmentSupervisorResponse, error) {
	return requestContainmentSupervisorPipeWithRequest(endpoint, containmentSupervisorRequest{
		Version:            containmentSupervisorProtocol,
		Operation:          operation,
		LaunchToken:        endpoint.LaunchToken,
		TargetPID:          endpoint.TargetPID,
		TargetIdentity:     endpoint.TargetIdentity,
		SupervisorPID:      endpoint.SupervisorPID,
		SupervisorIdentity: endpoint.SupervisorIdentity,
		Token:              endpoint.Token,
		JobID:              endpoint.JobID,
		Secret:             endpoint.Secret,
	}, deadline)
}

func requestContainmentSupervisorRenewPipe(endpoint containmentSupervisorEndpoint, leaseRemaining time.Duration, sequence uint64, deadline time.Time) (containmentSupervisorResponse, error) {
	if leaseRemaining <= 0 {
		return containmentSupervisorResponse{}, errors.New("containment supervisor lease deadline must be positive")
	}
	if sequence == 0 {
		return containmentSupervisorResponse{}, errors.New("containment supervisor lease sequence must be positive")
	}
	return requestContainmentSupervisorPipeWithRequest(endpoint, containmentSupervisorRequest{
		Version:            containmentSupervisorProtocol,
		Operation:          "renew",
		LaunchToken:        endpoint.LaunchToken,
		Sequence:           sequence,
		DeadlineMS:         leaseRemaining.Milliseconds(),
		TargetPID:          endpoint.TargetPID,
		TargetIdentity:     endpoint.TargetIdentity,
		SupervisorPID:      endpoint.SupervisorPID,
		SupervisorIdentity: endpoint.SupervisorIdentity,
		Token:              endpoint.Token,
		JobID:              endpoint.JobID,
		Secret:             endpoint.Secret,
	}, deadline)
}

func requestContainmentSupervisorPipeWithRequest(endpoint containmentSupervisorEndpoint, request containmentSupervisorRequest, deadline time.Time) (containmentSupervisorResponse, error) {
	requireSupervisor := true
	if err := validateSupervisorEndpoint(endpoint, requireSupervisor); err != nil {
		return containmentSupervisorResponse{}, err
	}
	if request.Operation != "hello" && request.Operation != "close" && request.Operation != "recover" && request.Operation != "abort" && request.Operation != "renew" && request.Operation != "release" {
		return containmentSupervisorResponse{}, fmt.Errorf("unknown containment supervisor operation %q", request.Operation)
	}
	retryHelloTransport := request.Operation == "hello"
	var lastErr error
	retryAfterHelloTransportError := func(err error) bool {
		if !retryHelloTransport || !retryableSupervisorHelloTransportError(err) {
			return false
		}
		lastErr = err
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		wait := containmentSupervisorProbeInterval
		if remaining < wait {
			wait = remaining
		}
		time.Sleep(wait)
		return true
	}
	for {
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = context.DeadlineExceeded
			}
			err := fmt.Errorf("containment supervisor connection timeout: %w", lastErr)
			return containmentSupervisorResponse{}, err
		}
		pipe, openErr := openContainmentSupervisorEndpointPipe(endpoint.PipeName)
		if openErr != nil {
			lastErr = openErr
			if !retryableSupervisorPipeError(openErr) {
				return containmentSupervisorResponse{}, openErr
			}
			time.Sleep(containmentSupervisorProbeInterval)
			continue
		}
		serverPID := uint32(0)
		if err := withContainmentSupervisorPipeHandle(pipe, func(handle windows.Handle) error {
			return getContainmentSupervisorServerPID(handle, &serverPID)
		}); err != nil {
			_ = pipe.Close()
			if retryAfterHelloTransportError(err) {
				continue
			}
			return containmentSupervisorResponse{}, fmt.Errorf("read containment supervisor pipe owner: %w", err)
		}
		if int(serverPID) != endpoint.SupervisorPID {
			_ = pipe.Close()
			return containmentSupervisorResponse{}, fmt.Errorf("containment supervisor pipe owner PID %d does not match %d", serverPID, endpoint.SupervisorPID)
		}
		serverIdentity, err := readSupervisorProcessIdentity(int(serverPID))
		if err != nil {
			_ = pipe.Close()
			return containmentSupervisorResponse{}, fmt.Errorf("read containment supervisor pipe owner identity: %w", err)
		}
		if serverIdentity != endpoint.SupervisorIdentity {
			_ = pipe.Close()
			return containmentSupervisorResponse{}, errors.New("containment supervisor pipe owner identity mismatch")
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			_ = pipe.Close()
			return containmentSupervisorResponse{}, err
		}
		encoded = append(encoded, '\n')
		if err := writeSupervisorLine(pipe, encoded, deadline); err != nil {
			_ = pipe.Close()
			if retryAfterHelloTransportError(err) {
				continue
			}
			return containmentSupervisorResponse{}, err
		}
		line, err := readSupervisorLine(pipe, deadline)
		_ = pipe.Close()
		if err != nil {
			if retryAfterHelloTransportError(err) {
				continue
			}
			return containmentSupervisorResponse{}, err
		}
		var response containmentSupervisorResponse
		if err := decodeSupervisorJSON(line, &response); err != nil {
			return containmentSupervisorResponse{}, fmt.Errorf("decode containment supervisor response: %w", err)
		}
		if response.SupervisorPID != int(serverPID) {
			return containmentSupervisorResponse{}, fmt.Errorf("containment supervisor response PID %d does not match pipe owner %d", response.SupervisorPID, serverPID)
		}
		if serverIdentity != response.SupervisorIdentity {
			return containmentSupervisorResponse{}, errors.New("containment supervisor process identity mismatch")
		}
		return response, nil
	}
}

func openContainmentSupervisorPipeFile(name string) (*os.File, error) {
	handle, err := windows.CreateFile(
		windows.StringToUTF16Ptr(name),
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return nil, sanitizeContainmentSupervisorPipeError(err)
	}
	return os.NewFile(uintptr(handle), containmentSupervisorPipeFileName), nil
}

func openContainmentSupervisorEndpointPipe(name string) (*os.File, error) {
	file, err := openContainmentSupervisorPipe(name)
	if err != nil {
		return nil, sanitizeContainmentSupervisorPipeError(err)
	}
	return file, nil
}

// Caller must durably prepare before starting the helper; the named Job identifier is never a
// credential, and CreatorSessionID keeps a cross-session absence from counting as abort proof.
func NewSupervisorHandoff(targetPID int, targetIdentity, jobID string) (authority.SupervisorHandoff, error) {
	if targetPID <= 0 || strings.TrimSpace(targetIdentity) == "" {
		return authority.SupervisorHandoff{}, errors.New("supervisor handoff target identity is required")
	}
	identityPID, _, err := parseWindowsProcessIdentity(targetIdentity)
	if err != nil || identityPID != targetPID {
		return authority.SupervisorHandoff{}, errors.New("supervisor handoff target identity does not match PID")
	}
	if !validContainmentToken(jobID) {
		return authority.SupervisorHandoff{}, errors.New("supervisor handoff Job identifier is invalid")
	}
	creatorSessionID, err := getCurrentContainmentSessionID()
	if err != nil {
		return authority.SupervisorHandoff{}, fmt.Errorf("capture supervisor handoff creator session: %w", err)
	}
	launchToken, err := randomContainmentToken()
	if err != nil {
		return authority.SupervisorHandoff{}, fmt.Errorf("generate supervisor handoff launch identifier: %w", err)
	}
	pipeToken, err := randomContainmentToken()
	if err != nil {
		return authority.SupervisorHandoff{}, fmt.Errorf("generate supervisor handoff pipe identifier: %w", err)
	}
	secret, err := randomContainmentSecret()
	if err != nil {
		return authority.SupervisorHandoff{}, fmt.Errorf("generate supervisor handoff secret: %w", err)
	}
	value := authority.SupervisorHandoff{
		Version:          authority.SupervisorHandoffVersion,
		LaunchToken:      launchToken,
		Secret:           secret,
		TargetPID:        targetPID,
		TargetIdentity:   targetIdentity,
		PipeToken:        pipeToken,
		JobID:            jobID,
		CreatorSessionID: &creatorSessionID,
	}
	if err := value.Validate(); err != nil {
		return authority.SupervisorHandoff{}, err
	}
	return value, nil
}

// The name derives only from the public random Job identifier; the authority secret never enters
// a kernel object name, command line, environment, or log.
func createNamedContainmentJob() (syscall.Handle, string, error) {
	jobID, err := randomContainmentToken()
	if err != nil {
		return 0, "", fmt.Errorf("generate containment Job identifier: %w", err)
	}
	name := containmentSupervisorJobPrefix + jobID
	namePointer, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, "", fmt.Errorf("encode containment Job name: %w", err)
	}
	result, _, callError := createJobObject.Call(0, uintptr(unsafe.Pointer(namePointer)))
	if result == 0 {
		return 0, "", fmt.Errorf("create named containment Job: %w", callError)
	}
	if errors.Is(callError, windows.ERROR_ALREADY_EXISTS) {
		_ = windows.CloseHandle(windows.Handle(result))
		return 0, "", errors.New("named containment Job identifier already exists")
	}
	return syscall.Handle(result), jobID, nil
}

func containmentJobName(jobID string) string {
	return containmentSupervisorJobPrefix + jobID
}

func openNamedContainmentJob(name string) (syscall.Handle, error) {
	if !strings.HasPrefix(name, containmentSupervisorJobPrefix) {
		return 0, errors.New("containment Job name has an invalid namespace")
	}
	jobID := strings.TrimPrefix(name, containmentSupervisorJobPrefix)
	if !validContainmentToken(jobID) || name != containmentJobName(jobID) {
		return 0, errors.New("containment Job name does not match its identifier")
	}
	namePointer, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, fmt.Errorf("encode containment Job name: %w", err)
	}
	const desiredAccess = uint32(0x0004 | 0x0008 | windows.SYNCHRONIZE) // QUERY | TERMINATE | SYNCHRONIZE
	result, _, callError := openJobObject.Call(uintptr(desiredAccess), 0, uintptr(unsafe.Pointer(namePointer)))
	if result == 0 {
		return 0, callError
	}
	return syscall.Handle(result), nil
}

func writeBootstrapPayload(file *os.File, value containmentSupervisorBootstrap, deadline time.Time) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return writeSupervisorLine(file, encoded, deadline)
}

func waitSupervisorIO(file *os.File, done <-chan error, deadline time.Time, operation string) error {
	if deadline.IsZero() {
		if err := <-done; err != nil {
			return fmt.Errorf("%s: %w", operation, err)
		}
		return nil
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		closeErr := file.Close()
		ioErr := <-done
		return joinSupervisorDeadlineFailure(operation, ioErr, closeErr)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%s: %w", operation, err)
		}
		return nil
	case <-timer.C:
		closeErr := file.Close()
		ioErr := <-done
		return joinSupervisorDeadlineFailure(operation, ioErr, closeErr)
	}
}

func joinSupervisorDeadlineFailure(operation string, ioErr, closeErr error) error {
	deadlineErr := fmt.Errorf("%s deadline expired: %w", operation, os.ErrDeadlineExceeded)
	if ioErr == nil && closeErr == nil {
		return deadlineErr
	}
	joined := []error{deadlineErr}
	if ioErr != nil {
		joined = append(joined, fmt.Errorf("%s: %w", operation, ioErr))
	}
	if closeErr != nil {
		joined = append(joined, closeErr)
	}
	return errors.Join(joined...)
}
