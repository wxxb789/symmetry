//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

func (anchor *linuxOwnerAnchor) writeRetirementStatus(connection *net.UnixConn, request linuxOwnerAnchorRequest, status string, helper *authority.LinuxCgroupProcessIdentity) {
	response := anchor.baseResponse(request, status)
	if helper != nil {
		response.Helper = helper
	}
	anchor.writeResponse(connection, response)
}

func anchorReleaseProofMatches(run *linuxOwnerAnchorRun, request linuxOwnerAnchorRequest) bool {
	launcher := linuxOwnerAnchorTrackedIdentity(run.children, "launcher")
	if request.PreGateReleaseProof != nil {
		proof := request.PreGateReleaseProof
		return proof.Validate() == nil && proof.Receipt.LaunchToken == run.grant.LaunchToken &&
			proof.Receipt.CgroupIdentity.Equal(run.grant.Leaf) && proof.Receipt.Anchor.Equal(run.grant.Anchor) &&
			proof.Receipt.Helper.Equal(run.helper) && launcher.Validate() == nil &&
			proof.Receipt.Launcher.Equal(launcher) && proof.Receipt.Proof.LauncherExit.Process.Equal(launcher) &&
			proof.Receipt.Proof.LauncherExit.ValidForOwnedDescendant(launcher, run.helper, run.grant.Anchor, nil)
	}
	if request.ReleaseProof == nil || request.ReleaseProof.LauncherExit == nil {
		return false
	}
	target := linuxOwnerAnchorTrackedIdentity(run.children, "native")
	if target.Validate() != nil {
		target = linuxOwnerAnchorTrackedIdentity(run.children, "gate")
	}
	return linuxOwnerHelperV2ReleaseProofMatches(*request.ReleaseProof, run.grant, run.helper,
		target, launcher, *request.ReleaseProof.LauncherExit)
}

func (anchor *linuxOwnerAnchor) finalizeReleaseRetirement(
	connection *net.UnixConn,
	request linuxOwnerAnchorRequest,
	run *linuxOwnerAnchorRun,
	clearedRun bool,
) {
	// retire-cleared-run-v2 includes Helper on mismatch/success and dials a live helper;
	// retire-helper-v2 omits Helper on mismatch/success and expects the helper to exit directly.
	var helperOnBoundary *authority.LinuxCgroupProcessIdentity
	if clearedRun {
		helperOnBoundary = &run.helper
	}
	if run.retired {
		exact := request.ReleaseProof != nil && run.retiredRelease != nil && run.retiredRelease.Equal(*request.ReleaseProof) ||
			request.PreGateReleaseProof != nil && run.retiredPreGateRelease != nil && run.retiredPreGateRelease.Equal(*request.PreGateReleaseProof)
		if exact {
			anchor.writeRetirementStatus(connection, request, "already_retired", &run.helper)
		} else {
			anchor.writeRetirementStatus(connection, request, "retirement_conflict", &run.helper)
		}
		return
	}
	if !anchorReleaseProofMatches(run, request) {
		anchor.writeRetirementStatus(connection, request, "release_proof_mismatch", helperOnBoundary)
		return
	}
	present, leafErr := linuxOwnerAnchorPinnedLeafPresent(run)
	if leafErr != nil || present {
		anchor.writeRetirementStatus(connection, request, "release_unproven", &run.helper)
		return
	}
	run.leafRemovedObserved = true
	run.leafEmptyObserved = true
	retireContext, cancel := context.WithTimeout(context.Background(), linuxOwnerAnchorWaitTimeout)
	defer cancel()
	if run.helperExit == nil {
		if clearedRun {
			if err := verifyLinuxOwnerAnchorPIDFD(int(run.helperPIDFD.Fd()), run.helper); err == nil {
				anchorClient := &LinuxOwnerAnchorClient{socketPath: anchor.socketPath, owner: anchor.owner}
				control, dialErr := dialLinuxOwnerHelperV2(retireContext, anchorClient, run.grant, run.helper)
				if dialErr != nil {
					anchor.writeRetirementStatus(connection, request, "helper_release_unresolved", &run.helper)
					return
				}
				if request.ReleaseProof != nil {
					dialErr = control.ReleaseAfterClear(retireContext, *request.ReleaseProof)
				} else {
					dialErr = control.ReleaseAfterPreGateClear(retireContext, *request.PreGateReleaseProof)
				}
				_ = control.Close()
				if dialErr != nil {
					anchor.writeRetirementStatus(connection, request, "helper_release_unresolved", &run.helper)
					return
				}
			}
		}
		if err := run.waitHelper(retireContext); err != nil {
			anchor.writeRetirementStatus(connection, request, "wait_unproven", &run.helper)
			return
		}
	}
	if err := anchor.verifyRetiredRunPhysicalState(retireContext, run); err != nil {
		anchor.writeRetirementStatus(connection, request, "release_unproven", &run.helper)
		return
	}
	if err := run.close(); err != nil {
		anchor.writeRetirementStatus(connection, request, "release_unproven", &run.helper)
		return
	}
	run.retired = true
	if request.ReleaseProof != nil {
		proof := request.ReleaseProof.Clone()
		run.retiredRelease = &proof
	} else {
		proof := request.PreGateReleaseProof.Clone()
		run.retiredPreGateRelease = &proof
	}
	anchor.writeRetirementStatus(connection, request, "retired", helperOnBoundary)
}

