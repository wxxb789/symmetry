//go:build linux && amd64

package execution

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
)

const (
	linuxV2StopTimeout            = 30 * time.Second
	linuxV2ControlTimeout         = 30 * time.Second
	linuxV2WitnessStatusTimeout   = 2 * time.Second
	linuxV2AdmissionStatusTimeout = 2 * time.Second
)

type linuxV2NativeReleaser interface {
	Release(context.Context, linuxgate.NativeCommand, func(context.Context, authority.LinuxCloneCheckoutReceipt) error) error
}

type linuxV2ProcessOwner struct {
	mu sync.Mutex

	invocation     *LinuxV2Invocation
	runContext     context.Context
	parent         *platform.LinuxCgroupV2Parent
	leaf           *platform.LinuxCgroupV2Leaf
	anchor         *platform.LinuxOwnerAnchorClient
	anchorID       platform.LinuxOwnerAnchorIdentity
	grant          platform.LinuxOwnerAnchorGrant
	cloneGrant     *authority.LinuxCloneGrant
	helper         *platform.LinuxOwnerAnchorHelper
	prepared       *platform.LinuxOwnerHelperV2Prepared
	prepareFailure *platform.LinuxOwnerHelperV2PrepareError

	reservation               state.LinuxCgroupReservation
	reservationAttempted      bool
	launcherExit              *authority.LinuxCgroupExitProof
	gate                      *authority.LinuxCgroupGateIdentity
	noGateOutcome             *authority.LinuxCgroupGateProductionResult
	handoff                   *authority.SupervisorHandoff
	verifiedUserNamespace     platform.LinuxUserNamespaceIdentity
	rootUserNamespaceVerified bool
	releaseSucceeded          bool
	observedWitnessDrop       *LinuxV2WitnessDropStatus
	cloneCheckout             *authority.LinuxCloneCheckoutReceipt
	cloneRunOutcome           *LinuxCloneRunOutcome
	cloneOutcomeKnown         bool
	cloneProposed             bool
	cloneProposedCommit       string
	clonePromotion            *authority.LinuxClonePromotionReceipt
	clonePromotionDone        bool
	cloneRetained             bool
	cloneAbortDone            bool

	helperBound           bool
	helperStartAttempted  bool
	grantArmed            bool
	launcherExited        bool
	gateBound             bool
	handoffPreparedFlag   bool
	handoffBound          bool
	handoffCommitTried    bool
	journalCommitted      bool
	helperCommitAck       bool
	leaseAck              bool
	leaseSequence         uint64
	leaseRenewalInFlight  bool
	leaseRenewalUncertain bool
	leaseRenewalSequence  uint64
	leaseRenewalDone      chan struct{}
	stopRequested         bool
	releaseAttempted      bool

	stopMu                  sync.Mutex
	stopEvidence            *platform.LinuxOwnerHelperV2StopEvidence
	abortProof              *authority.LinuxCgroupReservationAbortProof
	helperFencedBeforeAbort bool
	normalRelease           *platform.LinuxCgroupV2Release
	preGateRelease          *platform.LinuxCgroupV2Release
	stopReceiptAcked        bool
	preGateReceiptAcked     bool
	clearDone               bool
	helperReleased          bool
	anchorRetired           bool
	ownerReleased           bool

	waitMu     sync.Mutex
	waitResult *platform.LinuxOwnerHelperV2Exit

	closeSeams linuxV2CloseSeams
}

type linuxV2Containment struct {
	owner *linuxV2ProcessOwner
}

func (containment *linuxV2Containment) Terminate(force bool) error {
	if !force {
		return errors.ErrUnsupported
	}
	if containment == nil || containment.owner == nil {
		return errors.New("Linux v2 process owner is unavailable")
	}
	return containment.owner.stopForTermination()
}

func (containment *linuxV2Containment) Close() error {
	if containment == nil || containment.owner == nil {
		return nil
	}
	return containment.owner.finalize()
}

func (containment *linuxV2Containment) LeaseRenewalAvailable() bool {
	if containment == nil || containment.owner == nil {
		return false
	}
	containment.owner.mu.Lock()
	defer containment.owner.mu.Unlock()
	return containment.owner.helperCommitAck && containment.owner.leaseAck &&
		!containment.owner.stopRequested && !containment.owner.ownerReleased
}

