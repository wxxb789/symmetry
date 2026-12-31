package resident_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
)

type running struct {
	endpoint localipc.Endpoint
	stop     context.CancelFunc
	served   chan error
}

func newEndpoint(t *testing.T) (localipc.Endpoint, string) {
	t.Helper()
	// Short paths: Unix socket addresses are limited to about 100 bytes.
	dir, err := os.MkdirTemp("", "res")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint, err := localipc.Resolve(filepath.Join(dir, "state.db"), "serve")
	if err != nil {
		t.Fatal(err)
	}
	return endpoint, dir
}

// start serves command until the test ends and returns once it accepts clients.
func start(t *testing.T, config resident.Config) *running {
	t.Helper()
	endpoint, dir := newEndpoint(t)
	leader, err := oslock.Acquire(filepath.Join(dir, "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	config.Endpoint, config.OnReady = endpoint, func() { close(ready) }
	server, err := resident.New(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		served <- server.Serve(ctx, leader)
		close(finished)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
		_ = leader.Release()
	})
	select {
	case <-ready:
	case err := <-served:
		t.Fatalf("serve: %v", err)
	}
	return &running{endpoint: endpoint, stop: cancel, served: served}
}

func clientContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestExec(t *testing.T) {
	t.Parallel()
	var barrier sync.WaitGroup
	barrier.Add(3)
	server := start(t, resident.Config{Command: func(_ context.Context, argv []string, stdio resident.Streams) error {
		switch argv[0] {
		case "echo":
			input, err := io.ReadAll(stdio.Stdin)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdio.Stdout, "%q %s", argv[1:], input)
			fmt.Fprint(stdio.Stderr, "warning")
			return errors.New("command failed")
		case "lines":
			lines := bufio.NewScanner(stdio.Stdin)
			for lines.Scan() {
				fmt.Fprintf(stdio.Stdout, "got %s\n", lines.Text())
			}
			return lines.Err()
		case "meet":
			// Only returns if the executions really overlap.
			barrier.Done()
			barrier.Wait()
			fmt.Fprint(stdio.Stdout, argv[1])
			return nil
		}
		return fmt.Errorf("unknown command %q", argv[0])
	}})

	t.Run("forwards argv and stdin and returns both streams and the failure", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		err := resident.Exec(clientContext(t), server.endpoint, []string{"echo", "a b", ""},
			resident.Streams{Stdin: strings.NewReader("input"), Stdout: &stdout, Stderr: &stderr})
		var exit *resident.ExitError
		if !errors.As(err, &exit) || exit.Code != 1 || exit.Message != "command failed" {
			t.Fatalf("error = %v, want the command's ExitError", err)
		}
		if stdout.String() != `["a b" ""] input` || stderr.String() != "warning" {
			t.Fatalf("stdout = %q, stderr = %q", stdout.String(), stderr.String())
		}
	})

	t.Run("streams both directions before stdin closes", func(t *testing.T) {
		t.Parallel()
		stdin, send := io.Pipe()
		received, stdout := io.Pipe()
		done := make(chan error, 1)
		ctx := clientContext(t)
		context.AfterFunc(ctx, func() { _ = send.CloseWithError(ctx.Err()) })
		go func() {
			err := resident.Exec(ctx, server.endpoint, []string{"lines"}, resident.Streams{Stdin: stdin, Stdout: stdout})
			_ = stdout.CloseWithError(err)
			done <- err
		}()
		replies := bufio.NewReader(received)
		for _, message := range []string{"one", "two"} {
			if _, err := io.WriteString(send, message+"\n"); err != nil {
				t.Fatal(err)
			}
			if reply, err := replies.ReadString('\n'); err != nil || reply != "got "+message+"\n" {
				t.Fatalf("reply = %q, %v", reply, err)
			}
		}
		_ = send.Close()
		if err := <-done; err != nil {
			t.Fatalf("exec after stdin EOF: %v", err)
		}
	})

	t.Run("keeps concurrent executions apart", func(t *testing.T) {
		t.Parallel()
		var calls sync.WaitGroup
		for _, name := range []string{"first", "second", "third"} {
			calls.Go(func() {
				var stdout bytes.Buffer
				err := resident.Exec(clientContext(t), server.endpoint, []string{"meet", name}, resident.Streams{Stdout: &stdout})
				if err != nil || stdout.String() != name {
					t.Errorf("%s: stdout = %q, err = %v", name, stdout.String(), err)
				}
			})
		}
		calls.Wait()
	})
}

func TestExecWithoutAResidentReportsNotRunning(t *testing.T) {
	t.Parallel()
	endpoint, _ := newEndpoint(t)
	err := resident.Exec(context.Background(), endpoint, []string{"status"}, resident.Streams{})
	if !localipc.NotRunning(err) {
		t.Fatalf("error = %v, want not running", err)
	}
}

func TestInvalidArgvIsRejected(t *testing.T) {
	t.Parallel()
	encode := func(raw string) string { return base64.RawURLEncoding.EncodeToString([]byte(raw)) }
	oversized := encode(`["` + strings.Repeat("a", resident.MaxArgvBytes) + `"]`)
	for name, header := range map[string]string{
		"missing":       "",
		"not base64":    "!!",
		"not JSON":      encode("status"),
		"empty array":   encode("[]"),
		"empty command": encode(`[""]`),
		"oversized":     oversized,
	} {
		if argv, err := resident.DecodeArgv(header); err == nil {
			t.Errorf("%s: DecodeArgv = %q, want an error", name, argv)
		}
	}
}

func TestExecRequestWithInvalidArgvIsABadRequest(t *testing.T) {
	t.Parallel()
	server := start(t, resident.Config{Command: func(context.Context, []string, resident.Streams) error {
		t.Error("command ran")
		return nil
	}})
	for name, header := range map[string]string{"missing": "", "malformed": "!!"} {
		request := httptest.NewRequest(http.MethodPost, "http://symmetryd"+resident.ExecPath, nil).WithContext(clientContext(t))
		request.RequestURI = ""
		request.Header.Set(resident.ArgvHeader, header)
		response, err := server.endpoint.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusBadRequest {
			t.Errorf("%s argv: status = %d, want 400", name, response.StatusCode)
		}
	}
}
