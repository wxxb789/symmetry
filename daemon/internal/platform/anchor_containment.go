//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"path"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

func linuxOwnerAnchorClassifyNamespaceMembership(
	targetRun, originRun LinuxOwnerAnchorRunKey,
	cgroupPath, targetLeaf string,
) linuxOwnerAnchorRunChildOrigin {
	if !validLinuxOwnerAnchorRunID(targetRun.RunID) || targetRun.Generation <= 0 ||
		!validLinuxOwnerAnchorRunID(originRun.RunID) || originRun.Generation <= 0 || cgroupPath == "" || targetLeaf == "" {
		return linuxOwnerAnchorRunChildOriginUnknown
	}
	if originRun != targetRun {
		return linuxOwnerAnchorRunChildOriginOtherUserNSForeign
	}
	if linuxOwnerCgroupPathWithin(cgroupPath, targetLeaf) {
		return linuxOwnerAnchorRunChildOriginGateUserNSCurrent
	}
	return linuxOwnerAnchorRunChildOriginCurrentRunEscaped
}

func (anchor *linuxOwnerAnchor) verifyNormalStopChildMembership(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
	cgroupPath string,
) (bool, error) {
	if anchor == nil || ctx == nil || run == nil || run.grant.Validate() != nil || process.Validate() != nil || cgroupPath == "" {
		return false, errors.New("normal stop child membership check is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	leafPath := path.Join(run.grant.Parent.Path, run.grant.Leaf.LeafName)
	if process.Equal(run.helper) {
		if cgroupPath != anchor.managerPath {
			return false, errors.New("exact helper is outside the pinned manager subgroup during StopLeaf")
		}
		return false, nil
	}
	var pidfd int
	if tracked, exists := run.children[process.PID]; exists {
		if !tracked.identity.Equal(process) || tracked.pidfd == nil {
			return false, errors.New("anchor child differs from its exact current-run process pin")
		}
		pidfd = int(tracked.pidfd.Fd())
	} else {
		opened, err := unix.PidfdOpen(process.PID, 0)
		if err != nil {
			run.migrationObserved = true
			return false, fmt.Errorf("open exact anchor child pidfd before normal StopLeaf: %w", err)
		}
		defer unix.Close(opened)
		pidfd = opened
	}
	classification, err := anchor.classifyRunChildOrigin(ctx, run, process, pidfd)
	if err != nil {
		run.migrationObserved = true
		return false, fmt.Errorf("classify exact anchor child before normal StopLeaf: %w", err)
	}
	actualCgroupPath, err := readLinuxOwnerProcessCgroupPath(process.PID)
	if err != nil || actualCgroupPath != cgroupPath {
		run.migrationObserved = true
		return false, fmt.Errorf("recheck anchor child cgroup before normal StopLeaf: %w", errOr(err, ErrLinuxOwnerCgroupPathChanged))
	}
	switch classification.Origin {
	case linuxOwnerAnchorRunChildOriginRegisteredCurrent:
		if classification.Role == "launcher" {
			if cgroupPath != run.grant.Parent.Path {
				return false, errors.New("registered launcher left the exact manager subgroup before StopLeaf")
			}
		} else if !linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			return false, errors.New("registered current-run child left the exact run leaf before StopLeaf")
		}
		return false, nil
	case linuxOwnerAnchorRunChildOriginGateUserNSCurrent:
		if !linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			return false, errors.New("namespace-proven current-run child is outside the exact leaf before StopLeaf")
		}
		if _, exists := run.children[process.PID]; !exists {
			if err := run.trackNamespaceProvenChild(process, pidfd, classification); err != nil {
				return false, fmt.Errorf("retain exact namespace-proven anchor child before StopLeaf: %w", err)
			}
		}
		return false, nil
	case linuxOwnerAnchorRunChildOriginRegisteredForeign, linuxOwnerAnchorRunChildOriginOtherUserNSForeign,
		linuxOwnerAnchorRunChildOriginPhysicalOnlyForeign:
		if linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			run.migrationObserved = true
			return false, errors.New("different RunKey child is inside this exact run leaf before StopLeaf")
		}
		return true, nil
	case linuxOwnerAnchorRunChildOriginCurrentRunEscaped:
		run.migrationObserved = true
		return false, nil
	default:
		run.migrationObserved = true
		return false, errors.New("anchor observed an unclassified process before normal StopLeaf")
	}
}

