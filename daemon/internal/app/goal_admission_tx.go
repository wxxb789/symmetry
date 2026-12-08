package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/omo"
	"github.com/wxxb789/symmetry/daemon/internal/harness/omp"
	"github.com/wxxb789/symmetry/daemon/internal/harness/pi"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

type goalAdmissionCompensation struct {
	armed    bool
	released bool
	run      func(context.Context, error) error
}

type goalAdmissionTx struct {
	daemon             *daemon
	key                state.RunKey
	claim              protocol.ClaimResponse
	admission          protocol.Admission
	workspacePersisted func(workspace.Prepared)

	bindingID          string
	configuredKind     harness.Kind
	profile            config.AgentProfile
	providerAccess     *protocol.ProviderAccess
	linuxV2Required    bool
	linuxV2Owner       linuxV2NativeOwner
	linuxV2Environment []string
	goalAPI            goalControlAPI
	adapter            harness.Adapter
	environment        []string
	deadline           time.Time

	prepared      workspace.Prepared
	fingerprint   string
	localHandleID string
	sessionKey    state.GoalSessionKey
	resume        *harness.ResumeHandle
	attachQueued  bool
	attachReady   bool
	sink          harness.EventSink

	initialLeaseDeadlineAt time.Time
	initialLeaseDeadline   time.Duration
	nativeInvocation       execution.Invocation

	session          harness.Session
	staged           harness.StagedSession
	handle           harness.NativeSessionHandle
	operationContext context.Context
	operationCancel  context.CancelFunc
	attached         bool

	runJournal state.RunJournal
	receipt    *control.GoalSessionReceipt
	active     *runningRun
	turnErr    error

	linuxV2Fence              protocol.Fence
	linuxClone                *linuxCloneRun
	linuxCloneReuse           *authority.LinuxCloneReuseGrant
	releaseLinuxV2LaunchPhase func()
	providerBridge            *harness.ProviderBridgeLaunch

	bridgeCompensation        goalAdmissionCompensation
	cloneCompensation         goalAdmissionCompensation
	reuseCompensation         goalAdmissionCompensation
	nativeOutcomeCompensation goalAdmissionCompensation
	launchPhaseCompensation   goalAdmissionCompensation
}

func newGoalAdmissionTx(daemon *daemon, key state.RunKey, claim protocol.ClaimResponse, admission protocol.Admission, workspacePersisted func(workspace.Prepared)) *goalAdmissionTx {
	tx := &goalAdmissionTx{
		daemon:             daemon,
		key:                key,
		claim:              claim,
		admission:          admission,
		workspacePersisted: workspacePersisted,
	}
	tx.bridgeCompensation.run = tx.closeUnownedProviderBridge
	tx.cloneCompensation.run = tx.abortPreCheckoutLinuxClone
	tx.reuseCompensation.run = tx.abortPreNativeLinuxCloneReuse
	tx.nativeOutcomeCompensation.run = tx.typeNativeStartOutcome
	tx.launchPhaseCompensation.run = tx.releaseNativeLaunchPhase
	return tx
}

func (tx *goalAdmissionTx) abort(ctx context.Context, returnErr error) (aborted error) {
	aborted = returnErr
	// Deferred in reverse registration order so entries run bridge, clone, reuse, outcome,
	// launch-phase: one entry's panic cannot skip the remaining compensations.
	defer deferredCompensation(&tx.launchPhaseCompensation, ctx, &aborted)()
	defer deferredCompensation(&tx.nativeOutcomeCompensation, ctx, &aborted)()
	defer deferredCompensation(&tx.reuseCompensation, ctx, &aborted)()
	defer deferredCompensation(&tx.cloneCompensation, ctx, &aborted)()
	defer deferredCompensation(&tx.bridgeCompensation, ctx, &aborted)()
	return aborted
}

func deferredCompensation(entry *goalAdmissionCompensation, ctx context.Context, aborted *error) func() {
	return func() {
		if !entry.armed || entry.released {
			return
		}
		*aborted = entry.run(ctx, *aborted)
	}
}

