//go:build linux && amd64

package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

// LinuxOwnerHelperV2StopEvidence contains only measured v2 stop observations;
// it is not a State receipt and cannot clear a journal or release a cgroup.
type LinuxOwnerHelperV2StopEvidence struct {
	Version          int                                    `json:"version"`
	RunKey           LinuxOwnerAnchorRunKey                 `json:"run_key"`
	Fence            protocolFence                          `json:"fence"`
	LaunchToken      string                                 `json:"launch_token"`
	Parent           authority.LinuxCgroupParentIdentity    `json:"parent"`
	Leaf             authority.LinuxCgroupIdentity          `json:"leaf"`
	Anchor           authority.LinuxCgroupProcessIdentity   `json:"anchor"`
	Helper           authority.LinuxCgroupProcessIdentity   `json:"helper"`
	AnchorStop       *LinuxOwnerAnchorStopEvidence          `json:"anchor_stop"`
	RunReapEvidence  []LinuxOwnerAnchorReapEvidence         `json:"run_reap_evidence,omitempty"`
	Launcher         authority.LinuxCgroupProcessIdentity   `json:"launcher"`
	Gate             authority.LinuxCgroupGateIdentity      `json:"gate"`
	Proof            authority.LinuxCgroupStopProof         `json:"proof"`
	DescendantCount  uint64                                 `json:"descendant_count"`
	DescendantDigest string                                 `json:"descendant_digest"`
	PreGate          *LinuxOwnerHelperV2PreGateStopEvidence `json:"pre_gate,omitempty"`
}

// LinuxOwnerHelperV2PreGateStopEvidence is the helper's measured no-A-gate stop branch; only the
// daemon creates the State receipt, from the exact journal grant and this typed physical evidence.
type LinuxOwnerHelperV2PreGateStopEvidence struct {
	Version                int                                        `json:"version"`
	RunKey                 LinuxOwnerAnchorRunKey                     `json:"run_key"`
	Fence                  protocolFence                              `json:"fence"`
	LaunchToken            string                                     `json:"launch_token"`
	Parent                 authority.LinuxCgroupParentIdentity        `json:"parent"`
	Leaf                   authority.LinuxCgroupIdentity              `json:"leaf"`
	Anchor                 authority.LinuxCgroupProcessIdentity       `json:"anchor"`
	Helper                 authority.LinuxCgroupProcessIdentity       `json:"helper"`
	AnchorStop             *LinuxOwnerAnchorStopEvidence              `json:"anchor_stop"`
	PrepareAttempted       bool                                       `json:"prepare_attempted"`
	Launcher               *authority.LinuxCgroupProcessIdentity      `json:"launcher,omitempty"`
	LauncherExit           *authority.LinuxCgroupExitProof            `json:"launcher_exit,omitempty"`
	GateOutcome            *authority.LinuxCgroupGateProductionResult `json:"gate_outcome,omitempty"`
	Proof                  *authority.LinuxCgroupPreGateStopProof     `json:"proof,omitempty"`
	NoProducerCanAct       bool                                       `json:"no_producer_can_act"`
	PinnedLeafFD           bool                                       `json:"pinned_leaf_fd"`
	CgroupKillAcknowledged bool                                       `json:"cgroup_kill_acknowledged"`
	CgroupPopulatedZero    bool                                       `json:"cgroup_populated_zero"`
	NoMigrationObserved    bool                                       `json:"no_migration_observed"`
	DescendantsReaped      bool                                       `json:"descendants_reaped"`
	DescendantCount        uint64                                     `json:"descendant_count"`
	DescendantDigest       string                                     `json:"descendant_digest"`
}

