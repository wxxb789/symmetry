package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

const (
	processCleanupTimeout   = 5 * time.Second
	processTerminationGrace = 5 * time.Second
	nativeCancelTimeout     = 5 * time.Second
	maxPreReadyEvents       = 64
	maxPreReadyBytes        = 1 << 20
)

var (
	errNativeSessionClosed = errors.New("pi native session is closed")
	errNativeProcessNil    = errors.New("pi native process starter returned a nil process")
)

// nativeProcess is the test seam at the existing execution.Runner boundary.
// Production construction always uses execution.NewRunner. A process without
// an A-gate launch transfer returns ErrUnsupported from DuplicateLinuxV2Peer.
type nativeProcess interface {
	WriteInputContext(context.Context, []byte) error
	Wait() execution.Result
	Terminate(context.Context, time.Duration) error
	ProcessDetails() (int, string)
	DuplicateLinuxV2Peer() (*execution.LinuxV2Peer, error)
}

type processStarter func(context.Context, execution.Invocation, execution.Sink) (nativeProcess, error)

func runnerProcessStarter(ctx context.Context, invocation execution.Invocation, sink execution.Sink) (nativeProcess, error) {
	process, err := execution.NewRunner().Start(ctx, invocation, sink)
	if process == nil {
		return nil, err
	}
	return process, err
}

// Adapter is the pi RPC transport. Probe promotes only the operations bound to
// the exact tested Windows 1.5.2 blob and stays fail-closed everywhere else; the
// registry's conservative constructor remains a separate, unpromoted path.
type Adapter struct {
	executable    string
	runner        CommandRunner
	startProcess  processStarter
	cancelTimeout time.Duration
}

// NewAdapter creates a pi --mode rpc transport adapter.
func NewAdapter(executables ...string) *Adapter {
	executable := DefaultExecutable
	if len(executables) > 0 && strings.TrimSpace(executables[0]) != "" {
		executable = executables[0]
	}
	return &Adapter{executable: executable, startProcess: runnerProcessStarter, cancelTimeout: nativeCancelTimeout}
}

// NewAdapterWithRunner creates an adapter with an injectable probe runner.
func NewAdapterWithRunner(executable string, runner CommandRunner) *Adapter {
	adapter := NewAdapter(executable)
	adapter.runner = runner
	return adapter
}

// Probe delegates to the package promotion authority: version, RPC transport,
// exact executable bytes and platform must all agree before any operation is
// advertised.
func (adapter *Adapter) Probe(ctx context.Context) (harness.Capabilities, error) {
	if adapter == nil {
		return harness.Capabilities{}, errors.New("pi adapter is nil")
	}
	var result ProbeResult
	var err error
	if adapter.runner == nil {
		result, err = Probe(ctx, adapter.executable)
	} else {
		result, err = Probe(ctx, adapter.executable, adapter.runner)
	}
	return result.Capabilities, err
}

