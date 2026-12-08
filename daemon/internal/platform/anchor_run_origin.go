//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"path"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

// linuxOwnerAnchorRunChildOrigin is an Anchor-RPC-only process attribution result, never a State
// receipt, and it asserts no creator edge for an adopted process whose original parent was not observed.
type linuxOwnerAnchorRunChildOrigin string

// linuxOwnerAnchorRunChildClassification binds an origin result to the requested RunKey and, when
// known, the RunKey whose gate user namespace proves the origin; it travels only on the control socket.
type linuxOwnerAnchorRunChildClassification struct {
	Version      int                                  `json:"version"`
	RunKey       LinuxOwnerAnchorRunKey               `json:"run_key"`
	OriginRunKey LinuxOwnerAnchorRunKey               `json:"origin_run_key,omitempty"`
	Fence        protocol.Fence                       `json:"fence"`
	LaunchToken  string                               `json:"launch_token"`
	Helper       authority.LinuxCgroupProcessIdentity `json:"helper"`
	Process      authority.LinuxCgroupProcessIdentity `json:"process"`
	Role         string                               `json:"role,omitempty"`
	Origin       linuxOwnerAnchorRunChildOrigin       `json:"origin"`
}

func (classification linuxOwnerAnchorRunChildClassification) ValidateFor(
	grant LinuxOwnerAnchorGrant,
	helper, process authority.LinuxCgroupProcessIdentity,
) error {
	if grant.Validate() != nil || helper.Validate() != nil || process.Validate() != nil ||
		classification.Version != linuxOwnerAnchorRunChildClassificationVersion ||
		classification.RunKey != grant.RunKey || classification.Fence != grant.Fence ||
		classification.LaunchToken != grant.LaunchToken || !classification.Helper.Equal(helper) ||
		!classification.Process.Equal(process) {
		return errors.New("Linux owner anchor child classification differs from its exact RunKey and process")
	}
	switch classification.Origin {
	case linuxOwnerAnchorRunChildOriginRegisteredCurrent:
		if classification.OriginRunKey != grant.RunKey || !linuxOwnerAnchorValidChildRole(classification.Role) {
			return errors.New("registered-current child classification lacks its exact origin RunKey or role")
		}
	case linuxOwnerAnchorRunChildOriginGateUserNSCurrent:
		if classification.OriginRunKey != grant.RunKey || classification.Role != "descendant" {
			return errors.New("gate-userns child classification is not an exact current-run descendant")
		}
	case linuxOwnerAnchorRunChildOriginRegisteredForeign, linuxOwnerAnchorRunChildOriginOtherUserNSForeign:
		if !validLinuxOwnerAnchorRunID(classification.OriginRunKey.RunID) || classification.OriginRunKey.Generation <= 0 ||
			classification.OriginRunKey == grant.RunKey || classification.Role != "" && !linuxOwnerAnchorValidChildRole(classification.Role) {
			return errors.New("foreign child classification lacks a distinct exact origin RunKey")
		}
	case linuxOwnerAnchorRunChildOriginCurrentRunEscaped:
		if classification.OriginRunKey != grant.RunKey || !linuxOwnerAnchorValidChildRole(classification.Role) {
			return errors.New("escaped child classification lacks the current RunKey or process role")
		}
	case linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly, linuxOwnerAnchorRunChildOriginPhysicalOnlyForeign:
		if classification.OriginRunKey != (LinuxOwnerAnchorRunKey{}) || classification.Role != "pre_release_gate" {
			return errors.New("physical-only gate classification invents a durable RunKey gate identity")
		}
	case linuxOwnerAnchorRunChildOriginUnknown:
		if classification.OriginRunKey != (LinuxOwnerAnchorRunKey{}) ||
			classification.Role != "" && !linuxOwnerAnchorValidChildRole(classification.Role) {
			return errors.New("unknown child classification carries an unproven origin RunKey")
		}
	default:
		return errors.New("Linux owner anchor child classification has an unknown origin kind")
	}
	return nil
}

func (classification linuxOwnerAnchorRunChildClassification) currentRunMember() bool {
	return classification.Origin == linuxOwnerAnchorRunChildOriginRegisteredCurrent ||
		classification.Origin == linuxOwnerAnchorRunChildOriginGateUserNSCurrent
}

func (classification linuxOwnerAnchorRunChildClassification) Equal(other linuxOwnerAnchorRunChildClassification) bool {
	return classification.Version == other.Version && classification.RunKey == other.RunKey &&
		classification.OriginRunKey == other.OriginRunKey && classification.Fence == other.Fence &&
		classification.LaunchToken == other.LaunchToken && classification.Helper.Equal(other.Helper) &&
		classification.Process.Equal(other.Process) && classification.Role == other.Role && classification.Origin == other.Origin
}

