//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

func (helper *linuxOwnerHelperV2) handleStatus(connection *net.UnixConn) error {
	helper.stateMu.Lock()
	launcher := cloneLinuxOwnerProcessIdentity(helper.launcher)
	gate := cloneLinuxOwnerGateIdentity(helper.gate)
	userNamespace := helper.gateUserNamespace
	launcherExit := cloneLinuxOwnerAnchorExitProof(helper.launcherExit)
	leaseSequence, leaseLive := helper.lease.peekStatus()
	ownerLost := helper.ownerLost
	prepared := helper.prepareResponse != nil
	evidence := helper.stopEvidence
	commitAcknowledged := helper.commitAcknowledged
	releaseAttempted := helper.releaseAttempted
	releaseInFlight := helper.releaseInFlight
	released := helper.released
	stopRequested := helper.stopRequested
	stopAttempted := helper.stopAttempted
	witnessDropObserved := helper.witnessDropUsed
	witnessDropOperation := ""
	if witnessDropObserved {
		witnessDropOperation = helper.witnessDropResponse
	}
	witnessActionObserved := helper.witnessActionObserved
	witnessAction := helper.witnessAction
	if witnessActionObserved && (witnessAction != linuxOwnerHelperV2WitnessCrashAfterRelease ||
		helper.witnessRunKey != helper.grant.RunKey || !released || !releaseAttempted) ||
		!witnessActionObserved && witnessAction != "" {
		helper.stateMu.Unlock()
		return errors.New("Linux owner helper witness action is not bound to a successful exact RELEASE")
	}
	if !witnessActionObserved {
		witnessAction = ""
	}
	var errorCode string
	if evidence == nil && helper.stopAttempted {
		errorCode = helper.stopErrorCode
	}
	gatePIDFD := -1
	if gate != nil && helper.prepared != nil {
		if retained := helper.prepared.PIDFD(); retained != nil {
			gatePIDFD, _ = unix.FcntlInt(retained.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		}
	}
	helper.stateMu.Unlock()
	status := "active"
	if ownerLost {
		status = "recovery_only"
	}
	if evidence != nil {
		status = "stopped"
	}
	if !prepared && !ownerLost {
		status = "ready"
	}
	response := helper.baseResponse("status", status)
	response.Launcher = launcher
	response.Gate = gate
	response.LauncherExit = launcherExit
	response.UserNamespace = userNamespace
	response.StopEvidence = evidence
	response.ErrorCode = errorCode
	response.OwnerLost = ownerLost
	response.WitnessDropObserved = witnessDropObserved
	response.WitnessDropOperation = witnessDropOperation
	response.WitnessActionObserved = witnessActionObserved
	response.WitnessAction = witnessAction
	response.CommitAcknowledged = commitAcknowledged
	response.ReleaseAttempted = releaseAttempted
	response.Released = released
	response.LeaseSequence = leaseSequence
	response.StatusSnapshot = &linuxOwnerHelperV2StatusSnapshot{
		LeaseLive: leaseLive, LeaseSequence: leaseSequence,
		StopRequested: stopRequested, StopAttempted: stopAttempted, ReleaseInFlight: releaseInFlight,
	}
	helper.waitMu.Lock()
	if helper.waitDone != nil {
		select {
		case <-helper.waitDone:
			response.ExitResult = helper.waitResult
			if helper.waitError != nil {
				response.ErrorCode = "gate_wait_unproven"
			}
		default:
		}
	}
	helper.waitMu.Unlock()
	if gatePIDFD >= 0 {
		defer unix.Close(gatePIDFD)
		return writeLinuxOwnerHelperV2Response(connection, response, gatePIDFD)
	}
	return writeLinuxOwnerHelperV2Response(connection, response)
}

func (helper *linuxOwnerHelperV2) handlePrepare(connection *net.UnixConn) error {
	helper.stateMu.Lock()
	if !helper.helperBoundAck || helper.ownerLost || helper.stopRequested || helper.stopAttempted {
		code := "helper_bind_unacknowledged"
		if helper.ownerLost || helper.stopRequested || helper.stopAttempted {
			code = "owner_lost"
		}
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "prepare-failed", "rejected", nil, nil, nil, nil, nil, 0, nil, code)
	}
	if helper.prepareResponse != nil {
		response := *helper.prepareResponse
		helper.stateMu.Unlock()
		return helper.sendPrepareResponse(connection, response)
	}
	if helper.prepareStarted {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "prepare-failed", "unresolved", nil, nil, nil, nil, nil, 0, nil, "prepare_in_progress")
	}
	helper.prepareStarted = true
	helper.prepareDone = make(chan struct{})
	prepareContext, cancel := context.WithCancel(context.Background())
	helper.prepareCancel = cancel
	done := helper.prepareDone
	helper.stateMu.Unlock()
	defer func() {
		cancel()
		helper.stateMu.Lock()
		if helper.prepareDone == done {
			close(done)
		}
		helper.stateMu.Unlock()
	}()
	if err := helper.leaf.VerifyKillControl(); err != nil {
		return helper.cachePrepareFailure(connection, "leaf_kill_control_unavailable", nil)
	}

	birth, err := helper.leaf.BirthFD()
	if err != nil {
		return helper.cachePrepareFailure(connection, "leaf_unavailable", nil)
	}
	defer birth.Close()
	gateAuth := linuxgate.GateProductionAuth{LaunchToken: helper.grant.LaunchToken, Secret: helper.grant.Secret}
	var launcherIdentity authority.LinuxCgroupProcessIdentity
	onLauncherStart := func(ctx context.Context, launcher linuxgate.LauncherIdentity, pidfd *os.File) error {
		process := authority.LinuxCgroupProcessIdentity{PID: launcher.PID, Identity: launcher.Identity}
		if process.Validate() != nil || pidfd == nil {
			return errors.New("Linux root launcher event has no exact identity or pidfd")
		}
		if err := helper.anchorClient.RegisterProcess(ctx, helper.grant, helper.helper, helper.helper, process, "launcher", int(pidfd.Fd())); err != nil {
			return fmt.Errorf("register exact root launcher with owner anchor: %w", err)
		}
		launcherIdentity = process
		helper.stateMu.Lock()
		helper.launcher = cloneLinuxOwnerProcessIdentity(&process)
		helper.stateMu.Unlock()
		if err := helper.writeResponse(connection, "launcher-start", "awaiting_durable_grant", &process, nil, nil, nil, nil, 0, nil, ""); err != nil {
			return err
		}
		request, rights, err := readLinuxOwnerHelperV2Request(connection)
		if err != nil {
			closeLinuxOwnerAnchorFDs(rights)
			return err
		}
		if len(rights) != 0 {
			closeLinuxOwnerAnchorFDs(rights)
			return errors.New("Linux owner launcher ACK carried unexpected descriptors")
		}
		helper.stateMu.Lock()
		activeOwner := helper.activeOwner
		helper.stateMu.Unlock()
		if request.Version != linuxOwnerHelperV2Version || !request.Grant.Equal(helper.grant) ||
			request.ClientPID != activeOwner.PID || request.ClientIdentity != activeOwner.Identity ||
			request.Operation != "launcher-ack" || request.Launcher == nil || !request.Launcher.Equal(process) || !request.Accepted {
			return errors.New("daemon did not return an exact durable BindLauncher+ArmGrant ACK")
		}
		return ctx.Err()
	}
	preparedGate, prepareErr := linuxgate.Prepare(prepareContext, int(birth.Fd()), gateAuth, onLauncherStart)
	var gateIdentity authority.LinuxCgroupGateIdentity
	var processIdentity *authority.LinuxCgroupProcessIdentity
	var userNamespace *LinuxUserNamespaceIdentity
	var launcherExit *authority.LinuxCgroupExitProof
	gatePIDFD := -1
	if preparedGate != nil {
		identity := preparedGate.Identity()
		process, identityErr := linuxOwnerHelperGateProcessIdentity(identity)
		gateFile := preparedGate.PIDFD()
		if identityErr == nil && gateFile != nil {
			processIdentity = &process
			gatePIDFD = int(gateFile.Fd())
			if prepareErr == nil {
				namespace, namespaceErr := CaptureLinuxUserNamespaceIdentity(process.PID, process.Identity, preparedGate.PIDFD())
				if namespaceErr != nil || namespace.Device != identity.UserNSDevice || namespace.Inode != identity.UserNSInode {
					prepareErr = errors.Join(prepareErr, fmt.Errorf("capture exact parked-gate user namespace: %w", errOr(namespaceErr, errors.New("user namespace differs from launcher result"))))
				} else {
					userNamespace = &namespace
				}
			}
			if prepareErr == nil {
				gateIdentity = authority.LinuxCgroupGateIdentity{
					Process: process, HostUID: helper.owner.AUID, ObservedAt: time.Now().UTC(),
					BirthKind: authority.LinuxCgroupTargetBirthTrustedAGate, Cgroup: helper.grant.Leaf,
					BornInLeaf: true, TrustedImage: true,
				}
				if err := gateIdentity.Validate(); err != nil {
					prepareErr = fmt.Errorf("validate exact A gate identity: %w", err)
				}
			}
			registerContext, cancel := context.WithTimeout(context.Background(), linuxOwnerAnchorRequestTimeout)
			var registerErr error
			if gateIdentity.Validate() == nil && gateIdentity.Process.Equal(process) && userNamespace != nil {
				registerErr = helper.anchorClient.RegisterGate(registerContext, helper.grant, helper.helper, gateIdentity, *userNamespace, gatePIDFD)
			} else {
				// A failed Prepare may retain an exact A child for emergency stop,
				// but must never establish gate-release transition authority.
				if credentialErr := verifyLinuxOwnerRunChildCredentials(process.PID, "descendant", helper.owner); credentialErr != nil {
					registerErr = fmt.Errorf("failed-Prepare child credentials are unresolved: %w", credentialErr)
				} else if membershipErr := verifyLinuxOwnerRunChildMembership(process.PID, "descendant", helper.grant, helper.leaf); membershipErr != nil {
					registerErr = fmt.Errorf("failed-Prepare child membership is unresolved: %w", membershipErr)
				} else {
					registerErr = helper.anchorClient.RegisterProcess(registerContext, helper.grant, helper.helper, helper.helper, process, "descendant", gatePIDFD)
				}
			}
			cancel()
			if registerErr != nil {
				prepareErr = errors.Join(prepareErr, fmt.Errorf("register exact parked gate with owner anchor: %w", registerErr))
			}
		} else {
			if identityErr == nil {
				identityErr = errors.New("prepared gate omitted its retained pidfd")
			}
			prepareErr = errors.Join(prepareErr, identityErr)
		}
	}
	var observedLauncherExit authority.LinuxCgroupExitProof
	launcherExitProven := false
	if preparedGate != nil {
		observedLauncherExit, launcherExitProven = preparedGate.LauncherExitProof()
	}
	if !launcherExitProven {
		var neverProduced *linuxgate.GateNeverProducedError
		if errors.As(prepareErr, &neverProduced) {
			observedLauncherExit, launcherExitProven = neverProduced.LauncherExitProof()
		}
	}
	if !launcherExitProven {
		var launcherOutcome *linuxgate.LauncherOutcomeError
		if errors.As(prepareErr, &launcherOutcome) {
			observedLauncherExit, launcherExitProven = launcherOutcome.ExitProof()
		}
	}
	if launcherExitProven {
		if launcherIdentity.Validate() == nil && observedLauncherExit.ValidForOwnedDescendant(launcherIdentity, helper.helper, helper.grant.Anchor, nil) {
			launcherExit = &observedLauncherExit
		} else {
			prepareErr = errors.Join(prepareErr, errors.New("protocol launcher exit proof differs from the exact helper-owned launcher"))
		}
	} else if launcherIdentity.Validate() == nil && (preparedGate != nil || isGateNeverProduced(prepareErr)) {
		prepareErr = errors.Join(prepareErr, errors.New("protocol returned no exact launcher exit/reap proof"))
	}
	var gateOutcome *authority.LinuxCgroupGateProductionResult
	var neverProduced *linuxgate.GateNeverProducedError
	if errors.As(prepareErr, &neverProduced) {
		result := neverProduced.Result()
		gateOutcome = &result
	}
	helper.stateMu.Lock()
	if launcherIdentity.Validate() == nil {
		helper.launcher = cloneLinuxOwnerProcessIdentity(&launcherIdentity)
	}
	if launcherExit != nil {
		helper.launcherExit = cloneLinuxOwnerAnchorExitProof(launcherExit)
	}
	if gateOutcome != nil {
		helper.gateOutcome = gateOutcome
	}
	helper.stateMu.Unlock()
	if preparedGate == nil || prepareErr != nil {
		if preparedGate != nil {
			helper.stateMu.Lock()
			helper.prepared = preparedGate
			if gateOutcome != nil {
				helper.gateOutcome = gateOutcome
			}
			if gateIdentity.Validate() == nil {
				helper.gate = cloneLinuxOwnerGateIdentity(&gateIdentity)
				helper.gateUserNamespace = userNamespace
			}
			if launcherExit != nil {
				helper.launcherExit = cloneLinuxOwnerAnchorExitProof(launcherExit)
			}
			helper.stateMu.Unlock()
		}
		result := linuxOwnerHelperV2Response{
			Version: linuxOwnerHelperV2Version, Operation: "prepare-failed", Status: "unresolved",
			RunKey: helper.grant.RunKey, Fence: helper.grant.Fence, LaunchToken: helper.grant.LaunchToken,
			Helper: helper.helper, Launcher: cloneLinuxOwnerProcessIdentity(&launcherIdentity),
			Gate: cloneLinuxOwnerGateIdentityIfValid(gateIdentity), LauncherExit: cloneLinuxOwnerAnchorExitProof(launcherExit),
			GateProcess: processIdentity, UserNamespace: userNamespace, GateOutcome: gateOutcome,
			ErrorCode: linuxOwnerHelperV2ErrorCode(prepareErr),
		}
		helper.stateMu.Lock()
		helper.prepareResponse = &result
		helper.stateMu.Unlock()
		return helper.sendPrepareResponse(connection, result)
	}
	if processIdentity == nil || launcherExit == nil || userNamespace == nil {
		helper.stateMu.Lock()
		helper.prepared = preparedGate
		helper.stateMu.Unlock()
		return helper.cachePrepareFailure(connection, "producer_identity_unproven", nil)
	}
	helper.stateMu.Lock()
	helper.prepared = preparedGate
	helper.gate = cloneLinuxOwnerGateIdentity(&gateIdentity)
	helper.gateUserNamespace = userNamespace
	helper.launcher = cloneLinuxOwnerProcessIdentity(&launcherIdentity)
	helper.launcherExit = cloneLinuxOwnerAnchorExitProof(launcherExit)
	result := linuxOwnerHelperV2Response{
		Version: linuxOwnerHelperV2Version, Operation: "gate-ready", Status: "ready",
		RunKey: helper.grant.RunKey, Fence: helper.grant.Fence, LaunchToken: helper.grant.LaunchToken,
		Helper: helper.helper, Launcher: cloneLinuxOwnerProcessIdentity(&launcherIdentity),
		Gate: cloneLinuxOwnerGateIdentity(&gateIdentity), LauncherExit: cloneLinuxOwnerAnchorExitProof(launcherExit),
		UserNamespace: userNamespace,
	}
	helper.prepareResponse = &result
	helper.stateMu.Unlock()
	return helper.sendPrepareResponse(connection, result)
}

