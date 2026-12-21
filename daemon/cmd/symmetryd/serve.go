package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
)

const residentDrainTimeout = 60 * time.Second

// residentCommandHandler runs one runtime subcommand in the resident process.
type residentCommandHandler func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args []string) error

// residentCommands is the complete runtime surface the resident daemon serves.
var residentCommands = map[string]residentCommandHandler{
	"launch": func(ctx context.Context, _ io.Reader, stdout, stderr io.Writer, args []string) error {
		return runLaunchWithStreams(ctx, args, stdout, stderr)
	},
	"claim": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runClaim(ctx, args, stdout)
	},
	"release": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runRelease(ctx, args, stdout)
	},
	"worktree": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runWorktree(ctx, args, stdout)
	},
	"harness": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runHarness(ctx, args, stdout)
	},
	"workroom": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runWorkroom(ctx, args, stdout)
	},
	"collect": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runCollect(ctx, args, stdout)
	},
	"gdd": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runGdd(ctx, args, stdout)
	},
	"heartbeat": func(ctx context.Context, _ io.Reader, stdout, _ io.Writer, args []string) error {
		return runHeartbeat(ctx, args, stdout)
	},
	"mcp-proxy": func(ctx context.Context, stdin io.Reader, stdout, _ io.Writer, args []string) error {
		return runMCPProxy(ctx, args, stdin, stdout)
	},
}

// residentDispatch binds every command to the resident owner's single runtime.
func residentDispatch(runtime *daemonRuntime) resident.Command {
	return func(ctx context.Context, argv []string, stdio resident.Streams) error {
		handler, ok := residentCommands[argv[0]]
		if !ok {
			return fmt.Errorf("symmetryd serve cannot execute %q", argv[0])
		}
		if argv[0] == "heartbeat" && hasIntervalFlag(argv[1:]) {
			return errors.New("the heartbeat loop belongs to symmetryd serve; it cannot be nested")
		}
		return handler(withRuntime(ctx, runtime), stdio.Stdin, stdio.Stdout, stdio.Stderr, argv[1:])
	}
}

func runServe(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	interval := flags.Duration("interval", 30*time.Second, "periodic sync and heartbeat interval")
	statePath := flags.String("state", "", "state database path")
	configPath := flags.String("config", "", "collector JSON config path")
	roots := flags.String("roots", "", "collector session source roots")
	var repos []string
	flags.Func("repo", "enrolled repository as slug=origin_url[|worktree_root]", func(value string) error {
		repos = append(repos, value)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}

	loaded, err := config.Load()
	if err != nil {
		return err
	}
	if *statePath != "" {
		loaded.StatePath = *statePath
	}
	absoluteStatePath, err := filepath.Abs(loaded.StatePath)
	if err != nil {
		return fmt.Errorf("resolve state database path: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(absoluteStatePath); evalErr == nil && strings.TrimSpace(resolved) != "" {
		absoluteStatePath = resolved
	} else if dirResolved, dirErr := filepath.EvalSymlinks(filepath.Dir(absoluteStatePath)); dirErr == nil && strings.TrimSpace(dirResolved) != "" {
		absoluteStatePath = filepath.Join(dirResolved, filepath.Base(absoluteStatePath))
	}
	if err := os.MkdirAll(filepath.Dir(absoluteStatePath), 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}

	// One resident owner per state database: the OS lock is the authority that
	// also licenses stale IPC endpoint cleanup.
	lock, err := oslock.Acquire(filepath.Join(filepath.Dir(absoluteStatePath), "resident", "state.db.lock"), oslock.NonBlocking)
	if errors.Is(err, oslock.ErrHeld) {
		return fmt.Errorf("symmetryd serve is already running for state database %s", absoluteStatePath)
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	// Absorb a pre-cutover collector.db exactly once before state.db becomes the
	// sole runtime store. A migration failure stops serve so durable cursors,
	// pending uploads, and quarantine receipts are never silently dropped.
	migrated, err := collector.MigrateLegacyCollectorDB(ctx, absoluteStatePath)
	if err != nil {
		return err
	}
	if migrated {
		fmt.Fprintf(os.Stderr, "symmetryd serve migrated legacy %s into %s\n", collector.LegacyCollectorDBName, absoluteStatePath)
	}

	runtime, err := openRuntimeAt(ctx, absoluteStatePath)
	if err != nil {
		return err
	}
	// Record a monotonic serve boot generation in SQLite meta so starting and
	// stopping `symmetryd serve` between cutover readiness and cutover ALWAYS
	// invalidates any earlier read-only attestation fingerprint (Goal 0035b).
	if err := runtime.store.BumpServeBootGeneration(ctx); err != nil {
		_ = runtime.close()
		return fmt.Errorf("record serve boot generation: %w", err)
	}

	endpoint, err := localipc.Resolve(absoluteStatePath, "serve")
	if err != nil {
		_ = runtime.close()
		return err
	}
	server, err := resident.New(resident.Config{
		Endpoint:     endpoint,
		Version:      version,
		Command:      residentDispatch(runtime),
		DrainTimeout: residentDrainTimeout,
		Log:          os.Stderr,
		OnReady: func() {
			// Startup diagnostics go to stderr so `serve` stdout stays a pure
			// machine-readable tick stream for supervisors and tests.
			fmt.Fprintf(os.Stderr, "symmetryd serve listening on %s (state %s)\n", endpoint, runtime.store.Path())
		},
	})
	if err != nil {
		_ = runtime.close()
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var background sync.WaitGroup
	background.Add(1)
	go func() {
		defer background.Done()
		serveErr := runServeRuntime(runCtx, runtime, *interval, collectorRecoverFlags{
			ConfigPath: *configPath,
			Roots:      *roots,
			Repos:      repos,
		}, stdout)
		if serveErr != nil && runCtx.Err() == nil {
			fmt.Fprintf(stdout, "serve: %v\n", serveErr)
		}
	}()

	serveErr := server.Serve(runCtx, lock)
	cancel()
	background.Wait()
	return errors.Join(serveErr, runtime.close())
}
