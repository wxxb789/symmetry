// Package app owns the daemon control loop.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/linuxpreflight"
	"github.com/wxxb789/symmetry/daemon/internal/notification"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

const (
	minimumInterval               = time.Second
	maximumInterval               = time.Minute
	reconcileRetryMax             = 30 * time.Second
	leaseSafetyMargin             = 5 * time.Second
	retryMaximum                  = 30 * time.Second
	terminalGrace                 = 8 * time.Minute
	controlRequestLimit           = 15 * time.Second
	nativeUsageRetryLimit         = 5
	nativeUsageRetryWindow        = 2 * time.Minute
	linuxV2AdmissionStatusTimeout = 2 * time.Second
	// Bound the full owner snapshot so per-owner status deadlines cannot add up
	// without limit when execution callbacks have no caller context.
	linuxV2AdmissionSnapshotTimeout = 5 * time.Second
	maxJSONLRecordBytes             = 256 * 1024
	maxSemanticEventBytes           = 64 * 1024
	rawOutputChunkBytes             = 32 * 1024
	maxPendingOutputBytes           = 2 << 20
	inputWriteTimeout               = 60 * time.Second
	shutdownTerminateLimit          = 2 * time.Second
)

const controlUTCTimestampLayout = "2006-01-02T15:04:05.000000Z07:00"

// ControlAPI is the authenticated protocol boundary used by the loop.
type ControlAPI interface {
	RegisterSession(context.Context, string, string, protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error)
	Heartbeat(context.Context, string, protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error)
	Dispatch(context.Context, string, int64) (protocol.RuntimeSnapshot, error)
	Claim(context.Context, string, protocol.ClaimRequest) (protocol.ClaimResponse, error)
	RenewLease(context.Context, string, protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error)
	AppendEvents(context.Context, string, protocol.AppendEventsRequest) error
	Transition(context.Context, string, protocol.StateTransitionRequest) error
	Reconcile(context.Context, string, protocol.ReconcileRequest) (protocol.ReconcileResponse, error)
	AcknowledgeCommand(context.Context, string, protocol.CommandAcknowledgement) error
}

// goalControlAPI is a narrow optional extension to protocol v1 so non-Goal
// daemons stay compatible with an ordinary ControlAPI.
type goalControlAPI interface {
	AttachHarnessSession(context.Context, string, control.GoalSessionAttachRequest) (control.GoalSessionReceipt, error)
	FetchRunContext(context.Context, string, protocol.Fence) (control.GoalRunContext, error)
	AppendEvidence(context.Context, string, protocol.Fence, protocol.Evidence) (control.GoalEvidenceReceipt, error)
	RecordUsage(context.Context, string, protocol.Fence, protocol.Usage) (control.GoalUsageReceipt, error)
}

// goalSessionStopAPI is separate from goalControlAPI so older control servers
// fail closed through the durable outbox rather than appearing released.
type goalSessionStopAPI interface {
	MarkHarnessSessionStopped(context.Context, string, control.GoalSessionStoppedRequest) (control.GoalSessionStoppedReceipt, error)
}

// goalSubjectWorkspace is the immutable artifact boundary required only by
// Goal execution.
type goalSubjectWorkspace interface {
	PrepareSubject(context.Context, string, workspace.RunRef, protocol.Subject) (workspace.SubjectWorkspace, error)
	DeriveSubject(context.Context, workspace.Prepared, string) (protocol.Subject, error)
}

// linuxV2CloneWorkspace keeps all source Git operations in A-owned storage and
// never treats a B-owned .git directory as ownership evidence.
type linuxV2CloneWorkspace interface {
	PlanLinuxCloneIntent(string, workspace.RunRef, protocol.Subject) (authority.LinuxCloneIntent, error)
	PrepareLinuxCloneSeed(context.Context, authority.LinuxCloneIntent) (authority.LinuxCloneSeedReceipt, error)
	PrepareLinuxClone(context.Context, authority.LinuxCloneGrant) (workspace.Prepared, error)
	RecoverLinuxCloneReuse(context.Context, authority.LinuxCloneReuseGrant) (workspace.Prepared, error)
	ValidateLinuxCloneCheckout(authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt) error
	PromoteLinuxClone(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt, authority.LinuxClonePromotionIntent, platform.LinuxCgroupV2Release) (authority.LinuxClonePromotionReceipt, error)
	ReadExistingLinuxClonePromotion(context.Context, authority.LinuxCloneIntent, authority.LinuxClonePromotionIntent, state.RunJournal, platform.LinuxCgroupV2Release) (authority.LinuxClonePromotionReceipt, error)
	RemoveLinuxCloneTarget(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt, state.RunJournal, workspace.LinuxCloneTargetDeleter) (authority.LinuxCloneTargetRemovalProof, error)
	CleanupLinuxClone(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt, state.RunJournal) (authority.LinuxCloneCleanupProof, error)
	AbortLinuxCloneBeforeCheckout(context.Context, authority.LinuxCloneIntent, *authority.LinuxCloneSeedReceipt,
		*authority.LinuxCgroupPreGateReleaseProof, *authority.LinuxCgroupReservationAbortProof,
		*authority.SupervisorHandoffReleaseProof) (authority.LinuxCloneAbortProof, error)
}