func (anchor *linuxOwnerAnchor) handleRetireHelper(connection *net.UnixConn, request linuxOwnerAnchorRequest) {
	run, exists := anchor.runs[request.Grant.RunKey]
	if !exists || run == nil || !run.grant.Equal(request.Grant) || !run.helper.Equal(*request.Helper) {
		anchor.writeRetirementStatus(connection, request, "run_unavailable", nil)
		return
	}
	anchor.finalizeReleaseRetirement(connection, request, run, false)
}

func (anchor *linuxOwnerAnchor) handleRetireClearedRun(connection *net.UnixConn, request linuxOwnerAnchorRequest) {
	run, exists := anchor.runs[request.RunKey]
	if !exists || run == nil || run.grant.Fence != request.Fence || !run.helper.Equal(*request.Helper) {
		return
	}
	request.Grant = run.grant
	anchor.finalizeReleaseRetirement(connection, request, run, true)
}

func (anchor *linuxOwnerAnchor) handleRetireAbortedHelper(connection *net.UnixConn, request linuxOwnerAnchorRequest) {
	run, exists := anchor.runs[request.RunKey]
	if !exists || run == nil || run.grant.Fence != request.Fence || !run.helper.Equal(*request.Helper) {
		return
	}
	request.Grant = run.grant
	proof := request.AbortProof
	if run.retired {
		if proof != nil && run.retiredAbort != nil && run.retiredAbort.Equal(*proof) {
			anchor.writeRetirementStatus(connection, request, "already_retired", &run.helper)
		} else {
			anchor.writeRetirementStatus(connection, request, "retirement_conflict", &run.helper)
		}
		return
	}
	helperIdentity := run.helper
	helperPointer := &helperIdentity
	if proof == nil || proof.Validate() != nil || proof.LaunchToken != run.grant.LaunchToken ||
		!proof.Parent.Equal(run.grant.Parent) || proof.LeafName != run.grant.Leaf.LeafName ||
		!proof.CreateStarted || proof.CreateStarted != run.grant.CreateStarted || proof.LeafIdentity == nil ||
		!proof.LeafIdentity.Equal(run.grant.Leaf) ||
		(proof.LeafDisposition != authority.LinuxCgroupAbortLeafRemovedEmpty &&
			proof.LeafDisposition != authority.LinuxCgroupAbortLeafAbsentAfterRmdir) || proof.OwnerUID != run.grant.OwnerUID ||
		!proof.Anchor.Equal(run.grant.Anchor) || !proof.ValidFor(run.grant.LaunchToken, run.grant.Parent,
		run.grant.Leaf.LeafName, run.grant.CreateStarted, run.grant.OwnerUID, run.grant.Anchor, proof.Mirror, helperPointer, nil) ||
		proof.Launcher != nil || proof.Helper == nil || !proof.Helper.Equal(run.helper) || proof.HelperExit == nil ||
		!proof.HelperExit.ValidFor(run.helper, run.grant.Anchor) {
		anchor.writeRetirementStatus(connection, request, "abort_proof_mismatch", &run.helper)
		return
	}
	for _, child := range run.children {
		if child.role == "launcher" || child.role == "gate" || child.role == "native" {
			anchor.writeRetirementStatus(connection, request, "abort_has_producer", &run.helper)
			return
		}
	}
	waitContext, cancel := context.WithTimeout(context.Background(), linuxOwnerAnchorWaitTimeout)
	defer cancel()
	if run.helperExit == nil {
		if err := run.waitHelper(waitContext); err != nil {
			anchor.writeRetirementStatus(connection, request, "wait_unproven", &run.helper)
			return
		}
	}
	if !run.helperExit.Equal(*proof.HelperExit) {
		anchor.writeRetirementStatus(connection, request, "helper_exit_mismatch", &run.helper)
		return
	}
	if err := anchor.verifyRetiredRunPhysicalState(waitContext, run); err != nil {
		anchor.writeRetirementStatus(connection, request, "abort_unproven", &run.helper)
		return
	}
	if err := run.close(); err != nil {
		anchor.writeRetirementStatus(connection, request, "abort_unproven", &run.helper)
		return
	}
	run.retired = true
	proofCopy := proof.Clone()
	run.retiredAbort = &proofCopy
	anchor.writeRetirementStatus(connection, request, "retired", &run.helper)
}

