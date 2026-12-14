// Package resident owns the symmetryd resident command server.
//
// One `symmetryd serve` process owns the state database and executes every
// runtime subcommand in-process. Thin CLI clients send argv plus stdin to this
// server over the owner-only local IPC endpoint and stream stdout, stderr, and
// the exit status back, so no other process ever writes local state.
package resident

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

const (
	// ArgvHeader carries the base64url-encoded JSON argv of one exec request.
	ArgvHeader = "X-Symmetryd-Argv"
	// HealthPath reports resident readiness.
	HealthPath = "/v1/healthz"
	// ExecPath streams one runtime subcommand.
	ExecPath = "/v1/exec"
	// MaxArgvBytes bounds one encoded argv.
	MaxArgvBytes = 64 << 10
	// DefaultDrainTimeout bounds graceful shutdown of in-flight commands.
	DefaultDrainTimeout = 60 * time.Second
)

// Streams is the standard IO surface of one executor.
type Streams struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Command executes one runtime subcommand argv in the resident process.
type Command func(ctx context.Context, argv []string, stdio Streams) error

// Config composes one resident server.
type Config struct {
	Endpoint     localipc.Endpoint
	Version      string
	Command      Command
	DrainTimeout time.Duration
	Log          io.Writer
	// OnReady runs once the endpoint is bound and ready for clients.
	OnReady func()
}

// Server is the resident command server.
type Server struct {
	config       Config
	execCtx      context.Context
	cancel       context.CancelFunc
	handlers     sync.WaitGroup
	shuttingDown atomic.Bool
}

// New validates cfg and returns a server that has not bound its endpoint yet.
func New(config Config) (*Server, error) {
	if config.Command == nil {
		return nil, errors.New("resident: command executor is required")
	}
	if config.Endpoint.Address == "" {
		return nil, errors.New("resident: local IPC endpoint is required")
	}
	if config.DrainTimeout <= 0 {
		config.DrainTimeout = DefaultDrainTimeout
	}
	if config.Log == nil {
		config.Log = io.Discard
	}
	return &Server{config: config}, nil
}

// Serve binds the owner-only endpoint and serves until ctx is cancelled, then
// cancels in-flight commands and drains them before returning.
func (s *Server) Serve(ctx context.Context, leader *oslock.Lock) error {
	s.execCtx, s.cancel = context.WithCancel(context.Background())
	defer s.cancel()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- localipc.Serve(ctx, s.config.Endpoint, leader, s.routes(), s.config.DrainTimeout, s.config.OnReady)
	}()

	select {
	case err := <-serveErr:
		s.cancel()
		s.handlers.Wait()
		return err
	case <-ctx.Done():
	}

	// Cancel command contexts first so supervised runs stop their children and
	// persist terminal receipts while the HTTP server is still draining.
	s.shuttingDown.Store(true)
	s.cancel()
	err := <-serveErr
	s.handlers.Wait()
	return err
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(HealthPath, s.handleHealth)
	mux.HandleFunc(ExecPath, s.handleExec)
	return mux
}