func (tx *goalAdmissionTx) run(ctx context.Context) error {
	if settled, err := tx.validateGoalAdmissionInputs(ctx); err != nil || settled {
		return err
	}
	if settled, err := tx.prepareGoalSessionForLaunch(ctx); err != nil || settled {
		return err
	}
	if settled, err := tx.startGoalNativeSession(ctx); err != nil || settled {
		return err
	}
	if settled, err := tx.attachGoalNativeSession(ctx); err != nil || settled {
		return err
	}
	defer tx.operationCancel()
	if settled, err := tx.openGoalNativeSession(ctx); err != nil || settled {
		return err
	}
	// Holds start ownership through the returned StartTurn result: cancellation or lease expiry
	// may cancel operationContext meanwhile, but cannot close or settle before this caller sees it.
	defer tx.daemon.finishNativeStartPublication(tx.key)
	return tx.openGoalTurnAndSettleTerminalOwnership(ctx)
}

func (tx *goalAdmissionTx) closeUnownedProviderBridge(ctx context.Context, returnErr error) error {
	closeContext, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), piProviderBridgeCloseTimeout)
	closeErr := tx.providerBridge.Lifecycle.Close(closeContext)
	closeCancel()
	if closeErr != nil {
		returnErr = errors.Join(returnErr, fmt.Errorf("close unowned pi provider bridge: %w", closeErr))
	}
	return returnErr
}

func (tx *goalAdmissionTx) abortPreCheckoutLinuxClone(ctx context.Context, returnErr error) error {
	abortParent := context.Background()
	if ctx != nil {
		abortParent = context.WithoutCancel(ctx)
	}
	cleanupContext, cancel := tx.daemon.cleanupContext(abortParent)
	abortErr := tx.daemon.abortLinuxV2CloneBeforeCheckout(cleanupContext, tx.key, tx.linuxV2Fence, tx.linuxClone.grant.Intent)
	cancel()
	if abortErr != nil {
		returnErr = errors.Join(returnErr, fmt.Errorf("abort pre-checkout Linux clone after native-start refusal: %w", abortErr))
	}
	return returnErr
}

func (tx *goalAdmissionTx) abortPreNativeLinuxCloneReuse(ctx context.Context, returnErr error) error {
	abortParent := context.Background()
	if ctx != nil {
		abortParent = context.WithoutCancel(ctx)
	}
	cleanupContext, cancel := tx.daemon.cleanupContext(abortParent)
	abortErr := tx.daemon.abortLinuxCloneReuseBeforeNativeStart(cleanupContext, tx.key, tx.linuxV2Fence, *tx.linuxCloneReuse)
	cancel()
	if abortErr != nil {
		returnErr = errors.Join(returnErr, fmt.Errorf("retire pre-native Linux clone reuse after launch refusal: %w", abortErr))
	}
	return returnErr
}

func (tx *goalAdmissionTx) typeNativeStartOutcome(_ context.Context, returnErr error) error {
	if returnErr == nil {
		return nil
	}
	if _, typed := taskResultFailureReason(returnErr); !typed {
		return taskResultFailure(protocol.TaskResultReasonUnknownOutcome, returnErr)
	}
	return returnErr
}

func (tx *goalAdmissionTx) releaseNativeLaunchPhase(_ context.Context, returnErr error) error {
	if tx.releaseLinuxV2LaunchPhase != nil {
		tx.releaseLinuxV2LaunchPhase()
	}
	return returnErr
}

func (tx *goalAdmissionTx) validateGoalAdmissionInputs(ctx context.Context) (bool, error) {
	if handled, err := tx.validateAdmissionEnvelope(ctx); err != nil || handled {
		return handled, err
	}
	if err := tx.validateConfiguredHarness(); err != nil {
		return false, err
	}
	if err := tx.validateAdapterInvocationArgs(); err != nil {
		return false, err
	}
	if err := tx.acquireNativeLaunchPhase(ctx); err != nil {
		return false, err
	}
	if err := tx.resolveGoalAdapter(ctx); err != nil {
		return false, err
	}
	if err := tx.buildNativeEnvironment(); err != nil {
		return false, err
	}
	if err := tx.prepareProviderBridge(ctx); err != nil {
		return false, err
	}
	return false, nil
}