func linuxOwnerAnchorUnknownChildClassification(run *linuxOwnerAnchorRun, process authority.LinuxCgroupProcessIdentity) linuxOwnerAnchorRunChildClassification {
	if run == nil {
		return linuxOwnerAnchorRunChildClassification{}
	}
	return linuxOwnerAnchorRunChildClassification{
		Version: linuxOwnerAnchorRunChildClassificationVersion,
		RunKey:  run.grant.RunKey, Fence: run.grant.Fence, LaunchToken: run.grant.LaunchToken,
		Helper: run.helper, Process: process, Origin: linuxOwnerAnchorRunChildOriginUnknown,
	}
}

func (anchor *linuxOwnerAnchor) classifyRunChildOrigin(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
	pidfd int,
) (linuxOwnerAnchorRunChildClassification, error) {
	unknown := linuxOwnerAnchorUnknownChildClassification(run, process)
	if anchor == nil || ctx == nil || run == nil || run.grant.Validate() != nil || run.helper.Validate() != nil ||
		!run.grant.Anchor.Equal(anchor.identity) || process.Validate() != nil || pidfd < 0 {
		return unknown, errors.New("Linux owner anchor child-origin classifier is not bound to an exact active run")
	}
	if active, exists := anchor.runs[run.grant.RunKey]; !exists || active != run || !run.grant.Equal(active.grant) {
		return unknown, errors.New("Linux owner anchor child-origin classifier run is not the retained exact RunKey")
	}
	if err := ctx.Err(); err != nil {
		return unknown, err
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(pidfd, process); err != nil {
		return unknown, fmt.Errorf("verify exact process pidfd before origin classification: %w", err)
	}
	if identity, err := ProcessIdentity(process.PID); err != nil || identity != process.Identity {
		return unknown, fmt.Errorf("verify process identity before origin classification: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
	}
	if physicalOnly, exists := run.physicalOnlyChildren[process.PID]; exists {
		if !physicalOnly.identity.Equal(process) || physicalOnly.pidfd == nil || physicalOnly.imageFD == nil ||
			physicalOnly.classification.ValidateFor(run.grant, run.helper, process) != nil ||
			physicalOnly.classification.Origin != linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly {
			return unknown, errors.New("physical-only gate PID conflicts with its retained exact Anchor pin")
		}
		if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(physicalOnly.pidfd.Fd()), process); err != nil {
			return unknown, fmt.Errorf("verify retained physical-only gate pidfd: %w", err)
		}
		if err := verifyLinuxOwnerAnchorGateImageFD(physicalOnly.imageFD, process, int(physicalOnly.pidfd.Fd())); err != nil {
			return unknown, fmt.Errorf("verify retained physical-only static gate image: %w", err)
		}
		return physicalOnly.classification, nil
	}
	trackedAtStart, trackedAtStartExists := run.children[process.PID]
	emptyAfterStop := run.leafRemovedObserved || run.leafKillAcknowledged && run.leafEmptyObserved
	if trackedAtStartExists && trackedAtStart.identity.Equal(process) && trackedAtStart.pidfd != nil &&
		trackedAtStart.role == trackedAtStart.classification.Role &&
		trackedAtStart.classification.currentRunMember() &&
		trackedAtStart.classification.ValidateFor(run.grant, run.helper, process) == nil && emptyAfterStop {
		ready, err := linuxOwnerAnchorPIDFDReady(trackedAtStart.pidfd)
		if err != nil {
			return unknown, fmt.Errorf("poll cached namespace-proven child pidfd: %w", err)
		}
		if ready {
			if trackedAtStart.classification.Origin == linuxOwnerAnchorRunChildOriginGateUserNSCurrent ||
				trackedAtStart.role == "gate" || trackedAtStart.role == "native" {
				if err := run.verifyPinnedGateUserNamespace(); err != nil {
					return unknown, err
				}
			}
			if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(trackedAtStart.pidfd.Fd()), process); err != nil {
				return unknown, fmt.Errorf("recheck cached namespace-proven child pidfd: %w", err)
			}
			return trackedAtStart.classification, nil
		}
	}
	cgroupPath, err := readLinuxOwnerProcessCgroupPath(process.PID)
	if err != nil {
		return unknown, fmt.Errorf("read process cgroup before origin classification: %w", err)
	}
	leafPath := path.Join(run.grant.Parent.Path, run.grant.Leaf.LeafName)
	processInTargetLeaf := linuxOwnerCgroupPathWithin(cgroupPath, leafPath)
	var sourceRun *linuxOwnerAnchorRun
	var sourceKey LinuxOwnerAnchorRunKey
	var tracked *linuxOwnerAnchorTrackedProcess
	for key, candidate := range anchor.runs {
		if err := ctx.Err(); err != nil {
			return unknown, err
		}
		if candidate == nil || candidate.retired {
			continue
		}
		if candidate.grant.Validate() != nil || candidate.grant.RunKey != key || candidate.helper.Validate() != nil {
			return unknown, errors.New("anchor has an invalid active RunKey while classifying a process")
		}
		if physicalOnly, exists := candidate.physicalOnlyChildren[process.PID]; exists {
			if candidate.helperExit == nil || !candidate.helperExit.ValidFor(candidate.helper, anchor.identity) ||
				!physicalOnly.identity.Equal(process) || physicalOnly.pidfd == nil || physicalOnly.imageFD == nil || physicalOnly.waited ||
				physicalOnly.classification.ValidateFor(candidate.grant, candidate.helper, process) != nil ||
				physicalOnly.classification.Origin != linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly {
				return unknown, errors.New("physical-only foreign gate differs from its retained exact PIDFD origin")
			}
			if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(physicalOnly.pidfd.Fd()), process); err != nil {
				return unknown, fmt.Errorf("verify physical-only source gate pidfd: %w", err)
			}
			if err := verifyLinuxOwnerAnchorGateImageFD(physicalOnly.imageFD, process, int(physicalOnly.pidfd.Fd())); err != nil {
				return unknown, fmt.Errorf("verify physical-only source gate image: %w", err)
			}
			if key == run.grant.RunKey {
				return physicalOnly.classification, nil
			}
			if processInTargetLeaf {
				run.migrationObserved = true
			}
			return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd, cgroupPath,
				linuxOwnerAnchorRunChildOriginPhysicalOnlyForeign, LinuxOwnerAnchorRunKey{}, "pre_release_gate")
		}
		if candidate.helper.Equal(process) {
			if sourceRun != nil {
				return unknown, errors.New("process identity collides with multiple active RunKeys")
			}
			sourceRun = candidate
			sourceKey = key
			continue
		}
		if child, exists := candidate.children[process.PID]; exists {
			if !child.identity.Equal(process) {
				return unknown, errors.New("anchor child PID conflicts with a retained process identity")
			}
			if sourceRun != nil {
				return unknown, errors.New("process identity collides with multiple active RunKeys")
			}
			childCopy := child
			sourceRun = candidate
			sourceKey = key
			tracked = &childCopy
		}
	}
	if sourceRun != nil {
		return anchor.classifyRegisteredRunChild(ctx, run, sourceRun, sourceKey, tracked, process, pidfd, cgroupPath, processInTargetLeaf)
	}
	if process.Equal(run.helper) || process.Equal(anchor.identity) {
		return unknown, errors.New("Anchor/helper process cannot be classified as an unregistered run descendant")
	}
	pins, err := anchor.activeGateNamespacePins()
	if err != nil {
		return unknown, err
	}
	originRunKey, found, err := linuxOwnerAnchorUserNamespaceRun(ctx, process, pidfd, pins, anchor.userNamespaceFD)
	if err != nil {
		return unknown, err
	}
	if !found {
		physicalOnly, eligible, err := anchor.classifyUnregisteredPreReleaseGate(ctx, run, process, pidfd, cgroupPath)
		if err != nil {
			return unknown, err
		}
		if eligible {
			return physicalOnly, nil
		}
		run.migrationObserved = true
		return unknown, nil
	}
	origin := linuxOwnerAnchorClassifyNamespaceMembership(run.grant.RunKey, originRunKey, cgroupPath, leafPath)
	if origin == linuxOwnerAnchorRunChildOriginOtherUserNSForeign {
		if processInTargetLeaf {
			run.migrationObserved = true
		}
		return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd, cgroupPath, origin, originRunKey, "descendant")
	}
	if origin == linuxOwnerAnchorRunChildOriginUnknown {
		run.migrationObserved = true
		return unknown, nil
	}
	if err := verifyLinuxOwnerRunChildCredentials(process.PID, "native", run.owner); err != nil {
		return unknown, fmt.Errorf("verify unregistered B descendant host credentials: %w", err)
	}
	if origin == linuxOwnerAnchorRunChildOriginCurrentRunEscaped {
		run.migrationObserved = true
		return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd, cgroupPath, origin, originRunKey, "descendant")
	}
	return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd, cgroupPath,
		linuxOwnerAnchorRunChildOriginGateUserNSCurrent, originRunKey, "descendant")
}