func (anchor *linuxOwnerAnchor) verifyNoUnknownRunProducer(ctx context.Context, run *linuxOwnerAnchorRun) error {
	if anchor == nil || ctx == nil || run == nil || run.helperExit == nil || !run.helperExit.ValidFor(run.helper, anchor.identity) {
		return errors.New("Linux owner anchor takeover requires exact helper exit/reap evidence")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pids, err := readLinuxOwnerProcessChildren(ctx, anchor.identity)
	if err != nil {
		return fmt.Errorf("read all-thread anchor child census before takeover StopLeaf: %w", err)
	}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return err
		}
		identity, err := ProcessIdentity(pid)
		if err != nil {
			run.migrationObserved = true
			return fmt.Errorf("capture anchor child identity before takeover StopLeaf: %w", err)
		}
		process := authority.LinuxCgroupProcessIdentity{PID: pid, Identity: identity}
		credentials, err := readLinuxOwnerProcessCredentials(pid)
		if err != nil || credentials.Parent != anchor.identity.PID {
			run.migrationObserved = true
			return fmt.Errorf("verify anchor child ancestry before takeover StopLeaf: %w", errOr(err, ErrLinuxOwnerParentPIDDiffers))
		}
		if err := anchor.verifyTakeoverChildOrigin(ctx, run, process); err != nil {
			return err
		}
	}
	return nil
}

func (anchor *linuxOwnerAnchor) verifyTakeoverChildOrigin(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
) error {
	tracked, registered := run.children[process.PID]
	var pidfd int
	if registered {
		if !tracked.identity.Equal(process) || tracked.pidfd == nil {
			return errors.New("anchor child differs from its exact run registration during takeover")
		}
		pidfd = int(tracked.pidfd.Fd())
	} else {
		opened, err := unix.PidfdOpen(process.PID, 0)
		if err != nil {
			run.migrationObserved = true
			return fmt.Errorf("open exact unregistered anchor-child pidfd during takeover: %w", err)
		}
		pidfd = opened
		defer unix.Close(pidfd)
	}
	classification, err := anchor.classifyRunChildOrigin(ctx, run, process, pidfd)
	if err != nil {
		run.migrationObserved = true
		return fmt.Errorf("classify anchor child before takeover StopLeaf: %w", err)
	}
	cgroupPath, err := readLinuxOwnerProcessCgroupPath(process.PID)
	if err != nil {
		run.migrationObserved = true
		return fmt.Errorf("recheck anchor child cgroup during takeover: %w", err)
	}
	leafPath := path.Join(run.grant.Parent.Path, run.grant.Leaf.LeafName)
	switch classification.Origin {
	case linuxOwnerAnchorRunChildOriginRegisteredCurrent:
		if classification.Role == "launcher" {
			ready, err := linuxOwnerAnchorPIDFDReady(tracked.pidfd)
			if err != nil || !ready {
				return fmt.Errorf("registered launcher remains live at anchor takeover: %w", errOr(err, ErrLinuxOwnerPIDFDNotReady))
			}
			return nil
		}
		if !linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			run.migrationObserved = true
			return nil
		}
		return nil
	case linuxOwnerAnchorRunChildOriginGateUserNSCurrent:
		if !linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			run.migrationObserved = true
			return nil
		}
		if !registered {
			if err := run.trackNamespaceProvenChild(process, pidfd, classification); err != nil {
				return fmt.Errorf("retain namespace-proven takeover child: %w", err)
			}
		}
		return nil
	case linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly:
		if err := run.trackPreReleaseGatePhysicalOnlyChild(process, pidfd, classification); err != nil {
			return fmt.Errorf("retain pre-RegisterGate physical-only gate: %w", err)
		}
		return nil
	case linuxOwnerAnchorRunChildOriginRegisteredForeign, linuxOwnerAnchorRunChildOriginOtherUserNSForeign,
		linuxOwnerAnchorRunChildOriginPhysicalOnlyForeign:
		if linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			run.migrationObserved = true
			return errors.New("foreign RunKey process is inside this exact run leaf before takeover StopLeaf")
		}
		return nil
	case linuxOwnerAnchorRunChildOriginCurrentRunEscaped:
		run.migrationObserved = true
		return nil
	default:
		run.migrationObserved = true
		return errors.New("anchor observed an unclassified child before takeover StopLeaf")
	}
}