func (containment *linuxV2Containment) RenewLease(deadline time.Duration, sequence uint64) error {
	if containment == nil || containment.owner == nil {
		return errors.New("Linux v2 process owner is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), linuxV2ControlTimeout)
	defer cancel()
	return containment.owner.renewLease(ctx, deadline, sequence)
}

func launchLinuxV2Process(
	ctx context.Context,
	command *exec.Cmd,
	invocation Invocation,
	stdinRead, stdoutWrite, stderrWrite *os.File,
) (*startedProcess, error) {
	if ctx == nil || command == nil || !invocation.linuxV2Requested() || invocation.LinuxV2 == nil {
		return nil, errors.New("Linux v2 process launch grant is incomplete")
	}
	if err := validateLinuxV2Invocation(invocation.LinuxV2); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(command.Path) || !filepath.IsAbs(command.Dir) {
		return nil, errors.New("Linux v2 native executable and B workspace must be absolute paths")
	}
	native := linuxgate.NativeCommand{
		Path: command.Path, Args: command.Args, Env: command.Env, Dir: command.Dir,
		Stdin: stdinRead, Stdout: stdoutWrite, Stderr: stderrWrite,
	}
	if invocation.LinuxV2.CloneGrant != nil {
		grant := invocation.LinuxV2.CloneGrant.Clone()
		if err := validateLinuxCloneGrantForInvocation(grant, invocation.LinuxV2.RunKey, command.Dir); err != nil {
			return nil, err
		}
		native.Clone = &grant
	} else if invocation.LinuxV2.CloneReuse != nil {
		grant := invocation.LinuxV2.CloneReuse.Clone()
		if err := validateLinuxCloneReuseForInvocation(grant, invocation.LinuxV2.RunKey, command.Dir); err != nil {
			return nil, err
		}
		native.Reuse = &grant
	}
	if err := native.Validate(); err != nil {
		return nil, fmt.Errorf("validate native command and three Runner pipes before cgroup reservation: %w", err)
	}
	if err := validateLinuxV2ChildEnvironment(native.Env); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v2Invocation := *invocation.LinuxV2
	if invocation.LinuxV2.CloneGrant != nil {
		grant := invocation.LinuxV2.CloneGrant.Clone()
		v2Invocation.CloneGrant = &grant
	}
	if invocation.LinuxV2.CloneReuse != nil {
		grant := invocation.LinuxV2.CloneReuse.Clone()
		v2Invocation.CloneReuse = &grant
	}
	owner := &linuxV2ProcessOwner{
		invocation: &v2Invocation, runContext: ctx,
		parent: v2Invocation.Parent,
		anchor: v2Invocation.Anchor,
	}
	if v2Invocation.CloneGrant != nil {
		grant := v2Invocation.CloneGrant.Clone()
		owner.cloneGrant = &grant
	}
	started := owner.startedProcess()
	if err := owner.reserveAndCreate(ctx); err != nil {
		if !owner.reservationAttempted {
			return nil, err
		}
		return started, err
	}
	if err := owner.startHelper(ctx); err != nil {
		return started, err
	}
	if err := owner.prepareGate(ctx, command); err != nil {
		if owner.gate != nil {
			started.pid = owner.gate.Process.PID
			started.identity = owner.gate.Process.Identity
		}
		return started, err
	}
	started.pid = owner.gate.Process.PID
	started.identity = owner.gate.Process.Identity
	if err := owner.bindHandoff(); err != nil {
		return started, err
	}
	started.containmentHandoff = cloneSupervisorHandoff(owner.handoff)
	started.containmentHandoffStartedAt = owner.gate.ObservedAt
	if owner.cloneGrant != nil {
		started.deferLinuxV2FinalizeUntilOutputDrain = true
		started.stopLinuxV2BeforeOutputDrain = owner.stopForTermination
		started.recordLinuxV2CloneOutcome = owner.recordLinuxV2CloneOutcome
	}
	started.resume = func() error {
		return owner.release(ctx, native)
	}
	started.commitSupervisorHandoff = owner.commitHandoff
	return started, nil
}

func (owner *linuxV2ProcessOwner) recordLinuxV2CloneOutcome(outcome LinuxCloneRunOutcome) {
	owner.mu.Lock()
	copy := outcome
	owner.cloneRunOutcome = &copy
	owner.mu.Unlock()
}

func validateLinuxV2ChildEnvironment(environment []string) error {
	var home string
	var foundHome bool
	var xdgHomes [4]string
	var seenXDG uint8
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if key == "HOME" {
			if foundHome {
				return errors.New("Linux v2 native child environment contains duplicate HOME entries")
			}
			home, foundHome = value, true
		}
		index := -1
		switch key {
		case "XDG_CONFIG_HOME":
			index = 0
		case "XDG_DATA_HOME":
			index = 1
		case "XDG_STATE_HOME":
			index = 2
		case "XDG_CACHE_HOME":
			index = 3
		}
		if index < 0 {
			continue
		}
		bit := uint8(1 << index)
		if seenXDG&bit != 0 {
			return fmt.Errorf("Linux v2 native child environment contains duplicate %s entries", key)
		}
		seenXDG |= bit
		if value == "" {
			continue
		}
		if !filepath.IsAbs(value) {
			return fmt.Errorf("Linux v2 native child %s must be an absolute B path", key)
		}
		xdgHomes[index] = value
	}
	if !foundHome || !filepath.IsAbs(home) || filepath.Clean(home) == filepath.Clean(os.Getenv("HOME")) {
		return errors.New("Linux v2 native child requires an explicit absolute B HOME distinct from the inherited A HOME")
	}
	cleanHome := filepath.Clean(home)
	for _, xdgHome := range xdgHomes {
		if xdgHome == "" {
			continue
		}
		relative, err := filepath.Rel(cleanHome, filepath.Clean(xdgHome))
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return errors.New("Linux v2 native child XDG paths must remain within B HOME")
		}
	}
	return nil
}

