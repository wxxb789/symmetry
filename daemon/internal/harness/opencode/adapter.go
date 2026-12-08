package opencode

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
)

const (
	defaultReadinessRetryDelay = 50 * time.Millisecond
	defaultTerminationGrace    = 5 * time.Second
	streamReadChunkSize        = 32 * 1024
	maxReadinessLineBytes      = 4096
	// The recorded outcome readback settles with the terminal; the bound only covers a
	// server that answers the terminal frame before its own readback is queryable.
	sessionOutcomeReadbackTimeout  = 30 * time.Second
	sessionOutcomeReadbackInterval = 200 * time.Millisecond
)

var (
	errSessionClosed    = errors.New("opencode native session is closed")
	errTurnUnverified   = fmt.Errorf("%w: OpenCode terminal event semantics are unverified", harness.ErrNativeUnverified)
	errNilNativeProcess = errors.New("opencode native process starter returned a nil process")
	// The recorded 2.4.1 receipts print the bare readiness line; the optional `opencode `
	// form stays accepted for the inline synthetic streams that spell it that way.
	listeningLinePattern = regexp.MustCompile(`^(?:opencode )?server listening on http://127\.0\.0\.1:([1-9][0-9]{0,4})$`)
)

// nativeProcess retains only the shared execution.Runner behavior this adapter
// needs. The API server's stdin is deliberately never used as a control path.
// Linux API verification requires DuplicateLinuxV2Peer to return a launch-
// transferred capability; unsupported process owners fail before request data.
type nativeProcess interface {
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

type api interface {
	Readiness(context.Context, int) error
	CreateSession(context.Context, CreateSessionRequest) (SessionInfo, error)
	Prompt(context.Context, string, PromptRequest) (PromptAdmission, error)
	SessionOutcome(context.Context, string) (SessionState, error)
	Interrupt(context.Context, string) error
	OpenGlobalEvents(context.Context) (io.ReadCloser, error)
}

type apiFactory func(Config) (api, error)

func newAPI(config Config) (api, error) { return NewClient(config) }

type credentialFactory func() (username, password string, err error)

func newCredentials() (string, string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", "", fmt.Errorf("generate OpenCode server password: %w", err)
	}
	return "opencode", base64.RawURLEncoding.EncodeToString(bytes), nil
}

type peerVerifierFactory func(pid int, identity string, peer *linuxV2PeerOwner) ConnectionVerifier

func ownedPeerVerifier(pid int, identity string, peer *linuxV2PeerOwner) ConnectionVerifier {
	if runtime.GOOS == "linux" {
		return func(ctx context.Context, conn net.Conn) error {
			if peer == nil {
				return fmt.Errorf("%w: native Linux OpenCode process has no launch-retained v2 TCP peer capability", errors.ErrUnsupported)
			}
			return peer.verify(ctx, conn)
		}
	}
	return func(ctx context.Context, conn net.Conn) error {
		return platform.VerifyLoopbackTCPPeer(ctx, conn, pid, identity)
	}
}

// linuxV2PeerOwner serializes verifier use against session Close. The verifier
// borrows the pidfd only while the read lock is held; Close owns its duplicate
// and waits for current verification before releasing it.
type linuxV2PeerOwner struct {
	mu     sync.RWMutex
	peer   *execution.LinuxV2Peer
	err    error
	closed bool
}

func newLinuxV2PeerOwner(process nativeProcess, pid int, identity string) *linuxV2PeerOwner {
	owner := &linuxV2PeerOwner{}
	peer, err := process.DuplicateLinuxV2Peer()
	if err != nil {
		owner.err = errors.Join(fmt.Errorf("%w: duplicate native Linux OpenCode v2 TCP peer capability: %v", errors.ErrUnsupported, err), peer.Close())
		return owner
	}
	if peer == nil {
		owner.err = fmt.Errorf("%w: native Linux OpenCode process returned no v2 TCP peer capability", errors.ErrUnsupported)
		return owner
	}
	if peer.PID != pid || peer.Identity != identity || peer.PIDFD == nil || peer.UserNamespace.Device == 0 || peer.UserNamespace.Inode == 0 {
		owner.err = fmt.Errorf("%w: native Linux OpenCode v2 TCP peer capability does not match the launched process", errors.ErrUnsupported)
		_ = peer.Close()
		return owner
	}
	owner.peer = peer
	return owner
}

