//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

type LinuxOwnerAnchorRunKey struct {
	RunID      string `json:"run_id"`
	Generation int64  `json:"generation"`
}

// linuxOwnerAnchorRun is ephemeral process ownership, never a journal: Store stays the sole durable
// authority, and an entry is added only after the authenticated handoff pinned the exact leaf.
type linuxOwnerAnchorRun struct {
	grant                  LinuxOwnerAnchorGrant
	owner                  linuxgate.OwnerConfig
	helper                 authority.LinuxCgroupProcessIdentity
	helperPIDFD            *os.File
	helperExit             *authority.LinuxCgroupExitProof
	leaf                   *LinuxCgroupV2Leaf
	gateIdentity           *authority.LinuxCgroupGateIdentity
	gateUserNamespace      LinuxUserNamespaceIdentity
	gateUserNamespaceFD    *os.File
	gateImageFD            *os.File
	gateReadyAuthenticated bool
	gateReleaseAuthorized  bool
	stopRequested          bool
	stopLeafAttempted      bool
	stopFence              *LinuxOwnerAnchorProducerFence
	stopEvidence           *LinuxOwnerAnchorStopEvidence
	// migrationObserved is sticky: a foreign, escaped or unattributable process permanently prevents
	// this run from claiming NoMigrationObserved even if that process later exits or leaves the leaf.
	migrationObserved bool
	// noMigrationProven is set only after the authenticated GateReady/image, B-only namespace and
	// complete pinned-leaf membership checks; it never reaches durable State independently of AnchorStop.
	noMigrationProven bool
	// These observations are ephemeral emergency-stop state only; none can
	// authorize State receipt creation or journal clearing.
	helperDeathContainmentComplete  bool
	helperDeathContainmentAttempted bool
	supervisionRetryAfter           time.Time
	supervisionTerminal             bool
	supervisionError                error
	leafKillAttempted               bool
	leafKillCallStarted             bool
	leafKillAcknowledged            bool
	leafEmptyObserved               bool
	leafRemovedObserved             bool
	children                        map[int]linuxOwnerAnchorTrackedProcess
	physicalOnlyChildren            map[int]linuxOwnerAnchorPhysicalOnlyChild
	// reaped retains exact responses only while this anchor process lives. It
	// is not durable and cannot recover proof after correlated anchor loss.
	reaped                map[int]LinuxOwnerAnchorReapEvidence
	retired               bool
	retiredRelease        *authority.SupervisorHandoffReleaseProof
	retiredPreGateRelease *authority.LinuxCgroupPreGateReleaseProof
	retiredAbort          *authority.LinuxCgroupReservationAbortProof
}

type linuxOwnerAnchorTrackedProcess struct {
	identity       authority.LinuxCgroupProcessIdentity
	creator        authority.LinuxCgroupProcessIdentity
	classification linuxOwnerAnchorRunChildClassification
	role           string
	pidfd          *os.File
}

// linuxOwnerAnchorPhysicalOnlyChild pins a pre-RegisterGate A gate only so the subreaper can
// wait/reap its exact PIDFD after containment; it contributes no durable receipt authority.
type linuxOwnerAnchorPhysicalOnlyChild struct {
	identity       authority.LinuxCgroupProcessIdentity
	classification linuxOwnerAnchorRunChildClassification
	pidfd          *os.File
	imageFD        *os.File
	waited         bool
}