func validateLinuxV2Invocation(invocation *LinuxV2Invocation) error {
	if invocation == nil || invocation.RunKey.RunID == "" || len(invocation.RunKey.RunID) > 256 || strings.IndexByte(invocation.RunKey.RunID, 0) >= 0 || invocation.RunKey.Generation <= 0 ||
		invocation.Fence.Generation != invocation.RunKey.Generation || invocation.Fence.RuntimeID == "" || len(invocation.Fence.RuntimeID) > 256 ||
		strings.IndexByte(invocation.Fence.RuntimeID, 0) >= 0 || invocation.Fence.RuntimeEpoch <= 0 || invocation.Fence.ClaimID == "" || len(invocation.Fence.ClaimID) > 256 ||
		strings.IndexByte(invocation.Fence.ClaimID, 0) >= 0 || invocation.Fence.LeaseToken == "" || len(invocation.Fence.LeaseToken) > 8192 || strings.IndexByte(invocation.Fence.LeaseToken, 0) >= 0 ||
		invocation.Parent == nil || invocation.Anchor == nil ||
		!filepath.IsAbs(invocation.RecoveryEndpoint) || filepath.Clean(invocation.RecoveryEndpoint) != invocation.RecoveryEndpoint ||
		strings.IndexByte(invocation.RecoveryEndpoint, 0) >= 0 || len(invocation.RecoveryEndpoint) >= 108 ||
		invocation.Callbacks.Reserve == nil || invocation.Callbacks.MarkCreateStarted == nil ||
		invocation.Callbacks.BindLeaf == nil || invocation.Callbacks.BindHelper == nil ||
		invocation.Callbacks.BindLauncher == nil || invocation.Callbacks.ArmLauncherGrant == nil ||
		invocation.Callbacks.RecordLauncherExit == nil || invocation.Callbacks.RecordHelperExit == nil ||
		invocation.Callbacks.BindGate == nil || invocation.Callbacks.PrepareHandoff == nil ||
		invocation.Callbacks.BindHandoffV2 == nil || invocation.Callbacks.CommitHandoff == nil ||
		invocation.Callbacks.RecordStopReceipt == nil || invocation.Callbacks.RecordPreGateStopReceipt == nil ||
		invocation.Callbacks.AbortReservation == nil || invocation.Callbacks.ClearHandoffV2 == nil ||
		invocation.Callbacks.ClearProcessDetailsV2 == nil || invocation.Callbacks.ClearReservationV2 == nil {
		return errors.New("Linux v2 invocation requires the exact RunKey/fence, pinned owner, recovery endpoint, and complete Store callbacks")
	}
	if (invocation.CloneGrant == nil) == (invocation.CloneReuse == nil) {
		return errors.New("Linux v2 native release requires exactly one clone or reuse grant")
	}
	if invocation.CloneGrant != nil {
		if err := validateLinuxCloneGrantForInvocation(*invocation.CloneGrant, invocation.RunKey, invocation.CloneGrant.Intent.Target); err != nil {
			return err
		}
	} else if err := validateLinuxCloneReuseForInvocation(*invocation.CloneReuse, invocation.RunKey, invocation.CloneReuse.SourceCheckout.Target); err != nil {
		return err
	}
	if invocation.Callbacks.CheckNativeAdmission == nil {
		return errors.New("Linux v2 native release requires an App admission check")
	}
	if invocation.CloneGrant != nil && (invocation.Callbacks.RecordLinuxCloneCheckoutReady == nil || invocation.Callbacks.LinuxCloneProposedCommit == nil ||
		invocation.Callbacks.RetainUnpromotedLinuxClone == nil || invocation.Callbacks.PromoteLinuxClone == nil ||
		invocation.Callbacks.RecordLinuxClonePromotion == nil ||
		invocation.Callbacks.FinalizeNoCheckoutLinuxCloneAfterRetirement == nil) {
		return errors.New("Linux clone grant requires checkout, outcome, retention, promotion, receipt, and post-retirement abort callbacks")
	}
	return nil
}

