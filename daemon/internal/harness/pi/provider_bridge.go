package pi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

const (
	providerBridgePath                    = "/v1/actions"
	providerBridgeNonceHeader             = "X-Symmetry-Bridge-Nonce"
	providerBridgeMaxBodyBytes            = 64 << 10
	providerBridgeMaxResponseBytes        = 64 << 10
	providerBridgeMaxReplayEntries        = 256
	providerBridgeMaxActiveExecutions     = 32
	providerBridgeMaxReplayWaiters        = 64
	providerBridgeMaxRunIDBytes           = 256
	providerBridgeMaxResourceIDBytes      = 256
	providerBridgeMaxActionKeyBytes       = 256
	providerBridgeMaxFailureCodeBytes     = 256
	providerBridgeDefaultExecutionTimeout = 30 * time.Second
	providerBridgeMaxExecutionTimeout     = 5 * time.Minute
	providerBridgeCloseTimeout            = 5 * time.Second
	providerBridgeReadTimeout             = 15 * time.Second
	providerBridgeWriteTimeout            = 15 * time.Second
	providerBridgeIdleTimeout             = 30 * time.Second
	providerBridgeMaxHeaderBytes          = 32 << 10
	providerBridgePeerVerificationTimeout = 5 * time.Second
)

var (
	errProviderBridgeClosed               = errors.New("provider bridge is closed")
	errProviderBridgeNotStarted           = errors.New("provider bridge is not started")
	errProviderBridgeAlreadyStarted       = errors.New("provider bridge is already started")
	errProviderBridgeStartInProgress      = errors.New("provider bridge start is already in progress")
	errProviderBridgeServeFailed          = errors.New("provider bridge Serve failed")
	errProviderBridgeInvalidOptions       = errors.New("provider bridge options are invalid")
	errProviderBridgeReplayCapacity       = errors.New("provider bridge replay capacity is exhausted")
	errProviderBridgeExecutionCapacity    = errors.New("provider bridge execution capacity is exhausted")
	errProviderBridgeReplayWaiterCapacity = errors.New("provider bridge replay waiter capacity is exhausted")
	errProviderBridgeExecutionUnproven    = errors.New("provider bridge execution shutdown is unproven")
	errProviderBridgePeerNotBound         = errors.New("provider bridge process identity is not bound")
	errProviderBridgePeerAlreadyBound     = errors.New("provider bridge process identity is already bound")
	errProviderBridgeConflict             = errors.New("provider bridge idempotency conflict")

	errProviderBridgeConnectionUnavailable  = errors.New("provider bridge connection identity is unavailable")
	errProviderBridgeLinuxV2PeerUnavailable = fmt.Errorf("%w: Linux provider bridge peer has no launch-retained v2 TCP capability", errors.ErrUnsupported)
)

type providerBridgeDiagnosticsKey struct{}

type providerBridgeDiagnostics struct {
	runDigest  [sha256.Size]byte
	generation int64
}

// WithProviderBridgeDiagnostics enables stderr tracing for the Pi provider-action witness only.
func WithProviderBridgeDiagnostics(ctx context.Context, runID string, generation int64) context.Context {
	return context.WithValue(ctx, providerBridgeDiagnosticsKey{}, &providerBridgeDiagnostics{
		runDigest: sha256.Sum256([]byte(runID)), generation: generation,
	})
}

// ProviderBridgeDiagnosticsEnabled reports whether the witness opted in to tracing.
func ProviderBridgeDiagnosticsEnabled(ctx context.Context) bool {
	return providerBridgeDiagnosticsFromContext(ctx) != nil
}

// LogProviderBridgeDecision writes a fixed, code-owned decision. Never pass native text or raw errors here.
func LogProviderBridgeDecision(ctx context.Context, decision string) {
	if diagnostic := providerBridgeDiagnosticsFromContext(ctx); diagnostic != nil {
		diagnostic.log(decision)
	}
}

func providerBridgeDiagnosticsFromContext(ctx context.Context) *providerBridgeDiagnostics {
	if ctx == nil {
		return nil
	}
	diagnostic, _ := ctx.Value(providerBridgeDiagnosticsKey{}).(*providerBridgeDiagnostics)
	return diagnostic
}

func (diagnostic *providerBridgeDiagnostics) log(decision string) {
	if diagnostic != nil {
		fmt.Fprintf(os.Stderr, "Pi provider bridge: %s run_id_sha256=%x generation=%d\n", decision, diagnostic.runDigest, diagnostic.generation)
	}
}