// goalRecoveredSubjectWorkspace recovers the original daemon-owned workspace
// for retained-session resume rather than materializing a new worktree.
type goalRecoveredSubjectWorkspace interface {
	goalSubjectWorkspace
	RecoverSubject(context.Context, string, workspace.RunRef, string, protocol.Subject) (workspace.SubjectWorkspace, error)
}

// EnrollmentAPI is separate because it uses the one-time enrollment token
// rather than a persisted machine credential.
type EnrollmentAPI interface {
	Enroll(context.Context, string, string, protocol.EnrollRequest) (protocol.EnrollResponse, error)
}

// Process is the running-agent interface consumed by the control loop.
// WriteInputContext must unblock once its context cancels.
type Process interface {
	WriteInputContext(context.Context, []byte) error
	Terminate(context.Context, time.Duration) error
	Wait() execution.Result
	ProcessDetails() (int, string)
}

// processResultCompletion exposes a completion channel so callers can observe
// exit without starting an unowned Wait goroutine.
type processResultCompletion interface {
	ResultDone() <-chan struct{}
}

// ProcessFinalizer retries only durable containment receipt/release work and
// must return without waiting when the process result is not already complete.
type ProcessFinalizer interface {
	FinalizeContainment() error
}

// StartProcess permits deterministic runner tests without exposing os/exec.
type StartProcess func(context.Context, execution.Invocation, execution.Sink) (Process, error)

type linuxV2AdmissionStatusReader interface {
	LinuxV2LiveOwnerStatus(context.Context) (execution.LinuxV2LiveOwnerStatus, error)
}

var containmentOnlyRecovery = func(context.Context, config.Config) error {
	return errors.New("containment-only recovery is supported only on Linux amd64")
}

// RecoverContainmentOnly reconciles process ownership under the same exclusive
// StateDir lock as Run without registering, claiming, launching, or draining.
func RecoverContainmentOnly(ctx context.Context, value config.Config) error {
	if ctx == nil {
		return errors.New("containment-only recovery context must not be nil")
	}
	return containmentOnlyRecovery(ctx, value)
}

// NotificationClient is the durable-notification wakeup boundary.
type NotificationClient interface {
	Run(context.Context, chan<- notification.Hint) error
}

// Options overrides dependencies owned by Run (primarily for tests/embedding).
type Options func(*options)

type deadlineTimer interface {
	Chan() <-chan time.Time
	Stop()
}

type systemTimer struct{ timer *time.Timer }

func (timer systemTimer) Chan() <-chan time.Time { return timer.timer.C }
func (timer systemTimer) Stop()                  { timer.timer.Stop() }

type options struct {
	httpClient                            *http.Client
	store                                 journalStore
	control                               ControlAPI
	enrollment                            EnrollmentAPI
	workspace                             workspace.Service
	start                                 StartProcess
	harnessRegistry                       *harness.Registry
	processObserver                       func(state.RunKey, int, string, time.Time)
	containmentStopObserver               func(state.RunKey, int, string, authority.StopReceipt) error
	notifications                         NotificationClient
	logWriter                             io.Writer
	clock                                 func() time.Time
	localClock                            func() time.Time
	newTimer                              func(time.Duration) deadlineTimer
	newID                                 func() (string, error)
	newMachineToken                       func() (string, error)
	terminatePersist                      func(pid int, identity string) error
	terminatePersistAuthority             func(pid int, identity string, value *authority.Supervisor) (authority.StopReceipt, error)
	terminatePersistAuthorityWithScanSeal func(pid int, identity string, value *authority.Supervisor) (authority.StopReceipt, uint64, error)
	nativeCloseRetryPublished             func()
	linuxV2NativeOwnerFactory             linuxV2NativeOwnerFactory
}

func WithHTTPClient(client *http.Client) Options {
	return func(value *options) { value.httpClient = client }
}

func WithNotificationClient(client NotificationClient) Options {
	return func(value *options) { value.notifications = client }
}

func WithLogWriter(writer io.Writer) Options {
	return func(value *options) { value.logWriter = writer }
}