func validateLinuxCloneGrantForInvocation(grant authority.LinuxCloneGrant, key state.RunKey, workspace string) error {
	if err := grant.Validate(); err != nil || grant.Intent.RunID != key.RunID || grant.Intent.Generation != key.Generation ||
		workspace != grant.Intent.Target {
		return errors.Join(errors.New("Linux clone grant differs from the exact RunKey or B workspace"), err)
	}
	return nil
}

func validateLinuxCloneReuseForInvocation(grant authority.LinuxCloneReuseGrant, key state.RunKey, workspace string) error {
	if err := grant.Validate(); err != nil || grant.RunID != key.RunID || grant.Generation != key.Generation ||
		workspace != grant.SourceCheckout.Target {
		return errors.Join(errors.New("Linux clone reuse grant differs from the exact RunKey or B workspace"), err)
	}
	return nil
}

func (owner *linuxV2ProcessOwner) startedProcess() *startedProcess {
	return &startedProcess{
		containment:              &linuxV2Containment{owner: owner},
		wait:                     owner.wait,
		kill:                     owner.stopForTermination,
		close:                    owner.closeAfterClear,
		duplicateLinuxV2Peer:     owner.duplicatePeer,
		linuxV2WitnessDropStatus: owner.witnessDropStatus,
		linuxV2LiveOwnerStatus:   owner.liveOwnerStatus,
		closeLinuxV2Containment:  owner.finalize,
		renewLinuxV2Lease:        owner.renewLease,
	}
}

func (owner *linuxV2ProcessOwner) reserveAndCreate(ctx context.Context) error {
	parentIdentity := owner.parent.Identity()
	if parentIdentity.Validate() != nil || owner.parent.OwnerUID() == 0 || uint32(os.Geteuid()) != owner.parent.OwnerUID() {
		return errors.New("Linux v2 delegated parent is not the exact unprivileged A-owned handle")
	}
	anchor, err := owner.anchor.Discover(ctx)
	if err != nil {
		return fmt.Errorf("discover exact Linux owner anchor: %w", err)
	}
	if anchor.Parent != parentIdentity || anchor.OwnerUID != owner.parent.OwnerUID() ||
		anchor.Process.PID == os.Getpid() || anchor.Process.Validate() != nil || anchor.ManagerPath != parentIdentity.Path {
		return errors.New("Linux owner anchor and continuously pinned delegated parent identities differ")
	}
	mirrorIdentity, err := platform.ProcessIdentity(os.Getpid())
	if err != nil {
		return fmt.Errorf("capture daemon mirror identity: %w", err)
	}
	mirror := authority.LinuxCgroupProcessIdentity{PID: os.Getpid(), Identity: mirrorIdentity}
	if mirror.Validate() != nil || mirror.Equal(anchor.Process) {
		return errors.New("Linux v2 daemon mirror identity is invalid or aliases the owner anchor")
	}
	launchToken, err := randomLinuxV2Token(authority.TokenBytes)
	if err != nil {
		return err
	}
	secret, err := randomLinuxV2Token(authority.SecretBytes)
	if err != nil {
		return err
	}
	pipeToken, err := randomLinuxV2Token(authority.TokenBytes)
	if err != nil {
		return err
	}
	jobID, err := randomLinuxV2Token(authority.TokenBytes)
	if err != nil {
		return err
	}
	leafName, err := randomLinuxV2Token(authority.TokenBytes)
	if err != nil {
		return err
	}
	owner.anchorID = anchor
	owner.reservation = state.LinuxCgroupReservation{
		Version:     state.LinuxCgroupReservationVersion,
		LaunchToken: launchToken, Secret: secret, PipeToken: pipeToken, JobID: jobID,
		OwnerUID: anchor.OwnerUID, LauncherUID: 0, RecoveryEndpoint: owner.invocation.RecoveryEndpoint,
		Parent: parentIdentity, LeafName: leafName, Anchor: anchor.Process,
		Mirror: &mirror,
	}
	owner.reservationAttempted = true
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.Reserve(owner.reservation.Clone())
	}); err != nil {
		return fmt.Errorf("durably reserve exact Linux cgroup leaf: %w", err)
	}
	createIntent := owner.reservation.Clone()
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.MarkCreateStarted(createIntent.Clone())
	}); err != nil {
		return fmt.Errorf("durably record Linux cgroup creation intent before mkdir: %w", err)
	}
	owner.reservation.CreateStarted = true
	leaf, err := owner.parent.CreateLeaf(leafName)
	if err != nil {
		return fmt.Errorf("create reserved Linux cgroup leaf through pinned parent: %w", err)
	}
	owner.leaf = leaf
	leafIdentity := leaf.Identity()
	if err := leaf.VerifyKillControl(); err != nil {
		return fmt.Errorf("verify A-owned run leaf cgroup.kill: %w", err)
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.BindLeaf(owner.reservation.Clone(), leafIdentity)
	}); err != nil {
		return fmt.Errorf("durably bind measured Linux cgroup leaf: %w", err)
	}
	owner.reservation.LeafIdentity = &leafIdentity
	owner.grant = platform.LinuxOwnerAnchorGrant{
		ReservationVersion: state.LinuxCgroupReservationVersion,
		RunKey:             platform.LinuxOwnerAnchorRunKey{RunID: owner.invocation.RunKey.RunID, Generation: owner.invocation.RunKey.Generation},
		Fence:              owner.invocation.Fence, LaunchToken: owner.reservation.LaunchToken,
		Secret: owner.reservation.Secret, PipeToken: owner.reservation.PipeToken, JobID: owner.reservation.JobID,
		OwnerUID: owner.reservation.OwnerUID, LauncherUID: owner.reservation.LauncherUID,
		RecoveryEndpoint: owner.reservation.RecoveryEndpoint, CreateStarted: true,
		Anchor: owner.reservation.Anchor, Parent: owner.reservation.Parent, Leaf: leafIdentity,
	}
	if err := owner.grant.Validate(); err != nil {
		return fmt.Errorf("validate exact Linux owner launch grant: %w", err)
	}
	return nil
}

