//go:build linux && amd64

package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

// LinuxOwnerAnchorReapEvidence proves one exact wait/reap only: it cannot authorize leaf release or
// journal clearing and says nothing about other members of the cgroup subtree.
type LinuxOwnerAnchorReapEvidence struct {
	Version     int                                  `json:"version"`
	RunKey      LinuxOwnerAnchorRunKey               `json:"run_key"`
	Fence       protocol.Fence                       `json:"fence"`
	LaunchToken string                               `json:"launch_token"`
	Parent      authority.LinuxCgroupParentIdentity  `json:"parent"`
	Leaf        authority.LinuxCgroupIdentity        `json:"leaf"`
	Helper      authority.LinuxCgroupProcessIdentity `json:"helper"`
	Process     authority.LinuxCgroupProcessIdentity `json:"process"`
	ProcessRole string                               `json:"process_role"`
	HelperExit  authority.LinuxCgroupExitProof       `json:"helper_exit"`
	ProcessExit authority.LinuxCgroupExitProof       `json:"process_exit"`
}

// LinuxOwnerAnchorProducerFence is the helper's authenticated stop latch: lease renewal, preparation
// and release have quiesced, and it never attests to cgroup.kill or populated=0.
type LinuxOwnerAnchorProducerFence struct {
	Version                int                                        `json:"version"`
	RunKey                 LinuxOwnerAnchorRunKey                     `json:"run_key"`
	Fence                  protocol.Fence                             `json:"fence"`
	LaunchToken            string                                     `json:"launch_token"`
	Helper                 authority.LinuxCgroupProcessIdentity       `json:"helper"`
	StopLatched            bool                                       `json:"stop_latched"`
	LeaseStopped           bool                                       `json:"lease_stopped"`
	PrepareAttempted       bool                                       `json:"prepare_attempted"`
	PrepareQuiesced        bool                                       `json:"prepare_quiesced"`
	ReleaseAttempted       bool                                       `json:"release_attempted"`
	ReleaseQuiesced        bool                                       `json:"release_quiesced"`
	Released               bool                                       `json:"released"`
	LeafMembershipVerified bool                                       `json:"leaf_membership_verified"`
	Launcher               *authority.LinuxCgroupProcessIdentity      `json:"launcher,omitempty"`
	LauncherExit           *authority.LinuxCgroupExitProof            `json:"launcher_exit,omitempty"`
	Gate                   *authority.LinuxCgroupGateIdentity         `json:"gate,omitempty"`
	UserNamespace          *LinuxUserNamespaceIdentity                `json:"user_namespace,omitempty"`
	UntrustedProcess       *authority.LinuxCgroupProcessIdentity      `json:"untrusted_process,omitempty"`
	GateOutcome            *authority.LinuxCgroupGateProductionResult `json:"gate_outcome,omitempty"`
}

// LinuxOwnerAnchorStopEvidence is the anchor's ephemeral physical-kill and empty-leaf observation,
// never a State receipt; Anchor only identifies the cgroup.kill writer.
type LinuxOwnerAnchorStopEvidence struct {
	Version               int                                        `json:"version"`
	RunKey                LinuxOwnerAnchorRunKey                     `json:"run_key"`
	Fence                 protocol.Fence                             `json:"fence"`
	LaunchToken           string                                     `json:"launch_token"`
	Parent                authority.LinuxCgroupParentIdentity        `json:"parent"`
	Leaf                  authority.LinuxCgroupIdentity              `json:"leaf"`
	Anchor                authority.LinuxCgroupProcessIdentity       `json:"anchor"`
	Helper                authority.LinuxCgroupProcessIdentity       `json:"helper"`
	ProducerFence         *LinuxOwnerAnchorProducerFence             `json:"producer_fence,omitempty"`
	HelperExit            *authority.LinuxCgroupExitProof            `json:"helper_exit,omitempty"`
	Launcher              *authority.LinuxCgroupProcessIdentity      `json:"launcher,omitempty"`
	Gate                  *authority.LinuxCgroupGateIdentity         `json:"gate,omitempty"`
	UserNamespace         *LinuxUserNamespaceIdentity                `json:"user_namespace,omitempty"`
	UntrustedProcess      *authority.LinuxCgroupProcessIdentity      `json:"untrusted_process,omitempty"`
	GateOutcome           *authority.LinuxCgroupGateProductionResult `json:"gate_outcome,omitempty"`
	GateReleaseAuthorized bool                                       `json:"gate_release_authorized"`
	PinnedLeafFD          bool                                       `json:"pinned_leaf_fd"`
	KillAttempted         bool                                       `json:"kill_attempted"`
	KillAcknowledged      bool                                       `json:"kill_acknowledged"`
	CgroupPopulatedZero   bool                                       `json:"cgroup_populated_zero"`
	NoMigrationObserved   bool                                       `json:"no_migration_observed"`
	ProducerFenced        bool                                       `json:"producer_fenced"`
	DescendantsReaped     bool                                       `json:"descendants_reaped"`
	ReapCount             uint64                                     `json:"reap_count"`
	ReapDigest            string                                     `json:"reap_digest,omitempty"`
}