// Run enrolls or restores this machine identity, registers its configured
// runtime, and polls until ctx is cancelled.
func Run(ctx context.Context, value config.Config, changes ...Options) error {
	if ctx == nil {
		return errors.New("daemon context must not be nil")
	}
	if requiresLinuxV2NativeOwner(harness.Kind(value.Runtime.HarnessKind)) {
		stateDir, err := linuxpreflight.NormalizeOwnerStateDir(value.StateDir)
		if err != nil {
			return fmt.Errorf("normalize Linux v2 StateDir against root working directory: %w", err)
		}
		value.StateDir = stateDir
	}
	if err := value.Validate(); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}
	settings := options{
		httpClient:                            &http.Client{Timeout: 30 * time.Second},
		logWriter:                             os.Stderr,
		clock:                                 func() time.Time { return time.Now().UTC() },
		localClock:                            time.Now,
		newTimer:                              func(delay time.Duration) deadlineTimer { return systemTimer{timer: time.NewTimer(delay)} },
		newID:                                 state.NewDaemonInstanceID,
		newMachineToken:                       state.NewMachineToken,
		terminatePersist:                      terminatePersistedProcess,
		terminatePersistAuthority:             terminatePersistedProcessWithAuthority,
		terminatePersistAuthorityWithScanSeal: terminatePersistAuthorityWithScanSeal,
	}
	for _, change := range changes {
		if change != nil {
			change(&settings)
		}
	}
	if settings.logWriter == nil {
		settings.logWriter = io.Discard
	}
	loop := &daemon{
		config: value, options: settings, harnessRegistry: settings.harnessRegistry,
		log:     slog.New(slog.NewJSONHandler(settings.logWriter, &slog.HandlerOptions{Level: slog.LevelInfo})),
		running: make(map[state.RunKey]*runningRun),
	}
	return loop.run(ctx)
}

type daemon struct {
	config  config.Config
	options options
	log     *slog.Logger

	store               journalStore
	control             ControlAPI
	workspace           workspace.Service
	start               StartProcess
	harnessRegistry     *harness.Registry
	harnessCapabilities harness.Capabilities
	machineID           string
	runtimeID           string
	runtimeEpoch        int64
	leaseDuration       time.Duration
	pollEvery           time.Duration
	heartbeatEvery      time.Duration
	running             map[state.RunKey]*runningRun
	slots               chan struct{}
	mu                  sync.Mutex
	commandReceiptMu    sync.Mutex
	eventReceiptMu      sync.Mutex
	storeLifetimeMu     sync.RWMutex
	storeClosing        bool
	workers             sync.WaitGroup
	background          context.Context
	backgroundCancel    context.CancelFunc
	backgroundStop      bool
	backgroundWG        sync.WaitGroup
	terminalReleaseWG   sync.WaitGroup
	failedStartWatchWG  sync.WaitGroup
	// linuxV2AdmissionMu serializes live-owner snapshots and their short State
	// admission/CAS calls. Never hold daemon.mu while entering Store; helper and
	// pidfd observations are collected before the State call.
	linuxV2AdmissionMu sync.Mutex
	// linuxV2LaunchPhaseMu serializes only the pre-RELEASE launch phase. It is
	// released after exact live RELEASE proof or completed abort handling.
	linuxV2LaunchPhaseMu    sync.Mutex
	linuxV2LaunchPhaseOwner state.RunKey
	linuxV2LaunchPhaseDone  chan struct{}
	linuxV2OwnerInitMu      sync.Mutex
	linuxV2Owner            linuxV2NativeOwner
	recoveryOnly            bool
	commandWG               sync.WaitGroup
	snapshotWG              sync.WaitGroup
	outboxWake              chan struct{}
	outboxRetry             map[state.RunKey]outboxRetry
	cleanupWake             chan struct{}
	cleanupQueued           map[state.RunKey]struct{}
	cleanupRetry            map[state.RunKey]time.Time
	recoveredStops          map[state.RunKey]recoveredProcessStop
	retainedWorkspaces      map[state.RunKey]struct{}
	clockSkewWarned         bool
	commandWake             chan struct{}
	commands                commandQueue
}