// ProviderBridgeOutcome is the executor's conclusive classification. Unknown
// is intentionally terminal for this in-memory foundation: it is replayed and
// never dispatched a second time.
type ProviderBridgeOutcome string

const (
	ProviderBridgeOutcomeSucceeded ProviderBridgeOutcome = "succeeded"
	ProviderBridgeOutcomeFailed    ProviderBridgeOutcome = "failed"
	ProviderBridgeOutcomeUnknown   ProviderBridgeOutcome = "unknown"
)

// ProviderBridgeOptions configures the daemon-owned, session-local bridge.
// This first slice deliberately has no token, Control URL, or provider
// credential. It is not wired into Pi capability advertisement yet.
type ProviderBridgeOptions struct {
	RunID               string
	Grants              []protocol.ProviderGrant
	Execute             ExecuteProviderAction
	ExecutionTimeout    time.Duration
	RequirePeerIdentity bool
}

// ExecuteProviderAction is the narrow local seam used by the bridge. The
// action_id is derived by the bridge; callers cannot supply or replace it.
type ExecuteProviderAction func(context.Context, string, ProviderBridgeRequest) (ProviderBridgeResponse, error)

// ProviderBridgeRequest is the validated action delivered to the executor.
type ProviderBridgeRequest struct {
	ResourceID string          `json:"resource_id"`
	Operation  string          `json:"operation"`
	ActionKey  string          `json:"action_key"`
	Input      json.RawMessage `json:"input"`
}

// ProviderBridgeResponse is the executor result retained for exact replay.
// Result is opaque validated JSON; the bridge does not invent provider error
// semantics or retry an unknown external effect.
type ProviderBridgeResponse struct {
	Outcome     ProviderBridgeOutcome `json:"outcome"`
	Result      json.RawMessage       `json:"result,omitempty"`
	FailureCode string                `json:"failure_code,omitempty"`
}

// ProviderBridgeEndpoint is the local URL and per-session nonce required by a
// future daemon-owned native extension. The URL is always numeric IPv4
// loopback and already contains the bridge route.
type ProviderBridgeEndpoint struct {
	URL   string `json:"url"`
	Nonce string `json:"nonce"`
}

// ProviderBridge is an in-memory, bounded local protocol foundation. Its
// replay table is deliberately not durable and must not be advertised as
// ProviderAccess until later Pi wiring adds a durable run journal mapping and
// verifies the native process peer identity, lease/fence ownership, and
// Control-owned input normalization. A callback that ignores the bridge-owned
// cancellation cannot be claimed clean: Close returns an explicit unproven
// shutdown error until that callback exits.
type ProviderBridge struct {
	mu sync.Mutex
	// peerMu pins an owned v2 pidfd through verification. Close takes the
	// exclusive lock before releasing it, so the verifier never borrows a
	// descriptor concurrently with Close.
	peerMu     sync.RWMutex
	peerClosed bool

	runID               string
	grants              map[string]map[string]struct{}
	execute             ExecuteProviderAction
	replay              map[string]*providerBridgeReplayEntry
	executionTimeout    time.Duration
	lifetimeCtx         context.Context
	cancelLifetime      context.CancelFunc
	activeExecutions    int
	executionDone       chan struct{}
	replayWaiters       int
	requirePeerIdentity bool
	peerPID             int
	peerIdentity        string
	linuxV2Peer         *execution.LinuxV2Peer
	// onReplayWait is a package-local synchronization seam used only by the
	// deterministic single-flight tests; production construction leaves it nil.
	onReplayWait func()

	starting  bool
	started   bool
	closed    bool
	nonce     string
	endpoint  ProviderBridgeEndpoint
	server    *http.Server
	listener  net.Listener
	serveDone chan struct{}
	serveErr  error
	// Set once before the HTTP server is published; request handlers do not look up the gate.
	diagnostics *providerBridgeDiagnostics

	closeDone chan struct{}
	closeErr  error
	// closeFinalErr is the non-execution portion retained while a bounded close
	// waits for an executor to finish.
	closeFinalErr          error
	closeExecutionUnproven bool
}

type providerBridgeReplayEntry struct {
	actionKey string
	canonical []byte
	done      chan struct{}
	response  ProviderBridgeResponse
	err       error
}

type providerBridgeConnectionContextKey struct{}

