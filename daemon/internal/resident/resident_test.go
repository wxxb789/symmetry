package resident

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

type testAgent struct {
	endpoint localipc.Endpoint
	lock     *oslock.Lock
	cancel   context.CancelFunc
	stopped  chan struct{}
	serveErr error
}

func startTestAgent(t *testing.T, command Command) *testAgent {
	t.Helper()
	dir := t.TempDir()
	endpoint, err := localipc.Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	lock, err := oslock.Acquire(filepath.Join(dir, "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatalf("leader lock: %v", err)
	}
	server, err := New(Config{Endpoint: endpoint, Version: "test", Command: command, DrainTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	agent := &testAgent{
		endpoint: endpoint,
		lock:     lock,
		cancel:   cancel,
		stopped:  make(chan struct{}),
	}
	go func() {
		agent.serveErr = server.Serve(ctx, lock)
		close(agent.stopped)
	}()
	waitReady(t, endpoint)
	t.Cleanup(func() {
		cancel()
		select {
		case <-agent.stopped:
		case <-time.After(10 * time.Second):
			t.Error("resident server did not stop")
		}
		_ = lock.Release()
	})
	return agent
}

func waitReady(t *testing.T, endpoint localipc.Endpoint) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		response, err := endpoint.Client().Get("http://symmetryd" + HealthPath)
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusServiceUnavailable {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("resident endpoint did not become reachable")
}

func TestExecStreamsStdoutStderrStdinAndExitStatus(t *testing.T) {
	agent := startTestAgent(t, func(_ context.Context, argv []string, stdio Streams) error {
		input, err := io.ReadAll(stdio.Stdin)
		if err != nil {
			return err
		}
		_, _ = stdio.Stdout.Write(append([]byte("out:"), input...))
		_, _ = stdio.Stderr.Write([]byte("warn"))
		if argv[0] == "fail" {
			return &ExitError{Code: 1, Message: "expected failure"}
		}
		return nil
	})

	var stdout, stderr bytes.Buffer
	err := Exec(context.Background(), agent.endpoint, []string{"echo"}, Streams{
		Stdin:  strings.NewReader("payload"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if stdout.String() != "out:payload" || stderr.String() != "warn" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	stdout.Reset()
	err = Exec(context.Background(), agent.endpoint, []string{"fail"}, Streams{Stdout: &stdout})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 1 || exitErr.Message != "expected failure" {
		t.Fatalf("failure exit = %v", err)
	}
}

func TestExecStreamsInteractiveBidirectionalStdio(t *testing.T) {
	agent := startTestAgent(t, func(_ context.Context, _ []string, stdio Streams) error {
		buf := make([]byte, 64)
		for {
			n, err := stdio.Stdin.Read(buf)
			if n > 0 {
				if _, wErr := stdio.Stdout.Write(append([]byte("reply:"), buf[:n]...)); wErr != nil {
					return wErr
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	execDone := make(chan error, 1)
	go func() {
		execDone <- Exec(context.Background(), agent.endpoint, []string{"mcp-proxy"}, Streams{
			Stdin:  inR,
			Stdout: outW,
		})
		_ = outW.Close()
	}()

	for _, msg := range []string{"req1\n", "req2\n"} {
		if _, err := inW.Write([]byte(msg)); err != nil {
			t.Fatalf("write stdin %q: %v", msg, err)
		}
		reply := make([]byte, len("reply:")+len(msg))
		if _, err := io.ReadFull(outR, reply); err != nil {
			t.Fatalf("read reply for %q: %v", msg, err)
		}
		if string(reply) != "reply:"+msg {
			t.Fatalf("reply = %q, want %q", string(reply), "reply:"+msg)
		}
	}
	_ = inW.Close()
	if err := <-execDone; err != nil {
		t.Fatalf("exec: %v", err)
	}
}

func TestExecRejectsUnknownAndMalformedRequests(t *testing.T) {
	agent := startTestAgent(t, func(_ context.Context, _ []string, _ Streams) error { return nil })
	client := agent.endpoint.Client()

	response, err := client.Post("http://symmetryd"+ExecPath, "application/json", nil)
	if err != nil {
		t.Fatalf("post without argv: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing argv status = %d", response.StatusCode)
	}

	request, err := http.NewRequest(http.MethodPost, "http://symmetryd"+ExecPath, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set(ArgvHeader, "not-base64!")
	response, err = client.Do(request)
	if err != nil {
		t.Fatalf("post malformed argv: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed argv status = %d", response.StatusCode)
	}

	if _, err := DecodeArgv(""); err == nil {
		t.Fatal("empty argv decoded")
	}
	if _, err := DecodeArgv("W10"); err == nil {
		t.Fatal("empty argv array decoded")
	}
	if _, err := DecodeArgv(strings.Repeat("A", MaxArgvBytes+1)); err == nil {
		t.Fatal("oversized argv decoded")
	}
}

func TestConcurrentExecsAreServedByOneResidentProcess(t *testing.T) {
	gate := make(chan struct{})
	var running sync.WaitGroup
	running.Add(3)
	agent := startTestAgent(t, func(ctx context.Context, argv []string, stdio Streams) error {
		running.Done()
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
		_, _ = stdio.Stdout.Write([]byte(argv[0]))
		return nil
	})

	var clients sync.WaitGroup
	outputs := make([]string, 3)
	for index := range 3 {
		clients.Add(1)
		go func() {
			defer clients.Done()
			var stdout bytes.Buffer
			err := Exec(context.Background(), agent.endpoint, []string{string(rune('a' + index))}, Streams{Stdout: &stdout})
			if err != nil {
				t.Errorf("exec %d: %v", index, err)
			}
			outputs[index] = stdout.String()
		}()
	}
	waitGroup(t, &running)
	close(gate)
	waitGroup(t, &clients)
	for index, output := range outputs {
		if output != string(rune('a'+index)) {
			t.Fatalf("output %d = %q", index, output)
		}
	}
}

func TestGracefulShutdownCancelsCommandsAndWaitsForCleanup(t *testing.T) {
	started := make(chan struct{})
	cleaned := make(chan struct{})
	agent := startTestAgent(t, func(ctx context.Context, _ []string, _ Streams) error {
		close(started)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		close(cleaned)
		return ctx.Err()
	})
	execDone := make(chan error, 1)
	go func() {
		execDone <- Exec(context.Background(), agent.endpoint, []string{"workroom"}, Streams{})
	}()
	<-started
	agent.cancel()
	select {
	case <-agent.stopped:
		if agent.serveErr != nil {
			t.Fatalf("serve: %v", agent.serveErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
	select {
	case <-cleaned:
	default:
		t.Fatal("shutdown returned before the command cleaned up")
	}
	select {
	case <-execDone:
	case <-time.After(5 * time.Second):
		t.Fatal("client stream did not terminate")
	}
}

func TestExecFailsClosedWithoutAResidentDaemon(t *testing.T) {
	endpoint, err := localipc.Resolve(filepath.Join(t.TempDir(), "state.db"), "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	err = Exec(context.Background(), endpoint, []string{"workroom"}, Streams{})
	if !localipc.NotRunning(err) {
		t.Fatalf("exec error = %v, want a not-running failure", err)
	}
}

func waitGroup(t *testing.T, group *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		group.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("wait group did not finish")
	}
}

// An idle mcp-proxy blocks the resident command in a request-body Read.
// Cancelling the command context must expire the connection read deadline so
// graceful shutdown cannot wait for the 60s drain timeout. The command mirrors
// readMCPFrames, which closes the request body on cancellation.
func TestGracefulShutdownInterruptsIdleStreamingRequestBodyRead(t *testing.T) {
	reading := make(chan struct{})
	var signalOnce sync.Once
	agent := startTestAgent(t, func(ctx context.Context, _ []string, stdio Streams) error {
		signalOnce.Do(func() { close(reading) })
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			buffer := make([]byte, 64)
			_, _ = stdio.Stdin.Read(buffer)
		}()
		<-ctx.Done()
		if closer, ok := stdio.Stdin.(io.Closer); ok {
			_ = closer.Close()
		}
		<-readDone
		return ctx.Err()
	})
	stdinReader, stdinWriter := io.Pipe()
	defer stdinWriter.Close()
	execDone := make(chan error, 1)
	go func() {
		execDone <- Exec(context.Background(), agent.endpoint, []string{"mcp-proxy"}, Streams{
			Stdin:  stdinReader,
			Stdout: io.Discard,
		})
	}()
	select {
	case <-reading:
	case <-time.After(5 * time.Second):
		t.Fatal("command never started reading the request body")
	}
	started := time.Now()
	agent.cancel()
	select {
	case <-agent.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop after an idle request-body read")
	}
	if elapsed := time.Since(started); elapsed >= 1500*time.Millisecond {
		t.Fatalf("shutdown waited %s for an idle request-body read", elapsed)
	}
	if agent.serveErr != nil {
		t.Fatalf("serve: %v", agent.serveErr)
	}
	select {
	case <-execDone:
	case <-time.After(5 * time.Second):
		t.Fatal("client stream did not terminate")
	}
}
