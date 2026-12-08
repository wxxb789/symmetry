//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

func linuxOwnerHelperV2Supervisor(grant LinuxOwnerAnchorGrant, helper, launcher authority.LinuxCgroupProcessIdentity, gate authority.LinuxCgroupGateIdentity, launcherExit authority.LinuxCgroupExitProof) authority.Supervisor {
	launcherExitCopy := cloneLinuxOwnerAnchorExitProof(&launcherExit)
	return authority.Supervisor{
		Version:   authority.SupervisorVersionV2,
		TargetPID: gate.Process.PID, TargetIdentity: gate.Process.Identity,
		SupervisorPID: helper.PID, SupervisorIdentity: helper.Identity,
		AnchorPID: grant.Anchor.PID, AnchorIdentity: grant.Anchor.Identity,
		LauncherPID: launcher.PID, LauncherIdentity: launcher.Identity,
		TargetBirthKind: authority.LinuxCgroupTargetBirthTrustedAGate,
		CgroupIdentity:  &grant.Leaf, LauncherExit: launcherExitCopy,
	}
}

// RunLinuxOwnerHelperV2 is the fixed hidden dispatch target: its only startup inputs are the
// anchor-authenticated bootstrap packet and inherited pinned descriptors, and it opens no Store.
func RunLinuxOwnerHelperV2(args []string) error {
	if len(args) != 0 {
		return errors.New("Linux owner helper v2 accepts no command-line arguments")
	}
	bootstrapFile := os.NewFile(linuxOwnerHelperV2BootstrapFD, "linux-owner-helper-bootstrap")
	leafFile := os.NewFile(linuxOwnerHelperV2LeafFD, "linux-owner-helper-leaf-pin")
	parentFile := os.NewFile(linuxOwnerHelperV2ParentFD, "linux-owner-helper-parent-pin")
	ownerPipe := os.NewFile(linuxOwnerHelperV2OwnerPipeFD, "linux-owner-helper-owner-pipe")
	if bootstrapFile == nil || leafFile == nil || parentFile == nil || ownerPipe == nil {
		closeLinuxOwnerHelperFiles(bootstrapFile, leafFile, parentFile, ownerPipe)
		return errors.New("Linux owner helper v2 inherited descriptor set is incomplete")
	}
	defer closeLinuxOwnerHelperFiles(bootstrapFile, leafFile, parentFile)
	for _, file := range []*os.File{leafFile, parentFile, ownerPipe} {
		if _, err := unix.FcntlInt(file.Fd(), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
			_ = ownerPipe.Close()
			return fmt.Errorf("mark Linux owner helper inherited descriptor close-on-exec: %w", err)
		}
	}
	if err := verifyLinuxOwnerAnchorOwnerPipeReadFD(int(ownerPipe.Fd())); err != nil {
		_ = ownerPipe.Close()
		return err
	}
	bootstrap, err := readLinuxOwnerHelperV2Bootstrap(bootstrapFile)
	if err != nil {
		_ = ownerPipe.Close()
		return err
	}
	owner, err := linuxgate.ReadInstalledOwnerConfig()
	if err != nil {
		_ = ownerPipe.Close()
		return fmt.Errorf("read fixed Linux owner configuration in helper: %w", err)
	}
	if err := owner.Validate(); err != nil || uint32(os.Getuid()) != owner.AUID || uint32(os.Geteuid()) != owner.AUID ||
		uint32(os.Getgid()) != owner.AGID || uint32(os.Getegid()) != owner.AGID ||
		bootstrap.Grant.OwnerUID != owner.AUID || bootstrap.Grant.LauncherUID != 0 {
		_ = ownerPipe.Close()
		return errors.Join(errors.New("Linux owner helper v2 is not running under the fixed A identity"), err)
	}
	if bootstrap.Version != linuxOwnerHelperV2Version || bootstrap.Grant.Validate() != nil ||
		!canonicalAbsoluteLinuxPath(bootstrap.AnchorSocket) || bootstrap.OwnerProcess.Validate() != nil ||
		!linuxOwnerHelperV2WitnessBootstrapValid(bootstrap) {
		_ = ownerPipe.Close()
		return errors.New("Linux owner helper v2 bootstrap is invalid")
	}
	if err := ensureLinuxOwnerAnchorSubreaper(); err != nil {
		_ = ownerPipe.Close()
		return err
	}
	helperID, err := ProcessIdentity(os.Getpid())
	if err != nil {
		_ = ownerPipe.Close()
		return fmt.Errorf("capture Linux owner helper identity: %w", err)
	}
	if err := verifyLinuxOwnerAProcess(os.Getpid(), helperID, owner.AUID, owner.AGID, bootstrap.Grant.Anchor.PID, bootstrap.Grant.Parent.Path); err != nil {
		_ = ownerPipe.Close()
		return fmt.Errorf("verify exact Linux owner helper parent and manager membership: %w", err)
	}
	anchorID, err := ProcessIdentity(bootstrap.Grant.Anchor.PID)
	if err != nil || anchorID != bootstrap.Grant.Anchor.Identity {
		_ = ownerPipe.Close()
		return fmt.Errorf("verify exact Linux owner anchor identity from helper: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
	}
	parent, err := AdoptLinuxCgroupV2Parent(int(parentFile.Fd()), bootstrap.Grant.Parent)
	if err != nil {
		_ = ownerPipe.Close()
		return fmt.Errorf("adopt the continuously pinned Linux cgroup parent: %w", err)
	}
	defer parent.Close()
	leaf, err := parent.AdoptLeaf(bootstrap.Grant.Leaf.LeafName, int(leafFile.Fd()), bootstrap.Grant.Leaf)
	if err != nil {
		_ = ownerPipe.Close()
		return fmt.Errorf("adopt the exact reserved Linux cgroup leaf: %w", err)
	}
	defer leaf.Close()
	if err := verifyLinuxOwnerAnchorLeaf(leaf, bootstrap.Grant.Leaf, owner.AUID); err != nil {
		_ = ownerPipe.Close()
		return err
	}
	anchorClient, err := NewLinuxOwnerAnchorClient(bootstrap.AnchorSocket)
	if err != nil {
		_ = ownerPipe.Close()
		return fmt.Errorf("connect the helper to its authenticated owner anchor: %w", err)
	}
	listener, socketIdentity, err := listenLinuxOwnerAnchor(bootstrap.Grant.RecoveryEndpoint, owner)
	if err != nil {
		_ = ownerPipe.Close()
		return fmt.Errorf("listen on the exact helper recovery endpoint: %w", err)
	}
	defer unlinkLinuxOwnerAnchorSocket(bootstrap.Grant.RecoveryEndpoint, socketIdentity, owner.AUID)
	helper := &linuxOwnerHelperV2{
		owner: owner, grant: bootstrap.Grant, helper: authority.LinuxCgroupProcessIdentity{PID: os.Getpid(), Identity: helperID},
		initialOwner: bootstrap.OwnerProcess, anchorClient: anchorClient, parent: parent, leaf: leaf,
		listener: listener, ownerPipe: ownerPipe, activeConns: make(map[*net.UnixConn]struct{}),
		witnessDropResponse:       bootstrap.WitnessDropResponse,
		witnessHelperAction:       bootstrap.WitnessHelperAction,
		witnessHoldForReleaseFile: bootstrap.WitnessHoldForReleaseFile,
		witnessRunKey:             LinuxOwnerAnchorRunKey{RunID: bootstrap.WitnessRunID, Generation: bootstrap.WitnessGeneration},
		lease:                     newLinuxOwnerHelperV2Lease(),
	}
	ready := linuxOwnerHelperV2BootstrapReady{
		Version: linuxOwnerHelperV2Version, Status: "ready", Helper: helper.helper,
		Endpoint: bootstrap.Grant.RecoveryEndpoint,
	}
	if err := writeLinuxOwnerHelperV2BootstrapReady(bootstrapFile, ready); err != nil {
		return fmt.Errorf("acknowledge fixed Linux owner helper startup: %w", err)
	}
	return helper.serve()
}

type linuxOwnerHelperV2Lease struct {
	mu         sync.Mutex
	sequence   uint64
	generation uint64
	duration   time.Duration
	deadline   time.Time
	timer      *time.Timer
	stopped    bool
	wake       chan struct{}
}

func newLinuxOwnerHelperV2Lease() *linuxOwnerHelperV2Lease {
	return &linuxOwnerHelperV2Lease{wake: make(chan struct{}, 1)}
}

func (lease *linuxOwnerHelperV2Lease) renew(duration time.Duration, sequence uint64) (bool, error) {
	if lease == nil || duration <= 0 || sequence == 0 {
		return false, errors.New("Linux owner helper lease is incomplete")
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.stopped || !lease.deadline.IsZero() && !time.Now().Before(lease.deadline) {
		lease.latchLocked(true)
		return false, errors.New("Linux owner helper lease is expired")
	}
	if sequence == lease.sequence {
		if !lease.deadline.IsZero() && duration == lease.duration {
			return true, nil
		}
		return false, errors.New("Linux owner helper lease sequence replay differs")
	}
	if sequence < lease.sequence || lease.sequence == 0 && sequence != 1 || lease.sequence > 0 && sequence != lease.sequence+1 {
		return false, errors.New("Linux owner helper lease sequence is not the exact next value")
	}
	if lease.timer != nil {
		lease.timer.Stop()
	}
	lease.sequence = sequence
	lease.generation++
	generation := lease.generation
	lease.duration = duration
	lease.deadline = time.Now().Add(duration)
	lease.timer = time.AfterFunc(duration, func() {
		lease.mu.Lock()
		if lease.sequence == sequence && lease.generation == generation &&
			!lease.stopped && !time.Now().Before(lease.deadline) {
			lease.latchLocked(true)
		}
		lease.mu.Unlock()
	})
	return false, nil
}

// latchLocked freezes the lease; notify is true only for deadline expiry, because an explicit stop
// must still return its accepted stop response on the live connection.
func (lease *linuxOwnerHelperV2Lease) latchLocked(notify bool) {
	if lease == nil || lease.stopped {
		return
	}
	lease.stopped = true
	lease.deadline = time.Time{}
	if lease.timer != nil {
		lease.timer.Stop()
		lease.timer = nil
	}
	if notify {
		select {
		case lease.wake <- struct{}{}:
		default:
		}
	}
}

func (lease *linuxOwnerHelperV2Lease) stop() {
	if lease == nil {
		return
	}
	lease.mu.Lock()
	lease.latchLocked(false)
	lease.mu.Unlock()
}

func (lease *linuxOwnerHelperV2Lease) isStopped() bool {
	if lease == nil {
		return false
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.stopped
}

func (lease *linuxOwnerHelperV2Lease) snapshot() (uint64, bool) {
	if lease == nil {
		return 0, false
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.deadline.IsZero() {
		return lease.sequence, false
	}
	if lease.stopped || !time.Now().Before(lease.deadline) {
		lease.latchLocked(true)
		return lease.sequence, false
	}
	return lease.sequence, true
}

// peekStatus reports lease liveness without latching expiry or waking the
// owner-loss watcher. Status is an observation; effectful paths own expiry.
func (lease *linuxOwnerHelperV2Lease) peekStatus() (uint64, bool) {
	if lease == nil {
		return 0, false
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.sequence, !lease.deadline.IsZero() && !lease.stopped && time.Now().Before(lease.deadline)
}

func (lease *linuxOwnerHelperV2Lease) releaseGuard() (uint64, time.Time, bool) {
	if lease == nil {
		return 0, time.Time{}, false
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.deadline.IsZero() {
		return lease.sequence, time.Time{}, false
	}
	if lease.stopped || !time.Now().Before(lease.deadline) {
		lease.latchLocked(true)
		return lease.sequence, time.Time{}, false
	}
	return lease.sequence, lease.deadline, true
}

type linuxOwnerHelperV2 struct {
	owner                     linuxgate.OwnerConfig
	grant                     LinuxOwnerAnchorGrant
	helper                    authority.LinuxCgroupProcessIdentity
	initialOwner              authority.LinuxCgroupProcessIdentity
	anchorClient              *LinuxOwnerAnchorClient
	parent                    *LinuxCgroupV2Parent
	leaf                      *LinuxCgroupV2Leaf
	listener                  *net.UnixListener
	ownerPipe                 *os.File
	lease                     *linuxOwnerHelperV2Lease
	witnessDropResponse       string
	witnessHelperAction       string
	witnessHoldForReleaseFile bool
	witnessRunKey             LinuxOwnerAnchorRunKey

	stateMu                    sync.Mutex
	activeConns                map[*net.UnixConn]struct{}
	activeOwner                authority.LinuxCgroupProcessIdentity
	recoveryOwner              authority.LinuxCgroupProcessIdentity
	ownerLost                  bool
	finalized                  bool
	finalizing                 bool
	anchorTakeoverRequested    bool
	finalization               *linuxOwnerHelperV2Finalization
	prepareStarted             bool
	prepareDone                chan struct{}
	prepareCancel              context.CancelFunc
	prepareResponse            *linuxOwnerHelperV2Response
	launcher                   *authority.LinuxCgroupProcessIdentity
	launcherExit               *authority.LinuxCgroupExitProof
	gateOutcome                *authority.LinuxCgroupGateProductionResult
	gate                       *authority.LinuxCgroupGateIdentity
	gateUserNamespace          *LinuxUserNamespaceIdentity
	prepared                   *linuxgate.PreparedGate
	untrustedProcess           *authority.LinuxCgroupProcessIdentity
	helperBoundAck             bool
	commitAcknowledged         bool
	releaseAttempted           bool
	releaseInFlight            bool
	releaseDone                chan struct{}
	releaseCancel              context.CancelFunc
	released                   bool
	stopRequested              bool
	stopAttempted              bool
	stopInFlight               bool
	stopDone                   chan struct{}
	descendantReaped           map[int]authority.LinuxCgroupProcessIdentity
	stopEvidence               *LinuxOwnerHelperV2StopEvidence
	stopErrorCode              string
	witnessDropUsed            bool
	witnessActionObserved      bool
	witnessAction              string
	witnessExitRequested       bool
	witnessExitCause           error
	receiptAcknowledged        bool
	acknowledgedReceipt        *authority.StopReceipt
	acknowledgedPreGateReceipt *authority.LinuxCgroupPreGateStopReceipt
	waitMu                     sync.Mutex
	waitStarted                bool
	waitDone                   chan struct{}
	waitResult                 *LinuxOwnerHelperV2Exit
	waitError                  error
	untrustedWaitMu            sync.Mutex
	untrustedWaitAttempted     bool
	untrustedWaitResult        *LinuxOwnerHelperV2Exit
	untrustedWaitError         error
}

// linuxOwnerHelperV2Finalization serializes pin retirement for one exact durable proof and stays as
// the in-memory idempotency tombstone; it is not a journal and mints no State authority.
type linuxOwnerHelperV2Finalization struct {
	kind         string
	releaseProof *authority.SupervisorHandoffReleaseProof
	preGateProof *authority.LinuxCgroupPreGateReleaseProof
	abortProof   *authority.LinuxCgroupReservationAbortProof
	done         chan struct{}
	err          error
	completed    bool
}

func (finalization *linuxOwnerHelperV2Finalization) matches(request linuxOwnerHelperV2Request) bool {
	if finalization == nil {
		return false
	}
	switch finalization.kind {
	case "normal":
		return request.ReleaseProof != nil && request.PreGateReleaseProof == nil && request.AbortProof == nil &&
			finalization.releaseProof != nil && finalization.releaseProof.Equal(*request.ReleaseProof)
	case "pre-gate":
		return request.ReleaseProof == nil && request.PreGateReleaseProof != nil && request.AbortProof == nil &&
			finalization.preGateProof != nil && finalization.preGateProof.Equal(*request.PreGateReleaseProof)
	case "abort":
		return request.ReleaseProof == nil && request.PreGateReleaseProof == nil && request.AbortProof != nil &&
			finalization.abortProof != nil && finalization.abortProof.Equal(*request.AbortProof)
	default:
		return false
	}
}

func (helper *linuxOwnerHelperV2) serve() (result error) {
	if helper == nil || helper.listener == nil || helper.leaf == nil || helper.parent == nil || helper.ownerPipe == nil {
		return errors.New("Linux owner helper lifecycle is incomplete")
	}
	watchContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchersDone := make(chan struct{}, 2)
	var sessions sync.WaitGroup
	go func() {
		defer func() { watchersDone <- struct{}{} }()
		helper.watchOwnerPipe(watchContext)
	}()
	go func() {
		defer func() { watchersDone <- struct{}{} }()
		helper.watchLease(watchContext)
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	signalDone := make(chan struct{})
	go func() {
		defer close(signalDone)
		select {
		case <-watchContext.Done():
		case <-signals:
			if err := helper.markOwnerLost(); err != nil {
				helper.requestAnchorTakeover()
			}
		}
	}()
	defer func() {
		_ = helper.listener.Close()
		// Keep owner/lease watchers alive while active sessions quiesce: a failed drain must hand
		// control to the anchor rather than strand a live helper outside its pidfd-death observer.
		sessionsDone := make(chan struct{})
		go func() {
			sessions.Wait()
			close(sessionsDone)
		}()
		drainTimer := time.NewTimer(linuxOwnerHelperV2StopTimeout)
		select {
		case <-sessionsDone:
			if !drainTimer.Stop() {
				select {
				case <-drainTimer.C:
				default:
				}
			}
		case <-drainTimer.C:
			result = errors.Join(result, errors.New("Linux owner helper control sessions did not quiesce; yielding to anchor containment"))
			helper.requestAnchorTakeover()
			return
		}
		cancel()
		<-watchersDone
		<-watchersDone
		<-signalDone
		if helper.ownerPipe != nil {
			_ = helper.ownerPipe.Close()
		}
		helper.lease.stop()
		if helper.prepared != nil {
			_ = helper.prepared.Close()
		}
		if helper.leaf != nil {
			_ = helper.leaf.Close()
		}
		if helper.parent != nil {
			_ = helper.parent.Close()
		}
	}()
	for {
		connection, err := helper.listener.AcceptUnix()
		if err != nil {
			if helper.isFinalized() {
				return nil
			}
			if helper.isWitnessExitRequested() {
				return helper.witnessExitError()
			}
			acceptErr := fmt.Errorf("accept Linux owner helper control connection: %w", sanitizeLinuxOwnerAnchorSocketError(err))
			ownerErr := helper.markOwnerLost()
			if ownerErr != nil {
				helper.requestAnchorTakeover()
			}
			return errors.Join(acceptErr, ownerErr)
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			_ = helper.serveOwnerConnection(connection)
			_ = connection.Close()
			if helper.isFinalized() {
				_ = helper.listener.Close()
			}
		}()
	}
}

func (helper *linuxOwnerHelperV2) serveOwnerConnection(connection *net.UnixConn) error {
	if err := connection.SetDeadline(time.Now().Add(linuxOwnerAnchorRequestTimeout)); err != nil {
		return err
	}
	peer, err := linuxOwnerHelperPeerFromConn(connection, helper.owner)
	anchorPeer := peer.PID == helper.grant.Anchor.PID && peer.Identity == helper.grant.Anchor.Identity
	if err != nil || linuxOwnerCgroupPathsOverlap(peer.CgroupPath, helper.grant.Parent.Path) && !anchorPeer {
		return errors.Join(errors.New("Linux owner helper rejected an untrusted control peer"), err)
	}
	request, receivedFDs, err := readLinuxOwnerHelperV2Request(connection)
	closeLinuxOwnerAnchorFDs(receivedFDs)
	if err != nil {
		return err
	}
	if request.Operation != "hello" || !helper.requestMatchesPeer(request, peer) {
		return errors.New("Linux owner helper hello differs from exact SO_PEERCRED or RunKey grant")
	}
	helper.stateMu.Lock()
	if helper.finalized {
		helper.stateMu.Unlock()
		return errors.New("Linux owner helper already completed durable clear")
	}
	recoveryOnly := helper.ownerLost
	if !recoveryOnly && !anchorPeer && !peerProcessEqual(peer, helper.initialOwner) {
		helper.stateMu.Unlock()
		return errors.New("Linux owner helper initial control peer differs from the authenticated StartHelper caller")
	}
	peerIdentity := authority.LinuxCgroupProcessIdentity{PID: peer.PID, Identity: peer.Identity}
	if recoveryOnly && !anchorPeer {
		if helper.recoveryOwner.Validate() != nil {
			helper.recoveryOwner = peerIdentity
		} else if !helper.recoveryOwner.Equal(peerIdentity) {
			helper.stateMu.Unlock()
			return errors.New("Linux owner helper recovery peer differs from its first authenticated attacher")
		}
	} else if !anchorPeer && helper.activeOwner.Validate() != nil {
		helper.activeOwner = peerIdentity
	} else if !anchorPeer && !helper.activeOwner.Equal(peerIdentity) {
		helper.stateMu.Unlock()
		return errors.New("Linux owner helper control peer changed within the initial owner phase")
	}
	helper.activeConns[connection] = struct{}{}
	helper.stateMu.Unlock()
	defer func() {
		helper.stateMu.Lock()
		delete(helper.activeConns, connection)
		helper.stateMu.Unlock()
	}()
	helloStatus := "ready"
	if recoveryOnly {
		helloStatus = "recovery_only"
	}
	if err := helper.writeResponse(connection, "hello", helloStatus, nil, nil, nil, nil, nil, 0, nil, ""); err != nil {
		return err
	}
	for {
		if err := connection.SetDeadline(time.Now().Add(linuxOwnerHelperV2Timeout)); err != nil {
			return err
		}
		request, rights, err := readLinuxOwnerHelperV2Request(connection)
		if err != nil {
			return err
		}
		if !helper.requestMatchesPeer(request, peer) {
			closeLinuxOwnerAnchorFDs(rights)
			return errors.New("Linux owner helper request differs from exact SO_PEERCRED or RunKey grant")
		}
		if anchorPeer && request.Operation != "status" && request.Operation != "stop" && request.Operation != "release-run" {
			closeLinuxOwnerAnchorFDs(rights)
			return errors.New("Linux owner anchor recovery session may only inspect, stop, or finalize its exact helper")
		}
		finished, handleErr := helper.handleRequest(connection, request, rights)
		closeLinuxOwnerAnchorFDs(rights)
		if handleErr != nil {
			return handleErr
		}
		if finished {
			return nil
		}
	}
}

func (helper *linuxOwnerHelperV2) requestMatchesPeer(request linuxOwnerHelperV2Request, peer linuxOwnerAnchorPeer) bool {
	return request.Version == linuxOwnerHelperV2Version && request.Grant.Equal(helper.grant) &&
		request.ClientPID == peer.PID && request.ClientIdentity == peer.Identity
}

func (helper *linuxOwnerHelperV2) handleRequest(connection *net.UnixConn, request linuxOwnerHelperV2Request, rights []int) (bool, error) {
	helper.stateMu.Lock()
	ownerLost := helper.ownerLost
	finalized := helper.finalized
	finalizing := helper.finalizing
	helper.stateMu.Unlock()
	if finalized {
		if request.Operation == "release-run" {
			return helper.handleFinalRelease(connection, request)
		}
		return false, helper.writeResponse(connection, request.Operation, "rejected", nil, nil, nil, nil, nil, 0, nil, "already_finalized")
	}
	if finalizing && request.Operation != "status" && request.Operation != "release-run" {
		return false, helper.writeResponse(connection, request.Operation, "recovery_only", nil, nil, nil, nil, nil, 0, nil, "final_release_pending")
	}
	if ownerLost && request.Operation != "status" && request.Operation != "stop" && request.Operation != "fence-before-abort" && request.Operation != "ack-stop-receipt" && request.Operation != "release-run" {
		return false, helper.writeResponse(connection, request.Operation, "recovery_only", nil, nil, nil, nil, nil, 0, nil, "owner_lost")
	}
	switch request.Operation {
	case "status":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper status request carried unexpected descriptors")
		}
		return false, helper.handleStatus(connection)
	case "prepare":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper prepare request carried unexpected descriptors")
		}
		return false, helper.handlePrepare(connection)
	case "helper-bound":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper binding ACK carried unexpected descriptors")
		}
		return false, helper.handleHelperBound(connection, request)
	case "launcher-ack":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper launcher ACK carried unexpected descriptors")
		}
		return false, helper.handleLauncherAck(connection, request)
	case "commit":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper commit request carried unexpected descriptors")
		}
		return false, helper.handleCommit(connection, request)
	case "renew-lease":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper lease request carried unexpected descriptors")
		}
		return false, helper.handleRenewLease(connection, request)
	case "release":
		return false, helper.handleRelease(connection, request, rights)
	case "wait":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper wait request carried unexpected descriptors")
		}
		return false, helper.handleWait(connection)
	case "stop":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper stop request carried unexpected descriptors")
		}
		return false, helper.handleStop(connection)
	case "fence-before-abort":
		if len(rights) != 0 {
			return false, errors.New("Linux pre-abort fence request carried unexpected descriptors")
		}
		err := helper.handleFenceBeforeAbort(connection)
		return helper.isFinalized(), err
	case "ack-stop-receipt":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper receipt ACK carried unexpected descriptors")
		}
		return false, helper.handleReceiptAck(connection, request)
	case "release-run":
		if len(rights) != 0 {
			return false, errors.New("Linux owner helper final release carried unexpected descriptors")
		}
		return helper.handleFinalRelease(connection, request)
	default:
		return false, helper.writeResponse(connection, request.Operation, "rejected", nil, nil, nil, nil, nil, 0, nil, "unsupported_operation")
	}
}