func (tx *goalAdmissionTx) validateAdmissionEnvelope(ctx context.Context) (bool, error) {
	if err := tx.daemon.validateClaimLeaseForStart(tx.claim, tx.claim.RequestStartedAt, "native process"); err != nil {
		return false, err
	}
	if err := tx.admission.Validate(); err != nil {
		return false, fmt.Errorf("validate Goal admission: %w", err)
	}
	if tx.admission.ModelProfile != tx.daemon.config.Runtime.AgentProfile {
		return false, fmt.Errorf("Goal admission model_profile %q does not match configured runtime agent_profile %q", tx.admission.ModelProfile, tx.daemon.config.Runtime.AgentProfile)
	}
	if strings.TrimSpace(tx.daemon.config.Runtime.RepositoryResourceID) == "" {
		return false, errors.New("Goal admission requires a configured runtime repository_resource_id")
	}
	if tx.admission.Subject.ResourceID != tx.daemon.config.Runtime.RepositoryResourceID {
		return false, errors.New("Goal admission subject resource_id does not match the configured runtime repository_resource_id")
	}
	bindingID, err := goalSessionBindingID(tx.admission, tx.claim)
	if err != nil {
		return false, taskResultFailure(protocol.TaskResultReasonResumeRejected, err)
	}
	tx.bindingID = bindingID
	if tx.admission.Purpose == protocol.AdmissionPurposeValidate {
		deterministic, err := tx.daemon.tryDeterministicArtifactValidation(ctx, tx.key, tx.claim, tx.admission)
		if err != nil {
			// Control derives validation_failed from persisted failed validator
			// evidence; a local read/integrity failure has no such receipt.
			return false, err
		}
		if deterministic.Handled {
			tx.daemon.finishStarting(tx.key, true)
			tx.daemon.scheduleTerminalSlotRelease(tx.key, deterministic.Journal.TerminalPendingAt)
			tx.daemon.signalOutbox()
			return true, nil
		}
	}
	return false, nil
}

func (tx *goalAdmissionTx) validateConfiguredHarness() error {
	if err := admissionLaunchFailure(tx.admission, tx.daemon.harnessCapabilities, tx.claim.ProviderAccess); err != nil {
		return err
	}
	configuredKind, err := configuredHarnessKind(tx.daemon.config.Runtime.HarnessKind)
	if err != nil {
		return err
	}
	if configuredKind != tx.daemon.harnessCapabilities.Kind {
		return fmt.Errorf("configured Goal runtime harness %q does not match capability kind %q", configuredKind, tx.daemon.harnessCapabilities.Kind)
	}
	if !configuredKind.NativeGoal() {
		return fmt.Errorf("Goal admission harness %q is not a native staged adapter", configuredKind)
	}
	tx.configuredKind = configuredKind
	profile := tx.daemon.config.AgentProfiles[tx.daemon.config.Runtime.AgentProfile]
	tx.profile = profile
	providerAccess, err := goalProviderAccess(profile, tx.claim.ProviderAccess)
	if err != nil {
		return err
	}
	tx.providerAccess = providerAccess
	tx.linuxV2Required = requiresLinuxV2NativeOwner(configuredKind)
	return nil
}

func (tx *goalAdmissionTx) validateAdapterInvocationArgs() error {
	if tx.configuredKind == harness.KindPi {
		if err := pi.ValidateRPCProfileArgs(tx.profile.Args); err != nil {
			return fmt.Errorf("validate pi RPC invocation before native launch: %w", err)
		}
		if tx.providerAccess != nil {
			if err := pi.ValidateProviderBridgeProfileArgs(tx.profile.Args); err != nil {
				return fmt.Errorf("validate pi provider bridge invocation before native launch: %w", err)
			}
		}
	}
	if tx.configuredKind == harness.KindOMP {
		if err := omp.ValidateRPCProfileArgs(tx.profile.Args); err != nil {
			return fmt.Errorf("validate OMP RPC invocation before native launch: %w", err)
		}
	}
	if tx.configuredKind == harness.KindOmO {
		if err := omo.ValidateRPCProfileArgs(tx.profile.Args); err != nil {
			return fmt.Errorf("validate OmO RPC invocation before native launch: %w", err)
		}
	}
	return nil
}