func (anchor *linuxOwnerAnchor) skipChildOwnedByAnotherRun(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
	cgroupPath string,
) (bool, error) {
	if anchor == nil || ctx == nil || run == nil || run.grant.Validate() != nil || process.Validate() != nil || cgroupPath == "" {
		return false, errors.New("classify anchor child ownership requires an exact run and process identity")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var pidfd int
	if tracked, exists := run.children[process.PID]; exists {
		if !tracked.identity.Equal(process) || tracked.pidfd == nil {
			return false, errors.New("anchor child differs from its exact current-run registration")
		}
		pidfd = int(tracked.pidfd.Fd())
	} else {
		opened, err := unix.PidfdOpen(process.PID, 0)
		if err != nil {
			return false, fmt.Errorf("open exact anchor child pidfd for cross-run classification: %w", err)
		}
		defer unix.Close(opened)
		pidfd = opened
	}
	classification, err := anchor.classifyRunChildOrigin(ctx, run, process, pidfd)
	if err != nil {
		run.migrationObserved = true
		return false, fmt.Errorf("classify anchor child RunKey origin: %w", err)
	}
	actualCgroupPath, err := readLinuxOwnerProcessCgroupPath(process.PID)
	if err != nil || actualCgroupPath != cgroupPath {
		run.migrationObserved = true
		return false, fmt.Errorf("recheck anchor child cgroup for cross-run classification: %w", errOr(err, ErrLinuxOwnerCgroupPathChanged))
	}
	leafPath := path.Join(run.grant.Parent.Path, run.grant.Leaf.LeafName)
	switch classification.Origin {
	case linuxOwnerAnchorRunChildOriginRegisteredForeign, linuxOwnerAnchorRunChildOriginOtherUserNSForeign:
		if linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			run.migrationObserved = true
			return false, errors.New("anchor observed a different RunKey's child in this exact run leaf")
		}
		return true, nil
	case linuxOwnerAnchorRunChildOriginRegisteredCurrent, linuxOwnerAnchorRunChildOriginGateUserNSCurrent:
		return false, nil
	case linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly:
		return false, nil
	case linuxOwnerAnchorRunChildOriginPhysicalOnlyForeign:
		if linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			run.migrationObserved = true
			return false, errors.New("another RunKey's physical-only gate is inside this exact run leaf")
		}
		return true, nil
	case linuxOwnerAnchorRunChildOriginCurrentRunEscaped:
		run.migrationObserved = true
		return false, errors.New("anchor observed a current-run process outside its exact run leaf")
	default:
		run.migrationObserved = true
		return false, errors.New("anchor observed an unclassified child during cross-run ownership check")
	}
}