func newLinuxOwnerAnchorRun(grant LinuxOwnerAnchorGrant, helper authority.LinuxCgroupProcessIdentity, helperPIDFD *os.File, leaf *LinuxCgroupV2Leaf, owner linuxgate.OwnerConfig) (*linuxOwnerAnchorRun, error) {
	if grant.Validate() != nil || helper.Validate() != nil || helperPIDFD == nil || leaf == nil || owner.Validate() != nil ||
		owner.AUID == 0 || owner.AGID == 0 || grant.OwnerUID != owner.AUID || grant.LauncherUID != 0 ||
		leaf.OwnerUID() != owner.AUID || !leaf.Identity().Equal(grant.Leaf) {
		return nil, errors.New("Linux owner anchor run binding is incomplete")
	}
	anchorIdentity, err := ProcessIdentity(os.Getpid())
	if err != nil || os.Getpid() != grant.Anchor.PID || anchorIdentity != grant.Anchor.Identity {
		return nil, errors.Join(errors.New("Linux owner anchor process identity differs from the durable grant"), err)
	}
	if err := verifyLinuxOwnerAnchorLeaf(leaf, grant.Leaf, owner.AUID); err != nil {
		return nil, err
	}
	if err := verifyLinuxOwnerAnchorPIDFD(int(helperPIDFD.Fd()), helper); err != nil {
		return nil, err
	}
	if err := verifyLinuxOwnerAProcess(helper.PID, helper.Identity, owner.AUID, owner.AGID, grant.Anchor.PID, grant.Parent.Path); err != nil {
		return nil, fmt.Errorf("verify exact Linux owner helper credentials and manager subgroup: %w", err)
	}
	if err := verifyLinuxOwnerAnchorPIDFD(int(helperPIDFD.Fd()), helper); err != nil {
		return nil, fmt.Errorf("helper identity changed during owner-run binding: %w", err)
	}
	helperCopy, err := unix.FcntlInt(helperPIDFD.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("retain exact Linux owner helper pidfd: %w", err)
	}
	leafCopy, err := duplicateLinuxOwnerAnchorLeaf(leaf)
	if err != nil {
		_ = unix.Close(helperCopy)
		return nil, err
	}
	helperFile := os.NewFile(uintptr(helperCopy), "symmetry-owner-anchor-run-helper-pidfd")
	if helperFile == nil {
		_ = unix.Close(helperCopy)
		_ = leafCopy.Close()
		return nil, errors.New("wrap retained Linux owner helper pidfd")
	}
	return &linuxOwnerAnchorRun{
		grant: grant, owner: owner, helper: helper,
		helperPIDFD: helperFile,
		leaf:        leafCopy, children: make(map[int]linuxOwnerAnchorTrackedProcess), reaped: make(map[int]LinuxOwnerAnchorReapEvidence),
	}, nil
}