func (evidence LinuxOwnerHelperV2PreGateStopEvidence) ValidateFor(grant LinuxOwnerAnchorGrant, helper authority.LinuxCgroupProcessIdentity) error {
	if grant.Validate() != nil || helper.Validate() != nil || evidence.Version != linuxOwnerHelperV2Version ||
		evidence.RunKey != grant.RunKey || evidence.Fence != grant.Fence || evidence.LaunchToken != grant.LaunchToken ||
		!evidence.Parent.Equal(grant.Parent) || !evidence.Leaf.Equal(grant.Leaf) || !evidence.Anchor.Equal(grant.Anchor) ||
		!evidence.Helper.Equal(helper) || evidence.AnchorStop == nil ||
		evidence.AnchorStop.ValidateFor(grant, helper, grant.Anchor, nil, false) != nil ||
		!evidence.NoProducerCanAct || !evidence.PinnedLeafFD ||
		!evidence.CgroupKillAcknowledged || !evidence.CgroupPopulatedZero || !evidence.NoMigrationObserved || !evidence.DescendantsReaped {
		return errors.New("Linux owner helper pre-gate stop evidence differs from the exact reservation or physical observations")
	}
	if !isLowerHexSHA256(evidence.DescendantDigest) {
		return errors.New("Linux owner helper pre-gate stop evidence has an invalid exact-child digest")
	}
	if !evidence.PrepareAttempted {
		if evidence.Launcher != nil || evidence.LauncherExit != nil || evidence.GateOutcome != nil || evidence.Proof != nil {
			return errors.New("Linux owner helper pre-effect evidence contains a launcher or gate result")
		}
		return nil
	}
	if evidence.Launcher == nil || evidence.Launcher.Validate() != nil || evidence.LauncherExit == nil ||
		evidence.LauncherExit.Validate() != nil || evidence.GateOutcome == nil || evidence.Proof == nil ||
		!evidence.LauncherExit.ValidForOwnedDescendant(*evidence.Launcher, helper, grant.Anchor, nil) ||
		evidence.GateOutcome.ValidateFor(grant.LaunchToken, *evidence.Launcher) != nil {
		return errors.New("Linux owner helper no-gate evidence lacks the authenticated launcher exit")
	}
	proof := evidence.Proof
	if proof.Version != authority.LinuxCgroupIdentityVersion || proof.Kind != authority.LinuxCgroupStopProofHelper ||
		!proof.Issuer.Equal(helper) || !proof.Reaper.Equal(helper) || !proof.PinnedLeafFD ||
		!proof.CgroupKillAcknowledged || !proof.CgroupPopulatedZero || !proof.NoMigrationObserved ||
		!proof.ProducerFenced || !proof.DescendantsReaped || !proof.LauncherExit.Equal(*evidence.LauncherExit) ||
		!proof.GateOutcome.Equal(*evidence.GateOutcome) ||
		proof.CgroupKillAcknowledged != evidence.AnchorStop.KillAcknowledged ||
		proof.CgroupPopulatedZero != evidence.AnchorStop.CgroupPopulatedZero ||
		proof.NoMigrationObserved != evidence.AnchorStop.NoMigrationObserved ||
		proof.ProducerFenced != evidence.AnchorStop.ProducerFenced {
		return errors.New("Linux owner helper pre-gate physical proof is inconsistent")
	}
	return nil
}

func (evidence LinuxOwnerHelperV2StopEvidence) ValidateFor(grant LinuxOwnerAnchorGrant, helper authority.LinuxCgroupProcessIdentity, launcher authority.LinuxCgroupProcessIdentity, gate authority.LinuxCgroupGateIdentity) error {
	if grant.Validate() != nil || helper.Validate() != nil || evidence.Version != linuxOwnerHelperV2Version ||
		evidence.RunKey != grant.RunKey || evidence.Fence != grant.Fence ||
		evidence.LaunchToken != grant.LaunchToken || !evidence.Parent.Equal(grant.Parent) || !evidence.Leaf.Equal(grant.Leaf) ||
		!evidence.Anchor.Equal(grant.Anchor) || !evidence.Helper.Equal(helper) {
		return errors.New("Linux owner helper stop evidence differs from the exact RunKey, fence, gate, or producers")
	}
	if evidence.PreGate != nil {
		if evidence.AnchorStop != nil || len(evidence.RunReapEvidence) != 0 || evidence.PreGate.ValidateFor(grant, helper) != nil ||
			launcher.Validate() == nil || gate.Validate() == nil {
			return errors.New("Linux owner helper pre-gate stop evidence is mixed with gate-bound authority")
		}
		return nil
	}
	if evidence.AnchorStop == nil || evidence.AnchorStop.HelperExit != nil || len(evidence.RunReapEvidence) != 0 ||
		evidence.AnchorStop.ValidateFor(grant, helper, grant.Anchor, nil, false) != nil ||
		evidence.AnchorStop.UntrustedProcess != nil ||
		!equalLinuxOwnerAnchorProcessPointer(evidence.AnchorStop.Launcher, &launcher) ||
		!equalLinuxOwnerAnchorGatePointer(evidence.AnchorStop.Gate, &gate) ||
		evidence.Proof.CgroupKillAcknowledged != evidence.AnchorStop.KillAcknowledged ||
		evidence.Proof.CgroupPopulatedZero != evidence.AnchorStop.CgroupPopulatedZero ||
		evidence.Proof.NoMigrationObserved != evidence.AnchorStop.NoMigrationObserved ||
		evidence.Proof.ProducerFenced != evidence.AnchorStop.ProducerFenced ||
		launcher.Validate() != nil || gate.Validate() != nil || !evidence.Launcher.Equal(launcher) ||
		!evidence.Gate.Equal(gate) || evidence.Proof.ValidateFor(linuxOwnerHelperV2Supervisor(grant, helper, launcher, gate, evidence.Proof.LauncherExit)) != nil {
		return errors.New("Linux owner helper gate stop proof differs from the exact producer identities")
	}
	if !isLowerHexSHA256(evidence.DescendantDigest) {
		return errors.New("Linux owner helper stop evidence has an invalid exact-child digest")
	}
	return nil
}