func (daemon *daemon) run(ctx context.Context) error {
	if err := daemon.initialize(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	defer daemon.close()
	done := daemon.startBackground(ctx)
	defer func() {
		done()
	}()
	var reconcileRetry deadlineTimer
	var reconcileRetryChan <-chan time.Time
	reconcileBackoff := minimumInterval
	stopReconcileRetry := func() {
		if reconcileRetry != nil {
			reconcileRetry.Stop()
			reconcileRetry = nil
			reconcileRetryChan = nil
		}
		reconcileBackoff = minimumInterval
	}
	armReconcileRetry := func() {
		if reconcileRetry != nil {
			reconcileRetry.Stop()
		}
		reconcileRetry = daemon.timer(reconcileBackoff)
		reconcileRetryChan = reconcileRetry.Chan()
		if reconcileBackoff < reconcileRetryMax {
			reconcileBackoff *= 2
			if reconcileBackoff > reconcileRetryMax {
				reconcileBackoff = reconcileRetryMax
			}
		}
	}
	defer stopReconcileRetry()

	// Registration is complete before liveness starts, but reconciliation can
	// block on the control plane; keep lease maintenance alive while it runs.
	if !daemon.reconcile(ctx) {
		armReconcileRetry()
	}

	triggers := make(chan struct{}, 1)
	trigger := func() {
		select {
		case triggers <- struct{}{}:
		default:
		}
	}
	trigger()
	hints := make(chan notification.Hint, 16)
	if daemon.options.notifications != nil {
		go func() {
			if err := daemon.options.notifications.Run(ctx, hints); err != nil && !errors.Is(err, context.Canceled) {
				daemon.log.Warn("notification_client_stopped", "error", err)
			}
		}()
	}

	poll := time.NewTicker(daemon.interval(daemon.pollEvery))
	heartbeat := time.NewTicker(daemon.interval(daemon.heartbeatEvery))
	defer poll.Stop()
	defer heartbeat.Stop()

	for {
		select {
		case <-ctx.Done():
			daemon.stopBackground()
			daemon.stopAll()
			done()
			daemon.workers.Wait()
			daemon.failedStartWatchWG.Wait()
			return nil
		case hint := <-hints:
			if hint.Type == "connected" {
				if daemon.reconcile(ctx) {
					stopReconcileRetry()
				} else {
					armReconcileRetry()
				}
			}
			trigger()
		case <-reconcileRetryChan:
			reconcileRetry = nil
			reconcileRetryChan = nil
			if daemon.reconcile(ctx) {
				reconcileBackoff = minimumInterval
			} else {
				armReconcileRetry()
			}
		case <-triggers:
			daemon.sync(ctx)
		case <-poll.C:
			daemon.sync(ctx)
		case <-heartbeat.C:
			daemon.heartbeat(ctx)
		}
	}
}

// startBackground separates deadline-sensitive lease work from the reactor.
// Its returned function is idempotent and joins all background workers.
func (daemon *daemon) startBackground(ctx context.Context) func() {
	background, cancel := context.WithCancel(ctx)
	daemon.mu.Lock()
	daemon.background = background
	daemon.backgroundCancel = cancel
	daemon.backgroundStop = false
	daemon.outboxWake = make(chan struct{}, 1)
	daemon.outboxRetry = make(map[state.RunKey]outboxRetry)
	daemon.cleanupWake = make(chan struct{}, 1)
	daemon.cleanupQueued = make(map[state.RunKey]struct{})
	daemon.cleanupRetry = make(map[state.RunKey]time.Time)
	daemon.commandWake = make(chan struct{}, 1)
	daemon.commands = newCommandQueue()
	daemon.mu.Unlock()

	livenessStarted := make(chan struct{})
	daemon.enqueueRecoveredCleanups()
	daemon.backgroundWG.Add(4)
	go func() {
		defer daemon.backgroundWG.Done()
		close(livenessStarted)
		daemon.runLiveness(background)
	}()
	go func() {
		defer daemon.backgroundWG.Done()
		daemon.runOutbox(background)
	}()
	go func() {
		defer daemon.backgroundWG.Done()
		daemon.runCleanup(background)
	}()
	go func() {
		defer daemon.backgroundWG.Done()
		daemon.runCommandExecutor(background)
	}()
	<-livenessStarted

	var once sync.Once
	return func() {
		once.Do(func() {
			daemon.stopBackground()
			daemon.backgroundWG.Wait()
			daemon.commandWG.Wait()
			daemon.snapshotWG.Wait()
			daemon.terminalReleaseWG.Wait()
		})
	}
}

func (daemon *daemon) stopBackground() {
	daemon.mu.Lock()
	daemon.backgroundStop = true
	cancel := daemon.backgroundCancel
	daemon.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (daemon *daemon) initialize(ctx context.Context) error {
	if err := daemon.ensureHarnessProbe(ctx); err != nil {
		return fmt.Errorf("probe runtime harness: %w", err)
	}
	if _, err := platform.ProcessIdentity(os.Getpid()); err != nil {
		return fmt.Errorf("platform does not support restart-safe process identity: %w", err)
	}
	if daemon.options.store != nil {
		daemon.store = daemon.options.store
	} else {
		store, err := state.New(daemon.config.StateDir)
		if err != nil {
			return err
		}
		daemon.store = store
	}
	identity, err := daemon.ensureMachineIdentity(ctx)
	if err != nil {
		return err
	}
	daemon.machineID = identity.MachineID
	client := daemon.options.control
	if client == nil {
		built, buildErr := control.NewClient(daemon.config.ControlPlaneURL, identity.MachineToken, daemon.options.httpClient)
		if buildErr != nil {
			return buildErr
		}
		client = built
	}
	daemon.control = client
	if daemon.options.workspace != nil {
		daemon.workspace = daemon.options.workspace
	} else {
		daemon.workspace = workspace.New(daemon.config.Workspaces)
	}
	if daemon.options.start != nil {
		daemon.start = daemon.options.start
	} else {
		runner := execution.NewRunner()
		daemon.start = func(ctx context.Context, invocation execution.Invocation, sink execution.Sink) (Process, error) {
			return runner.Start(ctx, invocation, sink)
		}
	}
	if err := daemon.recoverUnresolvedInputIntents(ctx); err != nil {
		return fmt.Errorf("recover input command intents: %w", err)
	}
	if err := daemon.recoverUnclosedGoalSessions(ctx); err != nil {
		// Registration is an authority boundary: physical reconciliation may
		// stay pending after unknown-outcome fallback, but durable persistence
		// failures must stop registration.
		if !errors.Is(err, errRecoveryRegistrationReady) {
			return fmt.Errorf("recover unclosed Goal sessions: %w", err)
		}
		if daemon.log != nil {
			daemon.log.Warn("recover_unclosed_goal_sessions_pending", "error", err)
		}
	}
	daemon.slots = make(chan struct{}, daemon.config.Runtime.Capacity)
	instanceID, idErr := daemon.options.newID()
	if idErr != nil {
		return fmt.Errorf("generate daemon instance ID: %w", idErr)
	}
	profile := daemon.config.AgentProfiles[daemon.config.Runtime.AgentProfile]
	registeredRuntime, _, registrationMetadataErr := buildRuntimeRegistration(daemon.config.Runtime, profile, daemon.harnessCapabilities)
	if registrationMetadataErr != nil {
		return fmt.Errorf("build runtime registration: %w", registrationMetadataErr)
	}
	registrationRequest := protocol.SessionRegistrationRequest{Runtimes: []protocol.RuntimeRegistration{registeredRuntime}}
	var registration protocol.SessionRegistrationResponse
	registerErr := retry(ctx, func() error {
		requestContext, cancel := daemon.controlContext(ctx)
		defer cancel()
		var requestErr error
		registration, requestErr = daemon.control.RegisterSession(requestContext, identity.MachineID, instanceID, registrationRequest)
		return requestErr
	})
	if registerErr != nil {
		return fmt.Errorf("register daemon session: %w", registerErr)
	}
	for _, runtime := range registration.Runtimes {
		if runtime.RuntimeKey == daemon.config.Runtime.RuntimeKey {
			daemon.runtimeID, daemon.runtimeEpoch = runtime.RuntimeID, runtime.RuntimeEpoch
			break
		}
	}
	if daemon.runtimeID == "" || daemon.runtimeEpoch <= 0 {
		return errors.New("registration did not return configured runtime")
	}
	if registration.LeaseDurationMS < protocol.MinimumLeaseDurationMS {
		return fmt.Errorf("registration lease duration must be at least %dms", protocol.MinimumLeaseDurationMS)
	}
	daemon.leaseDuration = time.Duration(registration.LeaseDurationMS) * time.Millisecond
	daemon.pollEvery = time.Duration(registration.PollIntervalMS) * time.Millisecond
	daemon.heartbeatEvery = time.Duration(registration.HeartbeatIntervalMS) * time.Millisecond
	if daemon.options.notifications == nil && registration.WebSocketPath != "" {
		notifier, notifyErr := notification.New(daemon.config.ControlPlaneURL, registration.WebSocketPath, identity.MachineID, identity.MachineToken, daemon.options.httpClient)
		if notifyErr != nil {
			return fmt.Errorf("create notification client: %w", notifyErr)
		}
		daemon.options.notifications = notifier
	}
	daemon.log.Info("runtime_registered", "runtime_id", daemon.runtimeID, "runtime_epoch", daemon.runtimeEpoch)
	return nil
}

func (daemon *daemon) ensureMachineIdentity(ctx context.Context) (state.MachineIdentity, error) {
	identity, err := daemon.store.LoadIdentity()
	if err == nil {
		if deleteErr := daemon.store.DeleteEnrollmentIntent(); deleteErr != nil {
			daemon.log.Warn("delete_stale_enrollment_intent_failed", "error", deleteErr)
		}
		return identity, nil
	}
	if !state.IsNotFound(err) {
		return state.MachineIdentity{}, fmt.Errorf("load machine identity: %w", err)
	}
	intent, intentErr := daemon.loadOrCreateEnrollmentIntent()
	if intentErr != nil {
		return state.MachineIdentity{}, intentErr
	}
	token := os.Getenv("SYMMETRY_ENROLLMENT_TOKEN")
	if token == "" {
		return state.MachineIdentity{}, errors.New("SYMMETRY_ENROLLMENT_TOKEN is required for first enrollment")
	}
	enrollment := daemon.options.enrollment
	if enrollment == nil {
		client, buildErr := control.NewEnrollmentClient(daemon.config.ControlPlaneURL, daemon.options.httpClient)
		if buildErr != nil {
			return state.MachineIdentity{}, buildErr
		}
		enrollment = client
	}
	var response protocol.EnrollResponse
	enrollErr := retry(ctx, func() error {
		requestContext, cancel := daemon.controlContext(ctx)
		defer cancel()
		var requestErr error
		response, requestErr = enrollment.Enroll(requestContext, token, intent.IdempotencyKey, protocol.EnrollRequest{
			Machine:      protocol.MachineEnrollment{Name: intent.MachineName},
			MachineToken: intent.MachineToken,
		})
		return requestErr
	})
	if enrollErr != nil {
		return state.MachineIdentity{}, fmt.Errorf("enroll machine: %w", enrollErr)
	}
	if response.MachineToken != intent.MachineToken {
		return state.MachineIdentity{}, errors.New("enrollment response machine token does not match request")
	}
	identity = state.MachineIdentity{MachineID: response.MachineID, MachineToken: intent.MachineToken}
	if saveErr := daemon.store.SaveIdentity(identity); saveErr != nil {
		return state.MachineIdentity{}, fmt.Errorf("save machine identity: %w", saveErr)
	}
	if deleteErr := daemon.store.DeleteEnrollmentIntent(); deleteErr != nil {
		daemon.log.Warn("delete_enrollment_intent_failed", "error", deleteErr)
	}
	daemon.log.Info("machine_enrolled", "machine_id", identity.MachineID)
	return identity, nil
}

func (daemon *daemon) loadOrCreateEnrollmentIntent() (state.EnrollmentIntent, error) {
	intent, err := daemon.store.LoadEnrollmentIntent()
	if err == nil {
		return intent, nil
	}
	if !state.IsNotFound(err) {
		return state.EnrollmentIntent{}, fmt.Errorf("load enrollment intent: %w", err)
	}
	idempotencyKey, err := daemon.options.newID()
	if err != nil {
		return state.EnrollmentIntent{}, fmt.Errorf("generate enrollment idempotency key: %w", err)
	}
	newMachineToken := daemon.options.newMachineToken
	if newMachineToken == nil {
		newMachineToken = state.NewMachineToken
	}
	machineToken, err := newMachineToken()
	if err != nil {
		return state.EnrollmentIntent{}, err
	}
	intent = state.EnrollmentIntent{
		MachineName:    daemon.config.MachineName,
		MachineToken:   machineToken,
		IdempotencyKey: idempotencyKey,
	}
	if err := daemon.store.SaveEnrollmentIntent(intent); err != nil {
		return state.EnrollmentIntent{}, fmt.Errorf("save enrollment intent: %w", err)
	}
	return intent, nil
}

func (daemon *daemon) close() {
	daemon.storeLifetimeMu.Lock()
	defer daemon.storeLifetimeMu.Unlock()
	daemon.storeClosing = true
	daemon.linuxV2OwnerInitMu.Lock()
	if daemon.linuxV2Owner != nil {
		_ = daemon.linuxV2Owner.Close()
		daemon.linuxV2Owner = nil
	}
	daemon.linuxV2OwnerInitMu.Unlock()
	if daemon.options.store == nil && daemon.store != nil {
		_ = daemon.store.Close()
	}
}

func appErrorOr(err error, fallback string) error {
	if err != nil {
		return err
	}
	return errors.New(fallback)
}

func linuxNativeRuntimeRequiresGoalAdmission(harnessKind string) bool {
	return runtime.GOOS == "linux" &&
		(harnessKind == config.RuntimeHarnessPi || harnessKind == config.RuntimeHarnessOpenCode)
}

func (daemon *daemon) interval(value time.Duration) time.Duration {
	if value < minimumInterval {
		return minimumInterval
	}
	if value > maximumInterval {
		return maximumInterval
	}
	return value
}

func (daemon *daemon) now() time.Time {
	if daemon.options.clock != nil {
		return daemon.options.clock()
	}
	return time.Now().UTC()
}

// localNow is intentionally separate from now: LeaseRemainingMS is a relative
// Control measurement so its local deadline uses the monotonic-capable clock.
func (daemon *daemon) localNow() time.Time {
	if daemon.options.localClock != nil {
		return daemon.options.localClock()
	}
	return time.Now()
}

// formatControlUTCTimestamp matches Control's utc_datetime_usec boundary:
// sub-microsecond precision is truncated in UTC and trailing zeroes are kept.
func formatControlUTCTimestamp(value time.Time) string {
	return value.UTC().Truncate(time.Microsecond).Format(controlUTCTimestampLayout)
}

func (daemon *daemon) timer(delay time.Duration) deadlineTimer {
	if delay < 0 {
		delay = 0
	}
	if daemon.options.newTimer != nil {
		return daemon.options.newTimer(delay)
	}
	return systemTimer{timer: time.NewTimer(delay)}
}

func (daemon *daemon) controlContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, controlRequestLimit)
}

