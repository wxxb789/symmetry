//go:build linux

package platform

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

// Supplied by the caller that still owns the daemon/store lifetime. Must return nil only
// after the old writer is quiesced.
type SupervisorHandoffAbortVerifier func() error

// Consumed by execution's Linux launcher.  The target command is serialized over a private
// inherited pipe; it never enters helper argv or environment.
type LinuxSupervisorStartSpec struct {
	Command                *exec.Cmd
	HelperCommand          *exec.Cmd
	HelperPath             string
	HelperArgs             []string
	OwnerContext           string
	Prepare                func(authority.SupervisorHandoff) error
	Bind                   func(authority.SupervisorHandoff, int, string) error
	RecordRecoveryScanSeal func(authority.Supervisor, uint64) error
}

type linuxSupervisor struct {
	mu sync.Mutex

	authority authority.Supervisor
	handoff   authority.SupervisorHandoff
	anchor    LinuxProcessGroupAnchor

	helper         *os.Process
	helperIdentity string
	helperDone     chan struct{}
	helperWaitErr  error

	ownerWrite               *os.File
	controlWrite             *os.File
	responseRead             *os.File
	responseReader           *bufio.Reader
	statusRead               *os.File
	statusReader             *bufio.Reader
	scanConn                 *net.UnixConn
	scanEventsDone           chan struct{}
	scanPrepare              func(authority.SupervisorHandoff) error
	recoveryScanSealWrite    func(authority.Supervisor, uint64) error
	mirrorIdentity           string
	mirrorScanBarrierRestore func()
	pidfd                    int
	// Owns the duplicated pidfd; mirror may take over only after the exact helper has exited.
	mirror *processGroup
	// Mirror closed its pidfd; only the identity-bound read-only group proof remains retryable.
	finalProofPending bool

	requestMu     sync.Mutex
	stopMu        sync.Mutex
	statusMu      sync.Mutex
	leaseResumeMu sync.Mutex
	// Places helper exit at the control-write boundary and returns the resulting real pipe error.
	writeControlFrameForTesting func(*os.File, linuxSupervisorRequest) error

	committed             bool
	resumed               bool
	released              bool
	closed                bool
	receipt               *authority.StopReceipt
	closeErr              error
	responseDropTriggered bool
	responseTransportLost bool
	responseLossPending   bool
	// mirrorSealWitnessScanTriggered is a one-shot pre-resume production-witness latch.
	mirrorSealWitnessScanTriggered bool
	waitCode                       int
	waitErr                        error
	waitDone                       chan struct{}

	containmentUnprovenCallback func() error
	prepareUnknown              bool
	bindUnknown                 bool
}