type LinuxOwnerAnchorRunReapResult struct {
	Processes []LinuxOwnerAnchorReapEvidence `json:"processes"`
	Stop      LinuxOwnerAnchorStopEvidence   `json:"stop"`
}

func verifyLinuxOwnerAnchorStopEvidenceNamespacePin(evidence LinuxOwnerAnchorStopEvidence, retainedFD *os.File) error {
	if evidence.Gate == nil {
		if retainedFD != nil {
			return errors.New("pre-gate stop evidence unexpectedly has a retained gate namespace FD")
		}
		return nil
	}
	if retainedFD == nil || evidence.UserNamespace == nil || !evidence.UserNamespace.valid() {
		return errors.New("gate-bound Anchor stop evidence lacks its retained gate namespace pin")
	}
	identity, err := linuxOwnerAnchorUserNamespaceFDIdentity(retainedFD)
	if err != nil || identity != *evidence.UserNamespace {
		return fmt.Errorf("Anchor stop evidence user namespace differs from its retained exact nsfs FD: %w", errOr(err, ErrLinuxOwnerDeviceOrInodeDiffers))
	}
	return nil
}

func validateLinuxOwnerAnchorReapSet(
	grant LinuxOwnerAnchorGrant,
	helper, anchor authority.LinuxCgroupProcessIdentity,
	helperExit authority.LinuxCgroupExitProof,
	processes []LinuxOwnerAnchorReapEvidence,
	digest string,
) error {
	if helperExit.Validate() != nil || !helperExit.ValidFor(helper, anchor) {
		return errors.New("Linux owner anchor reap set lacks exact helper exit/reap evidence")
	}
	for index, process := range processes {
		if !linuxOwnerAnchorValidChildRole(process.ProcessRole) ||
			process.ValidateFor(grant, helper, process.Process, process.ProcessRole) != nil ||
			!process.HelperExit.Equal(helperExit) || index > 0 && processes[index-1].Process.PID >= process.Process.PID {
			return errors.New("Linux owner anchor reap set contains invalid, duplicate, or unordered process evidence")
		}
	}
	encoded, err := json.Marshal(processes)
	if err != nil {
		return fmt.Errorf("encode exact Linux owner anchor reap set: %w", err)
	}
	actual := sha256.Sum256(encoded)
	if len(digest) != sha256.Size*2 || hex.EncodeToString(actual[:]) != digest {
		return errors.New("Linux owner anchor stop evidence digest differs from its exact reap set")
	}
	return nil
}

func makeLinuxOwnerAnchorReapEvidence(grant LinuxOwnerAnchorGrant, helper, process authority.LinuxCgroupProcessIdentity, role string, helperExit, processExit authority.LinuxCgroupExitProof) (LinuxOwnerAnchorReapEvidence, error) {
	evidence := LinuxOwnerAnchorReapEvidence{
		Version: linuxOwnerAnchorProtocolVersion, RunKey: grant.RunKey, Fence: grant.Fence,
		LaunchToken: grant.LaunchToken, Parent: grant.Parent, Leaf: grant.Leaf, Helper: helper, Process: process, ProcessRole: role,
		HelperExit: helperExit, ProcessExit: processExit,
	}
	if err := evidence.ValidateFor(grant, helper, process, role); err != nil {
		return LinuxOwnerAnchorReapEvidence{}, err
	}
	return evidence, nil
}