func (daemon *daemon) rootContext(ctx context.Context) context.Context {
	root := ctx
	daemon.mu.Lock()
	if daemon.background != nil {
		root = daemon.background
	}
	daemon.mu.Unlock()
	if root == nil {
		return context.Background()
	}
	return root
}

func (daemon *daemon) failedStartFinalizationContext() context.Context {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.background != nil {
		return daemon.background
	}
	return context.Background()
}

func (daemon *daemon) heartbeat(ctx context.Context) {
	requestContext, cancel := daemon.controlContext(ctx)
	requestID := daemon.beginCommandRequest()
	snapshot, err := daemon.control.Heartbeat(requestContext, daemon.runtimeID, protocol.RuntimeHeartbeatRequest{RuntimeEpoch: daemon.runtimeEpoch, ActiveRuns: daemon.activeRuns()})
	cancel()
	if err != nil {
		daemon.finishCommandRequest(requestID)
		daemon.log.Warn("runtime_heartbeat_failed", "error", err)
		return
	}
	daemon.observeControlClock(snapshot.ServerTime)
	daemon.scheduleSnapshotForRequest(requestID, snapshot)
}

func (daemon *daemon) sync(ctx context.Context) {
	requestContext, cancel := daemon.controlContext(ctx)
	requestID := daemon.beginCommandRequest()
	snapshot, err := daemon.control.Dispatch(requestContext, daemon.runtimeID, daemon.runtimeEpoch)
	cancel()
	if err != nil {
		daemon.finishCommandRequest(requestID)
		daemon.log.Warn("runtime_poll_failed", "error", err)
		return
	}
	daemon.observeControlClock(snapshot.ServerTime)
	daemon.scheduleSnapshotForRequest(requestID, snapshot)
}