func (helper *linuxOwnerHelperV2) handleHelperBound(connection *net.UnixConn, request linuxOwnerHelperV2Request) error {
	helper.stateMu.Lock()
	if request.Helper == nil || !request.Helper.Equal(helper.helper) || helper.ownerLost || helper.stopRequested || helper.stopAttempted || helper.prepareStarted {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "helper-bound", "rejected", nil, nil, nil, nil, nil, 0, nil, "exact_helper_bind_ack_required")
	}
	if helper.helperBoundAck {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "helper-bound", "already_bound", nil, nil, nil, nil, nil, 0, nil, "")
	}
	helper.helperBoundAck = true
	helper.stateMu.Unlock()
	return helper.writeResponse(connection, "helper-bound", "bound", nil, nil, nil, nil, nil, 0, nil, "")
}

func (helper *linuxOwnerHelperV2) handleLauncherAck(connection *net.UnixConn, request linuxOwnerHelperV2Request) error {
	// launcher-ack is consumed synchronously by the protocol.Prepare hook.
	return helper.writeResponse(connection, request.Operation, "rejected", nil, nil, nil, nil, nil, 0, nil, "unexpected_ack")
}

func (helper *linuxOwnerHelperV2) handleCommit(connection *net.UnixConn, request linuxOwnerHelperV2Request) error {
	helper.stateMu.Lock()
	valid := !helper.ownerLost && !helper.stopRequested && !helper.stopAttempted && helper.prepareResponse != nil &&
		helper.prepared != nil && helper.gate != nil && helper.launcher != nil && helper.launcherExit != nil &&
		request.Gate != nil && request.Gate.Equal(*helper.gate) && request.Launcher != nil && request.Launcher.Equal(*helper.launcher) &&
		request.LauncherExit != nil && request.LauncherExit.Equal(*helper.launcherExit)
	if valid && helper.commitAcknowledged {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "commit", "already_committed", nil, nil, nil, nil, nil, 0, nil, "")
	}
	if valid {
		helper.commitAcknowledged = true
	}
	helper.stateMu.Unlock()
	if !valid {
		return helper.writeResponse(connection, "commit", "rejected", nil, nil, nil, nil, nil, 0, nil, "durable_handoff_ack_mismatch")
	}
	return helper.writeResponse(connection, "commit", "committed", nil, nil, nil, nil, nil, 0, nil, "")
}