// ValidateMirrorFor validates the post-helper-death anchor takeover proof: unlike ValidateFor it
// requires the anchor's exact helper exit and run-wide wait/reap set, never helper-supplied booleans.
func (evidence LinuxOwnerHelperV2StopEvidence) ValidateMirrorFor(
	grant LinuxOwnerAnchorGrant,
	helper, mirror authority.LinuxCgroupProcessIdentity,
	launcher authority.LinuxCgroupProcessIdentity,
	launcherExit authority.LinuxCgroupExitProof,
	gate authority.LinuxCgroupGateIdentity,
) error {
	if grant.Validate() != nil || helper.Validate() != nil || mirror.Validate() != nil ||
		launcher.Validate() != nil || launcherExit.Validate() != nil || gate.Validate() != nil || evidence.PreGate != nil ||
		evidence.Version != linuxOwnerHelperV2Version || evidence.RunKey != grant.RunKey ||
		evidence.Fence != grant.Fence || evidence.LaunchToken != grant.LaunchToken ||
		!evidence.Parent.Equal(grant.Parent) || !evidence.Leaf.Equal(grant.Leaf) ||
		!evidence.Anchor.Equal(grant.Anchor) || !evidence.Helper.Equal(helper) ||
		!evidence.Launcher.Equal(launcher) || !evidence.Gate.Equal(gate) || evidence.AnchorStop == nil ||
		evidence.AnchorStop.HelperExit == nil ||
		!equalLinuxOwnerAnchorProcessPointer(evidence.AnchorStop.Launcher, &launcher) ||
		!equalLinuxOwnerAnchorGatePointer(evidence.AnchorStop.Gate, &gate) ||
		evidence.AnchorStop.UserNamespace == nil ||
		!launcherExit.Process.Equal(launcher) || !launcherExit.ValidForOwnedDescendant(launcher, helper, grant.Anchor, nil) ||
		evidence.DescendantCount != evidence.AnchorStop.ReapCount || evidence.DescendantDigest != evidence.AnchorStop.ReapDigest {
		return errors.New("Linux v2 mirror stop evidence differs from the exact helper-death run")
	}
	if err := evidence.AnchorStop.ValidateFor(grant, helper, grant.Anchor, evidence.RunReapEvidence, true); err != nil {
		return fmt.Errorf("validate cached anchor mirror stop/reap evidence: %w", err)
	}
	if evidence.AnchorStop.HelperExit.Validate() != nil || !evidence.AnchorStop.HelperExit.ValidFor(helper, grant.Anchor) ||
		evidence.Proof.HelperExit == nil || !evidence.Proof.HelperExit.Equal(*evidence.AnchorStop.HelperExit) ||
		evidence.Proof.Kind != authority.LinuxCgroupStopProofMirror || !evidence.Proof.Issuer.Equal(mirror) ||
		!evidence.Proof.Reaper.Equal(grant.Anchor) || evidence.Proof.PinnedLeafFD != evidence.AnchorStop.PinnedLeafFD ||
		!evidence.Proof.LauncherExit.Equal(launcherExit) ||
		evidence.Proof.CgroupKillAcknowledged != evidence.AnchorStop.KillAcknowledged ||
		evidence.Proof.CgroupPopulatedZero != evidence.AnchorStop.CgroupPopulatedZero ||
		evidence.Proof.NoMigrationObserved != evidence.AnchorStop.NoMigrationObserved ||
		evidence.Proof.ProducerFenced != evidence.AnchorStop.ProducerFenced ||
		!evidence.Proof.DescendantsReaped {
		return errors.New("Linux v2 mirror proof is not derived from the exact anchor stop and helper exit")
	}
	var gateReap *LinuxOwnerAnchorReapEvidence
	for index := range evidence.RunReapEvidence {
		item := &evidence.RunReapEvidence[index]
		if item.ProcessRole != "gate" && item.ProcessRole != "native" {
			continue
		}
		if !item.Process.Equal(gate.Process) ||
			item.ProcessRole == "native" && !evidence.AnchorStop.GateReleaseAuthorized || gateReap != nil {
			return errors.New("Linux v2 mirror run-reap set contains an invalid or duplicate same-PID gate transition")
		}
		gateReap = item
	}
	if gateReap != nil && !gateReap.ProcessExit.Equal(evidence.Proof.GateExit) {
		return errors.New("Linux v2 mirror gate exit differs from the anchor's exact run-reap set")
	}
	supervisor := linuxOwnerHelperV2Supervisor(grant, helper, launcher, gate, launcherExit)
	mirrorCopy := mirror
	supervisor.Mirror = &mirrorCopy
	if err := evidence.Proof.ValidateFor(supervisor); err != nil {
		return fmt.Errorf("validate Linux v2 mirror StopReceipt proof: %w", err)
	}
	return nil
}

func isLowerHexSHA256(value string) bool {
	digest, err := hex.DecodeString(value)
	return err == nil && len(digest) == sha256.Size && hex.EncodeToString(digest) == value
}

func (helper *linuxOwnerHelperV2) stopEvidenceSnapshot() *LinuxOwnerHelperV2StopEvidence {
	if helper == nil {
		return nil
	}
	helper.stateMu.Lock()
	defer helper.stateMu.Unlock()
	if helper.stopEvidence == nil {
		return nil
	}
	evidence := cloneLinuxOwnerHelperV2StopEvidence(*helper.stopEvidence)
	return &evidence
}