// NewProviderBridge validates and copies its grants. It creates no listener
// and cannot expose ProviderAccess by itself.
func NewProviderBridge(options ProviderBridgeOptions) (*ProviderBridge, error) {
	if err := validateProviderBridgeOptions(options); err != nil {
		return nil, err
	}
	lifetimeContext, cancelLifetime := context.WithCancel(context.Background())

	grants := make(map[string]map[string]struct{}, len(options.Grants))
	for _, grant := range options.Grants {
		operations := make(map[string]struct{}, len(grant.Operations))
		for _, operation := range grant.Operations {
			operations[operation] = struct{}{}
		}
		grants[grant.ResourceID] = operations
	}

	return &ProviderBridge{
		runID:               options.RunID,
		grants:              grants,
		execute:             options.Execute,
		executionTimeout:    normalizedProviderBridgeExecutionTimeout(options.ExecutionTimeout),
		lifetimeCtx:         lifetimeContext,
		cancelLifetime:      cancelLifetime,
		replay:              make(map[string]*providerBridgeReplayEntry),
		executionDone:       closedProviderBridgeChannel(),
		closeDone:           make(chan struct{}),
		requirePeerIdentity: options.RequirePeerIdentity,
	}, nil
}

func (bridge *ProviderBridge) requirePeerBindingOpen() error {
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if bridge.closed {
		return errProviderBridgeClosed
	}
	if !bridge.requirePeerIdentity {
		return errors.New("provider bridge peer identity is not required")
	}
	return nil
}

// BindProcess retains the legacy v1 process identity binding for Windows.
// Linux native bridges must use BindLinuxV2Process with the launch-retained
// peer capability; this method fails unsupported there.
func (bridge *ProviderBridge) BindProcess(pid int, identity string) error {
	if bridge == nil || pid <= 0 || validateBridgeString(identity, 4096, false) != nil {
		return errors.New("provider bridge process identity is invalid")
	}
	if runtime.GOOS == "linux" {
		return fmt.Errorf("%w: Linux provider bridge binding requires the launch-retained v2 TCP peer capability", errors.ErrUnsupported)
	}
	if err := bridge.requirePeerBindingOpen(); err != nil {
		return err
	}
	bridge.peerMu.Lock()
	defer bridge.peerMu.Unlock()
	if bridge.peerClosed {
		return errProviderBridgeClosed
	}
	if bridge.peerPID != 0 || bridge.peerIdentity != "" {
		if bridge.peerPID == pid && bridge.peerIdentity == identity {
			return nil
		}
		return errProviderBridgePeerAlreadyBound
	}
	bridge.peerPID = pid
	bridge.peerIdentity = identity
	return nil
}

// BindLinuxV2Process transfers ownership of the caller's cloned launch-retained
// pidfd to the bridge. The bridge closes it when the bridge closes.
func (bridge *ProviderBridge) BindLinuxV2Process(peer *execution.LinuxV2Peer) error {
	if bridge == nil || peer == nil || peer.PID <= 0 || validateBridgeString(peer.Identity, 4096, false) != nil || peer.PIDFD == nil || peer.UserNamespace.Device == 0 || peer.UserNamespace.Inode == 0 {
		return errors.New("provider bridge v2 process capability is invalid")
	}
	if err := bridge.requirePeerBindingOpen(); err != nil {
		return err
	}
	bridge.peerMu.Lock()
	defer bridge.peerMu.Unlock()
	if bridge.peerClosed {
		return errProviderBridgeClosed
	}
	if bridge.peerPID != 0 || bridge.peerIdentity != "" || bridge.linuxV2Peer != nil {
		if bridge.linuxV2Peer == peer {
			return nil
		}
		return errProviderBridgePeerAlreadyBound
	}
	bridge.peerPID = peer.PID
	bridge.peerIdentity = peer.Identity
	bridge.linuxV2Peer = peer
	return nil
}

func (bridge *ProviderBridge) closePeer() error {
	bridge.peerMu.Lock()
	defer bridge.peerMu.Unlock()
	bridge.peerClosed = true
	peer := bridge.linuxV2Peer
	bridge.linuxV2Peer = nil
	if peer == nil {
		return nil
	}
	return peer.Close()
}