func (anchor *linuxOwnerAnchor) verifyRetiredRunPhysicalState(ctx context.Context, run *linuxOwnerAnchorRun) error {
	if anchor == nil || ctx == nil || run == nil || run.helperExit == nil || run.leaf == nil ||
		!run.helperExit.ValidFor(run.helper, anchor.identity) {
		return errors.New("anchor retirement lacks exact helper exit/reap and pinned leaf authority")
	}
	if run.stopEvidence != nil {
		if err := verifyLinuxOwnerAnchorStopEvidenceNamespacePin(*run.stopEvidence, run.gateUserNamespaceFD); err != nil {
			return fmt.Errorf("verify cached AnchorStop namespace pin before retirement: %w", err)
		}
	}
	present, err := linuxOwnerAnchorPinnedLeafPresent(run)
	if err != nil {
		return fmt.Errorf("verify exact pinned leaf before retirement: %w", err)
	}
	if present {
		return errors.New("exact pinned run leaf remains present despite the release or abort proof")
	}
	run.leafRemovedObserved = true
	run.leafEmptyObserved = true
	if _, err := anchor.reapRunChildren(ctx, run); err != nil {
		return fmt.Errorf("reap every exact anchor-adopted run child before retirement: %w", err)
	}
	if len(run.physicalOnlyChildren) != 0 {
		return errors.New("physical-only pre-RegisterGate gate remains outside RunReapEvidence; run cannot be retired or cleared")
	}
	return nil
}