func (helper *linuxOwnerHelperV2) baseResponse(operation, status string) linuxOwnerHelperV2Response {
	return linuxOwnerHelperV2Response{
		Version: linuxOwnerHelperV2Version, Operation: operation, Status: status,
		RunKey: helper.grant.RunKey, Fence: helper.grant.Fence, LaunchToken: helper.grant.LaunchToken,
		Helper: helper.helper,
	}
}

func (helper *linuxOwnerHelperV2) writeResponse(connection *net.UnixConn, operation, status string, launcher *authority.LinuxCgroupProcessIdentity, gate *authority.LinuxCgroupGateIdentity, launcherExit *authority.LinuxCgroupExitProof, gateProcess *authority.LinuxCgroupProcessIdentity, gateOutcome *authority.LinuxCgroupGateProductionResult, leaseSequence uint64, evidence *LinuxOwnerHelperV2StopEvidence, errorCode string, fds ...int) error {
	return helper.writeResponseWithDetail(connection, nil, operation, status, launcher, gate, launcherExit, gateProcess, gateOutcome, leaseSequence, evidence, errorCode, fds...)
}

// The unresolved release response is the only writer of the bounded release
// error detail; every other response passes nil.
func (helper *linuxOwnerHelperV2) writeResponseWithDetail(connection *net.UnixConn, releaseErrorDetail *LinuxOwnerHelperV2ReleaseErrorDetail, operation, status string, launcher *authority.LinuxCgroupProcessIdentity, gate *authority.LinuxCgroupGateIdentity, launcherExit *authority.LinuxCgroupExitProof, gateProcess *authority.LinuxCgroupProcessIdentity, gateOutcome *authority.LinuxCgroupGateProductionResult, leaseSequence uint64, evidence *LinuxOwnerHelperV2StopEvidence, errorCode string, fds ...int) error {
	if err := releaseErrorDetail.Validate(); err != nil {
		return fmt.Errorf("Linux owner helper release response detail: %w", err)
	}
	if helper.dropWitnessResponse(connection, operation, status, evidence) {
		return nil
	}
	response := helper.baseResponse(operation, status)
	response.Launcher = launcher
	response.Gate = gate
	response.LauncherExit = launcherExit
	response.GateProcess = gateProcess
	response.GateOutcome = gateOutcome
	response.LeaseSequence = leaseSequence
	response.StopEvidence = evidence
	response.ErrorCode = errorCode
	response.ReleaseErrorDetail = releaseErrorDetail
	helper.stateMu.Lock()
	response.OwnerLost = helper.ownerLost
	response.CommitAcknowledged = helper.commitAcknowledged
	response.ReleaseAttempted = helper.releaseAttempted
	response.Released = helper.released
	helper.stateMu.Unlock()
	return writeLinuxOwnerHelperV2Response(connection, response, fds...)
}

func (helper *linuxOwnerHelperV2) dropWitnessResponse(
	connection *net.UnixConn,
	operation, status string,
	evidence *LinuxOwnerHelperV2StopEvidence,
) bool {
	if helper == nil || connection == nil {
		return false
	}
	helper.stateMu.Lock()
	if helper.witnessDropUsed || helper.witnessRunKey != helper.grant.RunKey ||
		helper.witnessDropResponse != operation {
		helper.stateMu.Unlock()
		return false
	}
	mutated := false
	switch operation {
	case "stop":
		mutated = status == "stopped" && evidence != nil && helper.stopEvidence != nil &&
			evidence.RunKey == helper.grant.RunKey && evidence.Fence == helper.grant.Fence &&
			helper.stopEvidence.RunKey == helper.grant.RunKey && helper.stopEvidence.Fence == helper.grant.Fence
	case "ack-stop-receipt":
		mutated = status == "receipt_acknowledged" &&
			((helper.receiptAcknowledged && helper.acknowledgedReceipt != nil) || helper.acknowledgedPreGateReceipt != nil)
	}
	if !mutated {
		helper.stateMu.Unlock()
		return false
	}
	helper.witnessDropUsed = true
	helper.stateMu.Unlock()
	// The operation's measured state is already cached. Closing only this
	// response channel creates a lost-ACK witness without forging evidence.
	_ = connection.Close()
	return true
}

func (helper *linuxOwnerHelperV2) sendPrepareResponse(connection *net.UnixConn, response linuxOwnerHelperV2Response) error {
	if helper.dropPreparedGateResponse(connection, response) {
		return nil
	}
	if response.Operation == "gate-ready" && response.Gate != nil && helper.prepared != nil {
		pidfd, err := unix.FcntlInt(helper.prepared.PIDFD().Fd(), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("duplicate exact parked gate pidfd for daemon mirror: %w", err)
		}
		defer unix.Close(pidfd)
		return writeLinuxOwnerHelperV2Response(connection, response, pidfd)
	}
	if response.Operation == "prepare-failed" && response.GateProcess != nil && helper.prepared != nil {
		pidfd, err := unix.FcntlInt(helper.prepared.PIDFD().Fd(), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("duplicate unresolved gate pidfd for daemon recovery: %w", err)
		}
		defer unix.Close(pidfd)
		return writeLinuxOwnerHelperV2Response(connection, response, pidfd)
	}
	return writeLinuxOwnerHelperV2Response(connection, response)
}