func (daemon *daemon) reconcile(ctx context.Context) bool {
	recoveryPending := false
	if err := daemon.recoverUnresolvedInputIntents(ctx); err != nil {
		daemon.log.Warn("recover_input_command_intents_failed", "error", err)
		return false
	}
	journals, err := daemon.store.ListJournals()
	if err != nil {
		daemon.log.Error("list_journals_failed", "error", err)
		return false
	}
	runs := make([]protocol.ReconcileRun, 0, len(journals))
	for _, journal := range journals {
		if journal.LocalState == "terminal_pending" || journal.LocalState == "cleanup_pending" {
			continue
		}
		if journal.ContainmentUnproven || journal.ContainmentHandoff != nil {
			// Process containment recovery owns this lineage until cleared.
			continue
		}
		if isReconcileState(journal.LocalState) && hasFullFence(journal) {
			runs = append(runs, protocol.ReconcileRun{RunID: journal.RunID, Generation: journal.Generation, ClaimedRuntimeEpoch: journal.ClaimedRuntimeEpoch, ClaimID: journal.ClaimID, LeaseToken: journal.LeaseToken, LocalState: journal.LocalState, LastEventSequence: journal.LastEventSequence})
			continue
		}
		if !daemon.hasRun(journal.Key()) {
			daemon.stopRecoveredJournal(journal, "not eligible for reconcile")
		}
	}
	requestContext, cancel := daemon.controlContext(ctx)
	requestID := daemon.beginCommandRequest()
	response, err := daemon.control.Reconcile(requestContext, daemon.runtimeID, protocol.ReconcileRequest{RuntimeEpoch: daemon.runtimeEpoch, Runs: runs})
	cancel()
	if err != nil {
		daemon.finishCommandRequest(requestID)
		daemon.log.Warn("runtime_reconcile_failed", "error", err)
		return false
	}
	handledCancels := make(map[commandKey]struct{})
	for _, decision := range response.Decisions {
		key := state.RunKey{RunID: decision.RunID, Generation: decision.Generation}
		if decision.Decision == protocol.ReconcileCancel {
			if daemon.hasRun(key) {
				// Live runs receive the durable command from this snapshot.
				continue
			}
			if journal, loadErr := daemon.store.LoadJournal(key); loadErr == nil {
				commandID := reconcileCancelCommand(response.Commands, key)
				if daemon.cancelRecoveredJournal(ctx, journal, commandID) && commandID != "" {
					handledCancels[commandKey{run: key, id: commandID}] = struct{}{}
				}
			}
			continue
		}
		if decision.Decision != protocol.ReconcileContinue {
			if journal, loadErr := daemon.store.LoadJournal(key); loadErr == nil {
				if daemon.hasRun(key) {
					daemon.terminateForLease(journal, string(decision.Decision))
				} else {
					daemon.stopRecoveredJournal(journal, string(decision.Decision))
				}
			}
			continue
		}
		if decision.LeaseExpiresAt != nil {
			_, _ = daemon.store.AdvanceLeaseExpiry(key, *decision.LeaseExpiresAt)
		}
	}
	// Process-backed Goal sessions must observe ReconcileCancel before the
	// conservative unknown-outcome fallback can terminalize their journal.
	if err := daemon.recoverUnclosedGoalSessions(ctx); err != nil {
		if daemon.log != nil {
			daemon.log.Warn("recover_unclosed_goal_sessions_failed", "error", err)
		}
		if !errors.Is(err, errRecoveryPending) {
			daemon.finishCommandRequest(requestID)
			return false
		}
		recoveryPending = true
	}
	commands := response.Commands
	if len(handledCancels) != 0 {
		commands = make([]protocol.Command, 0, len(response.Commands)-len(handledCancels))
		for _, command := range response.Commands {
			if _, handled := handledCancels[commandKey{run: state.RunKey{RunID: command.RunID, Generation: command.Generation}, id: command.CommandID}]; !handled {
				commands = append(commands, command)
			}
		}
	}
	daemon.scheduleSnapshotForRequest(requestID, protocol.RuntimeSnapshot{Assignments: response.Assignments, Commands: commands})
	return !recoveryPending
}

