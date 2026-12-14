// Package localipc owns the resident daemon's owner-only local IPC endpoint.
//
// A resident `symmetryd serve` binds one endpoint beside the state database:
// a 0600 Unix domain socket inside a 0700 runtime directory on Linux/macOS, or
// a named pipe created with FILE_FLAG_FIRST_PIPE_INSTANCE and
// PIPE_REJECT_REMOTE_CLIENTS plus an explicit current-user SID DACL on Windows.
// Thin CLI clients connect to it, so no runtime subcommand opens the database
// or coordinates with another process.
package localipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Errors reported by endpoint resolution, binding, and dialing.
var (
	// ErrNotRunning reports that no resident daemon owns the endpoint.
	ErrNotRunning = errors.New("local ipc: no resident daemon is listening")
	// ErrInUse reports that the endpoint is already owned by a live or squatted owner.
	ErrInUse = errors.New("local ipc: endpoint is already owned")
	// ErrLeaderProof reports a bind attempt without the resident lock proof.
	ErrLeaderProof = errors.New("local ipc: binding requires the held resident lock")
)

// Endpoint is one resolved local IPC address.
type Endpoint struct {
	// Network is "unix" or "pipe".
	Network string
	// Address is the socket path or the full named pipe name.
	Address string
	// Dir is the owner-only runtime directory (Unix) or the state directory (Windows).
	Dir string
}

// String renders the endpoint for diagnostics.
func (e Endpoint) String() string {
	return e.Network + ":" + e.Address
}

// Resolve derives the owner-only endpoint for one named resident daemon beside
// the state database. The state path is absolutized so every process of the
// same user resolves the same endpoint regardless of its working directory.
func Resolve(statePath, name string) (Endpoint, error) {
	if statePath == "" {
		return Endpoint{}, errors.New("local ipc: state path is required")
	}
	if name == "" {
		return Endpoint{}, errors.New("local ipc: endpoint name is required")
	}
	return resolve(statePath, name)
}

// Client returns an HTTP client bound to this endpoint. Every request dials a
// fresh owner-only connection; the transport never falls back to TCP.
func (e Endpoint) Client() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return e.Dial(ctx)
		},
		DisableCompression:  true,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}}
}

// NotRunning reports whether err means the endpoint has no live owner.
func NotRunning(err error) bool {
	return errors.Is(err, ErrNotRunning)
}

// wrapDialError classifies a dial failure as either a missing owner or a
// concrete transport problem, preserving the platform error for diagnostics.
func wrapDialError(address string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %s: %v", ErrNotRunning, address, err)
}