func (bridge *ProviderBridge) verifyRequestPeer(ctx context.Context) error {
	if !bridge.requirePeerIdentity {
		return nil
	}
	bridge.peerMu.RLock()
	defer bridge.peerMu.RUnlock()
	if bridge.peerClosed {
		return errProviderBridgeClosed
	}
	pid := bridge.peerPID
	identity := bridge.peerIdentity
	if pid <= 0 || identity == "" {
		return errProviderBridgePeerNotBound
	}
	connection, ok := ctx.Value(providerBridgeConnectionContextKey{}).(net.Conn)
	if !ok || connection == nil {
		return errProviderBridgeConnectionUnavailable
	}
	verificationContext, cancel := context.WithTimeout(ctx, providerBridgePeerVerificationTimeout)
	defer cancel()
	if runtime.GOOS == "linux" {
		peer := bridge.linuxV2Peer
		if peer == nil {
			return errProviderBridgeLinuxV2PeerUnavailable
		}
		return platform.VerifyLoopbackTCPPeerV2(verificationContext, connection, peer.PID, peer.Identity, peer.PIDFD, peer.UserNamespace)
	}
	return platform.VerifyLoopbackTCPPeer(verificationContext, connection, pid, identity)
}

func normalizedProviderBridgeExecutionTimeout(timeout time.Duration) time.Duration {
	if timeout == 0 {
		return providerBridgeDefaultExecutionTimeout
	}
	return timeout
}

func closedProviderBridgeChannel() chan struct{} {
	channel := make(chan struct{})
	close(channel)
	return channel
}

// Start binds only numeric IPv4 loopback. The supplied context bounds the
// listener setup; it does not turn into a lifetime context for the server.
func (bridge *ProviderBridge) Start(ctx context.Context) (ProviderBridgeEndpoint, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	bridge.mu.Lock()
	if bridge.closed {
		bridge.mu.Unlock()
		return ProviderBridgeEndpoint{}, errProviderBridgeClosed
	}
	if bridge.serveErr != nil {
		bridge.mu.Unlock()
		return ProviderBridgeEndpoint{}, errProviderBridgeServeFailed
	}
	if bridge.started {
		bridge.mu.Unlock()
		return ProviderBridgeEndpoint{}, errProviderBridgeAlreadyStarted
	}
	if bridge.starting {
		bridge.mu.Unlock()
		return ProviderBridgeEndpoint{}, errProviderBridgeStartInProgress
	}
	bridge.starting = true
	bridge.mu.Unlock()

	nonceBytes := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, nonceBytes); err != nil {
		bridge.finishFailedStart()
		return ProviderBridgeEndpoint{}, errors.New("generate provider bridge nonce")
	}
	if err := ctx.Err(); err != nil {
		bridge.finishFailedStart()
		return ProviderBridgeEndpoint{}, err
	}
	nonce := hex.EncodeToString(nonceBytes)

	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		bridge.finishFailedStart()
		if ctx.Err() != nil {
			return ProviderBridgeEndpoint{}, ctx.Err()
		}
		return ProviderBridgeEndpoint{}, errors.New("listen on provider bridge loopback")
	}
	if err := ctx.Err(); err != nil {
		_ = listener.Close()
		bridge.finishFailedStart()
		return ProviderBridgeEndpoint{}, err
	}

	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || address.IP == nil || !address.IP.Equal(net.IPv4(127, 0, 0, 1)) || address.Port <= 0 {
		_ = listener.Close()
		bridge.finishFailedStart()
		return ProviderBridgeEndpoint{}, errors.New("provider bridge listener is not numeric IPv4 loopback")
	}

	server := &http.Server{
		Handler: http.HandlerFunc(bridge.serveHTTP),
		ConnContext: func(ctx context.Context, connection net.Conn) context.Context {
			return context.WithValue(ctx, providerBridgeConnectionContextKey{}, connection)
		},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       providerBridgeReadTimeout,
		WriteTimeout:      providerBridgeWriteTimeout,
		IdleTimeout:       providerBridgeIdleTimeout,
		MaxHeaderBytes:    providerBridgeMaxHeaderBytes,
	}
	diagnostic := providerBridgeDiagnosticsFromContext(ctx)
	serveDone := make(chan struct{})
	endpoint := ProviderBridgeEndpoint{
		URL:   fmt.Sprintf("http://127.0.0.1:%d%s", address.Port, providerBridgePath),
		Nonce: nonce,
	}

	bridge.mu.Lock()
	if bridge.closed {
		bridge.starting = false
		bridge.mu.Unlock()
		_ = listener.Close()
		return ProviderBridgeEndpoint{}, errProviderBridgeClosed
	}
	bridge.listener = listener
	bridge.server = server
	bridge.nonce = nonce
	bridge.endpoint = endpoint
	bridge.serveDone = serveDone
	bridge.diagnostics = diagnostic
	bridge.started = true
	bridge.starting = false
	bridge.mu.Unlock()

	go func() {
		serveErr := server.Serve(listener)
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		bridge.mu.Lock()
		bridge.serveErr = serveErr
		if serveErr != nil {
			bridge.started = false
			bridge.cancelLifetime()
		}
		close(serveDone)
		bridge.mu.Unlock()
	}()
	return endpoint, nil
}