func (anchor *linuxOwnerAnchor) establishRunNoMigrationProof(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	fence *LinuxOwnerAnchorProducerFence,
) error {
	if anchor == nil || ctx == nil || run == nil || run.grant.Validate() != nil || !run.grant.Anchor.Equal(anchor.identity) {
		return errors.New("NoMigrationObserved requires the exact retained Anchor and RunKey")
	}
	if fence != nil && fence.ValidateFor(run.grant, run.helper) != nil {
		return errors.New("NoMigrationObserved premise differs from the exact producer fence")
	}
	run.noMigrationProven = false
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(run.physicalOnlyChildren) != 0 {
		// The gate can be physically contained under its exact launcher-birth premise, but without a
		// registered GateIdentity it cannot participate in a RunKey-complete StopReceipt.
		return nil
	}
	if run.migrationObserved {
		return nil
	}
	if run.gateIdentity == nil {
		return anchor.establishPreGateNoMigrationProof(run, fence)
	}
	if run.gateIdentity.Validate() != nil || !run.gateIdentity.TrustedImage || !run.gateIdentity.BornInLeaf ||
		!run.gateIdentity.Cgroup.Equal(run.grant.Leaf) || !run.gateReadyAuthenticated || run.gateImageFD == nil {
		return errors.New("whole-leaf kill lacks the exact authenticated GateReady/image proof")
	}
	if err := run.verifyPinnedGateUserNamespace(); err != nil {
		return err
	}
	parentNamespace, err := linuxOwnerAnchorUserNamespaceParentIdentity(run.gateUserNamespaceFD)
	if err != nil || parentNamespace != anchor.userNamespace {
		return fmt.Errorf("verify exact gate user-namespace parent before cgroup.kill: %w", errOr(err, ErrLinuxOwnerParentNamespaceDiffers))
	}
	var gateImageStat unix.Stat_t
	if err := unix.Fstat(int(run.gateImageFD.Fd()), &gateImageStat); err != nil ||
		gateImageStat.Mode&unix.S_IFMT != unix.S_IFREG || gateImageStat.Uid != 0 || gateImageStat.Gid != 0 ||
		gateImageStat.Mode&0022 != 0 || gateImageStat.Mode&0111 == 0 || gateImageStat.Nlink != 1 {
		return fmt.Errorf("verify exact pinned gate image before cgroup.kill: %w", errOr(err, ErrLinuxOwnerGateImageIdentityDiffers))
	}
	if fence != nil {
		if fence.Gate == nil || !fence.Gate.Equal(*run.gateIdentity) || fence.UserNamespace == nil ||
			*fence.UserNamespace != run.gateUserNamespace || fence.ValidateFor(run.grant, run.helper) != nil {
			return errors.New("normal StopLeaf migration premise differs from the exact helper GateReady fence")
		}
	}
	// noMigrationProven rests on the pinned trusted gate's checks and the provisioned trusted-A
	// birth-only placement contract; a future A migration API must serialize through this Anchor.
	run.noMigrationProven = true
	return nil
}