// Starts the helper first; it launches the ptrace-stopped target and waits for
// prepare/bind/commit before allowing user code to run.
func StartLinuxSupervisor(spec LinuxSupervisorStartSpec) (*linuxSupervisor, error) {
	if spec.Command == nil {
		return nil, errors.New("Linux supervisor target command is required")
	}
	if strings.TrimSpace(spec.Command.Path) == "" {
		return nil, errors.New("Linux supervisor target path is required")
	}
	if strings.TrimSpace(spec.OwnerContext) == "" {
		return nil, errors.New("Linux supervisor owner context is required")
	}
	if spec.Prepare == nil || spec.Bind == nil {
		return nil, errors.New("Linux supervisor requires durable prepare and bind callbacks")
	}
	if len(spec.Command.ExtraFiles) != 0 {
		return nil, errors.New("Linux supervisor target ExtraFiles are unsupported")
	}
	stdin, stdinOK := spec.Command.Stdin.(*os.File)
	stdout, stdoutOK := spec.Command.Stdout.(*os.File)
	stderr, stderrOK := spec.Command.Stderr.(*os.File)
	if !stdinOK || !stdoutOK || !stderrOK {
		return nil, errors.New("Linux supervisor target stdio must be *os.File")
	}

	launchToken, err := linuxSupervisorRandomHex(authority.TokenBytes)
	if err != nil {
		return nil, fmt.Errorf("generate Linux supervisor launch token: %w", err)
	}
	pipeToken, err := linuxSupervisorRandomHex(authority.TokenBytes)
	if err != nil {
		return nil, fmt.Errorf("generate Linux supervisor pipe token: %w", err)
	}
	jobID, err := linuxSupervisorRandomHex(authority.TokenBytes)
	if err != nil {
		return nil, fmt.Errorf("generate Linux supervisor job ID: %w", err)
	}
	secret, err := linuxSupervisorRandomHex(authority.SecretBytes)
	if err != nil {
		return nil, fmt.Errorf("generate Linux supervisor secret: %w", err)
	}
	mirrorIdentity, err := linuxSupervisorRandomHex(authority.TokenBytes)
	if err != nil {
		return nil, fmt.Errorf("generate Linux supervisor mirror identity: %w", err)
	}
	secretDigest := sha256.Sum256([]byte(secret))
	endpoint, err := linuxSupervisorEndpointPath(jobID, os.TempDir(), "/tmp")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(endpoint)
	ownerContext := spec.OwnerContext + "|endpoint=" + endpoint
	if len(ownerContext) > 4096 {
		return nil, errors.New("Linux supervisor owner context is too long")
	}

	bootstrapRead, bootstrapWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create Linux supervisor bootstrap pipe: %w", err)
	}
	ownerRead, ownerWrite, err := os.Pipe()
	if err != nil {
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite)
		return nil, fmt.Errorf("create Linux supervisor owner pipe: %w", err)
	}
	controlRead, controlWrite, err := os.Pipe()
	if err != nil {
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite, ownerRead, ownerWrite)
		return nil, fmt.Errorf("create Linux supervisor control pipe: %w", err)
	}
	responseRead, responseWrite, err := os.Pipe()
	if err != nil {
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite, ownerRead, ownerWrite, controlRead, controlWrite)
		return nil, fmt.Errorf("create Linux supervisor response pipe: %w", err)
	}
	statusRead, statusWrite, err := os.Pipe()
	if err != nil {
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite, ownerRead, ownerWrite, controlRead, controlWrite, responseRead, responseWrite)
		return nil, fmt.Errorf("create Linux supervisor status pipe: %w", err)
	}
	metadataPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite, ownerRead, ownerWrite, controlRead, controlWrite, responseRead, responseWrite, statusRead, statusWrite)
		return nil, fmt.Errorf("create Linux supervisor metadata socket: %w", err)
	}
	metadataDaemon := os.NewFile(uintptr(metadataPair[0]), "linux-supervisor-metadata-daemon")
	metadataHelper := os.NewFile(uintptr(metadataPair[1]), "linux-supervisor-metadata-helper")
	if metadataDaemon == nil || metadataHelper == nil {
		_ = unix.Close(metadataPair[0])
		_ = unix.Close(metadataPair[1])
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite, ownerRead, ownerWrite, controlRead, controlWrite, responseRead, responseWrite, statusRead, statusWrite)
		return nil, errors.New("create Linux supervisor metadata file")
	}

	help, err := linuxSupervisorHelperCommandV2(spec, bootstrapRead, ownerRead, controlRead, responseWrite, statusWrite, metadataHelper, stdin, stdout, stderr)
	if err != nil {
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite, ownerRead, ownerWrite, controlRead, controlWrite, responseRead, responseWrite, statusRead, statusWrite, metadataDaemon, metadataHelper)
		return nil, err
	}
	if err := help.Start(); err != nil {
		closeLinuxSupervisorFilesV2(bootstrapRead, bootstrapWrite, ownerRead, ownerWrite, controlRead, controlWrite, responseRead, responseWrite, statusRead, statusWrite, metadataDaemon, metadataHelper)
		return nil, fmt.Errorf("start Linux supervisor helper: %w", err)
	}
	killHelper := func(files ...*os.File) {
		_ = help.Process.Kill()
		_, _ = help.Process.Wait()
		closeLinuxSupervisorFilesV2(files...)
	}
	helperIdentity, err := ProcessIdentity(help.Process.Pid)
	if err != nil {
		killHelper(bootstrapWrite, ownerWrite, controlWrite, responseRead, statusRead, metadataDaemon)
		return nil, fmt.Errorf("capture Linux supervisor helper identity: %w", err)
	}
	ownerContext = spec.OwnerContext + "|helper=" + helperIdentity + "|endpoint=" + endpoint
	if len(ownerContext) > 4096 {
		killHelper(bootstrapWrite, ownerWrite, controlWrite, responseRead, statusRead, metadataDaemon)
		return nil, errors.New("Linux supervisor owner context is too long")
	}
	closeLinuxSupervisorFilesV2(bootstrapRead, ownerRead, controlRead, responseWrite, statusWrite, metadataHelper)

	launch := linuxSupervisorLaunch{
		Version:        linuxSupervisorProtocolVersion,
		Operation:      linuxSupervisorOpLaunch,
		Program:        spec.Command.Path,
		Args:           append([]string(nil), spec.Command.Args[1:]...),
		Env:            append([]string(nil), spec.Command.Env...),
		Dir:            spec.Command.Dir,
		OwnerContext:   ownerContext,
		LaunchToken:    launchToken,
		PipeToken:      pipeToken,
		JobID:          jobID,
		MirrorIdentity: mirrorIdentity,
		SecretDigest:   hex.EncodeToString(secretDigest[:]),
		Endpoint:       endpoint,
		BootstrapFD:    3,
		OwnerFD:        4,
		ControlFD:      5,
		ResponseFD:     6,
		StatusFD:       7,
		MetadataFD:     8,
		StdinFD:        9,
		StdoutFD:       10,
		StderrFD:       11,
	}
	if err := writeLinuxSupervisorFrame(bootstrapWrite, launch); err != nil {
		killHelper(bootstrapWrite, ownerWrite, controlWrite, responseRead, statusRead, metadataDaemon)
		return nil, fmt.Errorf("send Linux supervisor launch: %w", err)
	}
	_ = bootstrapWrite.Close()

	pidfd, hello, err := receiveLinuxSupervisorHello(metadataDaemon, responseRead, helperIdentity)
	if err != nil {
		killHelper(ownerWrite, controlWrite, responseRead, statusRead, metadataDaemon)
		return nil, err
	}
	anchor := LinuxProcessGroupAnchor{PID: hello.TargetPID, PGRP: hello.TargetPGRP, Session: hello.TargetSession, StartTime: hello.TargetStartTime}
	if hello.LaunchToken != launchToken || hello.PipeToken != pipeToken || hello.JobID != jobID || hello.OwnerContext != ownerContext || hello.SupervisorPID != help.Process.Pid || hello.SupervisorIdentity != helperIdentity || anchor.PID != hello.TargetPID || anchor.PGRP != int64(hello.TargetPID) || anchor.Session == int64(hello.TargetPID) || anchor.StartTime == 0 {
		_ = unix.Close(pidfd)
		killHelper(ownerWrite, controlWrite, responseRead, statusRead, metadataDaemon)
		return nil, errors.New("Linux supervisor hello identity or anchor mismatch")
	}

	value := authority.Supervisor{Version: authority.SupervisorVersion, Secret: secret, LaunchToken: launchToken, OwnerKind: linuxSupervisorOwnerKind, OwnerContext: ownerContext, TargetPID: hello.TargetPID, TargetIdentity: hello.TargetIdentity, PipeToken: pipeToken, JobID: jobID, SupervisorPID: help.Process.Pid, SupervisorIdentity: helperIdentity}
	if err := value.Validate(); err != nil {
		_ = unix.Close(pidfd)
		killHelper(ownerWrite, controlWrite, responseRead, statusRead, metadataDaemon)
		return nil, fmt.Errorf("validate Linux supervisor authority: %w", err)
	}
	handoff := authority.SupervisorHandoff{Version: authority.SupervisorHandoffVersion, LaunchToken: launchToken, Secret: secret, OwnerKind: linuxSupervisorOwnerKind, OwnerContext: ownerContext, TargetPID: hello.TargetPID, TargetIdentity: hello.TargetIdentity, PipeToken: pipeToken, JobID: jobID, SupervisorPID: help.Process.Pid, SupervisorIdentity: helperIdentity}
	metadataConn, err := linuxSupervisorUnixConn(metadataDaemon)
	if err != nil {
		_ = unix.Close(pidfd)
		killHelper(ownerWrite, controlWrite, responseRead, statusRead, metadataDaemon)
		return nil, err
	}
	mirror := &processGroup{pid: hello.TargetPID, fd: pidfd, anchor: anchor.private(), anchorCaptured: true}
	supervisor := &linuxSupervisor{
		authority: value, handoff: handoff, anchor: anchor, helper: help.Process, helperIdentity: helperIdentity,
		helperDone: make(chan struct{}), ownerWrite: ownerWrite, controlWrite: controlWrite,
		responseRead: responseRead, responseReader: bufio.NewReader(responseRead),
		statusRead: statusRead, statusReader: bufio.NewReader(statusRead), scanConn: metadataConn,
		scanPrepare: spec.Prepare, recoveryScanSealWrite: spec.RecordRecoveryScanSeal,
		mirrorIdentity: mirrorIdentity, pidfd: pidfd, mirror: mirror,
	}
	go supervisor.waitHelper()

	preparedHandoff := handoff.Clone()
	preparedHandoff.SupervisorPID = 0
	preparedHandoff.SupervisorIdentity = ""
	if err := callLinuxSupervisorPrepare(spec.Prepare, preparedHandoff); err != nil {
		supervisor.prepareUnknown = true
		_ = supervisor.closeScanTransport(time.Now().Add(containmentCloseDeadline))
		return supervisor, fmt.Errorf("prepare Linux supervisor handoff: %w", err)
	}
	bindRequest := preparedHandoff.Clone()
	bindRequest.ScanUpdate = &authority.SupervisorScanUpdate{
		MirrorIdentity: mirrorIdentity, Owner: authority.SupervisorScanOwnerMirror,
		Sequence: 1, Phase: authority.SupervisorScanPhaseInitialize,
	}
	if err := callLinuxSupervisorBind(spec.Bind, bindRequest, handoff.SupervisorPID, handoff.SupervisorIdentity); err != nil {
		supervisor.bindUnknown = true
		_ = supervisor.closeScanTransport(time.Now().Add(containmentCloseDeadline))
		return supervisor, fmt.Errorf("bind Linux supervisor handoff: %w", err)
	}
	if err := supervisor.startScanEventServer(metadataConn, spec.Prepare); err != nil {
		_ = supervisor.closeScanTransport(time.Now().Add(containmentCloseDeadline))
		return supervisor, fmt.Errorf("start Linux supervisor scan event server: %w", err)
	}
	if err := mirror.pauseDescendantMonitoringUntilResume(); err != nil {
		_ = supervisor.closeScanTransport(time.Now().Add(containmentCloseDeadline))
		return supervisor, fmt.Errorf("pause Linux supervisor mirror monitoring before resume: %w", err)
	}
	if err := mirror.setDescendantScanObserver(supervisor.persistMirrorScanEvent); err != nil {
		_ = supervisor.closeScanTransport(time.Now().Add(containmentCloseDeadline))
		return supervisor, fmt.Errorf("install Linux supervisor mirror scan observer: %w", err)
	}
	supervisor.mirrorScanBarrierRestore = installLinuxSupervisorCleanScanBarrier(mirror, hello.TargetPID, hello.TargetIdentity, authority.SupervisorScanOwnerMirror)
	mirror.startDescendantMonitor()
	if err := mirror.waitForInitialDescendantScan(time.Now().Add(containmentCloseDeadline)); err != nil {
		return supervisor, fmt.Errorf("observe Linux supervisor mirror containment: %w", err)
	}
	if _, err := supervisor.request(linuxSupervisorOpBind, 0, 0); err != nil {
		return supervisor, fmt.Errorf("bind Linux supervisor helper: %w", err)
	}
	return supervisor, nil
}

