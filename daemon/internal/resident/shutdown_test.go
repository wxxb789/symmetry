package resident_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/resident"
)

func TestShutdownCancelsCommandsAndWaitsForTheirCleanup(t *testing.T) {
	t.Parallel()
	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := start(t, resident.Config{Command: func(ctx context.Context, _ []string, _ resident.Streams) error {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return ctx.Err()
	}})
	exec := make(chan error, 1)
	go func() {
		exec <- resident.Exec(clientContext(t), server.endpoint, []string{"run"}, resident.Streams{})
	}()
	<-started
	server.stop()
	<-cancelled
	select {
	case err := <-server.served:
		t.Fatalf("Serve returned before the command cleaned up: %v", err)
	case <-time.After(50 * time.Millisecond): // a negative check has no event to wait for
	}
	close(release)
	if err := <-server.served; err != nil {
		t.Fatalf("serve: %v", err)
	}
	var exit *resident.ExitError
	if err := <-exec; !errors.As(err, &exit) {
		t.Fatalf("client stream ended with %v, want the command's exit", err)
	}
}

func TestShutdownInterruptsAnIdleRequestRead(t *testing.T) {
	t.Parallel()
	reading := make(chan struct{})
	const drain = time.Minute
	server := start(t, resident.Config{DrainTimeout: drain, Command: func(_ context.Context, _ []string, stdio resident.Streams) error {
		close(reading)
		_, err := io.ReadAll(stdio.Stdin)
		return err
	}})
	ctx := clientContext(t)
	stdin, idle := io.Pipe()
	context.AfterFunc(ctx, func() { _ = idle.Close() })
	defer idle.Close()
	exec := make(chan error, 1)
	go func() {
		exec <- resident.Exec(ctx, server.endpoint, []string{"proxy"}, resident.Streams{Stdin: stdin})
	}()
	<-reading
	server.stop()
	select {
	case err := <-server.served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(drain / 4):
		t.Fatal("shutdown stalled behind an idle request read")
	}
	_ = idle.Close()
	if err := <-exec; err == nil {
		t.Fatal("the interrupted command reported success")
	}
}