func (owner *linuxV2ProcessOwner) startHelper(ctx context.Context) error {
	leafPin, err := owner.leaf.DuplicateFD()
	if err != nil {
		return fmt.Errorf("duplicate daemon mirror leaf pin for owner anchor: %w", err)
	}
	defer leafPin.Close()
	owner.mu.Lock()
	owner.helperStartAttempted = true
	owner.mu.Unlock()
	helper, err := owner.anchor.StartHelper(ctx, owner.grant, int(leafPin.Fd()))
	if err != nil {
		// The exact RunKey map is the only permitted replay path after an
		// uncertain StartHelper response. Lookup can attach to, but never create,
		// the one existing helper.
		lookedUp, lookupErr := owner.anchor.LookupHelper(ctx, owner.grant)
		if lookupErr != nil {
			return errors.Join(fmt.Errorf("start Linux v2 owner helper: %w", err), fmt.Errorf("lookup exact RunKey helper after unknown response: %w", lookupErr))
		}
		helper = lookedUp
	}
	owner.helper = helper
	if helper == nil || helper.Control == nil || helper.PIDFD == nil || helper.LeafFD == nil ||
		helper.PID <= 1 || helper.Identity == "" {
		return errors.New("Linux owner anchor returned an incomplete helper/leaf handle; retain the run reservation")
	}
	helperIdentity := authority.LinuxCgroupProcessIdentity{PID: helper.PID, Identity: helper.Identity}
	if helperIdentity.Validate() != nil || helperIdentity.Equal(owner.reservation.Anchor) ||
		owner.reservation.Mirror != nil && helperIdentity.Equal(*owner.reservation.Mirror) {
		return errors.New("Linux owner helper identity aliases a distinct A owner")
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.BindHelper(owner.reservation.Clone(), helperIdentity)
	}); err != nil {
		return fmt.Errorf("durably bind exact Linux v2 helper identity: %w", err)
	}
	owner.reservation.Helper = &helperIdentity
	if err := retryMutation(func() error { return helper.Control.AcknowledgeHelper(ctx) }); err != nil {
		return fmt.Errorf("acknowledge Store-bound Linux v2 helper grant: %w", err)
	}
	owner.helperBound = true
	return nil
}

