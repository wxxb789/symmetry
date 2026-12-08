//go:build linux && amd64

package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"golang.org/x/sys/unix"
)

func startLinuxOwnerAnchorHelperV2(anchor *linuxOwnerAnchor, grant LinuxOwnerAnchorGrant, ownerProcess authority.LinuxCgroupProcessIdentity, leafFD, ownerPipeFD int, witness *linuxOwnerAnchorWitnessConfig, beforeFork func() error) (*linuxOwnerAnchorRun, error) {
	if anchor == nil || grant.Validate() != nil || ownerProcess.Validate() != nil || leafFD < 0 || ownerPipeFD < 0 ||
		!grant.Anchor.Equal(anchor.identity) || !grant.Parent.Equal(anchor.parent.Identity()) || beforeFork == nil {
		return nil, errors.New("Linux owner anchor helper launch grant is incomplete")
	}
	if witness != nil && (witness.RunID != grant.RunKey.RunID || witness.Generation != grant.RunKey.Generation) {
		return nil, errors.New("Linux owner anchor witness selector differs from the exact RunKey")
	}
	if err := verifyLinuxOwnerHelperEndpointVacant(grant.RecoveryEndpoint, anchor.owner.AUID); err != nil {
		return nil, err
	}
	leaf, err := anchor.parent.AdoptLeaf(grant.Leaf.LeafName, leafFD, grant.Leaf)
	if err != nil {
		return nil, fmt.Errorf("anchor adopt exact helper leaf pin: %w", err)
	}
	defer leaf.Close()
	leafFile, err := leaf.DuplicateFD()
	if err != nil {
		return nil, err
	}
	parentFile, err := anchor.parent.DuplicateFD()
	if err != nil {
		_ = leafFile.Close()
		return nil, err
	}
	ownerRead, err := unix.FcntlInt(uintptr(ownerPipeFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		closeLinuxOwnerHelperFiles(leafFile, parentFile)
		return nil, fmt.Errorf("duplicate daemon owner-death pipe for helper: %w", err)
	}
	ownerFile := os.NewFile(uintptr(ownerRead), "symmetry-owner-helper-owner-latch")
	if ownerFile == nil {
		_ = unix.Close(ownerRead)
		closeLinuxOwnerHelperFiles(leafFile, parentFile)
		return nil, errors.New("wrap daemon owner-death pipe for helper")
	}
	bootFDs, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		closeLinuxOwnerHelperFiles(leafFile, parentFile, ownerFile)
		return nil, fmt.Errorf("create fixed helper bootstrap channel: %w", err)
	}
	anchorBoot := os.NewFile(uintptr(bootFDs[0]), "symmetry-owner-anchor-helper-bootstrap")
	helperBoot := os.NewFile(uintptr(bootFDs[1]), "symmetry-owner-helper-bootstrap")
	if anchorBoot == nil || helperBoot == nil {
		_ = unix.Close(bootFDs[0])
		_ = unix.Close(bootFDs[1])
		closeLinuxOwnerHelperFiles(leafFile, parentFile, ownerFile)
		return nil, errors.New("wrap fixed helper bootstrap channel")
	}
	command := exec.Command("/proc/self/exe", "-linux-owner-helper-v2")
	command.Args = []string{"symmetry-daemon", "-linux-owner-helper-v2"}
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	command.Dir = "/"
	command.ExtraFiles = []*os.File{helperBoot, leafFile, parentFile, ownerFile}
	helperPIDFD := -1
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, PidFD: &helperPIDFD}
	if err := beforeFork(); err != nil {
		closeLinuxOwnerHelperFiles(anchorBoot, helperBoot, leafFile, parentFile, ownerFile)
		return nil, fmt.Errorf("reserve exact RunKey before helper fork: %w", err)
	}
	if err := command.Start(); err != nil {
		closeLinuxOwnerHelperFiles(anchorBoot, helperBoot, leafFile, parentFile, ownerFile)
		return nil, fmt.Errorf("start the fixed hidden Linux owner helper: %w", err)
	}
	closeLinuxOwnerHelperFiles(helperBoot, leafFile, parentFile, ownerFile)
	if helperPIDFD < 0 {
		_ = anchorBoot.Close()
		return quarantineLinuxOwnerAnchorRun(grant, anchor.owner, authority.LinuxCgroupProcessIdentity{}, nil, leaf),
			errors.New("Linux owner helper was started without an exact pidfd; retain the RunKey as unresolved")
	}
	helperIdentity, identityErr := ProcessIdentity(command.Process.Pid)
	if identityErr != nil {
		file := os.NewFile(uintptr(helperPIDFD), "symmetry-owner-anchor-unresolved-helper-pidfd")
		quarantine := quarantineLinuxOwnerAnchorRun(grant, anchor.owner, authority.LinuxCgroupProcessIdentity{}, file, leaf)
		if file != nil {
			_ = pidfdKillAndReapUnidentified(int(file.Fd()))
			_ = file.Close()
		}
		_ = anchorBoot.Close()
		return quarantine, fmt.Errorf("capture exact new helper identity before granting it the RunKey: %w", identityErr)
	}
	helper := authority.LinuxCgroupProcessIdentity{PID: command.Process.Pid, Identity: helperIdentity}
	pidfdFile := os.NewFile(uintptr(helperPIDFD), "symmetry-owner-anchor-helper-pidfd")
	if pidfdFile == nil {
		_ = anchorBoot.Close()
		return nil, errors.New("wrap exact Linux owner helper pidfd")
	}
	run, err := newLinuxOwnerAnchorRun(grant, helper, pidfdFile, leaf, anchor.owner)
	if err != nil {
		quarantine := quarantineLinuxOwnerAnchorRun(grant, anchor.owner, helper, pidfdFile, leaf)
		_ = pidfdKillAndReap(pidfdFile, helper)
		_ = pidfdFile.Close()
		_ = anchorBoot.Close()
		return quarantine, fmt.Errorf("retain exact anchor/helper/leaf ownership before grant: %w", err)
	}
	_ = pidfdFile.Close()
	bootstrap := linuxOwnerHelperV2Bootstrap{
		Version: linuxOwnerHelperV2Version, Grant: grant, AnchorSocket: anchor.socketPath,
		OwnerProcess: ownerProcess,
	}
	if witness != nil {
		bootstrap.WitnessDropResponse = witness.DropResponse
		bootstrap.WitnessHelperAction = witness.HelperAction
		bootstrap.WitnessHoldForReleaseFile = witness.HoldForReleaseFile
		bootstrap.WitnessRunID = witness.RunID
		bootstrap.WitnessGeneration = witness.Generation
	}
	encoded, err := json.Marshal(bootstrap)
	if err != nil || len(encoded) > linuxOwnerAnchorMaxFrame {
		_ = anchorBoot.Close()
		return run, errors.Join(errors.New("encode bounded Linux owner helper bootstrap"), err)
	}
	if err := writeLinuxOwnerHelperV2Bootstrap(anchorBoot, encoded); err != nil {
		_ = anchorBoot.Close()
		return run, fmt.Errorf("send authenticated fixed helper bootstrap: %w", err)
	}
	ready, err := readLinuxOwnerHelperV2BootstrapReady(anchorBoot, linuxOwnerHelperV2StartupWait)
	_ = anchorBoot.Close()
	if err != nil {
		return run, fmt.Errorf("wait for exact helper startup acknowledgement: %w", err)
	}
	if ready.Version != linuxOwnerHelperV2Version || ready.Status != "ready" || !ready.Helper.Equal(helper) || ready.Endpoint != grant.RecoveryEndpoint {
		return run, errors.New("Linux owner helper startup acknowledgement differs from the exact child and endpoint")
	}
	if err := verifyLinuxOwnerAProcess(helper.PID, helper.Identity, anchor.owner.AUID, anchor.owner.AGID, anchor.identity.PID, anchor.managerPath); err != nil {
		return run, fmt.Errorf("verify launched helper credentials and manager membership: %w", err)
	}
	if err := verifyLinuxOwnerAnchorPIDFD(int(run.helperPIDFD.Fd()), helper); err != nil {
		return run, fmt.Errorf("verify launched helper pidfd after bootstrap: %w", err)
	}
	return run, nil
}