func (anchor *linuxOwnerAnchor) verifyStopProducerFence(ctx context.Context, run *linuxOwnerAnchorRun, fence LinuxOwnerAnchorProducerFence) error {
	if anchor == nil || ctx == nil || run == nil || run.helperExit != nil ||
		run.stopLeafAttempted && (run.stopFence == nil || !run.stopFence.Equal(fence) || run.leafKillCallStarted ||
			run.leafKillAttempted || run.leafKillAcknowledged || run.stopEvidence != nil) ||
		run.helperPIDFD == nil || run.leaf == nil || fence.ValidateFor(run.grant, run.helper) != nil {
		return errors.New("Linux owner anchor StopLeaf producer fence is not live or exact")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(run.helperPIDFD.Fd()), run.helper); err != nil {
		return fmt.Errorf("verify exact live helper at StopLeaf: %w", err)
	}
	if err := verifyLinuxOwnerAProcess(run.helper.PID, run.helper.Identity, run.owner.AUID, run.owner.AGID, anchor.identity.PID, anchor.managerPath); err != nil {
		return fmt.Errorf("verify exact helper credentials at StopLeaf: %w", err)
	}
	if (run.gateIdentity == nil) != (fence.Gate == nil) ||
		run.gateIdentity != nil && (!run.gateIdentity.Equal(*fence.Gate) || run.gateUserNamespace != *fence.UserNamespace) {
		return errors.New("Linux owner anchor StopLeaf gate differs from the exact registered process")
	}
	if fence.UntrustedProcess != nil {
		child, exists := run.children[fence.UntrustedProcess.PID]
		if !exists || !child.identity.Equal(*fence.UntrustedProcess) || !child.creator.Equal(run.helper) ||
			child.role != "descendant" || child.pidfd == nil {
			return errors.New("failed-Prepare StopLeaf identity differs from its exact retained descendant registration")
		}
		if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(child.pidfd.Fd()), child.identity); err != nil {
			return fmt.Errorf("verify failed-Prepare child pidfd before anchor kill: %w", err)
		}
		credentials, err := readLinuxOwnerProcessCredentials(child.identity.PID)
		if err != nil || credentials.Parent != run.helper.PID {
			return fmt.Errorf("verify failed-Prepare child ancestry before anchor kill: %w", errOr(err, errors.New("parent differs from exact helper")))
		}
		if err := verifyLinuxOwnerRunChildCredentials(child.identity.PID, "gate", run.owner); err != nil {
			return fmt.Errorf("failed-Prepare child is not the exact unprivileged A process: %w", err)
		}
		if err := run.verifyStopLeafChildMembershipOrMigration(child.identity.PID, "descendant"); err != nil {
			return err
		}
	}
	if run.gateReleaseAuthorized && !fence.ReleaseAttempted || fence.Released && !run.gateReleaseAuthorized {
		return errors.New("Linux owner anchor StopLeaf release fence differs from the one-use gate authorization")
	}
	if fence.Launcher != nil {
		launcher, exists := run.children[fence.Launcher.PID]
		if !exists || !launcher.identity.Equal(*fence.Launcher) || !launcher.creator.Equal(run.helper) ||
			launcher.role != "launcher" || launcher.pidfd == nil {
			return errors.New("Linux owner anchor StopLeaf launcher differs from its exact retained process pin")
		}
		ready, err := linuxOwnerAnchorPIDFDReady(launcher.pidfd)
		if err != nil || !ready {
			return fmt.Errorf("exact root launcher remains live at StopLeaf: %w", errOr(err, ErrLinuxOwnerLauncherPIDFDNotReady))
		}
	} else {
		for _, child := range run.children {
			if err := ctx.Err(); err != nil {
				return err
			}
			if child.role == "launcher" {
				return errors.New("Linux owner anchor StopLeaf omitted its registered launcher")
			}
		}
	}
	if present, err := linuxOwnerAnchorPinnedLeafPresent(run); err != nil || !present {
		return fmt.Errorf("verify exact pinned leaf before StopLeaf: %w", errOr(err, errors.New("run leaf is absent")))
	}
	for _, child := range run.children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if child.role == "launcher" {
			continue
		}
		if child.pidfd == nil {
			return errors.New("Linux owner anchor StopLeaf run child lacks an exact pidfd")
		}
		ready, err := linuxOwnerAnchorPIDFDReady(child.pidfd)
		if err != nil {
			return fmt.Errorf("poll exact StopLeaf child pidfd: %w", err)
		}
		if ready {
			continue
		}
		if identity, err := ProcessIdentity(child.identity.PID); err != nil || identity != child.identity.Identity {
			return fmt.Errorf("verify live StopLeaf child identity: %w", errOr(err, ErrLinuxOwnerCreationIdentityChanged))
		}
		switch child.role {
		case "gate":
			if run.gateIdentity == nil || !run.gateIdentity.Process.Equal(child.identity) {
				return errors.New("Linux owner anchor StopLeaf has an unbound gate child")
			}
			if fence.Released {
				if err := run.verifyAuthorizedGateExec(child.identity, true); err != nil {
					if looseErr := run.verifyAuthorizedGateExec(child.identity, false); looseErr != nil {
						return fmt.Errorf("helper reports RELEASEd without the exact B exec transition: %w", errors.Join(err, looseErr))
					}
					run.migrationObserved = true
				}
				continue
			}
			if run.gateReleaseAuthorized {
				if err := run.verifyAuthorizedGateExec(child.identity, true); err == nil {
					continue
				} else if looseErr := run.verifyAuthorizedGateExec(child.identity, false); looseErr == nil {
					run.migrationObserved = true
					continue
				}
			}
			if err := verifyLinuxOwnerRunChildCredentials(child.identity.PID, "gate", run.owner); err != nil {
				return err
			}
			if err := verifyLinuxOwnerAnchorGateNamespace(child.identity.PID, run.gateUserNamespace, run.owner); err != nil {
				return err
			}
			if err := run.verifyStopLeafChildMembershipOrMigration(child.identity.PID, "gate"); err != nil {
				return err
			}
		case "native":
			if err := run.verifyAuthorizedGateExec(child.identity, true); err != nil {
				if looseErr := run.verifyAuthorizedGateExec(child.identity, false); looseErr != nil {
					return errors.Join(err, looseErr)
				}
				run.migrationObserved = true
			}
		case "descendant":
			if err := verifyLinuxOwnerRunChildCredentials(child.identity.PID, child.role, run.owner); err != nil {
				return err
			}
			if err := run.verifyStopLeafChildMembershipOrMigration(child.identity.PID, child.role); err != nil {
				return err
			}
		default:
			return errors.New("Linux owner anchor StopLeaf observed an unknown tracked child role")
		}
	}
	return anchor.verifyAnchorChildrenBeforeStopLeaf(ctx, run)
}