func (owner *linuxV2ProcessOwner) prepareGate(ctx context.Context, command *exec.Cmd) (resultErr error) {
	defer func() {
		if resultErr != nil {
			owner.captureWitnessDropStatus()
		}
	}()
	if owner.helper == nil || owner.helper.Control == nil || !owner.helperBound || command == nil || command.Path == "" {
		return errors.New("Linux v2 helper must be durably bound before gate preparation")
	}
	prepared, prepareErr := owner.helper.Control.Prepare(ctx, func(_ context.Context, launcher authority.LinuxCgroupProcessIdentity) error {
		return owner.bindAndArmLauncher(launcher)
	})
	if prepared != nil {
		owner.prepared = prepared
		owner.gate = cloneLinuxV2Gate(&prepared.Gate)
		proof := prepared.LauncherExit
		if err := owner.recordLauncherExit(proof); err != nil {
			return errors.Join(prepareErr, fmt.Errorf("durably record exact transient launcher wait: %w", err))
		}
		if err := owner.bindGate(); err != nil {
			return errors.Join(prepareErr, fmt.Errorf("durably bind exact parked A gate: %w", err))
		}
		if prepareErr != nil {
			return prepareErr
		}
		if owner.gate == nil || !prepared.Gate.Equal(*owner.gate) ||
			prepared.UserNamespace.Device == 0 || prepared.UserNamespace.Inode == 0 {
			return errors.New("Linux v2 prepared gate lacks its exact root-cross-checked pre-release user namespace")
		}
		// Helper Prepare returns a ready gate only after its A-side nsfs capture
		// matched the authenticated root launcher's nsfs identity. Preserve that
		// exact pre-release value; a mismatch leaves the gate parked and never
		// reaches RELEASE or the native peer adapter.
		owner.mu.Lock()
		owner.verifiedUserNamespace = prepared.UserNamespace
		owner.rootUserNamespaceVerified = true
		owner.mu.Unlock()
		return nil
	}
	var failure *platform.LinuxOwnerHelperV2PrepareError
	if errors.As(prepareErr, &failure) {
		owner.prepareFailure = failure
		if owner.grantArmed && owner.reservation.Launcher != nil && failure.Launcher != nil &&
			owner.reservation.Launcher.Equal(*failure.Launcher) && failure.LauncherExit != nil &&
			failure.LauncherExit.ValidForOwnedDescendant(*failure.Launcher, authority.LinuxCgroupProcessIdentity{PID: owner.helper.PID, Identity: owner.helper.Identity}, owner.anchorID.Process, nil) {
			if !owner.launcherExited {
				if err := owner.recordLauncherExit(*failure.LauncherExit); err != nil {
					return errors.Join(prepareErr, fmt.Errorf("durably record failed root launcher wait: %w", err))
				}
			}
		}
		if owner.grantArmed && failure.GateOutcome != nil && owner.reservation.Launcher != nil &&
			failure.Launcher != nil && owner.reservation.Launcher.Equal(*failure.Launcher) && failure.LauncherExit != nil {
			outcome := *failure.GateOutcome
			if outcome.ValidateFor(owner.reservation.LaunchToken, *failure.Launcher) == nil {
				owner.noGateOutcome = &outcome
			}
		}
		if owner.gate != nil && owner.launcherExited {
			if err := owner.bindGate(); err != nil {
				return errors.Join(prepareErr, fmt.Errorf("durably bind observed but unresolved A gate: %w", err))
			}
			if err := owner.bindHandoff(); err != nil {
				return errors.Join(prepareErr, fmt.Errorf("durably bind cleanup handoff for observed A gate: %w", err))
			}
		}
	}
	if prepareErr != nil && owner.gate == nil && owner.grantArmed && owner.helper != nil && owner.helper.Control != nil {
		if err := owner.recoverGateAfterPrepareError(ctx, failure); err != nil {
			prepareErr = errors.Join(prepareErr, fmt.Errorf("read back exact Linux v2 gate after Prepare error: %w", err))
		}
	}
	if prepareErr != nil && owner.gate != nil && owner.launcherExited {
		if err := owner.bindGate(); err != nil {
			return errors.Join(prepareErr, fmt.Errorf("durably bind observed Linux v2 gate after Prepare error: %w", err))
		}
		if err := owner.bindHandoff(); err != nil {
			return errors.Join(prepareErr, fmt.Errorf("durably bind cleanup handoff for observed A gate: %w", err))
		}
	}
	return prepareErr
}

