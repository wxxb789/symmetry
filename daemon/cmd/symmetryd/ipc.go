package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
)

func isRuntimeSubcommand(name string) bool {
	_, ok := residentCommands[name]
	return ok
}

// commandStdin is the client stdin forwarded to the resident mcp-proxy.
var commandStdin io.Reader = os.Stdin

// runViaResident forwards one runtime subcommand to the resident daemon and
// streams its output. It fails closed with an actionable diagnostic when no
// `symmetryd serve` owns the state database. Path arguments resolve inside the
// resident process, so callers pass absolute paths.
func runViaResident(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	statePath, err := clientStatePath(args)
	if err != nil {
		return err
	}
	endpoint, err := localipc.Resolve(statePath, "serve")
	if err != nil {
		return err
	}
	// Refuse an unsafe directory before connecting to a socket inside it. A
	// missing one means no serve is running, and is not dialed: it could appear
	// unverified in between.
	var health resident.Health
	healthErr := config.VerifyPrivateStateDir(statePath)
	switch {
	case healthErr == nil:
		probeCtx, cancelProbe := context.WithTimeout(ctx, 5*time.Second)
		health, healthErr = resident.CheckHealth(probeCtx, endpoint)
		cancelProbe()
	case errors.Is(healthErr, fs.ErrNotExist):
		healthErr = fmt.Errorf("%w: %w", localipc.ErrNotRunning, healthErr)
	default:
		return healthErr
	}
	switch {
	case healthErr != nil:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("symmetryd serve is not running for state %s; start it with \"symmetryd serve\" (or as an OS user service) before symmetryd %s: %w",
			statePath, args[0], healthErr)
	case health.Status == "shutting_down":
		return fmt.Errorf("symmetryd serve is shutting down for state %s; retry symmetryd %s after it restarts", statePath, args[0])
	}

	var stdin io.Reader
	if args[0] == "mcp-proxy" {
		stdin = commandStdin
	}
	err = resident.Exec(ctx, endpoint, rewriteStateFlag(args, statePath), resident.Streams{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil && localipc.NotRunning(err) {
		return fmt.Errorf("symmetryd serve stopped while running symmetryd %s; start it again with \"symmetryd serve\": %w", args[0], err)
	}
	return err
}

// clientStatePath resolves the state database path the client must use, which
// is also the identity of the resident endpoint.
func clientStatePath(args []string) (string, error) {
	loaded, err := config.Load()
	if err != nil {
		return "", err
	}
	if override := stateFlagValue(args[1:]); override != "" {
		loaded.StatePath = override
	}
	if strings.TrimSpace(loaded.StatePath) == "" {
		return "", errors.New("state database path is required")
	}
	abs, err := filepath.Abs(loaded.StatePath)
	if err != nil {
		return "", fmt.Errorf("resolve state database path: %w", err)
	}
	return abs, nil
}

func findStateFlag(args []string) (index int, prefix, value string, found bool) {
	for i, arg := range args {
		if arg == "--" {
			return -1, "", "", false
		}
		switch {
		case arg == "--state" || arg == "-state":
			if i+1 < len(args) {
				return i + 1, "", args[i+1], true
			}
			return -1, "", "", false
		case strings.HasPrefix(arg, "--state="):
			return i, "--state=", strings.TrimPrefix(arg, "--state="), true
		case strings.HasPrefix(arg, "-state="):
			return i, "-state=", strings.TrimPrefix(arg, "-state="), true
		}
	}
	return -1, "", "", false
}

// rewriteStateFlag replaces an explicit relative --state with the absolute path
// the endpoint was resolved from, so the resident validates the same identity
// instead of re-resolving it against its own working directory.
func rewriteStateFlag(args []string, statePath string) []string {
	rewritten := append([]string(nil), args...)
	if index, prefix, _, ok := findStateFlag(rewritten); ok {
		rewritten[index] = prefix + statePath
	}
	return rewritten
}

// stateFlagValue finds --state/-state without parsing the subcommand's flag set,
// stopping at `--` so a supervised command's own flags are never inspected.
func stateFlagValue(args []string) string {
	_, _, value, _ := findStateFlag(args)
	return value
}