func (run *linuxOwnerAnchorRun) verifyStopLeafChildMembershipOrMigration(pid int, role string) error {
	if err := verifyLinuxOwnerRunChildMembership(pid, role, run.grant, run.leaf); err != nil {
		cgroupPath, pathErr := readLinuxOwnerProcessCgroupPath(pid)
		if pathErr != nil || linuxOwnerCgroupPathWithin(cgroupPath, path.Join(run.grant.Parent.Path, run.grant.Leaf.LeafName)) {
			return errors.Join(err, pathErr)
		}
		run.migrationObserved = true
	}
	return nil
}

func (anchor *linuxOwnerAnchor) verifyAnchorChildrenBeforeStopLeaf(ctx context.Context, run *linuxOwnerAnchorRun) error {
	if anchor == nil || ctx == nil || run == nil || run.helper.Validate() != nil || run.helperPIDFD == nil {
		return errors.New("normal StopLeaf anchor-child fence is incomplete")
	}
	pids, err := readLinuxOwnerProcessChildren(ctx, anchor.identity)
	if err != nil {
		return fmt.Errorf("read all-thread anchor child census before normal StopLeaf: %w", err)
	}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return err
		}
		identity, err := ProcessIdentity(pid)
		if err != nil {
			run.migrationObserved = true
			return fmt.Errorf("capture anchor child identity before normal StopLeaf: %w", err)
		}
		process := authority.LinuxCgroupProcessIdentity{PID: pid, Identity: identity}
		credentials, err := readLinuxOwnerProcessCredentials(pid)
		if err != nil || credentials.Parent != anchor.identity.PID {
			run.migrationObserved = true
			return fmt.Errorf("verify anchor-child ancestry before normal StopLeaf: %w", errOr(err, ErrLinuxOwnerParentPIDDiffers))
		}
		cgroupPath, err := readLinuxOwnerProcessCgroupPath(pid)
		if err != nil {
			run.migrationObserved = true
			return fmt.Errorf("read anchor child cgroup before normal StopLeaf: %w", err)
		}
		skip, err := anchor.verifyNormalStopChildMembership(ctx, run, process, cgroupPath)
		if err != nil {
			return fmt.Errorf("verify anchor-child RunKey membership before normal StopLeaf: %w", err)
		}
		if process.Equal(run.helper) {
			if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(run.helperPIDFD.Fd()), run.helper); err != nil {
				return fmt.Errorf("recheck exact helper pidfd before normal StopLeaf: %w", err)
			}
			if actual, err := ProcessIdentity(run.helper.PID); err != nil || actual != run.helper.Identity {
				return fmt.Errorf("recheck exact helper identity before normal StopLeaf: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
			}
			continue
		}
		if skip {
			continue
		}
		if tracked, exists := run.children[pid]; exists {
			if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(tracked.pidfd.Fd()), process); err != nil {
				return fmt.Errorf("verify exact current-run child pidfd before normal StopLeaf: %w", err)
			}
		}
		if actual, err := ProcessIdentity(pid); err != nil || actual != process.Identity {
			return fmt.Errorf("recheck anchor child identity before normal StopLeaf: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(run.helperPIDFD.Fd()), run.helper); err != nil {
		return fmt.Errorf("recheck exact helper pidfd after normal StopLeaf child scan: %w", err)
	}
	if err := verifyLinuxOwnerAProcess(run.helper.PID, run.helper.Identity, run.owner.AUID, run.owner.AGID,
		anchor.identity.PID, anchor.managerPath); err != nil {
		return fmt.Errorf("recheck exact helper credentials and manager subgroup after normal StopLeaf child scan: %w", err)
	}
	return nil
}

