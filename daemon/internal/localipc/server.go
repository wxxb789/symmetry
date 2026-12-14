package localipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

// Serve binds endpoint, serves handler over it, and blocks until ctx is
// cancelled. It then stops accepting, waits up to drainTimeout for in-flight
// requests, and removes the endpoint. leader must be the held resident lock;
// binding without it fails closed. ready, when non-nil, runs after the endpoint
// is bound and before the first request is accepted.
func Serve(ctx context.Context, endpoint Endpoint, leader *oslock.Lock, handler http.Handler, drainTimeout time.Duration, ready func()) error {
	listener, err := endpoint.Listen(leader)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}
	// Request contexts belong to the resident daemon, which cancels its own
	// command contexts before draining; the HTTP server must not inherit the
	// shutdown signal or every in-flight command would be aborted instantly.
	server.BaseContext = func(net.Listener) context.Context { return context.Background() }
	if ready != nil {
		ready()
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	if drainTimeout <= 0 {
		drainTimeout = 30 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	err = server.Shutdown(shutdownCtx)
	if err != nil {
		_ = server.Close()
	}
	_ = listener.Close()
	<-serveErr
	if err != nil {
		return fmt.Errorf("local ipc: drain in-flight requests: %w", err)
	}
	return nil
}