func (client *LinuxOwnerAnchorClient) RetireHelper(ctx context.Context, grant LinuxOwnerAnchorGrant, helper authority.LinuxCgroupProcessIdentity, proof authority.SupervisorHandoffReleaseProof) error {
	if client == nil || ctx == nil || grant.Validate() != nil || helper.Validate() != nil || proof.Validate() != nil {
		return errors.New("Linux owner anchor retirement is incomplete")
	}
	request := linuxOwnerAnchorRequest{
		Version: linuxOwnerAnchorProtocolVersion, Operation: linuxOwnerAnchorOperationRetire,
		Grant: grant, Helper: &helper, ReleaseProof: &proof,
	}
	response, rights, err := client.exchange(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if !response.matches(grant, linuxOwnerAnchorOperationRetire) || (response.Status != "retired" && response.Status != "already_retired") || len(rights) != 0 {
		return errors.New("Linux owner anchor retained the helper or leaf after retirement request")
	}
	return nil
}

func (client *LinuxOwnerAnchorClient) RetirePreGateHelper(ctx context.Context, grant LinuxOwnerAnchorGrant, helper authority.LinuxCgroupProcessIdentity, proof authority.LinuxCgroupPreGateReleaseProof) error {
	if client == nil || ctx == nil || grant.Validate() != nil || helper.Validate() != nil || proof.Validate() != nil {
		return errors.New("Linux owner anchor pre-gate retirement is incomplete")
	}
	request := linuxOwnerAnchorRequest{
		Version: linuxOwnerAnchorProtocolVersion, Operation: linuxOwnerAnchorOperationRetire,
		Grant: grant, Helper: &helper, PreGateReleaseProof: &proof,
	}
	response, rights, err := client.exchange(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if !response.matches(grant, linuxOwnerAnchorOperationRetire) || (response.Status != "retired" && response.Status != "already_retired") || len(rights) != 0 {
		return errors.New("Linux owner anchor retained pre-gate helper pins after retirement")
	}
	return nil
}

func (client *LinuxOwnerAnchorClient) RetireClearedRun(ctx context.Context, key LinuxOwnerAnchorRunKey, fence protocol.Fence, helper authority.LinuxCgroupProcessIdentity, release LinuxCgroupV2Release) error {
	normalProof, normalIssued := release.Snapshot()
	preGateProof, preGateIssued := release.SnapshotPreGate()
	if normalIssued == preGateIssued {
		return errors.New("Linux cgroup release capability is absent or ambiguous")
	}
	if normalIssued {
		return client.retireClearedRunWithProofs(ctx, key, fence, helper, &normalProof, nil)
	}
	return client.retireClearedRunWithProofs(ctx, key, fence, helper, nil, &preGateProof)
}

// RetireClearedRunWithProof is the restart-safe path for the exact durable
// post-clear normal release tombstone. It does not manufacture an opaque
// release capability; the anchor independently verifies its retained pins.
func (client *LinuxOwnerAnchorClient) RetireClearedRunWithProof(
	ctx context.Context,
	key LinuxOwnerAnchorRunKey,
	fence protocol.Fence,
	helper authority.LinuxCgroupProcessIdentity,
	proof authority.SupervisorHandoffReleaseProof,
) error {
	if proof.Validate() != nil || proof.CgroupIdentity == nil {
		return errors.New("Linux cleared-run normal release proof is incomplete")
	}
	proofCopy := proof.Clone()
	return client.retireClearedRunWithProofs(ctx, key, fence, helper, &proofCopy, nil)
}

// RetirePreGateClearedRunWithProof is the restart-safe path for the exact
// durable post-clear PID-zero release tombstone.
func (client *LinuxOwnerAnchorClient) RetirePreGateClearedRunWithProof(
	ctx context.Context,
	key LinuxOwnerAnchorRunKey,
	fence protocol.Fence,
	helper authority.LinuxCgroupProcessIdentity,
	proof authority.LinuxCgroupPreGateReleaseProof,
) error {
	if proof.Validate() != nil {
		return errors.New("Linux cleared-run pre-gate release proof is incomplete")
	}
	proofCopy := proof.Clone()
	return client.retireClearedRunWithProofs(ctx, key, fence, helper, nil, &proofCopy)
}

// sendRetireRequest does the authenticated bounded send/read the two retired-run paths share; each
// caller keeps its own response verification and purpose text, so the errors stay byte-identical.
func (client *LinuxOwnerAnchorClient) sendRetireRequest(
	ctx context.Context,
	request linuxOwnerAnchorRequest,
	expectedAnchor authority.LinuxCgroupProcessIdentity,
	purpose string,
) (linuxOwnerAnchorResponse, error) {
	connection, stopClose, err := client.dial(ctx, linuxOwnerAnchorTimeoutFor(request.Operation))
	if err != nil {
		return linuxOwnerAnchorResponse{}, err
	}
	defer connection.Close()
	defer stopClose()
	if err := verifyLinuxOwnerAnchorPeer(connection, client.owner, expectedAnchor); err != nil {
		return linuxOwnerAnchorResponse{}, fmt.Errorf("authenticate anchor for %s retirement: %w", purpose, err)
	}
	clientIdentity, err := ProcessIdentity(os.Getpid())
	if err != nil {
		return linuxOwnerAnchorResponse{}, err
	}
	request.ClientPID = os.Getpid()
	request.ClientIdentity = clientIdentity
	encoded, err := json.Marshal(request)
	if err != nil || len(encoded) > linuxOwnerAnchorMaxFrame {
		return linuxOwnerAnchorResponse{}, errors.Join(fmt.Errorf("encode bounded %s retirement request", purpose), err)
	}
	if written, _, err := connection.WriteMsgUnix(encoded, nil, nil); err != nil || written != len(encoded) {
		return linuxOwnerAnchorResponse{}, fmt.Errorf("send %s retirement request: %w", purpose, errOr(err, io.ErrShortWrite))
	}
	response, rights, err := readLinuxOwnerAnchorResponse(connection)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return linuxOwnerAnchorResponse{}, err
	}
	return response, nil
}

func (client *LinuxOwnerAnchorClient) retireClearedRunWithProofs(
	ctx context.Context,
	key LinuxOwnerAnchorRunKey,
	fence protocol.Fence,
	helper authority.LinuxCgroupProcessIdentity,
	normalProof *authority.SupervisorHandoffReleaseProof,
	preGateProof *authority.LinuxCgroupPreGateReleaseProof,
) error {
	if client == nil || ctx == nil || !validLinuxOwnerAnchorRunID(key.RunID) || key.Generation <= 0 ||
		fence.Generation != key.Generation || helper.Validate() != nil || (normalProof == nil) == (preGateProof == nil) {
		return errors.New("Linux cleared-run retirement identity is incomplete")
	}
	var anchor authority.LinuxCgroupProcessIdentity
	var parent authority.LinuxCgroupParentIdentity
	var ownerUID uint32
	if normalProof != nil {
		if normalProof.Validate() != nil || normalProof.CgroupIdentity == nil {
			return errors.New("normal Linux release capability lacks its exact cgroup receipt")
		}
		anchor = authority.LinuxCgroupProcessIdentity{PID: normalProof.AnchorPID, Identity: normalProof.AnchorIdentity}
		parent = normalProof.CgroupIdentity.Parent
		ownerUID = normalProof.OwnerUID
	} else {
		if preGateProof.Validate() != nil {
			return errors.New("pre-gate Linux release capability lacks its exact reservation receipt")
		}
		anchor = preGateProof.Receipt.Anchor
		parent = preGateProof.Receipt.CgroupIdentity.Parent
		ownerUID = preGateProof.Receipt.OwnerUID
	}
	if anchor.Validate() != nil || parent.Validate() != nil || ownerUID != client.owner.AUID {
		return errors.New("Linux release capability differs from the fixed anchor owner")
	}
	request := linuxOwnerAnchorRequest{
		Version: linuxOwnerAnchorProtocolVersion, Operation: linuxOwnerAnchorOperationRetireCleared,
		RunKey: key, Fence: fence, Helper: &helper,
	}
	if normalProof != nil {
		request.ReleaseProof = normalProof
	} else {
		request.PreGateReleaseProof = preGateProof
	}
	response, err := client.sendRetireRequest(ctx, request, anchor, "cleared-run")
	if err != nil {
		return err
	}
	if response.Version != linuxOwnerAnchorProtocolVersion || response.Operation != linuxOwnerAnchorOperationRetireCleared ||
		(response.Status != "retired" && response.Status != "already_retired") || response.RunKey != key || response.Fence != fence ||
		!response.Anchor.Equal(anchor) || !response.Parent.Equal(parent) || response.OwnerUID != ownerUID || response.ManagerPath != parent.Path ||
		response.Helper == nil || !response.Helper.Equal(helper) {
		return errors.New("anchor retirement response differs from the exact cleared RunKey/fence and release capability")
	}
	return nil
}

func (client *LinuxOwnerAnchorClient) RetireAbortedHelper(ctx context.Context, key LinuxOwnerAnchorRunKey, fence protocol.Fence, helper authority.LinuxCgroupProcessIdentity, proof authority.LinuxCgroupReservationAbortProof) error {
	if client == nil || ctx == nil || !validLinuxOwnerAnchorRunID(key.RunID) || key.Generation <= 0 ||
		fence.Generation != key.Generation || helper.Validate() != nil || proof.Validate() != nil {
		return errors.New("Linux aborted-helper retirement is incomplete")
	}
	anchor := proof.Anchor
	request := linuxOwnerAnchorRequest{
		Version: linuxOwnerAnchorProtocolVersion, Operation: linuxOwnerAnchorOperationRetireAborted,
		RunKey: key, Fence: fence, Helper: &helper, AbortProof: &proof,
	}
	response, err := client.sendRetireRequest(ctx, request, anchor, "aborted-helper")
	if err != nil {
		return err
	}
	if response.Version != linuxOwnerAnchorProtocolVersion || response.Operation != linuxOwnerAnchorOperationRetireAborted ||
		(response.Status != "retired" && response.Status != "already_retired") || response.RunKey != key || response.Fence != fence ||
		!response.Anchor.Equal(anchor) || response.Helper == nil || !response.Helper.Equal(helper) {
		return errors.New("anchor did not retire the exact aborted helper proof")
	}
	return nil
}