func (helper *linuxOwnerHelperV2) dropPreparedGateResponse(connection *net.UnixConn, response linuxOwnerHelperV2Response) bool {
	if helper == nil || connection == nil {
		return false
	}
	helper.stateMu.Lock()
	cached := helper.prepareResponse
	valid := helper.witnessDropResponse == "launcher-ready" && !helper.witnessDropUsed &&
		helper.witnessRunKey == helper.grant.RunKey && helper.prepareStarted && helper.prepared != nil && helper.gate != nil &&
		helper.launcher != nil && helper.launcherExit != nil && cached != nil && cached.Operation == "gate-ready" &&
		cached.Status == "ready" && response.Operation == "gate-ready" && response.Status == "ready" &&
		cached.Gate != nil && response.Gate != nil && cached.Gate.Equal(*response.Gate) &&
		cached.Launcher != nil && response.Launcher != nil && cached.Launcher.Equal(*response.Launcher) &&
		cached.LauncherExit != nil && response.LauncherExit != nil && cached.LauncherExit.Equal(*response.LauncherExit) &&
		cached.UserNamespace != nil && response.UserNamespace != nil && *cached.UserNamespace == *response.UserNamespace &&
		helper.gateUserNamespace != nil && *helper.gateUserNamespace == *response.UserNamespace &&
		helper.gate.Equal(*response.Gate) && helper.launcher.Equal(*response.Launcher) && helper.launcherExit.Equal(*response.LauncherExit)
	if valid {
		helper.witnessDropUsed = true
	}
	helper.stateMu.Unlock()
	if !valid {
		return false
	}
	_ = connection.Close()
	return true
}

func (helper *linuxOwnerHelperV2) cachePrepareFailure(connection *net.UnixConn, code string, outcome *authority.LinuxCgroupGateProductionResult) error {
	response := linuxOwnerHelperV2Response{
		Version: linuxOwnerHelperV2Version, Operation: "prepare-failed", Status: "unresolved",
		RunKey: helper.grant.RunKey, Fence: helper.grant.Fence, LaunchToken: helper.grant.LaunchToken,
		Helper: helper.helper, ErrorCode: code, GateOutcome: outcome,
	}
	helper.stateMu.Lock()
	helper.prepareResponse = &response
	helper.stateMu.Unlock()
	return helper.sendPrepareResponse(connection, response)
}

func (helper *linuxOwnerHelperV2) handleStop(connection *net.UnixConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), linuxOwnerHelperV2StopTimeout)
	defer cancel()
	evidence, err := helper.stopOwned(ctx)
	if err != nil {
		responseErr := helper.writeResponse(connection, "stop", "unresolved", nil, nil, nil, nil, nil, 0, nil, linuxOwnerHelperV2ErrorCode(err))
		helper.requestAnchorTakeover()
		return responseErr
	}
	if evidence.PreGate != nil {
		return helper.writeResponse(connection, "stop", "stopped", evidence.PreGate.Launcher, nil, evidence.PreGate.LauncherExit, nil, evidence.PreGate.GateOutcome, 0, &evidence, "")
	}
	return helper.writeResponse(connection, "stop", "stopped", &evidence.Launcher, &evidence.Gate, &evidence.Proof.LauncherExit, nil, nil, 0, &evidence, "")
}

func (helper *linuxOwnerHelperV2) handleFenceBeforeAbort(connection *net.UnixConn) error {
	helper.stateMu.Lock()
	evidence := helper.stopEvidence
	if helper.finalizing || helper.finalized || evidence == nil || evidence.PreGate == nil || evidence.PreGate.PrepareAttempted || helper.prepareStarted ||
		!evidence.PreGate.NoProducerCanAct {
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "fence-before-abort", "rejected", nil, nil, nil, nil, nil, 0, nil, "launcher_or_gate_may_exist")
	}
	helper.finalizing = true
	helper.stateMu.Unlock()
	if err := helper.closeAfterClear(); err != nil {
		responseErr := helper.writeResponse(connection, "fence-before-abort", "unresolved", nil, nil, nil, nil, nil, 0, evidence, "helper_pin_retirement_failed")
		helper.requestAnchorTakeover()
		return responseErr
	}
	if err := helper.writeResponse(connection, "fence-before-abort", "fenced_before_abort", nil, nil, nil, nil, nil, 0, evidence, ""); err != nil {
		helper.requestAnchorTakeover()
		return err
	}
	helper.finalizeAfterClear(connection)
	return nil
}

func cloneLinuxOwnerHelperV2StopReceipt(receipt authority.StopReceipt) authority.StopReceipt {
	cloned := receipt
	if receipt.CgroupIdentity != nil {
		identity := *receipt.CgroupIdentity
		cloned.CgroupIdentity = &identity
	}
	if receipt.LinuxProof != nil {
		proof := *receipt.LinuxProof
		proof.LauncherExit = *cloneLinuxOwnerAnchorExitProof(&receipt.LinuxProof.LauncherExit)
		proof.GateExit = *cloneLinuxOwnerAnchorExitProof(&receipt.LinuxProof.GateExit)
		proof.HelperExit = cloneLinuxOwnerAnchorExitProof(receipt.LinuxProof.HelperExit)
		cloned.LinuxProof = &proof
	}
	return cloned
}