func (anchor *linuxOwnerAnchor) classifyRegisteredRunChild(
	ctx context.Context,
	run, sourceRun *linuxOwnerAnchorRun,
	sourceKey LinuxOwnerAnchorRunKey,
	tracked *linuxOwnerAnchorTrackedProcess,
	process authority.LinuxCgroupProcessIdentity,
	pidfd int,
	cgroupPath string,
	processInTargetLeaf bool,
) (linuxOwnerAnchorRunChildClassification, error) {
	unknown := linuxOwnerAnchorUnknownChildClassification(run, process)
	if sourceRun.helper.Validate() != nil || !sourceRun.grant.Anchor.Equal(anchor.identity) {
		return unknown, errors.New("registered process source RunKey differs from the exact Anchor")
	}
	if sourceRun.helper.Equal(process) {
		if sourceRun.helperPIDFD == nil || sourceRun.helperExit != nil ||
			verifyLinuxOwnerAnchorPIDFDIdentity(int(sourceRun.helperPIDFD.Fd()), process) != nil {
			return unknown, errors.New("registered helper process is not pinned as an exact live child")
		}
		if sourceKey == run.grant.RunKey {
			if processInTargetLeaf {
				run.migrationObserved = true
			}
			return unknown, errors.New("helper itself is not a run-child origin candidate")
		}
		if processInTargetLeaf {
			run.migrationObserved = true
		}
		return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd,
			cgroupPath, linuxOwnerAnchorRunChildOriginRegisteredForeign, sourceKey, "")
	}
	if tracked == nil || tracked.pidfd == nil || tracked.classification.ValidateFor(sourceRun.grant, sourceRun.helper, process) != nil {
		return unknown, errors.New("registered child source lacks its exact retained PIDFD and RunKey classification")
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(tracked.pidfd.Fd()), process); err != nil {
		return unknown, fmt.Errorf("verify retained source-run child pidfd: %w", err)
	}
	switch tracked.classification.Origin {
	case linuxOwnerAnchorRunChildOriginRegisteredCurrent:
		if tracked.creator.Validate() != nil || tracked.classification.OriginRunKey != sourceKey {
			return unknown, errors.New("registered source-run child lacks its exact observed creator edge")
		}
		if linuxOwnerCgroupPathWithin(cgroupPath, path.Join(sourceRun.grant.Parent.Path, sourceRun.grant.Leaf.LeafName)) {
			if err := validateLinuxOwnerAnchorCreatorChain(ctx, sourceRun, *tracked); err != nil {
				return unknown, fmt.Errorf("verify registered source-run creator chain: %w", err)
			}
		}
	case linuxOwnerAnchorRunChildOriginGateUserNSCurrent:
		if tracked.creator.Validate() == nil || tracked.classification.OriginRunKey != sourceKey ||
			tracked.role != "descendant" {
			return unknown, errors.New("namespace-derived source-run child carries a synthetic creator edge")
		}
		pins, err := anchor.activeGateNamespacePins()
		if err != nil {
			return unknown, err
		}
		originRun, found, err := linuxOwnerAnchorUserNamespaceRun(ctx, process, pidfd, pins, anchor.userNamespaceFD)
		if err != nil || !found || originRun != sourceKey {
			return unknown, fmt.Errorf("recheck namespace-derived source-run origin: %w", errOr(err, errors.New("gate namespace ancestry differs")))
		}
	default:
		return unknown, errors.New("retained source-run child has an unsupported origin classification")
	}
	if sourceKey == run.grant.RunKey {
		if tracked.classification.Origin == linuxOwnerAnchorRunChildOriginGateUserNSCurrent {
			if run.leafKillAttempted && run.leafKillAcknowledged && run.leafEmptyObserved {
				ready, err := linuxOwnerAnchorPIDFDReady(tracked.pidfd)
				if err != nil {
					return unknown, fmt.Errorf("recheck cached namespace-proven child pidfd after cgroup.empty: %w", err)
				}
				if ready {
					if err := tracked.classification.ValidateFor(run.grant, run.helper, process); err != nil {
						return unknown, err
					}
					return tracked.classification, nil
				}
			}
			if !processInTargetLeaf {
				run.migrationObserved = true
				return anchor.makeLinuxOwnerAnchorChildClassification(run, process, sourceKey, "descendant",
					linuxOwnerAnchorRunChildOriginCurrentRunEscaped), nil
			}
			if err := verifyLinuxOwnerRunChildCredentials(process.PID, "native", run.owner); err != nil {
				return unknown, err
			}
			return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd, cgroupPath,
				linuxOwnerAnchorRunChildOriginGateUserNSCurrent, sourceKey, "descendant")
		}
		if tracked.classification.Origin != linuxOwnerAnchorRunChildOriginRegisteredCurrent {
			return unknown, errors.New("current-run child classification is not registered or namespace-proven")
		}
		role := tracked.role
		if role == "launcher" && cgroupPath != run.grant.Parent.Path || role != "launcher" && !processInTargetLeaf {
			run.migrationObserved = true
			return anchor.makeLinuxOwnerAnchorChildClassification(run, process, sourceKey, role,
				linuxOwnerAnchorRunChildOriginCurrentRunEscaped), nil
		}
		switch role {
		case "launcher":
			if err := verifyLinuxOwnerRunChildCredentials(process.PID, role, run.owner); err != nil {
				return unknown, err
			}
		case "gate":
			if processInTargetLeaf && run.gateReleaseAuthorized {
				if err := run.verifyAuthorizedGateExec(process, true); err == nil {
					role = "native"
					tracked.role = role
					tracked.classification.Role = role
					run.children[process.PID] = *tracked
				} else if err := run.verifyRegisteredGateA(process, true); err != nil {
					return unknown, fmt.Errorf("verify registered gate/native transition during origin classification: %w", errors.Join(err))
				}
			} else if err := run.verifyRegisteredGateA(process, true); err != nil {
				return unknown, err
			}
		case "native":
			if err := run.verifyAuthorizedGateExec(process, processInTargetLeaf); err != nil {
				return unknown, err
			}
		case "descendant":
			if err := verifyLinuxOwnerRunChildCredentials(process.PID, role, run.owner); err != nil {
				return unknown, err
			}
			if err := validateLinuxOwnerAnchorCreatorChain(ctx, run, *tracked); err != nil {
				return unknown, fmt.Errorf("verify current-run registered creator chain: %w", err)
			}
		default:
			return unknown, errors.New("registered current-run child has an unsupported process role")
		}
		return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd, cgroupPath,
			linuxOwnerAnchorRunChildOriginRegisteredCurrent, sourceKey, role)
	}
	if processInTargetLeaf {
		run.migrationObserved = true
	}
	return anchor.finishLinuxOwnerAnchorChildClassification(ctx, run, process, pidfd, cgroupPath,
		linuxOwnerAnchorRunChildOriginRegisteredForeign, sourceKey, tracked.role)
}