func (owner *linuxV2ProcessOwner) recoverGateAfterPrepareError(ctx context.Context, failure *platform.LinuxOwnerHelperV2PrepareError) error {
	status, err := owner.helper.Control.Status(ctx)
	if err != nil {
		return err
	}
	defer status.Close()
	if status.Gate == nil || status.Gate.Validate() != nil || status.Launcher == nil || status.LauncherExit == nil || owner.launcherExit == nil ||
		owner.reservation.Launcher == nil || !status.Launcher.Equal(*owner.reservation.Launcher) ||
		!status.LauncherExit.Equal(*owner.launcherExit) {
		return errors.New("helper status does not carry the exact durably bound launcher and gate")
	}
	var pidfd *os.File
	if status.PIDFD != nil {
		pidfd = status.PIDFD
		status.PIDFD = nil
	} else if failure != nil && failure.PIDFD != nil && failure.Gate != nil && failure.Gate.Equal(*status.Gate) {
		pidfd = failure.PIDFD
		failure.PIDFD = nil
	} else {
		return errors.New("helper status has no independently transferred exact gate pidfd")
	}
	owner.gate = cloneLinuxV2Gate(status.Gate)
	var userNamespace platform.LinuxUserNamespaceIdentity
	if status.UserNamespace != nil {
		userNamespace = *status.UserNamespace
	}
	owner.prepared = &platform.LinuxOwnerHelperV2Prepared{
		Gate: *status.Gate, Launcher: *status.Launcher, LauncherExit: *status.LauncherExit,
		UserNamespace: userNamespace, PIDFD: pidfd,
	}
	return nil
}

// noGateOutcome is the root-launcher's authenticated clone3-never-produced
// result, retained separately until a helper stop and pinned-leaf receipt bind
// it to physical stop evidence.
func (owner *linuxV2ProcessOwner) bindAndArmLauncher(launcher authority.LinuxCgroupProcessIdentity) error {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !owner.helperBound || owner.reservation.Helper == nil || owner.reservation.Launcher != nil ||
		owner.reservation.LauncherGrantPossible || launcher.Validate() != nil {
		return errors.New("Linux root launcher is not the exact first producer for this bound helper")
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.BindLauncher(owner.reservation.Clone(), launcher)
	}); err != nil {
		return fmt.Errorf("durably bind transient root launcher before its grant: %w", err)
	}
	copy := launcher
	owner.reservation.Launcher = &copy
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.ArmLauncherGrant(owner.reservation.Clone())
	}); err != nil {
		return fmt.Errorf("durably arm root launcher grant before release: %w", err)
	}
	owner.reservation.LauncherGrantPossible = true
	owner.grantArmed = true
	return nil
}

func (owner *linuxV2ProcessOwner) recordLauncherExit(proof authority.LinuxCgroupExitProof) error {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.launcherExited {
		if owner.launcherExit != nil && owner.launcherExit.Equal(proof) {
			return nil
		}
		return errors.New("Linux v2 launcher exit proof conflicts with the already recorded producer")
	}
	if owner.reservation.Launcher == nil || owner.reservation.Helper == nil ||
		!proof.ValidForOwnedDescendant(*owner.reservation.Launcher, *owner.reservation.Helper, owner.reservation.Anchor, owner.reservation.HelperExit) {
		return errors.New("Linux v2 launcher exit proof does not identify the exact durable launcher and helper")
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.RecordLauncherExit(owner.reservation.Clone(), proof)
	}); err != nil {
		return err
	}
	copy := proof
	owner.reservation.LauncherExit = &copy
	owner.launcherExit = &copy
	owner.launcherExited = true
	return nil
}

func (owner *linuxV2ProcessOwner) bindGate() error {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.gate == nil || owner.gate.Validate() != nil || owner.reservation.LauncherExit == nil ||
		owner.reservation.LeafIdentity == nil || !owner.gate.Cgroup.Equal(*owner.reservation.LeafIdentity) {
		return errors.New("Linux v2 gate lacks exact launcher-exit and pinned-leaf evidence")
	}
	if owner.gateBound {
		if owner.reservation.Gate != nil && owner.reservation.Gate.Equal(*owner.gate) {
			return nil
		}
		return errors.New("Linux v2 gate binding conflicts with its durable reservation")
	}
	if err := retryMutation(func() error {
		return owner.invocation.Callbacks.BindGate(owner.reservation.Clone(), *owner.gate)
	}); err != nil {
		return err
	}
	copy := *owner.gate
	owner.reservation.Gate = &copy
	owner.gateBound = true
	return nil
}