func (helper *linuxOwnerHelperV2) handleReceiptAck(connection *net.UnixConn, request linuxOwnerHelperV2Request) error {
	if (request.Receipt == nil) == (request.PreGateReceipt == nil) {
		return helper.writeResponse(connection, "ack-stop-receipt", "rejected", nil, nil, nil, nil, nil, 0, nil, "receipt_missing")
	}
	if request.PreGateReceipt != nil {
		helper.stateMu.Lock()
		evidence := helper.stopEvidence
		if helper.acknowledgedPreGateReceipt != nil {
			exactReplay := helper.acknowledgedPreGateReceipt.Equal(*request.PreGateReceipt)
			helper.stateMu.Unlock()
			if !exactReplay {
				return helper.writeResponse(connection, "ack-stop-receipt", "rejected", nil, nil, nil, nil, nil, 0, nil, "receipt_replay_conflict")
			}
			return helper.writeResponse(connection, "ack-stop-receipt", "receipt_acknowledged", nil, nil, nil, nil, nil, 0, evidence, "")
		}
		helper.stateMu.Unlock()
		if evidence == nil || evidence.PreGate == nil || evidence.PreGate.Proof == nil ||
			!linuxOwnerHelperV2PreGateReceiptMatches(*request.PreGateReceipt, helper.grant, helper.helper, *evidence.PreGate) {
			return helper.writeResponse(connection, "ack-stop-receipt", "rejected", nil, nil, nil, nil, nil, 0, nil, "pre_gate_receipt_differs_from_measured_stop")
		}
		helper.stateMu.Lock()
		receipt := request.PreGateReceipt.Clone()
		helper.acknowledgedPreGateReceipt = &receipt
		helper.stateMu.Unlock()
		return helper.writeResponse(connection, "ack-stop-receipt", "receipt_acknowledged", nil, nil, nil, nil, nil, 0, evidence, "")
	}
	helper.stateMu.Lock()
	evidence := helper.stopEvidence
	gate := cloneLinuxOwnerGateIdentity(helper.gate)
	launcher := cloneLinuxOwnerProcessIdentity(helper.launcher)
	if helper.receiptAcknowledged {
		exactReplay := helper.acknowledgedReceipt != nil && helper.acknowledgedReceipt.Equal(*request.Receipt)
		helper.stateMu.Unlock()
		if !exactReplay {
			return helper.writeResponse(connection, "ack-stop-receipt", "rejected", nil, nil, nil, nil, nil, 0, nil, "receipt_replay_conflict")
		}
		return helper.writeResponse(connection, "ack-stop-receipt", "receipt_acknowledged", nil, nil, nil, nil, nil, 0, evidence, "")
	}
	helper.stateMu.Unlock()
	if evidence == nil || gate == nil || launcher == nil || !linuxOwnerHelperV2ReceiptMatches(*request.Receipt, helper.grant, helper.helper, *launcher, *gate, evidence.Proof) {
		return helper.writeResponse(connection, "ack-stop-receipt", "rejected", nil, nil, nil, nil, nil, 0, nil, "receipt_differs_from_measured_stop")
	}
	clonedReceipt := cloneLinuxOwnerHelperV2StopReceipt(*request.Receipt)
	helper.stateMu.Lock()
	helper.receiptAcknowledged = true
	helper.acknowledgedReceipt = &clonedReceipt
	helper.stateMu.Unlock()
	return helper.writeResponse(connection, "ack-stop-receipt", "receipt_acknowledged", nil, nil, nil, nil, nil, 0, evidence, "")
}

func (helper *linuxOwnerHelperV2) handleFinalRelease(connection *net.UnixConn, request linuxOwnerHelperV2Request) (bool, error) {
	record, owner, alreadyFinalized, claimErr := helper.beginFinalization(request)
	if claimErr != nil {
		return false, helper.writeResponse(connection, "release-run", "rejected", nil, nil, nil, nil, nil, 0, nil, "finalization_proof_conflict")
	}
	evidence := helper.stopEvidenceSnapshot()
	if alreadyFinalized {
		return true, helper.writeResponse(connection, "release-run", "released_after_clear", nil, nil, nil, nil, nil, 0, evidence, "")
	}
	if !owner {
		if err := waitLinuxOwnerHelperV2Finalization(record); err != nil {
			return false, helper.writeResponse(connection, "release-run", "unresolved", nil, nil, nil, nil, nil, 0, evidence, "finalization_in_progress")
		}
		return true, helper.writeResponse(connection, "release-run", "released_after_clear", nil, nil, nil, nil, nil, 0, evidence, "")
	}
	return helper.performFinalRelease(connection, request, record)
}