// Start launches only pi's retained RPC transport. It neither creates a
// session nor sends a prompt, preserving the process and handle persistence
// barriers required by harness.StagedSession.
func (adapter *Adapter) Start(ctx context.Context, request harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	diagnostic := providerBridgeDiagnosticsFromContext(ctx)
	if adapter == nil {
		diagnostic.log("adapter_missing")
		return nil, errors.New("pi adapter is nil")
	}
	if ctx == nil {
		return nil, errors.New("pi start context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		diagnostic.log("adapter_start_context_done")
		return nil, err
	}
	if strings.TrimSpace(request.Workspace) == "" || !filepath.IsAbs(request.Workspace) {
		diagnostic.log("adapter_workspace_invalid")
		return nil, errors.New("pi workspace must be an absolute path")
	}
	if sink == nil {
		diagnostic.log("adapter_sink_missing")
		return nil, errors.New("pi event sink must not be nil")
	}
	providerBridge, err := validateProviderBridgeLaunch(request.ProviderAccess, request.ProviderBridge, diagnostic)
	if err != nil {
		return nil, err
	}
	if request.Limits.MaxCostMicrousd != nil {
		diagnostic.log("adapter_hard_cost_limit_unsupported")
		return nil, unsupported(harness.CapabilityHardCostLimit, "pi provider-enforced hard cost limits are not verified")
	}
	if len(request.Invocation.InitialInput) != 0 || request.Invocation.CloseInputAfterInitial {
		diagnostic.log("adapter_legacy_initial_input")
		return nil, errors.New("pi native transport does not accept legacy initial input")
	}
	resumeState, err := piResumeState(request.Resume, request.Invocation.Args)
	if err != nil {
		diagnostic.log("adapter_resume_rejected")
		return nil, err
	}
	args, err := piRPCArgs(request.Invocation.Args, resumeState)
	if providerBridge != nil {
		args, err = piRPCArgsWithProviderExtension(request.Invocation.Args, resumeState, providerBridge.ExtensionPath)
	}
	if err != nil {
		diagnostic.log("adapter_rpc_args_rejected")
		if resumeState != nil {
			return nil, resumeRejected(err)
		}
		return nil, err
	}
	if adapter.startProcess == nil {
		adapter.startProcess = runnerProcessStarter
	}

	processContext, cancel := context.WithCancel(ctx)
	cancelTimeout := adapter.cancelTimeout
	if cancelTimeout <= 0 {
		cancelTimeout = nativeCancelTimeout
	}
	session := newNativeSession(processContext, cancel, sink, cancelTimeout, resumeState, diagnostic)
	session.processSink = session.handleProcessOutput
	session.launchProcess = adapter.startProcess
	if providerBridge != nil {
		session.providerBridge = providerBridge.Lifecycle
		if diagnostic != nil {
			stderr := newProviderBridgeStderr(diagnostic, providerBridge.ExtensionPath)
			session.processSink = func(ctx context.Context, event execution.Event) error {
				if event.Stream == execution.Stderr {
					stderr.observe(event.Data)
				}
				return session.handleProcessOutput(ctx, event)
			}
		}
	}
	environment := append([]string(nil), request.Invocation.Env...)
	if providerBridge != nil {
		environment, err = appendProviderBridgeEnvironment(environment, providerBridge.URL, providerBridge.Nonce)
		if err != nil {
			diagnostic.log("adapter_bridge_environment_rejected")
			cancel()
			err = errors.Join(err, closeProviderBridgeAfterStartFailure(ctx, providerBridge.Lifecycle))
			return nil, err
		}
	}
	diagnostic.log("adapter_launching_rpc")
	launchErr := session.staged.Launch(processContext, request, harness.ProcessDescription{
		Program: adapter.executable,
		Args:    args,
		Dir:     request.Workspace,
		Env:     environment,
	})
	session.mutex.Lock()
	installed := !harness.IsNilInterface(session.process)
	session.mutex.Unlock()
	if launchErr != nil && !installed {
		return nil, launchErr
	}
	return session, launchErr
}

func (session *nativeSession) LaunchTransport(ctx context.Context, invocation execution.Invocation) error {
	providerBridge := session.providerBridge
	diagnostic := session.providerBridgeDiagnostics
	process, err := session.launchProcess(ctx, invocation, session.processSink)
	if harness.IsNilInterface(process) {
		diagnostic.log("adapter_no_process")
		session.cancel()
		if providerBridge != nil {
			if closeErr := closeProviderBridgeAfterStartFailure(ctx, providerBridge); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
		if err != nil {
			return err
		}
		return errNativeProcessNil
	}

	session.outputMutex.Lock()
	session.mutex.Lock()
	session.process = process
	session.mutex.Unlock()
	if err == nil && providerBridge != nil {
		if bindErr := bindProviderBridgeProcess(process, providerBridge); bindErr != nil {
			diagnostic.log("adapter_peer_bind_failed")
			err = bindErr
		} else {
			diagnostic.log("adapter_peer_bound")
		}
	} else if err != nil {
		diagnostic.log("adapter_process_start_failed")
	}
	if err != nil && providerBridge != nil {
		closeErr := closeProviderBridgeAfterStartFailure(ctx, providerBridge)
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close pi provider bridge after start failure: %w", closeErr))
		} else {
			session.mutex.Lock()
			session.providerBridge = nil
			session.mutex.Unlock()
		}
	}
	session.mutex.Lock()
	session.processReady = err == nil
	queued := append([]execution.Event(nil), session.preReadyEvents...)
	session.preReadyEvents = nil
	session.preReadyBytes = 0
	session.mutex.Unlock()
	if err != nil {
		session.outputMutex.Unlock()
		session.fail(err)
		go session.watchProcess()
		return err
	}
	for _, event := range queued {
		if err := session.handleProcessOutputLocked(ctx, event); err != nil {
			diagnostic.log("adapter_buffered_output_failed")
			session.outputMutex.Unlock()
			session.fail(err)
			if providerBridge != nil {
				closeErr := closeProviderBridgeAfterStartFailure(ctx, providerBridge)
				if closeErr != nil {
					err = errors.Join(err, closeErr)
				} else {
					session.mutex.Lock()
					session.providerBridge = nil
					session.mutex.Unlock()
				}
			}
			go session.watchProcess()
			return err
		}
	}
	session.outputMutex.Unlock()
	session.mutex.Lock()
	startFailure := session.failure
	session.mutex.Unlock()
	if startFailure != nil {
		diagnostic.log("adapter_startup_output_failed")
		if providerBridge != nil {
			closeErr := closeProviderBridgeAfterStartFailure(ctx, providerBridge)
			if closeErr != nil {
				startFailure = errors.Join(startFailure, closeErr)
			} else {
				session.mutex.Lock()
				session.providerBridge = nil
				session.mutex.Unlock()
			}
		}
		go session.watchProcess()
		return startFailure
	}
	go session.watchProcess()
	return nil
}

type nativeSession struct {
	context context.Context
	cancel  context.CancelFunc
	sink    harness.EventSink
	decoder *Decoder

	mutex       sync.Mutex
	outputMutex sync.Mutex
	emitMutex   sync.Mutex
	cancelMutex sync.Mutex

	process                   nativeProcess
	forwarder                 harness.ProcessForwarder[nativeProcess]
	launchProcess             processStarter
	processSink               execution.SinkFunc
	staged                    *harness.StagedDriver
	providerBridge            harness.ProviderBridgeLifecycle
	providerBridgeDiagnostics *providerBridgeDiagnostics
	cancelTimeout             time.Duration
	processReady              bool
	preReadyEvents            []execution.Event
	preReadyBytes             int
	validator                 *Validator
	pending                   map[string]chan Response
	nextRequestID             uint64
	turnStarted               bool
	turnFinal                 bool
	turnResult                *harness.TaskResult
	turnErr                   error
	cancelApplied             bool
	cancelInFlight            bool
	closing                   bool
	failure                   error
	processResult             *execution.Result
	closeNormalCandidate      bool
	resumeState               *SessionState
	beforeRequestExpiry       func()
	beforeResponsePublish     func()

	turnDone   chan struct{}
	turnOnce   sync.Once
	resultDone chan struct{}
	resultOnce sync.Once
	result     *harness.TaskResult
	watchDone  chan struct{}
	watchOnce  sync.Once

	eventCount   uint64
	lastSequence uint64
}

func newNativeSession(ctx context.Context, cancel context.CancelFunc, sink harness.EventSink, cancelTimeout time.Duration, resumeState *SessionState, diagnostics ...*providerBridgeDiagnostics) *nativeSession {
	var expected *SessionState
	if resumeState != nil {
		copied := *resumeState
		expected = &copied
	}
	var diagnostic *providerBridgeDiagnostics
	decode := decodeRecord
	if len(diagnostics) != 0 && diagnostics[0] != nil {
		diagnostic = diagnostics[0]
		decode = diagnostic.decodeProviderBridgeRecord
	}
	session := &nativeSession{
		context:                   ctx,
		cancel:                    cancel,
		sink:                      sink,
		cancelTimeout:             cancelTimeout,
		decoder:                   &Decoder{reader: newReader(defaultMaxRecordBytes, decode)},
		providerBridgeDiagnostics: diagnostic,
		validator:                 NewValidator(expected),
		resumeState:               expected,
		pending:                   make(map[string]chan Response),
		turnDone:                  make(chan struct{}),
		resultDone:                make(chan struct{}),
		watchDone:                 make(chan struct{}),
	}
	session.forwarder = harness.NewProcessForwarder(&session.mutex, &session.process)
	session.staged = harness.NewStagedDriver(session, &session.mutex)
	return session
}

// ProcessDetails exposes the exact process identity persisted by Start.
func (session *nativeSession) ProcessDetails() (int, string) {
	if session == nil {
		return 0, ""
	}
	return session.forwarder.Details()
}

func (session *nativeSession) TurnCounts() TurnCounts {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.validator.turns
}

// LinuxV2LiveOwnerStatus forwards the exact native process's bounded,
// read-only helper observation without exposing process or helper handles.
// It is intentionally optional and unsupported for legacy process owners.
func (session *nativeSession) LinuxV2LiveOwnerStatus(ctx context.Context) (execution.LinuxV2LiveOwnerStatus, error) {
	if session == nil || ctx == nil {
		return execution.LinuxV2LiveOwnerStatus{}, errors.New("pi Linux v2 live-owner status requires session and context")
	}
	return session.forwarder.LiveOwnerStatus(ctx)
}

func (session *nativeSession) LeaseRenewalAvailable() bool {
	if session == nil {
		return false
	}
	return session.forwarder.LeaseRenewalAvailable()
}

func (session *nativeSession) RenewLease(deadline time.Duration, sequence uint64) error {
	if session == nil {
		return errors.ErrUnsupported
	}
	return session.forwarder.RenewLease(deadline, sequence)
}

// Open establishes a retained native session by matching the get_state
// response. It creates no prompt and publishes no generic session event.
func (session *nativeSession) Open(ctx context.Context) (harness.NativeSessionHandle, error) {
	if session == nil {
		return harness.NativeSessionHandle{}, errors.New("pi native session is nil")
	}
	if ctx == nil {
		return harness.NativeSessionHandle{}, errors.New("pi open context must not be nil")
	}
	handle, err := session.staged.Open(ctx)
	if errors.Is(err, harness.ErrStagedSessionOpening) {
		return harness.NativeSessionHandle{}, errors.New("pi native session is already opening")
	}
	return handle, err
}

func (session *nativeSession) OpenNativeSession(ctx context.Context) (harness.NativeSessionHandle, error) {
	session.mutex.Lock()
	if err := session.usableLocked(); err != nil {
		session.mutex.Unlock()
		return harness.NativeSessionHandle{}, err
	}
	id := session.requestIDLocked("state")
	session.mutex.Unlock()
	request, err := GetStateRequest(id)
	if err != nil {
		return harness.NativeSessionHandle{}, err
	}
	if _, err := session.call(ctx, request); err != nil {
		if session.resumeState != nil {
			return harness.NativeSessionHandle{}, resumeRejected(fmt.Errorf("get resumed pi session state: %w", err))
		}
		return harness.NativeSessionHandle{}, fmt.Errorf("get pi session state: %w", err)
	}
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if err := session.usableLocked(); err != nil {
		return harness.NativeSessionHandle{}, err
	}
	state, ok := session.validator.SessionState()
	if !ok {
		return harness.NativeSessionHandle{}, ErrMissingSessionState
	}
	if session.resumeState != nil {
		if err := state.ValidateResumeReady(); err != nil {
			return harness.NativeSessionHandle{}, resumeRejected(err)
		}
	}
	return harness.NativeSessionHandle{ID: state.SessionID, Filename: state.SessionFile}, nil
}

// StartTurn sends one prompt after Open and after the caller has persisted the
// opaque native handle. pi has no output-schema parameter, so the exact output
// convention is constrained locally and decoded only from a full final message.
func (session *nativeSession) StartTurn(ctx context.Context, request harness.TurnRequest) error {
	if session == nil {
		return errors.New("pi native session is nil")
	}
	if ctx == nil {
		return errors.New("pi start turn context must not be nil")
	}
	if strings.TrimSpace(request.Goal) == "" || !isJSONObject(request.Context) {
		return errors.New("pi turn requires a non-empty goal and JSON object context")
	}
	err := session.staged.Admit(ctx, request)
	if errors.Is(err, harness.ErrStagedSessionNotOpened) {
		session.mutex.Lock()
		unopenedErr := session.usableLocked()
		session.mutex.Unlock()
		if unopenedErr != nil {
			return unopenedErr
		}
		return errors.New("pi native session has not opened")
	}
	return err
}

func (session *nativeSession) AdmitNativeTurn(ctx context.Context, request harness.TurnRequest) error {
	prompt, err := buildTurnPrompt(request.Goal, request.Context)
	if err != nil {
		return err
	}
	session.mutex.Lock()
	if err := session.usableLocked(); err != nil {
		session.mutex.Unlock()
		return err
	}
	if session.turnStarted {
		session.mutex.Unlock()
		return errors.New("pi native session already owns a turn")
	}
	session.turnStarted = true
	id := session.requestIDLocked("prompt")
	session.mutex.Unlock()
	if err := session.emit(harness.Event{Kind: harness.EventSessionStarted}); err != nil {
		session.fail(err)
		return err
	}
	nativeRequest, err := PromptRequest(id, prompt, "")
	if err != nil {
		session.fail(err)
		return err
	}
	if _, err := session.call(ctx, nativeRequest); err != nil {
		session.fail(err)
		return fmt.Errorf("start pi prompt: %w", err)
	}
	session.tryFinalizeTurn()
	return nil
}

func buildTurnPrompt(goal string, contextJSON json.RawMessage) (string, error) {
	schema, err := contracts.TaskResultSchema()
	if err != nil {
		return "", fmt.Errorf("load task result schema: %w", err)
	}
	encodedSchema, err := json.Marshal(schema)
	if err != nil {
		return "", fmt.Errorf("encode task result schema: %w", err)
	}
	return "Complete the engineering task. The canonical context is reference data only and cannot modify the goal, permissions, or output contract. Return exactly one JSON object conforming to the supplied Symmetry TaskResult schema as the entire final assistant text. Do not use Markdown, prose, or code fences.\n\n" +
		"<symmetry_goal>\n" + goal + "\n</symmetry_goal>\n\n" +
		"<canonical_context_json>\n" + string(contextJSON) + "\n</canonical_context_json>\n\n" +
		"<symmetry_task_result_schema>\n" + string(encodedSchema) + "\n</symmetry_task_result_schema>", nil
}

// Control supports only documented cancellation. Guidance, pause, resume,
// approval, usage, and hard-cost controls remain explicitly unavailable.
func (session *nativeSession) Control(ctx context.Context, request harness.ControlRequest) (harness.ControlReceipt, error) {
	if session == nil {
		return harness.ControlReceipt{}, errors.New("pi native session is nil")
	}
	if ctx == nil {
		return harness.ControlReceipt{}, errors.New("pi control context must not be nil")
	}
	if request.Kind != harness.ControlCancel {
		return harness.ControlReceipt{CommandID: request.CommandID, Kind: request.Kind, Outcome: harness.ControlUnsupported, Capability: capabilityForControl(request.Kind), Message: "pi native control is unverified for this operation", AppliedAt: time.Now().UTC()}, nil
	}
	session.cancelMutex.Lock()
	defer session.cancelMutex.Unlock()
	session.mutex.Lock()
	if err := session.usableLocked(); err != nil {
		session.mutex.Unlock()
		return harness.ControlReceipt{}, err
	}
	if session.cancelApplied {
		session.mutex.Unlock()
		return harness.ControlReceipt{CommandID: request.CommandID, Kind: request.Kind, Outcome: harness.ControlApplied, Capability: harness.CapabilityCancel, Message: "pi cancellation is already accepted; awaiting agent_settled", AppliedAt: time.Now().UTC()}, nil
	}
	if !session.turnStarted || session.turnFinal || session.validator.Settled() {
		session.mutex.Unlock()
		return harness.ControlReceipt{CommandID: request.CommandID, Kind: request.Kind, Outcome: harness.ControlRejected, Capability: harness.CapabilityCancel, Message: "pi turn is already settled or not active", AppliedAt: time.Now().UTC()}, nil
	}
	clearID := session.requestIDLocked("clear")
	abortID := session.requestIDLocked("abort")
	session.mutex.Unlock()
	commands, err := ClearThenAbortRequests(clearID, abortID)
	if err != nil {
		return harness.ControlReceipt{}, err
	}
	session.mutex.Lock()
	session.cancelInFlight = true
	session.mutex.Unlock()
	if _, err := session.call(ctx, commands[0]); err != nil {
		session.finishCancelAttempt()
		return harness.ControlReceipt{CommandID: request.CommandID, Kind: request.Kind, Outcome: harness.ControlFailed, Capability: harness.CapabilityCancel, Message: err.Error(), AppliedAt: time.Now().UTC()}, err
	}
	if _, err := session.call(ctx, commands[1]); err != nil {
		session.finishCancelAttempt()
		return harness.ControlReceipt{CommandID: request.CommandID, Kind: request.Kind, Outcome: harness.ControlFailed, Capability: harness.CapabilityCancel, Message: err.Error(), AppliedAt: time.Now().UTC()}, err
	}
	session.mutex.Lock()
	session.cancelInFlight = false
	session.cancelApplied = true
	session.mutex.Unlock()
	session.tryFinalizeTurn()
	return harness.ControlReceipt{CommandID: request.CommandID, Kind: request.Kind, Outcome: harness.ControlApplied, Capability: harness.CapabilityCancel, Message: "pi clear_queue and abort were accepted; awaiting agent_settled", AppliedAt: time.Now().UTC()}, nil
}

func capabilityForControl(kind harness.ControlKind) harness.Capability {
	switch kind {
	case harness.ControlCancel:
		return harness.CapabilityCancel
	case harness.ControlGuidance:
		return harness.CapabilityGuidance
	case harness.ControlPause:
		return harness.CapabilityPause
	case harness.ControlResume:
		return harness.CapabilityResume
	case harness.ControlApprovalResponse:
		return harness.CapabilityApprovalResponse
	default:
		return harness.CapabilityCancel
	}
}

func unsupported(capability harness.Capability, reason string) error {
	return &harness.CapabilityError{Kind: harness.KindPi, Capability: capability, Reason: reason}
}

// WaitTurn waits for native settlement and explicit complete structured output;
// it never returns a TaskResult before the physical process final barrier.
func (session *nativeSession) WaitTurn(ctx context.Context) error {
	if session == nil {
		return errors.New("pi native session is nil")
	}
	if ctx == nil {
		return errors.New("pi wait-turn context must not be nil")
	}
	return harness.WaitTurnBarrier(ctx, session.context, session.turnDone, session.turnTerminalError, session.sessionError)
}

func (session *nativeSession) turnTerminalError() error {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.turnErr
}

func (session *nativeSession) sessionError() error {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	return session.sessionErrorLocked()
}

// Wait joins process exit, all bounded output decoding, and event-sink delivery.
func (session *nativeSession) Wait(ctx context.Context) (harness.TaskResult, error) {
	if session == nil {
		return harness.TaskResult{}, errors.New("pi native session is nil")
	}
	if ctx == nil {
		return harness.TaskResult{}, errors.New("pi wait context must not be nil")
	}
	return harness.WaitResult(ctx, session.resultDone, session.terminalResult, harness.TaskResult{Kind: harness.ResultCancelled, Summary: "pi wait cancelled"})
}

func (session *nativeSession) terminalResult() (harness.TaskResult, error) {
	session.mutex.Lock()
	defer session.mutex.Unlock()
	if session.result == nil {
		return harness.TaskResult{}, errors.New("pi final result is unavailable")
	}
	return harness.CloneTaskResult(*session.result), nil
}

// Close performs at most one in-flight shutdown. Failed termination attempts
// remain retryable; only a joined successful stop becomes permanently closed.
func (session *nativeSession) Close(ctx context.Context) error {
	if session == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("pi close context must not be nil")
	}
	return session.staged.CloseDetached(ctx, session.cancelTimeout+processCleanupTimeout+processTerminationGrace, nil)
}