func (owner *linuxV2ProcessOwner) bindHandoff() error {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !owner.gateBound || owner.gate == nil || owner.reservation.Helper == nil || owner.reservation.Mirror == nil ||
		owner.reservation.Launcher == nil || owner.reservation.LauncherExit == nil {
		return errors.New("Linux v2 handoff requires a durably bound gate and every exact producer")
	}
	prepared := authority.SupervisorHandoff{
		Version:     authority.SupervisorHandoffVersionV2,
		LaunchToken: owner.reservation.LaunchToken, Secret: owner.reservation.Secret,
		OwnerKind:    authority.OwnerKindLinuxHelper,
		OwnerContext: owner.reservation.RecoveryEndpoint,
		TargetPID:    owner.gate.Process.PID, TargetIdentity: owner.gate.Process.Identity,
		OwnerUID: owner.reservation.OwnerUID, LauncherUID: owner.reservation.LauncherUID,
		PipeToken: owner.reservation.PipeToken, JobID: owner.reservation.JobID,
		TargetBirthKind: authority.LinuxCgroupTargetBirthTrustedAGate,
		CgroupIdentity:  cloneLinuxV2Cgroup(&owner.reservation.LeafIdentity),
		AnchorPID:       owner.reservation.Anchor.PID, AnchorIdentity: owner.reservation.Anchor.Identity,
		LauncherPID: owner.reservation.Launcher.PID, LauncherIdentity: owner.reservation.Launcher.Identity,
		LauncherExit: cloneLinuxV2Exit(owner.reservation.LauncherExit),
	}
	if err := prepared.Validate(); err != nil {
		return fmt.Errorf("validate exact v2 supervisor handoff: %w", err)
	}
	if !owner.handoffPreparedFlag {
		if err := retryMutation(func() error {
			return owner.invocation.Callbacks.PrepareHandoff(prepared.Clone())
		}); err != nil {
			return fmt.Errorf("durably prepare exact Linux v2 handoff: %w", err)
		}
		owner.handoffPreparedFlag = true
	}
	helperIdentity := *owner.reservation.Helper
	mirrorIdentity := *owner.reservation.Mirror
	if !owner.handoffBound {
		if err := retryMutation(func() error {
			return owner.invocation.Callbacks.BindHandoffV2(prepared.Clone(), helperIdentity, mirrorIdentity)
		}); err != nil {
			return fmt.Errorf("durably bind exact helper and daemon mirror to Linux v2 handoff: %w", err)
		}
		bound := prepared.Clone()
		bound.SupervisorPID = helperIdentity.PID
		bound.SupervisorIdentity = helperIdentity.Identity
		mirror := mirrorIdentity
		bound.Mirror = &mirror
		owner.handoff = &bound
		owner.handoffBound = true
	}
	return nil
}

func (owner *linuxV2ProcessOwner) commitHandoff(expected authority.SupervisorHandoff, startedAt time.Time) error {
	owner.mu.Lock()
	if !owner.handoffBound || owner.handoff == nil || !owner.handoff.Equal(expected) || owner.gate == nil || !startedAt.Equal(owner.gate.ObservedAt) {
		owner.mu.Unlock()
		return errors.New("Linux v2 durable handoff commit differs from the parked gate")
	}
	owner.handoffCommitTried = true
	journalCommitted := owner.journalCommitted
	prepared := owner.prepared
	owner.mu.Unlock()
	if !journalCommitted {
		if err := retryMutation(func() error {
			return owner.invocation.Callbacks.CommitHandoff(expected.Clone(), startedAt)
		}); err != nil {
			return fmt.Errorf("durably commit Linux v2 handoff and process authority: %w", err)
		}
		owner.mu.Lock()
		owner.journalCommitted = true
		owner.mu.Unlock()
	}
	if prepared == nil || owner.helper == nil || owner.helper.Control == nil {
		return errors.New("Linux v2 helper commit acknowledgement handle is unavailable")
	}
	controlContext, cancel := context.WithTimeout(context.Background(), linuxV2ControlTimeout)
	defer cancel()
	if err := owner.helper.Control.Commit(controlContext, *prepared); err != nil {
		return fmt.Errorf("acknowledge durable Linux v2 gate commit to its helper: %w", err)
	}
	owner.mu.Lock()
	owner.helperCommitAck = true
	owner.mu.Unlock()
	return nil
}

// At most two attempts of one idempotent mutation: an ACK-loss first attempt
// already took durable effect and is never replayed; other failures retry once.
func retryMutation(callback func() error) error {
	first := callback()
	if first == nil || errors.Is(first, ErrLinuxV2MutationAckLost) {
		return first
	}
	second := callback()
	if second == nil {
		return nil
	}
	return errors.Join(first, second)
}

func randomLinuxV2Token(size int) (string, error) {
	bytes := make([]byte, size)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate Linux v2 run authority: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}