func (helper *linuxOwnerHelperV2) completeFinalRelease(
	connection *net.UnixConn,
	record *linuxOwnerHelperV2Finalization,
	pinFailureCode string,
) (bool, error) {
	if err := helper.closeAfterClear(); err != nil {
		helper.finishFinalization(record, err, false)
		return false, helper.writeResponse(connection, "release-run", "rejected", nil, nil, nil, nil, nil, 0, nil, pinFailureCode)
	}
	helper.finishFinalization(record, nil, false)
	helper.finalizeAfterClear(connection)
	return true, helper.writeResponse(connection, "release-run", "released_after_clear", nil, nil, nil, nil, nil, 0, helper.stopEvidenceSnapshot(), "")
}

func (helper *linuxOwnerHelperV2) performFinalRelease(
	connection *net.UnixConn,
	request linuxOwnerHelperV2Request,
	record *linuxOwnerHelperV2Finalization,
) (bool, error) {
	if request.AbortProof != nil && request.ReleaseProof == nil && request.PreGateReleaseProof == nil {
		helper.stateMu.Lock()
		evidence := helper.stopEvidence
		helper.stateMu.Unlock()
		proof := request.AbortProof
		helperIdentity := helper.helper
		if proof.Validate() != nil || proof.Helper == nil || !proof.Helper.Equal(helperIdentity) ||
			!proof.ValidFor(helper.grant.LaunchToken, helper.grant.Parent, helper.grant.Leaf.LeafName, true,
				helper.grant.OwnerUID, helper.grant.Anchor, proof.Mirror, proof.Helper, proof.Launcher) ||
			evidence == nil || evidence.PreGate == nil || evidence.PreGate.PrepareAttempted ||
			!evidence.PreGate.NoProducerCanAct || !evidence.PreGate.PinnedLeafFD || !evidence.PreGate.CgroupKillAcknowledged ||
			!evidence.PreGate.CgroupPopulatedZero || !evidence.PreGate.NoMigrationObserved || !evidence.PreGate.DescendantsReaped {
			helper.finishFinalization(record, errors.New("reservation abort proof differs from measured pre-gate stop"), true)
			return false, helper.writeResponse(connection, "release-run", "rejected", nil, nil, nil, nil, nil, 0, nil, "reservation_abort_proof_mismatch")
		}
		return helper.completeFinalRelease(connection, record, "aborted_helper_pin_retirement_failed")
	}
	if request.PreGateReleaseProof != nil && request.ReleaseProof == nil {
		helper.stateMu.Lock()
		evidence := helper.stopEvidence
		receipt := helper.acknowledgedPreGateReceipt
		helper.stateMu.Unlock()
		proof := request.PreGateReleaseProof
		if evidence == nil || evidence.PreGate == nil || proof.Validate() != nil ||
			!proof.Receipt.CgroupIdentity.Equal(helper.grant.Leaf) || !proof.Receipt.Anchor.Equal(helper.grant.Anchor) ||
			!proof.Receipt.Helper.Equal(helper.helper) || !linuxOwnerHelperV2PreGateReceiptMatches(proof.Receipt, helper.grant, helper.helper, *evidence.PreGate) ||
			receipt != nil && !proof.ValidFor(*receipt) {
			helper.finishFinalization(record, errors.New("pre-gate release proof differs from the acknowledged receipt"), true)
			return false, helper.writeResponse(connection, "release-run", "rejected", nil, nil, nil, nil, nil, 0, nil, "pre_gate_release_or_receipt_mismatch")
		}
		if receipt == nil {
			receiptCopy := proof.Receipt.Clone()
			helper.stateMu.Lock()
			helper.acknowledgedPreGateReceipt = &receiptCopy
			helper.stateMu.Unlock()
		}
		return helper.completeFinalRelease(connection, record, "pre_gate_pin_retirement_failed")
	}
	if request.ReleaseProof == nil || request.PreGateReleaseProof != nil || request.AbortProof != nil {
		helper.finishFinalization(record, errors.New("normal release proof shape is invalid"), true)
		return false, helper.writeResponse(connection, "release-run", "rejected", nil, nil, nil, nil, nil, 0, nil, "release_proof_missing")
	}
	helper.stateMu.Lock()
	evidence := helper.stopEvidence
	gate := cloneLinuxOwnerGateIdentity(helper.gate)
	launcher := cloneLinuxOwnerProcessIdentity(helper.launcher)
	receiptAcknowledged := helper.receiptAcknowledged
	acknowledgedReceipt := helper.acknowledgedReceipt
	helper.stateMu.Unlock()
	if evidence == nil || gate == nil || launcher == nil || request.ReleaseProof.StopReceipt == nil ||
		!linuxOwnerHelperV2ReceiptMatches(*request.ReleaseProof.StopReceipt, helper.grant, helper.helper, *launcher, *gate, evidence.Proof) ||
		!linuxOwnerHelperV2ReleaseProofMatches(*request.ReleaseProof, helper.grant, helper.helper, gate.Process, *launcher, evidence.Proof.LauncherExit) ||
		(acknowledgedReceipt != nil && !request.ReleaseProof.StopReceipt.Equal(*acknowledgedReceipt)) {
		helper.finishFinalization(record, errors.New("normal release proof differs from the acknowledged stop receipt"), true)
		return false, helper.writeResponse(connection, "release-run", "rejected", nil, nil, nil, nil, nil, 0, nil, "durable_release_or_receipt_missing")
	}
	if !receiptAcknowledged {
		receiptCopy := cloneLinuxOwnerHelperV2StopReceipt(*request.ReleaseProof.StopReceipt)
		helper.stateMu.Lock()
		helper.receiptAcknowledged = true
		helper.acknowledgedReceipt = &receiptCopy
		helper.stateMu.Unlock()
	}
	return helper.completeFinalRelease(connection, record, "helper_pin_retirement_failed")
}