func (anchor *linuxOwnerAnchor) reapRunChildren(ctx context.Context, run *linuxOwnerAnchorRun) ([]LinuxOwnerAnchorReapEvidence, error) {
	if anchor == nil || ctx == nil || run == nil || run.helperExit == nil || run.leaf == nil ||
		!run.helperExit.ValidFor(run.helper, anchor.identity) {
		return nil, errors.New("anchor run-wide reap is not fenced by exact helper death and leaf pins")
	}
	wasRemoved := run.leafRemovedObserved
	present, err := linuxOwnerAnchorPinnedLeafPresent(run)
	if err != nil {
		return nil, fmt.Errorf("verify exact pinned leaf before anchor reap: %w", err)
	}
	if present {
		if wasRemoved {
			return nil, errors.New("exact pinned run leaf reappeared after removal was observed")
		}
		if err := run.leaf.WaitEmpty(ctx); err != nil {
			return nil, fmt.Errorf("observe exact reserved leaf empty before anchor reap: %w", err)
		}
		run.leafEmptyObserved = true
	} else {
		run.leafRemovedObserved = true
		run.leafEmptyObserved = true
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pids, err := readLinuxOwnerProcessChildren(ctx, anchor.identity)
		if err != nil {
			return nil, fmt.Errorf("read anchor's exact kernel child list: %w", err)
		}
		var foundRunChild bool
		for _, pid := range pids {
			tracked, known := run.children[pid]
			if known && (tracked.identity.PID != pid || tracked.identity.Validate() != nil || tracked.pidfd == nil) {
				return nil, errors.New("anchor run child lacks its exact retained process identity and pidfd")
			}
			if physicalOnly, exists := run.physicalOnlyChildren[pid]; exists {
				process := physicalOnly.identity
				if known || process.PID != pid || process.Validate() != nil || physicalOnly.pidfd == nil ||
					physicalOnly.classification.ValidateFor(run.grant, run.helper, process) != nil ||
					physicalOnly.classification.Origin != linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly {
					return nil, errors.New("anchor physical-only gate child differs from its exact dedicated PIDFD tracker")
				}
				if _, alreadyInRunEvidence := run.reaped[pid]; alreadyInRunEvidence {
					return nil, errors.New("physical-only pre-RegisterGate child entered RunReapEvidence")
				}
				// This A gate is physical-containment-only, never a Run child receipt.
				if err := anchor.reapPhysicalOnlyChild(ctx, run, process); err != nil {
					return nil, fmt.Errorf("wait/reap exact physical-only pre-RegisterGate child: %w", err)
				}
				continue
			}
			var classification linuxOwnerAnchorRunChildClassification
			classified := false
			postKillRetained := false
			postKillObservation := run.leafRemovedObserved || run.leafKillAcknowledged && run.leafEmptyObserved
			var process authority.LinuxCgroupProcessIdentity
			if known && tracked.classification.currentRunMember() {
				process = tracked.identity
				tracked, classification, err = anchor.classifyRunChildForReap(ctx, run, process, tracked, known)
				if err != nil {
					return nil, err
				}
				classified = true
				if postKillObservation {
					ready, err := linuxOwnerAnchorPIDFDReady(tracked.pidfd)
					if err != nil {
						return nil, fmt.Errorf("poll exact retained child pidfd after run-leaf containment: %w", err)
					}
					postKillRetained = ready && classification.currentRunMember()
				}
			}
			if !postKillRetained {
				identity, err := ProcessIdentity(pid)
				if err != nil {
					return nil, fmt.Errorf("capture anchor-adopted process creation identity: %w", err)
				}
				process = authority.LinuxCgroupProcessIdentity{PID: pid, Identity: identity}
				if known && !tracked.identity.Equal(process) {
					return nil, errors.New("anchor adopted a reused process PID for this run")
				}
				credentials, err := readLinuxOwnerProcessCredentials(pid)
				if err != nil || credentials.Parent != anchor.identity.PID {
					return nil, fmt.Errorf("verify exact anchor-adopted child ancestry: %w", errOr(err, errors.New("PPid differs from anchor")))
				}
			}
			if !known {
				cgroupPath, err := readLinuxOwnerProcessCgroupPath(pid)
				if err != nil {
					return nil, fmt.Errorf("read untracked anchor child cgroup before cross-RunKey skip: %w", err)
				}
				otherRunChild, err := anchor.skipChildOwnedByAnotherRun(ctx, run, process, cgroupPath)
				if err != nil {
					return nil, fmt.Errorf("classify unknown anchor child before run-wide reap: %w", err)
				}
				if otherRunChild {
					continue
				}
			}
			if evidence, reaped := run.reaped[pid]; reaped {
				if err := evidence.ValidateFor(run.grant, run.helper, process, evidence.ProcessRole); err != nil {
					return nil, err
				}
				return nil, errors.New("anchor child is marked reaped but still appears in the kernel child list")
			}
			if !classified {
				tracked, classification, err = anchor.classifyRunChildForReap(ctx, run, process, tracked, known)
				if err != nil {
					return nil, err
				}
			}
			if classification.Origin == linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly {
				return nil, errors.New("physical-only pre-RegisterGate child lacks its dedicated Anchor PIDFD tracker")
			}
			role := tracked.role
			if classification.Role != role {
				return nil, errors.New("anchor child origin role differs from its exact retained run classification")
			}
			if !postKillRetained {
				switch role {
				case "gate":
					if transitionErr := run.verifyAuthorizedGateExec(process, !run.leafRemovedObserved); transitionErr == nil {
						role = "native"
						tracked.role = role
						tracked.classification.Role = role
						run.children[pid] = tracked
					} else if gateErr := run.verifyRegisteredGateA(process, !run.leafRemovedObserved); gateErr != nil {
						return nil, errors.Join(fmt.Errorf("verify authorized gate-to-native transition: %w", transitionErr), gateErr)
					}
				case "native":
					if err := run.verifyAuthorizedGateExec(process, !run.leafRemovedObserved); err != nil {
						return nil, fmt.Errorf("verify exact authorized native role before reap: %w", err)
					}
				default:
					if err := verifyLinuxOwnerRunChildCredentials(pid, role, run.owner); err != nil {
						return nil, err
					}
					postKillNamespaceOrigin := classification.Origin == linuxOwnerAnchorRunChildOriginGateUserNSCurrent &&
						(run.leafRemovedObserved || run.leafKillAcknowledged && run.leafEmptyObserved)
					if !run.leafRemovedObserved && !postKillNamespaceOrigin {
						if err := verifyLinuxOwnerRunChildMembership(pid, role, run.grant, run.leaf); err != nil {
							return nil, err
						}
					}
				}
			}
			foundRunChild = true
			if _, err := run.reapChild(ctx, anchor.identity, process, role); err != nil {
				return nil, err
			}
		}
		if !foundRunChild {
			break
		}
	}
	result := make([]LinuxOwnerAnchorReapEvidence, 0, len(run.reaped))
	for _, evidence := range run.reaped {
		result = append(result, evidence)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Process.PID < result[right].Process.PID })
	return result, nil
}