func (daemon *daemon) observeControlClock(serverTime time.Time) {
	if serverTime.IsZero() {
		return
	}
	skew := serverTime.Sub(daemon.now())
	absSkew := skew
	if absSkew < 0 {
		absSkew = -absSkew
	}
	outOfTolerance := absSkew > leaseSafetyMargin
	daemon.mu.Lock()
	changed := daemon.clockSkewWarned != outOfTolerance
	daemon.clockSkewWarned = outOfTolerance
	daemon.mu.Unlock()
	if !changed || daemon.log == nil {
		return
	}
	if outOfTolerance {
		daemon.log.Warn("control_clock_skew_detected", "skew_ms", skew.Milliseconds(), "lease_safety_margin_ms", leaseSafetyMargin.Milliseconds())
	} else {
		daemon.log.Info("control_clock_skew_cleared", "skew_ms", skew.Milliseconds(), "lease_safety_margin_ms", leaseSafetyMargin.Milliseconds())
	}
}

func (daemon *daemon) startAssignment(ctx context.Context, assignment protocol.Assignment) {
	if ctx.Err() != nil {
		return
	}
	key := state.RunKey{RunID: assignment.RunID, Generation: assignment.Generation}
	if assignment.RunID == "" || assignment.Generation <= 0 {
		return
	}
	if journal, err := daemon.store.LoadJournal(key); err == nil {
		if journal.LocalState == "cleanup_pending" || journal.ContainmentUnproven || journal.ContainmentHandoff != nil ||
			linuxNativeRuntimeRequiresGoalAdmission(daemon.config.Runtime.HarnessKind) && hasLinuxV2ContainmentState(journal) {
			return
		}
	}
	if linuxNativeRuntimeRequiresGoalAdmission(daemon.config.Runtime.HarnessKind) && !daemon.linuxV2LaunchPhasePendingFor(key) {
		if err := daemon.checkLinuxV2NativeAdmissionBeforeClaim(ctx); err != nil {
			if daemon.log != nil {
				daemon.log.Warn("linux_v2_native_assignment_blocked_by_owner_recovery", "run_id", key.RunID,
					"generation", key.Generation, "error", err)
			}
			return
		}
	}
	select {
	case daemon.slots <- struct{}{}:
	default:
		return
	}
	daemon.mu.Lock()
	if _, exists := daemon.running[key]; exists {
		daemon.mu.Unlock()
		<-daemon.slots
		return
	}
	runContext, cancel := context.WithCancel(ctx)
	daemon.running[key] = &runningRun{runLifecycle: runLifecycle{starting: true, cancel: cancel, slotHeld: true}, cleanupBlocked: true}
	daemon.mu.Unlock()
	daemon.workers.Add(1)
	go func() {
		defer daemon.workers.Done()
		daemon.startAssigned(runContext, key, assignment)
	}()
}

func (daemon *daemon) activeRuns() []protocol.ActiveRun {
	journals, err := daemon.store.ListJournals()
	if err != nil {
		return nil
	}
	runs := make([]protocol.ActiveRun, 0, len(journals))
	for _, journal := range journals {
		stateName, include := activeRunState(journal)
		if include {
			runs = append(runs, protocol.ActiveRun{RunID: journal.RunID, Generation: journal.Generation, ClaimedRuntimeEpoch: journal.ClaimedRuntimeEpoch, ClaimID: journal.ClaimID, LeaseToken: journal.LeaseToken, State: stateName})
		}
	}
	return runs
}

func activeRunState(journal state.RunJournal) (string, bool) {
	if journal.LeaseToken == "" || journal.LocalState == "stale" || journal.LocalState == "claiming" {
		return "", false
	}
	switch journal.LocalState {
	case "claimed", "running", "paused", "waiting_for_input", "cancelling":
		return journal.LocalState, true
	default:
		return "", false
	}
}