func (helper *linuxOwnerHelperV2) finalizeAfterClear(_ *net.UnixConn) {
	helper.stateMu.Lock()
	helper.finalized = true
	helper.finalizing = false
	listener := helper.listener
	helper.stateMu.Unlock()
	helper.lease.stop()
	if listener != nil {
		_ = listener.Close()
	}
}

func (helper *linuxOwnerHelperV2) setStopError(code string) {
	helper.stateMu.Lock()
	helper.stopErrorCode = code
	helper.stateMu.Unlock()
}

func (helper *linuxOwnerHelperV2) handleWait(connection *net.UnixConn) error {
	helper.stateMu.Lock()
	allowed := helper.released || helper.stopRequested || helper.stopAttempted
	gate := cloneLinuxOwnerGateIdentity(helper.gate)
	helper.stateMu.Unlock()
	if !allowed || gate == nil {
		return helper.writeResponse(connection, "wait", "rejected", nil, nil, nil, nil, nil, 0, nil, "gate_not_released")
	}
	result, err := helper.waitGateForConnection(connection)
	if err != nil {
		return helper.writeResponse(connection, "wait", "unresolved", nil, gate, nil, nil, nil, 0, nil, "gate_wait_unproven")
	}
	response := helper.baseResponse("wait", "waited")
	response.Gate = gate
	response.ExitResult = &result
	if err := connection.SetDeadline(time.Time{}); err != nil {
		return err
	}
	return writeLinuxOwnerHelperV2Response(connection, response)
}

func isGateNeverProduced(err error) bool {
	var failure *linuxgate.GateNeverProducedError
	return errors.As(err, &failure)
}

func cloneLinuxOwnerHelperV2StopEvidence(value LinuxOwnerHelperV2StopEvidence) LinuxOwnerHelperV2StopEvidence {
	cloned := value
	if value.AnchorStop != nil {
		stop := value.AnchorStop.Clone()
		cloned.AnchorStop = &stop
	}
	cloned.RunReapEvidence = append([]LinuxOwnerAnchorReapEvidence(nil), value.RunReapEvidence...)
	for index := range cloned.RunReapEvidence {
		cloned.RunReapEvidence[index].HelperExit = value.RunReapEvidence[index].HelperExit.Clone()
		cloned.RunReapEvidence[index].ProcessExit = value.RunReapEvidence[index].ProcessExit.Clone()
	}
	if value.PreGate != nil {
		preGate := *value.PreGate
		if value.PreGate.AnchorStop != nil {
			stop := value.PreGate.AnchorStop.Clone()
			preGate.AnchorStop = &stop
		}
		preGate.Launcher = cloneLinuxOwnerProcessIdentity(value.PreGate.Launcher)
		preGate.LauncherExit = cloneLinuxOwnerAnchorExitProof(value.PreGate.LauncherExit)
		if value.PreGate.GateOutcome != nil {
			gateOutcome := *value.PreGate.GateOutcome
			preGate.GateOutcome = &gateOutcome
		}
		if value.PreGate.Proof != nil {
			proof := *value.PreGate.Proof
			proof.HelperExit = cloneLinuxOwnerAnchorExitProof(value.PreGate.Proof.HelperExit)
			preGate.Proof = &proof
		}
		cloned.PreGate = &preGate
	}
	cloned.Proof.LauncherExit = *cloneLinuxOwnerAnchorExitProof(&value.Proof.LauncherExit)
	cloned.Proof.GateExit = *cloneLinuxOwnerAnchorExitProof(&value.Proof.GateExit)
	cloned.Proof.HelperExit = cloneLinuxOwnerAnchorExitProof(value.Proof.HelperExit)
	return cloned
}

func (helper *linuxOwnerHelperV2) closeAfterClear() error {
	if helper == nil {
		return nil
	}
	helper.stateMu.Lock()
	prepared := helper.prepared
	helper.prepared = nil
	ownerPipe := helper.ownerPipe
	helper.ownerPipe = nil
	leaf := helper.leaf
	helper.leaf = nil
	parent := helper.parent
	helper.parent = nil
	helper.stateMu.Unlock()
	var result error
	if prepared != nil {
		if err := prepared.Close(); err != nil {
			result = errors.Join(result, err)
		}
	}
	if ownerPipe != nil {
		if err := ownerPipe.Close(); err != nil {
			result = errors.Join(result, err)
		}
	}
	if leaf != nil {
		if err := leaf.Close(); err != nil {
			result = errors.Join(result, err)
		}
	}
	if parent != nil {
		if err := parent.Close(); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func closeLinuxOwnerHelperFiles(files ...*os.File) {
	for _, file := range files {
		if file != nil {
			_ = file.Close()
		}
	}
}