func (run *linuxOwnerAnchorRun) writeCgroupKillOnce(ctx context.Context, write func(context.Context) error) error {
	if ctx == nil || write == nil || run == nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, errors.New("anchor cgroup.kill operation is incomplete"))
	}
	if run.leafKillAcknowledged {
		return nil
	}
	if run.leafKillCallStarted {
		if run.leafKillAttempted {
			return errors.New("anchor cgroup.kill write outcome is unknown and cannot be replayed")
		}
		return errors.New("anchor cgroup.kill call was already attempted and cannot be replayed")
	}
	run.leafKillCallStarted = true
	err := write(ctx)
	if err != nil {
		if errors.Is(err, errLinuxCgroupKillWriteNotAttempted) {
			run.leafKillCallStarted = false
		} else {
			run.leafKillAttempted = true
		}
		return err
	}
	run.leafKillAttempted = true
	run.leafKillAcknowledged = true
	return nil
}

func (run *linuxOwnerAnchorRun) cachedStopLeaf(fence *LinuxOwnerAnchorProducerFence) (*LinuxOwnerAnchorStopEvidence, error) {
	if run == nil || !run.stopLeafAttempted {
		return nil, errors.New("anchor StopLeaf cache lookup has no recorded one-use attempt")
	}
	if fence != nil && (run.stopFence == nil || !run.stopFence.Equal(*fence)) {
		return nil, errors.New("StopLeaf replay differs from its exact one-use producer fence")
	}
	if run.stopEvidence != nil {
		if !run.leafKillAttempted || !run.leafKillAcknowledged {
			return nil, errors.New("cached anchor StopLeaf evidence lacks a positive write acknowledgement")
		}
		copy := run.stopEvidence.Clone()
		return &copy, nil
	}
	if !run.leafKillAcknowledged {
		if run.leafKillAttempted {
			return nil, errors.New("prior anchor cgroup.kill write result is unknown; no retry is permitted")
		}
		if run.leafKillCallStarted {
			return nil, errors.New("anchor cgroup.kill write attempt is still unresolved")
		}
		// No syscall was attempted: repeat the exact producer fence or takeover scan before the first physical write.
		return nil, nil
	}
	return nil, nil
}

func (anchor *linuxOwnerAnchor) remeasureStopLeaf(ctx context.Context, run *linuxOwnerAnchorRun) error {
	if anchor == nil || ctx == nil || run == nil || run.stopEvidence == nil || run.leaf == nil ||
		!run.leafKillAttempted || !run.leafKillAcknowledged || !run.stopEvidence.KillAcknowledged || run.migrationObserved {
		return errors.New("anchor StopLeaf replay lacks a cached positive cgroup.kill acknowledgement")
	}
	if err := verifyLinuxOwnerAnchorStopEvidenceNamespacePin(*run.stopEvidence, run.gateUserNamespaceFD); err != nil {
		return err
	}
	if run.stopEvidence.Gate != nil {
		if err := run.verifyPinnedGateUserNamespace(); err != nil {
			return err
		}
	}
	present, err := linuxOwnerAnchorPinnedLeafPresent(run)
	if err != nil {
		return fmt.Errorf("remeasure exact pinned leaf identity on StopLeaf replay: %w", err)
	}
	if present {
		if err := run.leaf.WaitEmpty(ctx); err != nil {
			return fmt.Errorf("remeasure recursive empty leaf on StopLeaf replay: %w", err)
		}
	}
	return nil
}