func (anchor *linuxOwnerAnchor) makeLinuxOwnerAnchorChildClassification(
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
	originRun LinuxOwnerAnchorRunKey,
	role string,
	origin linuxOwnerAnchorRunChildOrigin,
) linuxOwnerAnchorRunChildClassification {
	classification := linuxOwnerAnchorUnknownChildClassification(run, process)
	classification.OriginRunKey = originRun
	classification.Role = role
	classification.Origin = origin
	return classification
}

func (anchor *linuxOwnerAnchor) finishLinuxOwnerAnchorChildClassification(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
	pidfd int,
	cgroupPath string,
	origin linuxOwnerAnchorRunChildOrigin,
	originRun LinuxOwnerAnchorRunKey,
	role string,
) (linuxOwnerAnchorRunChildClassification, error) {
	unknown := linuxOwnerAnchorUnknownChildClassification(run, process)
	if ctx == nil || ctx.Err() != nil || anchor == nil || run == nil || process.Validate() != nil || pidfd < 0 ||
		!linuxOwnerAnchorValidChildRole(role) {
		return unknown, errors.New("finish exact run-child classification requires a live bounded request")
	}
	if identity, err := ProcessIdentity(process.PID); err != nil || identity != process.Identity {
		return unknown, fmt.Errorf("recheck child creation identity after origin classification: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(pidfd, process); err != nil {
		return unknown, fmt.Errorf("recheck child pidfd after origin classification: %w", err)
	}
	currentCgroupPath, err := readLinuxOwnerProcessCgroupPath(process.PID)
	if err != nil || currentCgroupPath != cgroupPath {
		return unknown, fmt.Errorf("recheck child cgroup after origin classification: %w", errOr(err, ErrLinuxOwnerCgroupPathChanged))
	}
	classification := anchor.makeLinuxOwnerAnchorChildClassification(run, process, originRun, role, origin)
	if err := classification.ValidateFor(run.grant, run.helper, process); err != nil {
		return unknown, err
	}
	return classification, nil
}