func (anchor *linuxOwnerAnchor) establishPreGateNoMigrationProof(
	run *linuxOwnerAnchorRun,
	fence *LinuxOwnerAnchorProducerFence,
) error {
	if fence == nil || fence.Launcher == nil || fence.LauncherExit == nil ||
		fence.Gate != nil || fence.UserNamespace != nil || run.gateUserNamespaceFD != nil || run.gateImageFD != nil {
		// A takeover before RegisterGate has no authenticated no-gate result: containable only when
		// the earlier producer scans show no unknown process, and it cannot issue a stop receipt.
		return nil
	}
	if !fence.LauncherExit.ValidForOwnedDescendant(*fence.Launcher, run.helper, anchor.identity, nil) {
		return errors.New("pre-gate no-target proof lacks exact helper-owned launcher reap evidence")
	}
	if fence.GateOutcome != nil {
		if fence.UntrustedProcess != nil ||
			linuxgate.VerifyGateNeverProducedAuthenticator(run.grant.Secret, *fence.GateOutcome) != nil ||
			!fence.GateOutcome.Launcher.Equal(*fence.Launcher) {
			return errors.New("pre-gate no-gate migration premise differs from its exact authenticated launcher outcome")
		}
		launcherSeen := false
		for _, child := range run.children {
			if child.role != "launcher" || !child.identity.Equal(*fence.Launcher) ||
				!child.creator.Equal(run.helper) || child.pidfd == nil ||
				child.classification.ValidateFor(run.grant, run.helper, child.identity) != nil ||
				child.classification.Origin != linuxOwnerAnchorRunChildOriginRegisteredCurrent {
				return errors.New("pre-gate no-target proof contains an unbound root launcher")
			}
			if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(child.pidfd.Fd()), child.identity); err != nil {
				return fmt.Errorf("verify pre-gate launcher pidfd: %w", err)
			}
			ready, err := linuxOwnerAnchorPIDFDReady(child.pidfd)
			if err != nil || !ready {
				return fmt.Errorf("verify pre-gate launcher exit: %w", errOr(err, ErrLinuxOwnerPIDFDNotReady))
			}
			launcherSeen = true
		}
		if !launcherSeen {
			return errors.New("pre-gate no-target proof lacks its retained exact root launcher")
		}
		run.noMigrationProven = true
		return nil
	}
	if fence.UntrustedProcess == nil || run.gateReleaseAuthorized || fence.ReleaseAttempted || fence.Released {
		return nil
	}
	untrusted, exists := run.children[fence.UntrustedProcess.PID]
	if !exists || !untrusted.identity.Equal(*fence.UntrustedProcess) || untrusted.role != "descendant" ||
		!untrusted.creator.Equal(run.helper) || untrusted.pidfd == nil ||
		untrusted.classification.ValidateFor(run.grant, run.helper, untrusted.identity) != nil ||
		untrusted.classification.Origin != linuxOwnerAnchorRunChildOriginRegisteredCurrent {
		return errors.New("pre-gate failed-Prepare migration premise lacks its exact retained A child")
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(untrusted.pidfd.Fd()), untrusted.identity); err != nil {
		return fmt.Errorf("verify failed-Prepare child pidfd for no-migration proof: %w", err)
	}
	if err := verifyLinuxOwnerRunChildCredentials(untrusted.identity.PID, "gate", run.owner); err != nil {
		return fmt.Errorf("verify failed-Prepare child remains host A: %w", err)
	}
	if !run.migrationObserved {
		if err := verifyLinuxOwnerRunChildMembership(untrusted.identity.PID, "descendant", run.grant, run.leaf); err != nil {
			return err
		}
	}
	launcherSeen, untrustedSeen := false, false
	for _, child := range run.children {
		switch child.role {
		case "launcher":
			if !child.identity.Equal(*fence.Launcher) || child.pidfd == nil ||
				child.classification.ValidateFor(run.grant, run.helper, child.identity) != nil ||
				child.classification.Origin != linuxOwnerAnchorRunChildOriginRegisteredCurrent {
				return errors.New("pre-gate failed-Prepare proof contains an unbound root launcher")
			}
			launcherSeen = true
		case "descendant":
			if !child.identity.Equal(*fence.UntrustedProcess) || !child.creator.Equal(run.helper) ||
				child.pidfd == nil || child.classification.ValidateFor(run.grant, run.helper, child.identity) != nil ||
				child.classification.Origin != linuxOwnerAnchorRunChildOriginRegisteredCurrent {
				return errors.New("pre-gate failed-Prepare proof contains an unbound helper descendant")
			}
			untrustedSeen = true
		default:
			return errors.New("pre-gate failed-Prepare proof contains a gate or native process")
		}
	}
	if !launcherSeen || !untrustedSeen {
		return errors.New("pre-gate failed-Prepare proof lacks its exact producer set")
	}
	run.noMigrationProven = true
	return nil
}