func (run *linuxOwnerAnchorRun) registerChild(process authority.LinuxCgroupProcessIdentity, creator authority.LinuxCgroupProcessIdentity, role string, pidfd int) error {
	if run == nil || run.grant.Validate() != nil || run.helper.Validate() != nil || process.Validate() != nil ||
		creator.Validate() != nil || pidfd < 0 || run.helperPIDFD == nil || run.helperExit != nil || run.leaf == nil || run.stopRequested {
		return errors.New("Linux owner anchor child registration is not within the live helper phase")
	}
	if role != "launcher" && role != "gate" && role != "native" && role != "descendant" {
		return errors.New("Linux owner anchor refuses an unknown process role")
	}
	if !creator.Equal(run.helper) {
		parent, ok := run.children[creator.PID]
		if !ok || parent.pidfd == nil || !parent.identity.Equal(creator) {
			return errors.New("Linux owner anchor child has an unregistered creator ancestry")
		}
		if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(parent.pidfd.Fd()), creator); err != nil {
			return fmt.Errorf("verify Linux owner child creator identity: %w", err)
		}
	} else if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(run.helperPIDFD.Fd()), run.helper); err != nil {
		return fmt.Errorf("verify Linux owner helper creator identity: %w", err)
	}
	if existing, exists := run.children[process.PID]; exists {
		if !existing.identity.Equal(process) || !existing.creator.Equal(creator) ||
			existing.classification.ValidateFor(run.grant, run.helper, process) != nil ||
			existing.classification.Origin != linuxOwnerAnchorRunChildOriginRegisteredCurrent {
			return errors.New("Linux owner anchor refuses a reused process PID")
		}
		if existing.role == role {
			if evidence, reaped := run.reaped[process.PID]; reaped {
				return evidence.ValidateFor(run.grant, run.helper, process, role)
			}
			if role == "native" {
				if err := run.verifyAuthorizedGateExec(process, true); err != nil {
					return err
				}
			}
			if err := verifyLinuxOwnerAnchorChildPIDFD(pidfd, process, role); err != nil {
				return fmt.Errorf("verify replayed Linux owner child pidfd: %w", err)
			}
			return nil
		}
		if existing.role != "gate" || role != "native" {
			return errors.New("Linux owner anchor refuses invalid same-PID role transition")
		}
		if err := run.verifyAuthorizedGateExec(process, true); err != nil {
			return fmt.Errorf("verify authorized same-PID A-gate to B-native transition: %w", err)
		}
	} else if role == "native" {
		return errors.New("Linux owner anchor refuses a native process without its exact registered A-gate")
	}
	if err := verifyLinuxOwnerAnchorChildPIDFD(pidfd, process, role); err != nil {
		return err
	}
	if role != "launcher" {
		if actual, err := ProcessIdentity(process.PID); err != nil || actual != process.Identity {
			return fmt.Errorf("verify registered Linux owner child identity: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
		}
	}
	credentials, err := readLinuxOwnerProcessCredentials(process.PID)
	if err != nil || credentials.Parent != creator.PID {
		return fmt.Errorf("verify registered Linux owner child ancestry: %w", errOr(err, ErrLinuxOwnerParentPIDDiffers))
	}
	if err := verifyLinuxOwnerRunChildCredentials(process.PID, role, run.owner); err != nil {
		return err
	}
	if err := verifyLinuxOwnerRunChildMembership(process.PID, role, run.grant, run.leaf); err != nil {
		return err
	}
	if err := verifyLinuxOwnerAnchorChildPIDFD(pidfd, process, role); err != nil {
		return err
	}
	if existing, exists := run.children[process.PID]; exists {
		existing.role = role
		existing.classification.Role = role
		run.children[process.PID] = existing
		return nil
	}
	if process.Equal(run.helper) || process.Equal(run.grant.Anchor) {
		return errors.New("Linux owner anchor child aliases its helper or anchor")
	}
	copyFD, err := unix.FcntlInt(uintptr(pidfd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("retain exact Linux owner child pidfd: %w", err)
	}
	classification := linuxOwnerAnchorRunChildClassification{
		Version: linuxOwnerAnchorRunChildClassificationVersion,
		RunKey:  run.grant.RunKey, OriginRunKey: run.grant.RunKey,
		Fence: run.grant.Fence, LaunchToken: run.grant.LaunchToken,
		Helper: run.helper, Process: process, Role: role,
		Origin: linuxOwnerAnchorRunChildOriginRegisteredCurrent,
	}
	run.children[process.PID] = linuxOwnerAnchorTrackedProcess{
		identity: process, creator: creator, classification: classification, role: role,
		pidfd: os.NewFile(uintptr(copyFD), "symmetry-owner-anchor-run-child-pidfd"),
	}
	return nil
}

// trackNamespaceProvenChild keeps an exact PIDFD and Anchor-classified run-origin result for a
// process whose creator edge was lost at subreaper adoption; only namespace ancestry proves the origin.
func (run *linuxOwnerAnchorRun) trackNamespaceProvenChild(
	process authority.LinuxCgroupProcessIdentity,
	pidfd int,
	classification linuxOwnerAnchorRunChildClassification,
) error {
	if run == nil || run.grant.Validate() != nil || run.helper.Validate() != nil || run.helperPIDFD == nil ||
		run.leaf == nil || run.gateUserNamespaceFD == nil ||
		process.Validate() != nil || pidfd < 0 ||
		classification.ValidateFor(run.grant, run.helper, process) != nil ||
		classification.Origin != linuxOwnerAnchorRunChildOriginGateUserNSCurrent || classification.Role != "descendant" {
		return errors.New("anchor namespace-derived child lacks the exact RunKey and gate-namespace evidence")
	}
	if err := run.verifyPinnedGateUserNamespace(); err != nil {
		return err
	}
	if run.helperExit != nil {
		if !run.helperExit.ValidFor(run.helper, run.grant.Anchor) {
			return errors.New("anchor namespace-derived child helper exit differs from the exact wait")
		}
	} else {
		if verifyLinuxOwnerAnchorPIDFDIdentity(int(run.helperPIDFD.Fd()), run.helper) != nil {
			return errors.New("anchor namespace-derived child live-helper phase lacks the exact helper pidfd")
		}
		ready, err := linuxOwnerAnchorPIDFDReady(run.helperPIDFD)
		if err != nil || ready {
			return fmt.Errorf("verify namespace-derived child helper remains live: %w", errOr(err, errors.New("helper pidfd is ready")))
		}
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(pidfd, process); err != nil {
		return fmt.Errorf("verify namespace-derived adopted child pidfd: %w", err)
	}
	if identity, err := ProcessIdentity(process.PID); err != nil || identity != process.Identity {
		return fmt.Errorf("verify namespace-derived adopted child identity: %w", errOr(err, ErrLinuxOwnerCreationIdentityDiffers))
	}
	if !run.leafRemovedObserved {
		if err := verifyLinuxOwnerRunChildCredentials(process.PID, "native", run.owner); err != nil {
			return fmt.Errorf("verify namespace-derived adopted child B credentials: %w", err)
		}
		if err := verifyLinuxOwnerRunChildMembership(process.PID, "descendant", run.grant, run.leaf); err != nil {
			return err
		}
	}
	if existing, exists := run.children[process.PID]; exists {
		if !existing.identity.Equal(process) {
			return errors.New("anchor namespace-derived process PID was reused")
		}
		if existing.classification.ValidateFor(run.grant, run.helper, process) != nil {
			return errors.New("anchor namespace-derived process conflicts with its prior origin classification")
		}
		if existing.classification.Origin == linuxOwnerAnchorRunChildOriginRegisteredCurrent {
			return nil
		}
		if existing.classification.Origin != linuxOwnerAnchorRunChildOriginGateUserNSCurrent ||
			!existing.classification.Equal(classification) || existing.pidfd == nil {
			return errors.New("anchor namespace-derived process differs from its retained exact origin pin")
		}
		return verifyLinuxOwnerAnchorPIDFDIdentity(int(existing.pidfd.Fd()), process)
	}
	copyFD, err := unix.FcntlInt(uintptr(pidfd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("retain namespace-derived adopted child pidfd: %w", err)
	}
	pidfdFile := os.NewFile(uintptr(copyFD), "symmetry-owner-anchor-namespace-child-pidfd")
	if pidfdFile == nil {
		_ = unix.Close(copyFD)
		return errors.New("wrap namespace-derived adopted child pidfd")
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(pidfdFile.Fd()), process); err != nil {
		_ = pidfdFile.Close()
		return fmt.Errorf("recheck retained namespace-derived child pidfd: %w", err)
	}
	if run.children == nil {
		run.children = make(map[int]linuxOwnerAnchorTrackedProcess)
	}
	run.children[process.PID] = linuxOwnerAnchorTrackedProcess{
		identity: process, classification: classification, role: "descendant", pidfd: pidfdFile,
	}
	return nil
}

func (anchor *linuxOwnerAnchor) reapPhysicalOnlyChild(
	ctx context.Context,
	run *linuxOwnerAnchorRun,
	process authority.LinuxCgroupProcessIdentity,
) error {
	if anchor == nil || ctx == nil || run == nil || run.grant.Validate() != nil ||
		!run.grant.Anchor.Equal(anchor.identity) || run.helperExit == nil ||
		!run.helperExit.ValidFor(run.helper, anchor.identity) || run.leaf == nil ||
		!(run.leafRemovedObserved || run.leafKillAttempted && run.leafKillAcknowledged && run.leafEmptyObserved) || process.Validate() != nil {
		return errors.New("physical-only gate wait lacks the exact helper-death and empty-leaf observation")
	}
	child, exists := run.physicalOnlyChildren[process.PID]
	if !exists || !child.identity.Equal(process) || child.pidfd == nil || child.waited ||
		child.imageFD == nil ||
		child.classification.ValidateFor(run.grant, run.helper, process) != nil ||
		child.classification.Origin != linuxOwnerAnchorRunChildOriginPreReleaseGatePhysicalOnly {
		return errors.New("physical-only gate wait lacks its exact retained Anchor PIDFD")
	}
	if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(child.pidfd.Fd()), process); err != nil {
		return fmt.Errorf("verify retained physical-only gate PIDFD before wait: %w", err)
	}
	if err := linuxOwnerAnchorWaitPIDFD(ctx, child.pidfd, process); err != nil {
		return fmt.Errorf("wait/reap exact physical-only gate with P_PIDFD: %w", err)
	}
	child.waited = true
	run.physicalOnlyChildren[process.PID] = child
	return nil
}

func verifyLinuxOwnerRunChildCredentials(pid int, role string, owner linuxgate.OwnerConfig) error {
	if pid <= 0 || owner.Validate() != nil {
		return errors.New("Linux owner child credential check is incomplete")
	}
	credentials, err := readLinuxOwnerProcessCredentials(pid)
	if err != nil {
		return err
	}
	switch role {
	case "launcher":
		if credentials.UIDs != [4]uint32{owner.AUID, 0, 0, 0} || credentials.GIDs != [4]uint32{owner.AGID, owner.AGID, owner.AGID, owner.AGID} {
			return errors.New("Linux transient launcher credentials differ from the fixed A-to-root contract")
		}
	case "gate":
		if credentials.UIDs != [4]uint32{owner.AUID, owner.AUID, owner.AUID, owner.AUID} || credentials.GIDs != [4]uint32{owner.AGID, owner.AGID, owner.AGID, owner.AGID} {
			return errors.New("Linux parked gate credentials differ from configured host UID/GID A")
		}
	case "native":
		if credentials.UIDs != [4]uint32{owner.BUID, owner.BUID, owner.BUID, owner.BUID} || credentials.GIDs != [4]uint32{owner.BGID, owner.BGID, owner.BGID, owner.BGID} {
			return errors.New("Linux native process credentials differ from configured host UID/GID B")
		}
	case "descendant":
		ownerA := credentials.UIDs == [4]uint32{owner.AUID, owner.AUID, owner.AUID, owner.AUID} && credentials.GIDs == [4]uint32{owner.AGID, owner.AGID, owner.AGID, owner.AGID}
		ownerB := credentials.UIDs == [4]uint32{owner.BUID, owner.BUID, owner.BUID, owner.BUID} && credentials.GIDs == [4]uint32{owner.BGID, owner.BGID, owner.BGID, owner.BGID}
		if !ownerA && !ownerB {
			return errors.New("Linux run descendant has unknown host UID/GID credentials")
		}
	default:
		return errors.New("Linux owner anchor refuses an unknown process role")
	}
	return nil
}

func (run *linuxOwnerAnchorRun) waitHelper(ctx context.Context) error {
	if run == nil || run.grant.Validate() != nil || run.helper.Validate() != nil || run.helperPIDFD == nil || run.helperExit != nil {
		return errors.New("Linux owner anchor helper wait is not bound to a live run")
	}
	if err := verifyLinuxOwnerAProcess(run.helper.PID, run.helper.Identity, run.owner.AUID, run.owner.AGID, run.grant.Anchor.PID, run.grant.Parent.Path); err != nil {
		return fmt.Errorf("verify exact Linux owner helper before wait: %w", err)
	}
	if err := linuxOwnerAnchorWaitPIDFD(ctx, run.helperPIDFD, run.helper); err != nil {
		return err
	}
	proof := authority.LinuxCgroupExitProof{
		Version: authority.LinuxCgroupIdentityVersion, Process: run.helper, Witness: run.grant.Anchor, Waited: true, Reaped: true,
	}
	if err := proof.Validate(); err != nil {
		return err
	}
	run.helperExit = &proof
	return nil
}

func (run *linuxOwnerAnchorRun) close() error {
	if run == nil {
		return nil
	}
	var result error
	if run.helperPIDFD != nil {
		result = run.helperPIDFD.Close()
		run.helperPIDFD = nil
	}
	for pid, child := range run.children {
		if child.pidfd != nil {
			if err := child.pidfd.Close(); result == nil {
				result = err
			}
		}
		delete(run.children, pid)
	}
	for pid, child := range run.physicalOnlyChildren {
		if child.pidfd != nil {
			if err := child.pidfd.Close(); result == nil {
				result = err
			}
		}
		if child.imageFD != nil {
			if err := child.imageFD.Close(); result == nil {
				result = err
			}
		}
		delete(run.physicalOnlyChildren, pid)
	}
	clear(run.reaped)
	if run.gateUserNamespaceFD != nil {
		if err := run.gateUserNamespaceFD.Close(); result == nil {
			result = err
		}
		run.gateUserNamespaceFD = nil
	}
	if run.gateImageFD != nil {
		if err := run.gateImageFD.Close(); result == nil {
			result = err
		}
		run.gateImageFD = nil
	}
	run.gateIdentity = nil
	run.gateUserNamespace = LinuxUserNamespaceIdentity{}
	run.gateReadyAuthenticated = false
	run.gateReleaseAuthorized = false
	run.stopRequested = false
	run.stopLeafAttempted = false
	run.stopFence = nil
	run.stopEvidence = nil
	run.noMigrationProven = false
	if run.leaf != nil {
		if err := run.leaf.Close(); result == nil {
			result = err
		}
		run.leaf = nil
	}
	return result
}

func (run *linuxOwnerAnchorRun) waitForAdoptedChild(ctx context.Context, anchor authority.LinuxCgroupProcessIdentity, target authority.LinuxCgroupProcessIdentity, role string) error {
	if ctx == nil || run == nil || run.leaf == nil {
		return errors.New("Linux owner anchor adoption wait is incomplete")
	}
	bounded, cancel := context.WithTimeout(ctx, linuxOwnerAnchorWaitTimeout)
	defer cancel()
	if run.leafRemovedObserved || run.leafKillAcknowledged && run.leafEmptyObserved {
		if tracked, exists := run.children[target.PID]; exists && tracked.identity.Equal(target) && tracked.role == role &&
			tracked.role == tracked.classification.Role &&
			tracked.pidfd != nil && tracked.classification.ValidateFor(run.grant, run.helper, target) == nil &&
			tracked.classification.currentRunMember() {
			ready, err := linuxOwnerAnchorPIDFDReady(tracked.pidfd)
			if err != nil {
				return fmt.Errorf("poll exact empty-leaf child pidfd before wait: %w", err)
			}
			if ready {
				if tracked.classification.Origin == linuxOwnerAnchorRunChildOriginGateUserNSCurrent {
					if err := run.verifyPinnedGateUserNamespace(); err != nil {
						return err
					}
				}
				if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(tracked.pidfd.Fd()), target); err != nil {
					return fmt.Errorf("recheck retained empty-leaf child pidfd: %w", err)
				}
				// The exact process and its in-leaf origin were retained before cgroup.kill, so empty
				// plus this PIDFD proves adoption/reap without depending on dead-task procfs entries.
				return nil
			}
		}
	}
	for {
		if err := bounded.Err(); err != nil {
			return fmt.Errorf("wait for exact Linux run child adoption: %w", err)
		}
		identity, err := ProcessIdentity(target.PID)
		if err != nil || identity != target.Identity {
			return fmt.Errorf("verify Linux run child identity during adoption: %w", errOr(err, ErrLinuxOwnerCreationIdentityChanged))
		}
		switch role {
		case "gate":
			if err := run.verifyRegisteredGateA(target, !run.leafRemovedObserved); err != nil {
				return fmt.Errorf("revalidate exact A gate before anchor wait/reap: %w", err)
			}
		case "native":
			if err := run.verifyAuthorizedGateExec(target, !run.leafRemovedObserved); err != nil {
				return fmt.Errorf("revalidate exact authorized B native before anchor wait/reap: %w", err)
			}
		default:
			if run.leafRemovedObserved {
				tracked, exists := run.children[target.PID]
				if !exists || !tracked.identity.Equal(target) || tracked.role != role || tracked.pidfd == nil {
					return errors.New("removed-leaf reap target lacks its earlier exact anchor registration")
				}
				if err := verifyLinuxOwnerRunChildCredentials(target.PID, role, run.owner); err != nil {
					return err
				}
				ready, err := linuxOwnerAnchorPIDFDReady(tracked.pidfd)
				if err != nil || !ready {
					return fmt.Errorf("live run child remains after exact run-leaf removal: %w", errOr(err, ErrLinuxOwnerPIDFDNotReady))
				}
			} else if err := verifyLinuxOwnerRunChildMembership(target.PID, role, run.grant, run.leaf); err != nil {
				return err
			}
		}
		credentials, err := readLinuxOwnerProcessCredentials(target.PID)
		if err != nil {
			return err
		}
		if credentials.Parent == anchor.PID {
			return nil
		}
		parent, known := run.children[credentials.Parent]
		if !known || parent.pidfd == nil {
			return errors.New("Linux owner anchor refuses run child with unknown live parent ancestry")
		}
		if err := verifyLinuxOwnerAnchorPIDFDIdentity(int(parent.pidfd.Fd()), parent.identity); err != nil {
			return fmt.Errorf("verify Linux run-child ancestor pidfd: %w", err)
		}
		if run.leafRemovedObserved {
			if err := verifyLinuxOwnerRunChildCredentials(parent.identity.PID, parent.role, run.owner); err != nil {
				return err
			}
		} else if err := verifyLinuxOwnerRunChildMembership(parent.identity.PID, parent.role, run.grant, run.leaf); err != nil {
			return err
		}
		timer := time.NewTimer(linuxOwnerAnchorWaitPoll)
		select {
		case <-bounded.Done():
			timer.Stop()
			return fmt.Errorf("wait for exact Linux run child adoption: %w", bounded.Err())
		case <-timer.C:
		}
	}
}

func (run *linuxOwnerAnchorRun) reapChild(ctx context.Context, anchor authority.LinuxCgroupProcessIdentity, target authority.LinuxCgroupProcessIdentity, role string) (LinuxOwnerAnchorReapEvidence, error) {
	if run == nil || run.grant.Validate() != nil || anchor.Validate() != nil || target.Validate() != nil ||
		!anchor.Equal(run.grant.Anchor) || run.helper.Validate() != nil || run.helperExit == nil ||
		!run.helperExit.ValidFor(run.helper, anchor) || run.leaf == nil ||
		!run.leaf.Identity().Equal(run.grant.Leaf) {
		return LinuxOwnerAnchorReapEvidence{}, errors.New("Linux owner anchor run is not bound to the exact grant, helper exit, and pinned leaf")
	}
	tracked, ok := run.children[target.PID]
	if !ok || !tracked.identity.Equal(target) || tracked.role != role || tracked.pidfd == nil {
		return LinuxOwnerAnchorReapEvidence{}, errors.New("Linux owner anchor refuses an unregistered run child")
	}
	if evidence, ok := run.reaped[target.PID]; ok {
		if err := evidence.ValidateFor(run.grant, run.helper, target, role); err != nil {
			return LinuxOwnerAnchorReapEvidence{}, err
		}
		return evidence, nil
	}
	if err := run.waitForAdoptedChild(ctx, anchor, target, tracked.role); err != nil {
		return LinuxOwnerAnchorReapEvidence{}, err
	}
	if err := linuxOwnerAnchorWaitPIDFD(ctx, tracked.pidfd, target); err != nil {
		return LinuxOwnerAnchorReapEvidence{}, err
	}
	processExit := authority.LinuxCgroupExitProof{
		Version: authority.LinuxCgroupIdentityVersion, Process: target, Witness: anchor, Waited: true, Reaped: true,
		HelperExit: cloneLinuxOwnerAnchorExitProof(run.helperExit),
	}
	evidence, err := makeLinuxOwnerAnchorReapEvidence(run.grant, run.helper, target, tracked.role, *run.helperExit, processExit)
	if err != nil {
		return LinuxOwnerAnchorReapEvidence{}, err
	}
	if run.reaped == nil {
		run.reaped = make(map[int]LinuxOwnerAnchorReapEvidence)
	}
	run.reaped[target.PID] = evidence
	return evidence, nil
}

func verifyLinuxOwnerRunChildMembership(pid int, role string, grant LinuxOwnerAnchorGrant, leaf *LinuxCgroupV2Leaf) error {
	if pid <= 0 || grant.Validate() != nil || leaf == nil || !leaf.Identity().Equal(grant.Leaf) {
		return errors.New("Linux owner anchor run-child membership identity is incomplete")
	}
	if err := leaf.verifyLive(); err != nil {
		return err
	}
	cgroupPath, err := readLinuxOwnerProcessCgroupPath(pid)
	if err != nil {
		return err
	}
	leafPath := path.Join(grant.Parent.Path, grant.Leaf.LeafName)
	switch role {
	case "gate", "native", "descendant":
		if !linuxOwnerCgroupPathWithin(cgroupPath, leafPath) {
			return errors.New("Linux owner anchor process is outside the exact reserved run leaf")
		}
	case "launcher":
		if cgroupPath != grant.Parent.Path {
			return errors.New("Linux owner anchor launcher is outside the exact manager subgroup")
		}
	default:
		return errors.New("Linux owner anchor refuses an unknown run process role")
	}
	return nil
}