func (anchor *linuxOwnerAnchor) finalizeRunStopEvidence(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	processes []LinuxOwnerAnchorReapEvidence,
) (LinuxOwnerAnchorStopEvidence, error) {
	if anchor == nil || ctx == nil || run == nil || run.stopEvidence == nil || run.helperExit == nil ||
		!run.helperExit.ValidFor(run.helper, anchor.identity) || run.migrationObserved {
		return LinuxOwnerAnchorStopEvidence{}, errors.New("anchor run stop proof lacks the exact helper wait/reap and cached kill")
	}
	if err := anchor.remeasureStopLeaf(ctx, run); err != nil {
		return LinuxOwnerAnchorStopEvidence{}, fmt.Errorf("recheck cached anchor kill/empty proof before run-reap response: %w", err)
	}
	evidence := run.stopEvidence.Clone()
	helperExit := *cloneLinuxOwnerAnchorExitProof(run.helperExit)
	evidence.HelperExit = &helperExit
	evidence.DescendantsReaped = true
	evidence.ReapCount = uint64(len(processes))
	encoded, err := json.Marshal(processes)
	if err != nil {
		return LinuxOwnerAnchorStopEvidence{}, fmt.Errorf("encode exact anchor run reaps: %w", err)
	}
	digest := sha256.Sum256(encoded)
	evidence.ReapDigest = hex.EncodeToString(digest[:])
	if err := evidence.ValidateFor(run.grant, run.helper, anchor.identity, processes, true, run.gateUserNamespaceFD); err != nil {
		return LinuxOwnerAnchorStopEvidence{}, err
	}
	run.stopEvidence = new(LinuxOwnerAnchorStopEvidence)
	*run.stopEvidence = evidence.Clone()
	return evidence, nil
}

func makeLinuxOwnerAnchorStopEvidence(run *linuxOwnerAnchorRun, anchor authority.LinuxCgroupProcessIdentity) LinuxOwnerAnchorStopEvidence {
	evidence := LinuxOwnerAnchorStopEvidence{
		Version: linuxOwnerAnchorStopEvidenceVersion, RunKey: run.grant.RunKey, Fence: run.grant.Fence,
		LaunchToken: run.grant.LaunchToken, Parent: run.grant.Parent, Leaf: run.grant.Leaf,
		Anchor: anchor, Helper: run.helper, PinnedLeafFD: true, KillAttempted: run.leafKillAttempted,
		KillAcknowledged: run.leafKillAcknowledged, CgroupPopulatedZero: run.leafEmptyObserved,
		NoMigrationObserved: run.noMigrationProven && !run.migrationObserved, ProducerFenced: true,
		GateReleaseAuthorized: run.gateReleaseAuthorized,
	}
	if run.stopFence != nil {
		fence := run.stopFence.Clone()
		evidence.ProducerFence = &fence
		evidence.Launcher = cloneLinuxOwnerProcessIdentity(fence.Launcher)
		evidence.Gate = cloneLinuxOwnerGateIdentity(fence.Gate)
		evidence.UntrustedProcess = cloneLinuxOwnerProcessIdentity(fence.UntrustedProcess)
		if fence.UserNamespace != nil {
			copy := *fence.UserNamespace
			evidence.UserNamespace = &copy
		}
		if fence.GateOutcome != nil {
			copy := *fence.GateOutcome
			evidence.GateOutcome = &copy
		}
	} else {
		evidence.HelperExit = cloneLinuxOwnerAnchorExitProof(run.helperExit)
		if run.gateIdentity != nil {
			gate := *run.gateIdentity
			evidence.Gate = &gate
			userNamespace := run.gateUserNamespace
			evidence.UserNamespace = &userNamespace
		}
		for _, child := range run.children {
			if child.role == "launcher" {
				launcher := child.identity
				evidence.Launcher = &launcher
				break
			}
		}
	}
	return evidence
}