func (anchor *linuxOwnerAnchor) classifyRunChildForReap(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
	tracked linuxOwnerAnchorTrackedProcess,
	known bool,
) (linuxOwnerAnchorTrackedProcess, linuxOwnerAnchorRunChildClassification, error) {
	if anchor == nil || ctx == nil || run == nil || process.Validate() != nil {
		return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, errors.New("anchor run-child classification is incomplete")
	}
	pidfd := -1
	if known {
		if !tracked.identity.Equal(process) || tracked.pidfd == nil {
			return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, errors.New("registered run child lacks its exact pidfd")
		}
		pidfd = int(tracked.pidfd.Fd())
	} else {
		var err error
		pidfd, err = unix.PidfdOpen(process.PID, 0)
		if err != nil {
			return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, fmt.Errorf("open pidfd for unregistered anchor child classification: %w", err)
		}
		defer unix.Close(pidfd)
		if err := verifyLinuxOwnerAnchorPIDFDIdentity(pidfd, process); err != nil {
			return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, err
		}
	}
	classification, err := anchor.classifyRunChildOrigin(ctx, run, process, pidfd)
	if err != nil {
		return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, fmt.Errorf("classify exact anchor run-child origin before wait: %w", err)
	}
	if err := classification.ValidateFor(run.grant, run.helper, process); err != nil {
		return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, err
	}
	switch classification.Origin {
	case linuxOwnerAnchorRunChildOriginRegisteredCurrent:
		registered, exists := run.children[process.PID]
		if !exists || !registered.identity.Equal(process) || registered.pidfd == nil ||
			registered.role != classification.Role || !registered.classification.Equal(classification) {
			return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, errors.New("registered-current origin lacks the exact retained RunKey child")
		}
		return registered, classification, nil
	case linuxOwnerAnchorRunChildOriginGateUserNSCurrent:
		if classification.Role != "descendant" {
			return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, errors.New("gate-userns current origin is not a run descendant")
		}
		if known {
			if !tracked.identity.Equal(process) || tracked.classification.ValidateFor(run.grant, run.helper, process) != nil ||
				!tracked.classification.Equal(classification) || tracked.role != classification.Role {
				return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, errors.New("namespace-proven current child differs from its retained origin pin")
			}
			return tracked, classification, nil
		}
		if err := run.trackNamespaceProvenChild(process, pidfd, classification); err != nil {
			return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, fmt.Errorf("retain exact namespace-proven anchor child: %w", err)
		}
		registered, exists := run.children[process.PID]
		if !exists || !registered.identity.Equal(process) || registered.pidfd == nil ||
			!registered.classification.Equal(classification) || registered.creator.Validate() == nil {
			return linuxOwnerAnchorTrackedProcess{}, linuxOwnerAnchorRunChildClassification{}, errors.New("namespace-proven child was not retained without a synthetic creator")
		}
		return registered, classification, nil
	case linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly:
		return linuxOwnerAnchorTrackedProcess{}, classification, errors.New("physical-only pre-RegisterGate gate cannot become RunReapEvidence")
	case linuxOwnerAnchorRunChildOriginPhysicalOnlyForeign:
		return linuxOwnerAnchorTrackedProcess{}, classification, errors.New("foreign physical-only gate is not a current-RunKey reap candidate")
	case linuxOwnerAnchorRunChildOriginCurrentRunEscaped:
		run.migrationObserved = true
		return linuxOwnerAnchorTrackedProcess{}, classification, errors.New("exact current-run child escaped its reserved cgroup leaf")
	default:
		return linuxOwnerAnchorTrackedProcess{}, classification, fmt.Errorf("Anchor classified child as non-member of this RunKey (%s)", classification.Origin)
	}
}