// Close stops accepting requests and bounds server shutdown. Repeated calls
// replay the completed shutdown result; an execution-unproven result is
// provisional until all executor goroutines have exited. A caller with a
// canceled context may stop waiting without creating a second shutdown owner.
func (bridge *ProviderBridge) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	bridge.mu.Lock()
	if !bridge.closed {
		bridge.closed = true
		server := bridge.server
		serveDone := bridge.serveDone
		cancelLifetime := bridge.cancelLifetime
		bridge.mu.Unlock()
		peerErr := bridge.closePeer()
		if server == nil {
			cancelLifetime()
			bridge.mu.Lock()
			bridge.closeErr = peerErr
			bridge.closeFinalErr = peerErr
			bridge.closeExecutionUnproven = false
			close(bridge.closeDone)
			bridge.mu.Unlock()
			return peerErr
		}

		cancelLifetime()
		shutdownErr, executionUnproven := bridge.shutdownServer(ctx, server, serveDone)
		shutdownErr = errors.Join(shutdownErr, peerErr)
		firstCloseErr := shutdownErr
		if executionUnproven {
			firstCloseErr = errors.Join(firstCloseErr, errProviderBridgeExecutionUnproven)
		}
		bridge.mu.Lock()
		bridge.closeFinalErr = shutdownErr
		bridge.closeErr = firstCloseErr
		bridge.closeExecutionUnproven = executionUnproven
		bridge.refreshProviderBridgeCloseResultLocked()
		close(bridge.closeDone)
		bridge.mu.Unlock()
		return firstCloseErr
	}
	done := bridge.closeDone
	bridge.mu.Unlock()

	select {
	case <-done:
		bridge.mu.Lock()
		bridge.refreshProviderBridgeCloseResultLocked()
		err := bridge.closeErr
		bridge.mu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (bridge *ProviderBridge) shutdownServer(ctx context.Context, server *http.Server, serveDone <-chan struct{}) (error, bool) {
	shutdownContext, cancel := providerBridgeCloseContext(ctx)
	defer cancel()

	var shutdownErrors []error
	executionUnproven := false
	if err := server.Shutdown(shutdownContext); err != nil {
		shutdownErrors = append(shutdownErrors, err)
		_ = server.Close()
	}
	if serveDone != nil {
		select {
		case <-serveDone:
		case <-shutdownContext.Done():
			_ = server.Close()
			shutdownErrors = append(shutdownErrors, shutdownContext.Err())
		}
	}
	if err := bridge.waitForExecutions(shutdownContext); err != nil {
		if errors.Is(err, errProviderBridgeExecutionUnproven) {
			executionUnproven = true
		} else {
			shutdownErrors = append(shutdownErrors, err)
		}
	}

	bridge.mu.Lock()
	serveErr := bridge.serveErr
	bridge.mu.Unlock()
	if serveErr != nil {
		shutdownErrors = append(shutdownErrors, serveErr)
	}
	return errors.Join(shutdownErrors...), executionUnproven
}

func (bridge *ProviderBridge) refreshProviderBridgeCloseResultLocked() {
	if bridge.closeExecutionUnproven && bridge.activeExecutions == 0 {
		bridge.closeErr = bridge.closeFinalErr
		bridge.closeExecutionUnproven = false
	}
}

func providerBridgeCloseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(providerBridgeCloseTimeout)
	if existingDeadline, ok := ctx.Deadline(); ok && existingDeadline.Before(deadline) {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline)
}

func (bridge *ProviderBridge) waitForExecutions(ctx context.Context) error {
	bridge.mu.Lock()
	done := bridge.executionDone
	active := bridge.activeExecutions
	bridge.mu.Unlock()
	if active == 0 {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errProviderBridgeExecutionUnproven
	}
}

func (bridge *ProviderBridge) finishFailedStart() {
	bridge.mu.Lock()
	bridge.starting = false
	bridge.mu.Unlock()
}