// Health is the readiness payload.
type Health struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	PID     int    `json:"pid"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	status := "ready"
	code := http.StatusOK
	if s.shuttingDown.Load() {
		status = "shutting_down"
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(Health{Status: status, Version: s.config.Version, PID: os.Getpid()})
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	argv, err := DecodeArgv(r.Header.Get(ArgvHeader))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if s.shuttingDown.Load() {
		http.Error(w, "symmetryd serve is shutting down", http.StatusServiceUnavailable)
		return
	}
	s.handlers.Add(1)
	if s.shuttingDown.Load() {
		s.handlers.Done()
		http.Error(w, "symmetryd serve is shutting down", http.StatusServiceUnavailable)
		return
	}
	defer s.handlers.Done()

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "local IPC connection cannot stream", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	frames := localipc.NewFrameWriter(w, func() error {
		flusher.Flush()
		return nil
	})

	ctx, cancel := context.WithCancel(s.execCtx)
	defer cancel()
	stop := context.AfterFunc(r.Context(), cancel)
	defer stop()
	// An idle streaming client can block the command in a request-body Read
	// (mcp-proxy). Cancelling the command context cannot interrupt that read,
	// and closing the body waits on the read lock, so expire the connection's
	// read deadline as soon as the command context is cancelled.
	interruptRead := context.AfterFunc(ctx, func() {
		if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil &&
			!errors.Is(err, http.ErrNotSupported) {
			fmt.Fprintf(s.config.Log, "resident: interrupt request read: %v\n", err)
		}
	})
	defer interruptRead()

	stdio := Streams{
		Stdin:  r.Body,
		Stdout: frames.StreamWriter("stdout"),
		Stderr: frames.StreamWriter("stderr"),
	}
	runErr := s.run(ctx, argv, stdio)
	code, message := 0, ""
	if runErr != nil {
		code, message = 1, runErr.Error()
	}
	if err := frames.Exit(code, message); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		fmt.Fprintf(s.config.Log, "resident: stream command %s exit: %v\n", strings.Join(argv, " "), err)
	}
}

func (s *Server) run(ctx context.Context, argv []string, stdio Streams) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("resident: command %q panicked", argv[0])
			fmt.Fprintf(s.config.Log, "resident: command %v panicked: %v\n", argv, recovered)
		}
	}()
	return s.config.Command(ctx, argv, stdio)
}

// CheckHealth probes the resident endpoint and decodes its readiness payload.
// A reachable endpoint that does not answer the health contract is a foreign
// listener, not this daemon.
func CheckHealth(ctx context.Context, endpoint localipc.Endpoint) (Health, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://symmetryd"+HealthPath, nil)
	if err != nil {
		return Health{}, err
	}
	response, err := endpoint.Client().Do(request)
	if err != nil {
		return Health{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusServiceUnavailable {
		return Health{}, fmt.Errorf("local IPC endpoint %s answered %s instead of the resident health contract", endpoint, response.Status)
	}
	var health Health
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&health); err != nil {
		return Health{}, fmt.Errorf("local IPC endpoint %s is not a symmetryd serve endpoint: %w", endpoint, err)
	}
	if health.Status == "" {
		return Health{}, fmt.Errorf("local IPC endpoint %s is not a symmetryd serve endpoint", endpoint)
	}
	return health, nil
}

// EncodeArgv serializes argv for the exec request header.
func EncodeArgv(argv []string) (string, error) {
	raw, err := json.Marshal(argv)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeArgv parses an exec request header, failing closed on malformed or
// oversized input.
func DecodeArgv(encoded string) ([]string, error) {
	if encoded == "" {
		return nil, errors.New("resident: exec request has no argv")
	}
	if len(encoded) > MaxArgvBytes {
		return nil, errors.New("resident: exec argv exceeds the size limit")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("resident: decode exec argv: %w", err)
	}
	var argv []string
	if err := json.Unmarshal(raw, &argv); err != nil {
		return nil, fmt.Errorf("resident: parse exec argv: %w", err)
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("resident: exec argv names no command")
	}
	return argv, nil
}

// ExitError reports a command that ran to a non-zero exit status.
type ExitError struct {
	Code    int
	Message string
}

func (e *ExitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("command exited with status %d", e.Code)
}

// Exec forwards one command to the resident daemon and streams its output to
// stdio. It fails closed when no resident daemon is listening.
func Exec(ctx context.Context, endpoint localipc.Endpoint, argv []string, stdio Streams) error {
	encoded, err := EncodeArgv(argv)
	if err != nil {
		return err
	}
	body := stdio.Stdin
	if body == nil {
		body = http.NoBody
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://symmetryd"+ExecPath, body)
	if err != nil {
		return err
	}
	request.Header.Set(ArgvHeader, encoded)
	response, err := endpoint.Client().Do(request)
	if err != nil {
		if localipc.NotRunning(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		return fmt.Errorf("resident: %s: %s", response.Status, strings.TrimSpace(string(detail)))
	}
	reader := localipc.NewFrameReader(bufio.NewReader(response.Body))
	for {
		frame, err := reader.Next()
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return errors.New("resident: command stream ended before the exit status")
			}
			return err
		}
		if frame.Exit != nil {
			if frame.Exit.Code == 0 && frame.Exit.Error == "" {
				return nil
			}
			return &ExitError{Code: frame.Exit.Code, Message: frame.Exit.Error}
		}
		target := stdio.Stdout
		if frame.Stream == "stderr" {
			target = stdio.Stderr
		}
		if target != nil {
			if _, err := target.Write(frame.Data); err != nil {
				return err
			}
		}
	}
}