func (helper *linuxOwnerHelperV2) handleRenewLease(connection *net.UnixConn, request linuxOwnerHelperV2Request) error {
	helper.stateMu.Lock()
	allowed := helper.commitAcknowledged && !helper.ownerLost && !helper.stopRequested && !helper.stopAttempted &&
		(request.Sequence == 1 || helper.released)
	if !allowed || request.LeaseNanos <= 0 {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "renew-lease", "rejected", nil, nil, nil, nil, nil, 0, nil, "commit_or_lease_state_invalid")
	}
	replay, err := helper.lease.renew(time.Duration(request.LeaseNanos), request.Sequence)
	if err != nil {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "renew-lease", "rejected", nil, nil, nil, nil, nil, 0, nil, "lease_sequence_or_deadline_invalid")
	}
	sequence, _ := helper.lease.snapshot()
	helper.stateMu.Unlock()
	status := "acknowledged"
	if replay {
		status = "already_acknowledged"
	}
	return helper.writeResponse(connection, "renew-lease", status, nil, nil, nil, nil, nil, sequence, nil, "")
}

func (helper *linuxOwnerHelperV2) handleRelease(connection *net.UnixConn, request linuxOwnerHelperV2Request, rights []int) error {
	if len(rights) != 3 || request.Command == nil || (request.Command.Clone == nil && request.Command.Reuse == nil) || request.Helper != nil ||
		request.Launcher != nil || request.Gate != nil || request.LauncherExit != nil || request.Sequence != 0 ||
		request.LeaseNanos != 0 || request.Accepted || request.CheckoutReceipt != nil || request.Receipt != nil ||
		request.PreGateReceipt != nil || request.ReleaseProof != nil || request.PreGateReleaseProof != nil || request.AbortProof != nil {
		return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, 0, nil, "stdio_or_command_invalid")
	}
	files := [3]*os.File{}
	fileNames := [3]string{"symmetry-owner-stdin-read", "symmetry-owner-stdout-write", "symmetry-owner-stderr-write"}
	for index, fd := range rights {
		duplicate, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			closeLinuxOwnerHelperFiles(files[:]...)
			return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, 0, nil, "stdio_duplicate_failed")
		}
		files[index] = os.NewFile(uintptr(duplicate), fileNames[index])
		if files[index] == nil {
			_ = unix.Close(duplicate)
			closeLinuxOwnerHelperFiles(files[:]...)
			return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, 0, nil, "stdio_wrap_failed")
		}
	}
	defer closeLinuxOwnerHelperFiles(files[:]...)
	command := linuxgate.NativeCommand{
		Path: request.Command.Path, Args: append([]string(nil), request.Command.Args...),
		Env: append([]string(nil), request.Command.Env...), Dir: request.Command.Dir,
		Stdin: files[0], Stdout: files[1], Stderr: files[2],
	}
	var cloneGrant *authority.LinuxCloneGrant
	if request.Command.Clone != nil {
		copy := request.Command.Clone.Clone()
		cloneGrant = &copy
		command.Clone = cloneGrant
	}
	if request.Command.Reuse != nil {
		copy := request.Command.Reuse.Clone()
		command.Reuse = &copy
	}
	if !linuxOwnerHelperV2CloneGrantMatchesRun(command, helper.grant, command.Dir) {
		return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, 0, nil, "clone_grant_mismatch")
	}
	if err := command.Validate(); err != nil {
		return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, 0, nil, "native_command_invalid")
	}
	if command.Reuse != nil {
		if err := verifyLinuxCloneReuseTarget(*command.Reuse, helper.owner); err != nil {
			return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, 0, nil, "reuse_target_mismatch")
		}
	}
	helper.stateMu.Lock()
	sequence, leaseDeadline, leaseLive := helper.lease.releaseGuard()
	if helper.ownerLost {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, sequence, nil, "owner_lost")
	}
	if !helper.commitAcknowledged {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, sequence, nil, "handoff_not_committed")
	}
	if !leaseLive {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, sequence, nil, "initial_lease_not_acknowledged")
	}
	if helper.stopRequested || helper.stopAttempted || helper.releaseAttempted || helper.prepared == nil || helper.gate == nil {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "release", "rejected", nil, nil, nil, nil, nil, sequence, nil, "release_closed_or_used")
	}
	helper.releaseAttempted = true
	helper.releaseInFlight = true
	helper.releaseDone = make(chan struct{})
	releaseDone := helper.releaseDone
	releaseContext, cancelRelease := context.WithTimeout(context.Background(), linuxOwnerHelperV2Timeout)
	helper.releaseCancel = cancelRelease
	prepared := helper.prepared
	gateProcess := helper.gate.Process
	gateIdentity := cloneLinuxOwnerGateIdentity(helper.gate)
	var gateUserNamespace *LinuxUserNamespaceIdentity
	if helper.gateUserNamespace != nil {
		copy := *helper.gateUserNamespace
		gateUserNamespace = &copy
	}
	ownerPipe := helper.ownerPipe
	helper.stateMu.Unlock()
	var onCheckoutReady func(context.Context, authority.LinuxCloneCheckoutReceipt) error
	if cloneGrant != nil {
		onCheckoutReady = func(callbackContext context.Context, receipt authority.LinuxCloneCheckoutReceipt) error {
			if !linuxOwnerHelperV2CheckoutReceiptMatches(receipt, *cloneGrant) {
				return linuxgate.NewReleaseSubStepError(linuxgate.ReleaseSubStepCloneCheckout,
					linuxgate.ReleaseArmCheckoutReceiptMismatch, 0,
					errors.New("Linux gate checkout receipt differs from the exact clone grant"))
			}
			return helper.relayCheckoutReady(callbackContext, connection, request, *cloneGrant, receipt)
		}
	}
	var err error
	if gateIdentity == nil || gateUserNamespace == nil {
		err = linuxgate.NewReleaseSubStepError(linuxgate.ReleaseSubStepGateAuthorize,
			linuxgate.ReleaseArmGateMissingIdentity, 0,
			errors.New("Linux owner helper lacks the exact registered gate/user namespace for release authorization"))
	} else {
		err = helper.anchorClient.AuthorizeGateRelease(releaseContext, helper.grant, helper.helper, *gateIdentity, *gateUserNamespace)
		if err != nil {
			err = linuxgate.NewReleaseSubStepError(linuxgate.ReleaseSubStepGateAuthorize,
				linuxgate.ReleaseArmGateAuthorize, 0, err)
		}
	}
	if err == nil {
		sequence, leaseDeadline, leaseLive = helper.lease.releaseGuard()
		if !leaseLive {
			err = errors.New("Linux owner helper lease expired before gate RELEASE")
		}
	}
	if err == nil {
		err = prepared.Release(releaseContext, int(helper.leaf.leafFD), command, linuxgate.ReleaseGuard{
			OwnerPipe: ownerPipe, LeaseDeadline: leaseDeadline,
		}, onCheckoutReady)
	}
	helper.stateMu.Lock()
	helper.releaseCancel = nil
	witnessAction := ""
	if err == nil {
		helper.released = true
		if helper.witnessHelperAction != "" {
			if helper.witnessHelperAction != linuxOwnerHelperV2WitnessCrashAfterRelease ||
				helper.witnessRunKey != helper.grant.RunKey || !helper.witnessHoldForReleaseFile {
				err = errors.New("Linux owner helper post-RELEASE witness action differs from its exact RunKey contract")
			} else {
				witnessAction = helper.witnessHelperAction
				helper.witnessAction = witnessAction
				helper.witnessActionObserved = true
			}
		}
	}
	helper.stateMu.Unlock()
	cancelRelease()
	if witnessAction != "" {
		if err := helper.waitForWitnessSelectorUnlink(); err != nil {
			return helper.exitAtWitnessAction(fmt.Errorf("wait for root to unlink the exact post-RELEASE selector: %w", err))
		}
		return helper.exitAtWitnessAction(nil)
	}
	if err == nil {
		registerContext, cancel := context.WithTimeout(context.Background(), linuxOwnerAnchorRequestTimeout)
		registerErr := helper.anchorClient.RegisterProcess(registerContext, helper.grant, helper.helper, helper.helper, gateProcess, "native", int(prepared.PIDFD().Fd()))
		cancel()
		if registerErr != nil {
			err = linuxgate.NewReleaseSubStepError(linuxgate.ReleaseSubStepRegister,
				linuxgate.ReleaseArmRegisterProcess, 0,
				fmt.Errorf("register same-PID B exec with owner anchor: %w", registerErr))
		} else if _, waitErr := helper.ensureGateWait(); waitErr != nil {
			err = linuxgate.NewReleaseSubStepError(linuxgate.ReleaseSubStepRegister,
				linuxgate.ReleaseArmRegisterWaiter, 0,
				fmt.Errorf("start exact helper-owned gate waiter: %w", waitErr))
		}
	}
	helper.stateMu.Lock()
	helper.releaseInFlight = false
	close(releaseDone)
	sequence, leaseDeadline, leaseLive = helper.lease.releaseGuard()
	ownerLost := helper.ownerLost
	stopRequested := helper.stopRequested || helper.stopAttempted
	helper.stateMu.Unlock()
	if err != nil || ownerLost || stopRequested || !leaseLive {
		ctx, cancel := context.WithTimeout(context.Background(), linuxOwnerHelperV2StopTimeout)
		stopEvidence, stopErr := helper.stopOwned(ctx)
		cancel()
		code := "release_outcome_unknown"
		if ownerLost {
			code = "owner_lost_during_release"
		} else if !leaseLive {
			code = "lease_expired_during_release"
		}
		var evidence *LinuxOwnerHelperV2StopEvidence
		if stopErr == nil {
			copy := stopEvidence
			evidence = &copy
		}
		detail := linuxOwnerHelperV2ReleaseErrorDetailFor(err, ownerLost, leaseLive, stopRequested)
		responseErr := helper.writeResponseWithDetail(connection, detail, "release", "unresolved", nil, nil, nil, nil, nil, sequence, evidence, code)
		if stopErr != nil {
			helper.requestAnchorTakeover()
		}
		return responseErr
	}
	return helper.writeResponse(connection, "release", "released", nil, nil, nil, nil, nil, sequence, nil, "")
}