func (tx *goalAdmissionTx) acquireNativeLaunchPhase(ctx context.Context) error {
	if !tx.linuxV2Required {
		return nil
	}
	if tx.claim.RunID != tx.key.RunID || tx.claim.Generation != tx.key.Generation || tx.claim.ClaimID == "" || tx.claim.LeaseToken == "" {
		return errors.New("Linux v2 native admission claim does not match the exact RunKey fence")
	}
	tx.linuxV2Fence = protocol.Fence{
		RuntimeID: tx.daemon.runtimeID, RuntimeEpoch: tx.daemon.runtimeEpoch, Generation: tx.key.Generation,
		ClaimID: tx.claim.ClaimID, LeaseToken: tx.claim.LeaseToken,
	}
	releasePhase, err := tx.daemon.acquireLinuxV2LaunchPhase(ctx, tx.key, tx.claim)
	tx.releaseLinuxV2LaunchPhase = releasePhase
	if tx.releaseLinuxV2LaunchPhase != nil {
		tx.launchPhaseCompensation.armed = true
	}
	if err != nil {
		return fmt.Errorf("wait for Linux v2 native launch phase: %w", err)
	}
	if err := tx.daemon.checkLinuxV2NativeAdmission(ctx, tx.key, tx.linuxV2Fence); err != nil {
		return fmt.Errorf("recheck exact Linux v2 owner after launch-phase wait: %w", err)
	}
	owner, environment, err := tx.daemon.prepareLinuxV2NativeOwner(ctx, tx.key, tx.linuxV2Fence, tx.configuredKind, tx.profile, tx.providerAccess != nil)
	if err != nil {
		return err
	}
	tx.linuxV2Owner = owner
	tx.linuxV2Environment = environment
	return nil
}

func (tx *goalAdmissionTx) resolveGoalAdapter(ctx context.Context) error {
	goalAPI, ok := tx.daemon.control.(goalControlAPI)
	if !ok {
		return errors.New("control API does not implement Goal session admission")
	}
	tx.goalAPI = goalAPI
	if tx.daemon.harnessRegistry == nil {
		return errors.New("native harness registry is unavailable")
	}
	deadline := parseAdmissionDeadline(tx.admission.Limits.DeadlineAt)
	if deadline.IsZero() || !deadline.After(tx.daemon.now()) {
		return errors.New("Goal admission deadline has elapsed before native launch")
	}
	tx.deadline = deadline
	adapter, err := tx.daemon.harnessRegistry.Lookup(tx.configuredKind)
	if err != nil {
		return fmt.Errorf("lookup configured Goal adapter %q: %w", tx.configuredKind, err)
	}
	tx.adapter = adapter
	probedCapabilities, err := tx.daemon.harnessRegistry.Probe(ctx, tx.configuredKind)
	if err != nil {
		return fmt.Errorf("probe configured Goal adapter %q before native launch: %w", tx.configuredKind, err)
	}
	if !reflect.DeepEqual(probedCapabilities, tx.daemon.harnessCapabilities) {
		return fmt.Errorf("configured Goal adapter %q capability projection changed since runtime registration", tx.configuredKind)
	}
	return nil
}

func (tx *goalAdmissionTx) buildNativeEnvironment() error {
	environment, err := execution.BuildEnvironment(tx.profile.EnvAllowlist...)
	if err != nil {
		return fmt.Errorf("build native environment: %w", err)
	}
	if tx.linuxV2Required {
		environment, err = mergeEnvironmentOverrides(environment, tx.linuxV2Environment)
		if err != nil {
			return fmt.Errorf("build fixed-B Linux native environment: %w", err)
		}
	}
	tx.environment = environment
	return nil
}

func (tx *goalAdmissionTx) prepareProviderBridge(ctx context.Context) error {
	providerBridge, err := tx.daemon.preparePiProviderBridge(ctx, tx.key, tx.configuredKind, tx.providerAccess)
	if err != nil {
		return err
	}
	tx.providerBridge = providerBridge
	if tx.providerBridge != nil {
		tx.bridgeCompensation.armed = true
	}
	return nil
}