func (supervisor *linuxSupervisor) waitHelper() {
	_, err := supervisor.helper.Wait()
	supervisor.mu.Lock()
	supervisor.helperWaitErr = err
	supervisor.mu.Unlock()
	close(supervisor.helperDone)
}

func (supervisor *linuxSupervisor) PID() int {
	if supervisor == nil {
		return 0
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return supervisor.authority.TargetPID
}

func (supervisor *linuxSupervisor) Identity() string {
	if supervisor == nil {
		return ""
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return supervisor.authority.TargetIdentity
}

func (supervisor *linuxSupervisor) ProcessGroupAnchor() LinuxProcessGroupAnchor {
	if supervisor == nil {
		return LinuxProcessGroupAnchor{}
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return supervisor.anchor
}

func (supervisor *linuxSupervisor) HelperPID() int {
	if supervisor == nil || supervisor.helper == nil {
		return 0
	}
	return supervisor.helper.Pid
}

func (supervisor *linuxSupervisor) HelperIdentity() string {
	if supervisor == nil {
		return ""
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return supervisor.helperIdentity
}

func (supervisor *linuxSupervisor) Handoff() authority.SupervisorHandoff {
	if supervisor == nil {
		return authority.SupervisorHandoff{}
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	value := supervisor.handoff.Clone()
	if supervisor.receipt != nil {
		receipt := *supervisor.receipt
		value.StopReceipt = &receipt
	}
	return value
}

func (supervisor *linuxSupervisor) PrepareUnknown() bool {
	if supervisor == nil {
		return false
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return supervisor.prepareUnknown
}

func (supervisor *linuxSupervisor) BindUnknown() bool {
	if supervisor == nil {
		return false
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return supervisor.bindUnknown
}

func (supervisor *linuxSupervisor) ContainmentAuthority() *authority.Supervisor {
	if supervisor == nil {
		return nil
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	value := supervisor.authority.Clone()
	if supervisor.receipt != nil {
		receipt := *supervisor.receipt
		value.StopReceipt = &receipt
	}
	return &value
}

func (supervisor *linuxSupervisor) ContainmentAuthorityAvailable() bool {
	return supervisor != nil && supervisor.HelperPID() > 0 && supervisor.HelperIdentity() != ""
}

func (supervisor *linuxSupervisor) ContainmentStopReceipt() (authority.StopReceipt, bool) {
	if supervisor == nil {
		return authority.StopReceipt{}, false
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	if supervisor.receipt == nil {
		return authority.StopReceipt{}, false
	}
	return *supervisor.receipt, true
}

func (supervisor *linuxSupervisor) ContainmentCloseRetryable() bool {
	if supervisor == nil {
		return false
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return !supervisor.released && supervisor.receipt == nil && (supervisor.pidfd >= 0 || supervisor.finalProofPending)
}

func (supervisor *linuxSupervisor) SetContainmentUnprovenCallback(callback func() error) error {
	if supervisor == nil {
		return errors.New("Linux supervisor is unavailable")
	}
	supervisor.mu.Lock()
	supervisor.containmentUnprovenCallback = callback
	mirror := supervisor.mirror
	supervisor.mu.Unlock()
	if mirror != nil {
		return mirror.SetContainmentUnprovenCallback(callback)
	}
	return nil
}

func (supervisor *linuxSupervisor) Commit() error {
	if supervisor == nil {
		return ErrLinuxSupervisorHelperExited
	}
	supervisor.mu.Lock()
	if supervisor.committed {
		supervisor.mu.Unlock()
		return nil
	}
	supervisor.mu.Unlock()
	response, err := supervisor.request(linuxSupervisorOpCommit, 0, 0)
	if err != nil {
		return err
	}
	if response.Status != "committed" {
		return fmt.Errorf("Linux supervisor commit returned %q", response.Status)
	}
	supervisor.mu.Lock()
	supervisor.committed = true
	supervisor.mu.Unlock()
	return nil
}

func (supervisor *linuxSupervisor) Resume() error {
	if supervisor == nil {
		return ErrLinuxSupervisorHelperExited
	}
	supervisor.leaseResumeMu.Lock()
	defer supervisor.leaseResumeMu.Unlock()
	supervisor.mu.Lock()
	if supervisor.resumed {
		supervisor.mu.Unlock()
		return errors.New("Linux supervisor target was already resumed")
	}
	if !supervisor.committed {
		supervisor.mu.Unlock()
		return ErrLinuxSupervisorNotCommitted
	}
	supervisor.mu.Unlock()
	if err := supervisor.verifyMirrorObservation(); err != nil {
		return fmt.Errorf("verify Linux supervisor observations before resume: %w", err)
	}
	supervisor.mu.Lock()
	mirror := supervisor.mirror
	supervisor.mu.Unlock()
	if mirror == nil {
		return fmt.Errorf("%w: daemon mirror is unavailable", ErrLinuxSupervisorStopUnproven)
	}
	response, err := supervisor.request(linuxSupervisorOpResume, 0, 0)
	if err != nil {
		return err
	}
	if response.Status != "resumed" {
		return fmt.Errorf("Linux supervisor resume returned %q", response.Status)
	}
	if err := mirror.resumeDescendantMonitoring(); err != nil {
		return fmt.Errorf("resume Linux supervisor mirror monitoring: %w", err)
	}
	supervisor.mu.Lock()
	supervisor.resumed = true
	supervisor.mu.Unlock()
	return nil
}

func (supervisor *linuxSupervisor) Wait() (int, error) {
	if supervisor == nil {
		return -1, ErrLinuxSupervisorHelperExited
	}
	supervisor.statusMu.Lock()
	defer supervisor.statusMu.Unlock()
	if supervisor.waitDone != nil {
		<-supervisor.waitDone
		return supervisor.waitCode, supervisor.waitErr
	}
	supervisor.waitDone = make(chan struct{})
	defer close(supervisor.waitDone)
	var status linuxSupervisorResponse
	if err := readLinuxSupervisorFrame(supervisor.statusReader, &status); err != nil {
		supervisor.waitErr = fmt.Errorf("read Linux supervisor target status: %w", err)
		return -1, supervisor.waitErr
	}
	if status.Version != linuxSupervisorProtocolVersion || status.Operation != linuxSupervisorOpWait || status.TargetPID != supervisor.PID() || status.TargetIdentity != supervisor.Identity() {
		supervisor.waitErr = errors.New("Linux supervisor target status identity mismatch")
		return -1, supervisor.waitErr
	}
	supervisor.waitCode = status.ExitCode
	if status.ExitError != "" {
		supervisor.waitErr = errors.New(status.ExitError)
	}
	return supervisor.waitCode, supervisor.waitErr
}

func (supervisor *linuxSupervisor) RenewLease(deadline time.Duration, sequence uint64) error {
	if deadline <= 0 || sequence == 0 {
		return errors.New("Linux supervisor lease deadline and sequence must be positive")
	}
	supervisor.leaseResumeMu.Lock()
	defer supervisor.leaseResumeMu.Unlock()
	response, err := supervisor.request(linuxSupervisorOpRenew, sequence, deadline)
	if err != nil {
		return err
	}
	if response.Status != "renewed" && response.Status != "already_renewed" {
		return fmt.Errorf("Linux supervisor lease returned %q", response.Status)
	}
	return supervisor.sealInitialMirrorScanForWitness(sequence)
}

func (supervisor *linuxSupervisor) LeaseRenewalAvailable() bool {
	if supervisor == nil {
		return false
	}
	supervisor.mu.Lock()
	defer supervisor.mu.Unlock()
	return !supervisor.closed && !supervisor.released && !channelClosedV2(supervisor.helperDone)
}

func (supervisor *linuxSupervisor) request(operation string, sequence uint64, deadline time.Duration) (linuxSupervisorResponse, error) {
	supervisor.requestMu.Lock()
	defer supervisor.requestMu.Unlock()
	supervisor.mu.Lock()
	if supervisor.closed || supervisor.released {
		supervisor.mu.Unlock()
		return linuxSupervisorResponse{}, ErrLinuxSupervisorReleased
	}
	if supervisor.responseTransportLost || supervisor.responseLossPending || supervisor.responseRead == nil || supervisor.responseReader == nil {
		controlWrite := supervisor.markResponseTransportLostLocked()
		supervisor.mu.Unlock()
		if controlWrite != nil {
			_ = controlWrite.Close()
		}
		return linuxSupervisorResponse{}, ErrLinuxSupervisorResponseLost
	}
	if channelClosedV2(supervisor.helperDone) {
		supervisor.mu.Unlock()
		return linuxSupervisorResponse{}, ErrLinuxSupervisorHelperExited
	}
	request := linuxSupervisorRequest{Version: linuxSupervisorProtocolVersion, Operation: operation, LaunchToken: supervisor.authority.LaunchToken, Sequence: sequence, DeadlineMS: deadline.Milliseconds(), TargetPID: supervisor.authority.TargetPID, TargetIdentity: supervisor.authority.TargetIdentity, OwnerKind: supervisor.authority.OwnerKind, OwnerContext: supervisor.authority.OwnerContext, SupervisorPID: supervisor.authority.SupervisorPID, SupervisorIdentity: supervisor.authority.SupervisorIdentity, Token: supervisor.authority.PipeToken, JobID: supervisor.authority.JobID, Secret: supervisor.authority.Secret}
	control, reader := supervisor.controlWrite, supervisor.responseReader
	supervisor.mu.Unlock()
	if control == nil || reader == nil {
		return linuxSupervisorResponse{}, ErrLinuxSupervisorHelperExited
	}
	var writeErr error
	if supervisor.writeControlFrameForTesting != nil {
		writeErr = supervisor.writeControlFrameForTesting(control, request)
	} else {
		writeErr = writeLinuxSupervisorFrame(control, request)
	}
	if writeErr != nil {
		supervisor.closeControlAfterResponseLossRequestLocked()
		return linuxSupervisorResponse{}, errors.Join(errLinuxSupervisorControlWriteLost, fmt.Errorf("write Linux supervisor request: %w", writeErr))
	}
	supervisor.dropResponseTransportOnce(operation)
	var response linuxSupervisorResponse
	if err := readLinuxSupervisorFrame(reader, &response); err != nil {
		supervisor.closeControlAfterResponseLossRequestLocked()
		return linuxSupervisorResponse{}, errors.Join(ErrLinuxSupervisorResponseLost, err)
	}
	if response.Version != linuxSupervisorProtocolVersion || response.Operation != operation || response.LaunchToken != supervisor.authority.LaunchToken || response.TargetPID != supervisor.authority.TargetPID || response.TargetIdentity != supervisor.authority.TargetIdentity || response.OwnerKind != supervisor.authority.OwnerKind || response.OwnerContext != supervisor.authority.OwnerContext || response.SupervisorPID != supervisor.authority.SupervisorPID || response.SupervisorIdentity != supervisor.authority.SupervisorIdentity || response.Token != supervisor.authority.PipeToken || response.JobID != supervisor.authority.JobID {
		return linuxSupervisorResponse{}, errors.New("Linux supervisor response identity mismatch")
	}
	if response.Status == "error" {
		if response.Error == "" {
			return linuxSupervisorResponse{}, errors.New("Linux supervisor returned an unspecified error")
		}
		return response, errors.New(response.Error)
	}
	return response, nil
}

// Caller must hold supervisor.mu and requestMu, and must close the returned file only after
// releasing supervisor.mu.
func (supervisor *linuxSupervisor) markResponseTransportLostLocked() *os.File {
	supervisor.responseTransportLost = true
	supervisor.responseLossPending = true
	controlWrite := supervisor.controlWrite
	supervisor.controlWrite = nil
	return controlWrite
}

// closeControlAfterResponseLossRequestLocked preserves pipe ordering: callers
// hold requestMu, while mu protects detaching the writer from other cleanup.
func (supervisor *linuxSupervisor) closeControlAfterResponseLossRequestLocked() {
	supervisor.mu.Lock()
	controlWrite := supervisor.markResponseTransportLostLocked()
	supervisor.mu.Unlock()
	if controlWrite != nil {
		_ = controlWrite.Close()
	}
}

func (supervisor *linuxSupervisor) dropResponseTransportOnce(operation string) bool {
	if supervisor == nil {
		return false
	}
	witness := linuxSupervisorWitnessConfigFromEnv()
	if witness.productionWitness != "1" {
		return false
	}
	configuredOperation := witness.dropResponseOnce
	if configuredOperation != linuxSupervisorOpStop && configuredOperation != linuxSupervisorOpRelease || configuredOperation != operation {
		return false
	}

	supervisor.mu.Lock()
	if supervisor.responseDropTriggered || supervisor.responseRead == nil ||
		(operation == linuxSupervisorOpRelease && supervisor.receipt == nil) {
		supervisor.mu.Unlock()
		return false
	}
	responseRead := supervisor.responseRead
	supervisor.responseDropTriggered = true
	supervisor.responseRead = nil
	supervisor.responseReader = nil
	controlWrite := supervisor.markResponseTransportLostLocked()
	supervisor.mu.Unlock()

	if markerPath := strings.TrimSpace(witness.dropResponseFiredPath); markerPath != "" {
		_ = publishLinuxSupervisorWitnessFile(markerPath, []byte("fired\n"))
	}
	_ = responseRead.Close()
	if controlWrite != nil {
		_ = controlWrite.Close()
	}
	return true
}

// Opt-in production witness seam: the reached marker is created before automatic recovery, and
// recovery/clear proceeds only after the test-owned release marker appears.
func (supervisor *linuxSupervisor) waitForLinuxSupervisorReleaseResponseLossBarrier() error {
	witness := linuxSupervisorWitnessConfigFromEnv()
	if witness.productionWitness != "1" ||
		witness.dropResponseOnce != linuxSupervisorOpRelease {
		return nil
	}
	supervisor.mu.Lock()
	dropTriggered := supervisor.responseDropTriggered && supervisor.responseTransportLost
	receiptPresent := supervisor.receipt != nil
	supervisor.mu.Unlock()
	if !dropTriggered {
		return nil
	}
	reachedPath, reachedConfigured := witness.releaseBarrierReachedPath, witness.releaseBarrierReachedSet
	releasePath, releaseConfigured := witness.releaseBarrierReleasePath, witness.releaseBarrierReleaseSet
	if !reachedConfigured && !releaseConfigured {
		return nil
	}
	if reachedConfigured != releaseConfigured {
		return fmt.Errorf("Linux supervisor release response-loss barrier requires both %s and %s", linuxSupervisorReleaseBarrierReachedEnv, linuxSupervisorReleaseBarrierReleaseEnv)
	}
	reachedPath = strings.TrimSpace(reachedPath)
	releasePath = strings.TrimSpace(releasePath)
	if reachedPath == "" || releasePath == "" {
		return errors.New("Linux supervisor release response-loss barrier marker paths must not be empty")
	}
	if filepath.Clean(reachedPath) == filepath.Clean(releasePath) {
		return errors.New("Linux supervisor release response-loss barrier marker paths must be distinct")
	}
	if err := assertLinuxSupervisorBarrierPathAbsent(reachedPath); err != nil {
		return fmt.Errorf("validate release response-loss reached marker %q: %w", reachedPath, err)
	}
	if err := assertLinuxSupervisorBarrierPathAbsent(releasePath); err != nil {
		return fmt.Errorf("validate release response-loss release marker %q: %w", releasePath, err)
	}
	if !receiptPresent {
		return errors.New("Linux supervisor release response-loss barrier requires a stop receipt")
	}

	marker := fmt.Sprintf(
		"pid=%d\ntime=%s\noperation=%s\nreceipt_present=%t\n",
		os.Getpid(),
		time.Now().UTC().Format(time.RFC3339Nano),
		linuxSupervisorOpRelease,
		receiptPresent,
	)
	if err := publishLinuxSupervisorWitnessFile(reachedPath, []byte(marker)); err != nil {
		return fmt.Errorf("publish release response-loss reached marker %q: %w", reachedPath, err)
	}

	deadline := time.NewTimer(linuxSupervisorReleaseBarrierTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(linuxSupervisorReleaseBarrierPollInterval)
	defer poll.Stop()
	for {
		if _, err := os.Lstat(releasePath); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("observe release response-loss release marker %q: %w", releasePath, err)
		}
		select {
		case <-deadline.C:
			return fmt.Errorf("release response-loss barrier release marker %q did not appear within %s", releasePath, linuxSupervisorReleaseBarrierTimeout)
		case <-poll.C:
		}
	}
}

func persistedLinuxSupervisorStopReceipt(value authority.Supervisor) (authority.StopReceipt, error) {
	receipt := authority.StopReceipt{Version: authority.SupervisorVersion, Status: "stopped", OwnerKind: value.OwnerKind, OwnerContext: value.OwnerContext, TargetPID: value.TargetPID, TargetIdentity: value.TargetIdentity, PipeToken: value.PipeToken, JobID: value.JobID, SupervisorPID: value.SupervisorPID, SupervisorIdentity: value.SupervisorIdentity, ActiveProcesses: 0}
	if !receipt.ValidFor(value) {
		return authority.StopReceipt{}, fmt.Errorf("%w: persisted helper receipt identity mismatch", ErrLinuxSupervisorStopUnproven)
	}
	return receipt, nil
}

// A bound helper is authenticated before its secret is sent; any live object or uncertain
// observation remains unresolved, and this proof never mints a stop receipt.
func ProvePreparedSupervisorAborted(handoff authority.SupervisorHandoff, verifyOldOwnerQuiesced SupervisorHandoffAbortVerifier) (authority.SupervisorHandoffAbortProof, error) {
	if verifyOldOwnerQuiesced == nil {
		return authority.SupervisorHandoffAbortProof{}, errors.New("supervisor handoff abort verifier is required")
	}
	if err := handoff.Validate(); err != nil {
		return authority.SupervisorHandoffAbortProof{}, err
	}
	if handoff.OwnerKind != authority.OwnerKindLinuxHelper || handoff.CreatorSessionID != nil {
		return authority.SupervisorHandoffAbortProof{}, errors.New("Linux supervisor abort proof has invalid owner binding")
	}
	if handoff.StopReceipt != nil {
		return authority.SupervisorHandoffAbortProof{}, errors.New("Linux supervisor abort proof cannot carry a stop receipt")
	}
	if err := verifyOldOwnerQuiesced(); err != nil {
		return authority.SupervisorHandoffAbortProof{}, fmt.Errorf("verify old supervisor owner quiescence: %w", err)
	}
	if _, err := requestLinuxSupervisorAbort(handoff); err != nil {
		return authority.SupervisorHandoffAbortProof{}, err
	}
	if err := waitForLinuxSupervisorAbortAbsence(handoff); err != nil {
		return authority.SupervisorHandoffAbortProof{}, err
	}

	proof := authority.SupervisorHandoffAbortProof{
		Version:            authority.SupervisorHandoffAbortProofVersion,
		Disposition:        authority.SupervisorHandoffAbortDisposition,
		LaunchToken:        handoff.LaunchToken,
		JobID:              handoff.JobID,
		OwnerKind:          handoff.OwnerKind,
		OwnerContext:       handoff.OwnerContext,
		TargetPID:          handoff.TargetPID,
		TargetIdentity:     handoff.TargetIdentity,
		SupervisorPID:      handoff.SupervisorPID,
		SupervisorIdentity: handoff.SupervisorIdentity,
	}
	if err := proof.Validate(); err != nil {
		return authority.SupervisorHandoffAbortProof{}, err
	}
	if !proof.ValidFor(handoff) {
		return authority.SupervisorHandoffAbortProof{}, errors.New("supervisor handoff abort proof does not match handoff")
	}
	return proof, nil
}