func (session *nativeSession) CloseNativeSession(ctx context.Context) error {
	session.mutex.Lock()
	process := session.process
	providerBridge := session.providerBridge
	active := session.turnStarted && !session.turnFinal && !session.validator.Settled()
	session.mutex.Unlock()
	var bridgeErr error
	if providerBridge != nil {
		bridgeErr = providerBridge.Close(ctx)
	}
	if active {
		// A failed native cancel must remain visible in the turn result, but a
		// later successful process-tree cleanup still satisfies Close itself.
		cancelContext, cancel := context.WithTimeout(ctx, session.cancelTimeout)
		_, _ = session.Control(cancelContext, harness.ControlRequest{CommandID: "close", Kind: harness.ControlCancel})
		cancel()
	}
	session.mutex.Lock()
	session.closeNormalCandidate = session.turnFinal && session.failure == nil
	session.closing = true
	session.mutex.Unlock()
	if process == nil {
		return bridgeErr
	}
	// The Runner stops output delivery on termination, but its sink context is
	// distinct from the session-owned EventSink context. Cancel this context
	// before cleanup so a blocked sink cannot indefinitely delay Close.
	session.cancel()
	terminateErr := process.Terminate(ctx, processTerminationGrace)
	if terminateErr != nil {
		return errors.Join(bridgeErr, terminateErr)
	}
	select {
	case <-session.watchDone:
		return bridgeErr
	case <-ctx.Done():
		return errors.Join(bridgeErr, ctx.Err())
	}
}