func validateLinuxOwnerAnchorCreatorChain(ctx context.Context, run *linuxOwnerAnchorRun, child linuxOwnerAnchorTrackedProcess) error {
	if ctx == nil || run == nil || run.grant.Validate() != nil || run.helper.Validate() != nil || child.identity.Validate() != nil ||
		child.creator.Validate() != nil || child.pidfd == nil || !linuxOwnerAnchorValidChildRole(child.role) ||
		child.classification.ValidateFor(run.grant, run.helper, child.identity) != nil ||
		child.classification.Origin != linuxOwnerAnchorRunChildOriginRegisteredCurrent || child.classification.Role != child.role {
		return errors.New("RunKey creator chain has incomplete process identities")
	}
	current := child
	var visited [linuxOwnerAnchorMaxCreatorChainDepth]int
	visitedCount := 0
	for range linuxOwnerAnchorMaxCreatorChainDepth {
		if err := ctx.Err(); err != nil {
			return err
		}
		for index := range visitedCount {
			if visited[index] == current.identity.PID {
				return errors.New("RunKey child creator ancestry contains a cycle")
			}
		}
		visited[visitedCount] = current.identity.PID
		visitedCount++
		if current.creator.Equal(run.helper) {
			if run.helperExit != nil {
				if !run.helperExit.ValidFor(run.helper, run.grant.Anchor) {
					return errors.New("RunKey helper creator exit differs from its exact anchor wait")
				}
				return nil
			}
			if run.helperPIDFD == nil {
				return errors.New("live RunKey helper creator has no retained pidfd")
			}
			ready, err := linuxOwnerAnchorPIDFDReady(run.helperPIDFD)
			if err != nil || ready {
				return fmt.Errorf("verify live RunKey helper creator: %w", errOr(err, errors.New("pidfd is not live")))
			}
			if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(run.helperPIDFD.Fd()), run.helper); err != nil {
				return fmt.Errorf("verify live RunKey helper creator pidfd: %w", err)
			}
			if err := verifyLinuxOwnerAProcess(run.helper.PID, run.helper.Identity, run.owner.AUID, run.owner.AGID,
				run.grant.Anchor.PID, run.grant.Parent.Path); err != nil {
				return fmt.Errorf("verify live RunKey helper creator ancestry: %w", err)
			}
			return nil
		}
		parent, exists := run.children[current.creator.PID]
		if !exists || !parent.identity.Equal(current.creator) || !linuxOwnerAnchorValidChildRole(parent.role) {
			return errors.New("RunKey child creator is not the exact retained parent identity")
		}
		if evidence, reaped := run.reaped[parent.identity.PID]; reaped {
			if !evidence.Process.Equal(parent.identity) || evidence.ValidateFor(run.grant, run.helper, parent.identity, parent.role) != nil {
				return errors.New("RunKey child creator has invalid exact anchor wait/reap evidence")
			}
		} else {
			if parent.pidfd == nil {
				return errors.New("unreaped RunKey child creator has no retained exact pidfd")
			}
			ready, err := linuxOwnerAnchorPIDFDReady(parent.pidfd)
			if err != nil {
				return fmt.Errorf("poll retained RunKey child creator pidfd: %w", err)
			}
			if ready {
				// The retained pidfd and stored creator identity remain the exact historical edge even
				// if the parent has exited and been reaped outside the anchor's wait domain.
				flags, err := unix.FcntlInt(parent.pidfd.Fd(), unix.F_GETFD, 0)
				if err != nil || flags&unix.FD_CLOEXEC == 0 {
					return errors.Join(errors.New("exited RunKey child creator pidfd is not a retained close-on-exec descriptor"), err)
				}
			} else {
				if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(parent.pidfd.Fd()), parent.identity); err != nil {
					return fmt.Errorf("verify live RunKey child creator pidfd: %w", err)
				}
				if identity, err := ProcessIdentity(parent.identity.PID); err != nil || identity != parent.identity.Identity {
					return fmt.Errorf("verify live RunKey child creator identity: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
				}
				if err := verifyLinuxOwnerRunChildCredentials(parent.identity.PID, parent.role, run.owner); err != nil {
					return fmt.Errorf("verify live RunKey child creator credentials: %w", err)
				}
				if !run.leafRemovedObserved {
					if err := verifyLinuxOwnerRunChildMembership(parent.identity.PID, parent.role, run.grant, run.leaf); err != nil {
						return fmt.Errorf("verify live RunKey child creator membership: %w", err)
					}
				}
			}
		}
		current = parent
	}
	return errors.New("RunKey child creator ancestry exceeds its bounded depth")
}