func (owner *linuxV2PeerOwner) verify(ctx context.Context, conn net.Conn) error {
	owner.mu.RLock()
	defer owner.mu.RUnlock()
	if owner.closed {
		return errors.New("native Linux OpenCode v2 TCP peer capability is closed")
	}
	if owner.err != nil {
		return owner.err
	}
	peer := owner.peer
	if peer == nil {
		return errors.ErrUnsupported
	}
	return platform.VerifyLoopbackTCPPeerV2(ctx, conn, peer.PID, peer.Identity, peer.PIDFD, peer.UserNamespace)
}

func (owner *linuxV2PeerOwner) Close() error {
	if owner == nil {
		return nil
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed {
		return nil
	}
	owner.closed = true
	peer := owner.peer
	owner.peer = nil
	if peer == nil {
		return nil
	}
	return peer.Close()
}

// Adapter is the OpenCode native transport the composition root registers on Windows;
// only the exact tested 2.4.1 blob promotes start/events/cancel.
type Adapter struct {
	executable         string
	runner             CommandRunner
	startProcess       processStarter
	newAPI             apiFactory
	newCredentials     credentialFactory
	newPeerVerifier    peerVerifierFactory
	readinessRetryWait time.Duration
	terminationWait    time.Duration
}

// NewAdapter creates the OpenCode native transport the composition root registers.
// The capability projection promotes it only for the exact tested Windows blob.
func NewAdapter(executables ...string) *Adapter {
	executable := DefaultExecutable
	if len(executables) > 0 && strings.TrimSpace(executables[0]) != "" {
		executable = executables[0]
	}
	return newAdapter(executable, nil, runnerProcessStarter, newAPI, newCredentials, ownedPeerVerifier)
}

// NewAdapterWithRunner supplies deterministic executable probing for tests
// without depending on a host binary.
func NewAdapterWithRunner(executable string, runner CommandRunner) *Adapter {
	if strings.TrimSpace(executable) == "" {
		executable = DefaultExecutable
	}
	return newAdapter(executable, runner, runnerProcessStarter, newAPI, newCredentials, ownedPeerVerifier)
}

func newAdapter(executable string, runner CommandRunner, start processStarter, apiFactory apiFactory, credentials credentialFactory, peerVerifier peerVerifierFactory) *Adapter {
	return &Adapter{
		executable:         executable,
		runner:             runner,
		startProcess:       start,
		newAPI:             apiFactory,
		newCredentials:     credentials,
		newPeerVerifier:    peerVerifier,
		readinessRetryWait: defaultReadinessRetryDelay,
		terminationWait:    defaultTerminationGrace,
	}
}

// Start launches only the daemon-owned HTTP server. It records a process
// identity through execution.Runner before output delivery; Open creates the
// opaque native session and StartTurn admits exactly one prompt.
func (adapter *Adapter) Start(ctx context.Context, request harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	if adapter == nil {
		return nil, errors.New("opencode adapter is nil")
	}
	if ctx == nil {
		return nil, errors.New("opencode start context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request.ProviderAccess != nil {
		return nil, unsupportedCapability(harness.CapabilityProviderAccess, "OpenCode provider broker bridge is not verified")
	}
	if request.Limits.MaxCostMicrousd != nil {
		return nil, unsupportedCapability(harness.CapabilityHardCostLimit, "OpenCode provider-enforced hard cost limit is not verified")
	}
	if request.Resume != nil {
		return nil, unsupportedCapability(harness.CapabilityResume, "OpenCode native resume is not verified")
	}
	// ModelProfile is the daemon-validated admission alias (admission.model_profile
	// must equal runtime.agent_profile); this transport selects no native model.
	if len(request.Invocation.Args) != 0 {
		return nil, errors.New("opencode native transport does not accept invocation arguments")
	}
	if strings.TrimSpace(request.Workspace) == "" || !filepath.IsAbs(request.Workspace) {
		return nil, errors.New("opencode workspace must be an absolute path")
	}
	if sink == nil {
		return nil, errors.New("opencode event sink must not be nil")
	}
	if len(request.Invocation.InitialInput) != 0 || request.Invocation.CloseInputAfterInitial {
		return nil, errors.New("opencode native transport does not accept legacy initial input")
	}
	if adapter.startProcess == nil || adapter.newAPI == nil || adapter.newCredentials == nil || adapter.newPeerVerifier == nil {
		return nil, errors.New("opencode adapter dependencies are incomplete")
	}
	username, password, err := adapter.newCredentials()
	if err != nil {
		return nil, err
	}
	sessionContext, cancel := context.WithCancel(ctx)
	eventContext, cancelEvents := context.WithCancel(ctx)
	session := newNativeSession(sessionContext, cancel, eventContext, cancelEvents, sink, request.Workspace, adapter.newAPI, username, password, adapter.newPeerVerifier, adapter.readinessRetryWait, adapter.terminationWait)
	invocation := execution.Invocation{
		Program:                            adapter.executable,
		Args:                               []string{"serve", "--hostname", "127.0.0.1", "--port", "0"},
		Dir:                                request.Workspace,
		Env:                                appendCredentialEnvironment(request.Invocation.Env, username, password),
		InitialLeaseDeadline:               request.Invocation.InitialLeaseDeadline,
		InitialLeaseDeadlineAt:             request.Invocation.InitialLeaseDeadlineAt,
		InitialLeaseSequence:               request.Invocation.InitialLeaseSequence,
		PrepareSupervisorHandoff:           request.Invocation.PrepareSupervisorHandoff,
		BindSupervisorHandoff:              request.Invocation.BindSupervisorHandoff,
		CommitSupervisorHandoff:            request.Invocation.CommitSupervisorHandoff,
		RecordSupervisorHandoffStopReceipt: request.Invocation.RecordSupervisorHandoffStopReceipt,
		ClearSupervisorHandoff:             request.Invocation.ClearSupervisorHandoff,
		PersistProcessWithAuthority:        request.Invocation.PersistProcessWithAuthority,
		PersistProcess:                     request.PersistProcess,
		PersistProcessAuthority:            request.PersistProcessAuthority,
		PersistContainmentStopReceipt:      request.PersistContainmentStopReceipt,
		PersistContainmentUnproven:         request.Invocation.PersistContainmentUnproven,
		LinuxV2Required:                    request.Invocation.LinuxV2Required,
		LinuxV2:                            request.Invocation.LinuxV2,
	}
	process, err := adapter.startProcess(sessionContext, invocation, execution.SinkFunc(session.handleProcessOutput))
	if harness.IsNilInterface(process) {
		cancelEvents()
		cancel()
		if err != nil {
			return nil, fmt.Errorf("start OpenCode serve: %w", err)
		}
		return nil, errNilNativeProcess
	}
	session.mu.Lock()
	session.process = process
	if err != nil {
		err = fmt.Errorf("start OpenCode serve: %w", err)
		session.openErr = err
	}
	session.mu.Unlock()
	go session.watchProcess(process)
	return session, err
}

func unsupportedCapability(capability harness.Capability, reason string) error {
	return &harness.CapabilityError{Kind: harness.KindOpenCode, Capability: capability, Reason: reason}
}

func appendCredentialEnvironment(environment []string, username, password string) []string {
	result := make([]string, 0, len(environment)+2)
	for _, entry := range environment {
		key, _, found := strings.Cut(entry, "=")
		if found && (strings.EqualFold(key, "OPENCODE_SERVER_USERNAME") || strings.EqualFold(key, "OPENCODE_SERVER_PASSWORD")) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, "OPENCODE_SERVER_USERNAME="+username, "OPENCODE_SERVER_PASSWORD="+password)
}

type openAttempt struct {
	done   chan struct{}
	handle harness.NativeSessionHandle
	err    error
}

type interruptAttempt struct {
	done chan struct{}
	err  error
}

type nativeSession struct {
	context      context.Context
	cancel       context.CancelFunc
	eventContext context.Context
	cancelEvents context.CancelFunc
	sink         harness.EventSink

	workspace          string
	newAPI             apiFactory
	username           string
	password           string
	newPeerVerifier    peerVerifierFactory
	client             api
	readinessRetryWait time.Duration
	terminationWait    time.Duration

	mu              sync.Mutex
	process         nativeProcess
	forwarder       harness.ProcessForwarder[nativeProcess]
	peerOwner       *linuxV2PeerOwner
	readinessBuffer []byte
	listeningPort   int
	readinessErr    error
	readinessDone   chan struct{}
	readinessOnce   sync.Once
	opened          bool
	closed          bool
	openAttempt     *openAttempt
	openErr         error
	handle          harness.NativeSessionHandle
	turnStarted     bool
	turnStarting    bool
	turnErr         error
	turnCancel      context.CancelFunc
	turnAttemptDone chan struct{}
	turnDone        chan struct{}
	turnSettled     bool
	turnSettledErr  error
	turnOutcome     string
	stream          *streamHandle
	streamDone      chan struct{}
	streamErr       error
	sinkErr         error
	eventCount      uint64
	lastSequence    uint64
	processResult   execution.Result
	processDone     chan struct{}
	processDoneOnce sync.Once
	emitMu          sync.Mutex

	interruptMu        sync.Mutex
	interruptAttempt   *interruptAttempt
	interruptSucceeded bool
	closeGate          harness.CloseGate
}

func newNativeSession(ctx context.Context, cancel context.CancelFunc, eventContext context.Context, cancelEvents context.CancelFunc, sink harness.EventSink, workspace string, newAPI apiFactory, username, password string, peerVerifier peerVerifierFactory, readinessRetryWait, terminationWait time.Duration) *nativeSession {
	session := &nativeSession{
		context:            ctx,
		cancel:             cancel,
		eventContext:       eventContext,
		cancelEvents:       cancelEvents,
		sink:               sink,
		workspace:          workspace,
		newAPI:             newAPI,
		username:           username,
		password:           password,
		newPeerVerifier:    peerVerifier,
		readinessRetryWait: readinessRetryWait,
		terminationWait:    terminationWait,
		readinessDone:      make(chan struct{}),
		processDone:        make(chan struct{}),
	}
	session.forwarder = harness.NewProcessForwarder(&session.mu, &session.process)
	return session
}

func (session *nativeSession) ProcessDetails() (int, string) {
	if session == nil {
		return 0, ""
	}
	return session.forwarder.Details()
}

// LinuxV2LiveOwnerStatus forwards the exact native process's bounded,
// read-only helper observation without exposing process or helper handles.
// It is intentionally optional and unsupported for legacy process owners.
func (session *nativeSession) LinuxV2LiveOwnerStatus(ctx context.Context) (execution.LinuxV2LiveOwnerStatus, error) {
	if session == nil || ctx == nil {
		return execution.LinuxV2LiveOwnerStatus{}, errors.New("OpenCode Linux v2 live-owner status requires session and context")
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

// Open establishes authenticated readiness and persists the server-returned
// native session identity before any turn can be admitted.
func (session *nativeSession) Open(ctx context.Context) (harness.NativeSessionHandle, error) {
	if session == nil {
		return harness.NativeSessionHandle{}, errors.New("opencode native session is nil")
	}
	if ctx == nil {
		return harness.NativeSessionHandle{}, errors.New("opencode open context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return harness.NativeSessionHandle{}, err
	}
	session.mu.Lock()
	if session.openErr != nil {
		err := session.openErr
		session.mu.Unlock()
		return harness.NativeSessionHandle{}, err
	}
	if session.closed {
		session.mu.Unlock()
		return harness.NativeSessionHandle{}, errSessionClosed
	}
	if session.opened {
		handle := session.handle
		session.mu.Unlock()
		return handle, nil
	}
	if attempt := session.openAttempt; attempt != nil {
		session.mu.Unlock()
		select {
		case <-attempt.done:
			return attempt.handle, attempt.err
		case <-ctx.Done():
			return harness.NativeSessionHandle{}, ctx.Err()
		}
	}
	attempt := &openAttempt{done: make(chan struct{})}
	session.openAttempt = attempt
	session.mu.Unlock()

	handle, err := session.openOnce(ctx)
	if err != nil {
		cleanupContext, cancel := context.WithTimeout(context.Background(), session.terminationGrace()*2)
		cleanupErr := session.Close(cleanupContext)
		cancel()
		if cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}
	session.mu.Lock()
	if err == nil && session.closed {
		err = errSessionClosed
		handle = harness.NativeSessionHandle{}
	}
	attempt.handle = handle
	attempt.err = err
	if err == nil {
		session.opened = true
		session.handle = handle
	} else {
		session.openErr = err
	}
	if session.openAttempt == attempt {
		session.openAttempt = nil
	}
	close(attempt.done)
	session.mu.Unlock()
	return handle, err
}

func (session *nativeSession) openOnce(ctx context.Context) (harness.NativeSessionHandle, error) {
	client, serverPID, err := session.clientForOwnedServer(ctx)
	if err != nil {
		return harness.NativeSessionHandle{}, err
	}
	if err := session.waitForReadinessIdentity(ctx, client, serverPID); err != nil {
		return harness.NativeSessionHandle{}, err
	}
	info, err := client.CreateSession(ctx, CreateSessionRequest{ID: randomID("ses_"), Location: SessionLocation{Directory: session.workspace}})
	if err != nil {
		return harness.NativeSessionHandle{}, fmt.Errorf("create OpenCode session: %w", err)
	}
	session.mu.Lock()
	closed := session.closed
	session.mu.Unlock()
	if closed {
		return harness.NativeSessionHandle{}, errSessionClosed
	}
	return harness.NativeSessionHandle{ID: info.ID}, nil
}

func (session *nativeSession) clientForOwnedServer(ctx context.Context) (api, int, error) {
	if err := session.waitForReadiness(ctx); err != nil {
		return nil, 0, err
	}
	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return nil, 0, errSessionClosed
	}
	if session.client != nil {
		client := session.client
		pid, _ := session.forwarder.DetailsLocked()
		session.mu.Unlock()
		return client, pid, nil
	}
	process := session.process
	port := session.listeningPort
	newAPI := session.newAPI
	verifierFactory := session.newPeerVerifier
	username, password := session.username, session.password
	session.mu.Unlock()
	if process == nil || port <= 0 || newAPI == nil || verifierFactory == nil {
		return nil, 0, ErrPeerOwnership
	}
	pid, identity := process.ProcessDetails()
	if pid <= 0 || strings.TrimSpace(identity) == "" {
		return nil, 0, ErrPeerOwnership
	}
	var peerOwner *linuxV2PeerOwner
	if runtime.GOOS == "linux" {
		peerOwner = newLinuxV2PeerOwner(process, pid, identity)
	}
	verifier := verifierFactory(pid, identity, peerOwner)
	if verifier == nil {
		if peerOwner != nil {
			_ = peerOwner.Close()
		}
		return nil, 0, ErrPeerOwnership
	}
	client, err := newAPI(Config{
		BaseURL:          "http://127.0.0.1:" + strconv.Itoa(port),
		Username:         username,
		Password:         password,
		VerifyConnection: verifier,
	})
	if err != nil {
		if peerOwner != nil {
			err = errors.Join(err, peerOwner.Close())
		}
		return nil, 0, fmt.Errorf("configure verified OpenCode local API: %w", err)
	}
	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		if peerOwner != nil {
			_ = peerOwner.Close()
		}
		return nil, 0, errSessionClosed
	}
	session.client = client
	session.peerOwner = peerOwner
	session.mu.Unlock()
	return client, pid, nil
}

func (session *nativeSession) waitForReadiness(ctx context.Context) error {
	select {
	case <-session.readinessDone:
		session.mu.Lock()
		port, err := session.listeningPort, session.readinessErr
		session.mu.Unlock()
		if err != nil {
			return err
		}
		if port <= 0 {
			return ErrPeerOwnership
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-session.context.Done():
		return errSessionClosed
	}
}

// waitForReadinessIdentity retries the /api/info identity boundary until the server
// answers as the launched process, or the caller's context ends.
func (session *nativeSession) waitForReadinessIdentity(ctx context.Context, client api, serverPID int) error {
	for {
		err := client.Readiness(ctx, serverPID)
		if err == nil {
			return nil
		}
		if !retryableReadinessError(err) {
			return fmt.Errorf("check OpenCode readiness identity: %w", err)
		}
		wait := session.readinessRetryWait
		if wait <= 0 {
			wait = defaultReadinessRetryDelay
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("check OpenCode readiness identity: %w", ctx.Err())
		case <-session.context.Done():
			timer.Stop()
			return errSessionClosed
		case <-timer.C:
		}
	}
}

// retryableReadinessError retries only a listening-but-not-ready API and an
// unanswered transport; any decoded identity or protocol refusal is terminal.
func retryableReadinessError(err error) bool {
	if errors.Is(err, ErrNotReady) {
		return true
	}
	for _, terminal := range []error{ErrPeerOwnership, ErrInvalidConfig, ErrUnexpectedStatus, ErrMalformedResponse, ErrInvalidIdentity, ErrResponseTooLarge} {
		if errors.Is(err, terminal) {
			return false
		}
	}
	return true
}

func randomID(prefix string) string {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		// This fallback preserves opaque uniqueness enough to fail closed at the
		// server boundary instead of ever fabricating a successful session.
		return prefix + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(bytes)
}
