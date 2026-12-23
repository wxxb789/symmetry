// Command symmetryd supervises local coding-agent CLIs for one Symmetry instance.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/enroll"
	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// Build metadata is injected for tagged releases with
// -ldflags "-X main.version=... -X main.commit=... -X main.buildDate=...".
// A local source build keeps the development version and no commit metadata.
var (
	version   = "0.3.0-dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("a subcommand is required")
	}

	// `serve` is the resident owner; every runtime subcommand is a thin client
	// of it and fails closed when no resident daemon is running.
	if args[0] == "serve" {
		sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runServe(sigCtx, args[1:], stdout)
	}
	if isRuntimeSubcommand(args[0]) {
		if args[0] == "heartbeat" && hasIntervalFlag(args[1:]) {
			return errors.New("the heartbeat loop belongs to symmetryd serve; start \"symmetryd serve\" instead of passing --interval")
		}
		sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runViaResident(sigCtx, args, stdout, stderr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	switch args[0] {
	case "version", "--version", "-v":
		_, err := fmt.Fprintln(stdout, versionText())
		return err
	case "status":
		return runStatus(ctx, args[1:], stdout)
	case "enroll":
		return runEnroll(ctx, args[1:], stdout)
	case "recover":
		return runRecover(ctx, args[1:], stdout)
	case "cutover":
		return runCutover(ctx, args[1:], stdout)
	case "probe":
		return runProbe(ctx, args[1:], stdout)
	case "help", "--help", "-h":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func runStatus(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	statePath := flags.String("state", "", "state database path")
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

	store, err := state.Open(loaded.StatePath)
	if err != nil {
		return err
	}
	defer store.Close()

	enrollment, err := store.Enrollment(ctx)
	if err != nil {
		return err
	}
	if enrollment == nil {
		_, err := fmt.Fprintln(stdout, "not enrolled")
		return err
	}

	_, err = fmt.Fprintf(stdout, "instance %s (%s) enrolled %s, token expires %s\n",
		enrollment.InstanceID,
		enrollment.InstanceKind,
		enrollment.EnrolledAt.UTC().Format(time.RFC3339),
		enrollment.ExpiresAt.UTC().Format(time.RFC3339),
	)
	if err != nil {
		return err
	}
	return writeResidentStatus(ctx, loaded.StatePath, stdout)
}

// writeResidentStatus reports whether a resident daemon owns this state
// database. Status stays readable without one, and operators can use this line
// to wait for `serve` readiness.
func writeResidentStatus(ctx context.Context, statePath string, stdout io.Writer) error {
	endpoint, err := localipc.Resolve(statePath, "serve")
	if err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	health, healthErr := resident.CheckHealth(probeCtx, endpoint)
	switch {
	case healthErr != nil:
		_, err = fmt.Fprintln(stdout, "resident: not running")
	case health.Status == "shutting_down":
		_, err = fmt.Fprintf(stdout, "resident: shutting down (pid %d, %s)\n", health.PID, endpoint)
	default:
		_, err = fmt.Fprintf(stdout, "resident: running (pid %d, %s)\n", health.PID, endpoint)
	}
	return err
}

func runEnroll(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("enroll", flag.ContinueOnError)
	statePath := flags.String("state", "", "state database path")
	controlURL := flags.String("control", "", "control base URL")
	automation := flags.Bool("automation", false, "enroll a dedicated automation instance")
	reEnroll := flags.Bool("re-enroll", false, "explicitly re-enroll a revoked instance identity")
	instanceIDFlag := flags.String("instance-id", "", "revoked instance ID for --re-enroll (defaults to persisted enrollment)")
	hostname := flags.String("hostname", "", "reported hostname")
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

	host, err := os.Hostname()
	if err != nil {
		return err
	}
	if *hostname != "" {
		host = *hostname
	}

	platformOS, platformArch, err := platform()
	if err != nil {
		return err
	}

	store, err := state.Open(loaded.StatePath)
	if err != nil {
		return err
	}
	defer store.Close()

	explicitAutomation := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "automation" {
			explicitAutomation = true
		}
	})

	instanceKind := "member"
	if *automation {
		instanceKind = "automation"
	}

	var targetInstanceID string
	if *reEnroll {
		existing, err := store.Enrollment(ctx)
		if err != nil {
			return fmt.Errorf("read existing enrollment for --re-enroll: %w", err)
		}
		targetInstanceID = strings.TrimSpace(*instanceIDFlag)
		if targetInstanceID == "" {
			if existing == nil || existing.InstanceID == "" {
				return errors.New("--re-enroll requires --instance-id or an existing local enrollment")
			}
			targetInstanceID = existing.InstanceID
		}
		if existing != nil {
			if !explicitAutomation && existing.InstanceKind != "" {
				instanceKind = existing.InstanceKind
			}
			if *controlURL == "" && existing.ControlURL != "" {
				loaded.ControlURL = existing.ControlURL
			}
		}
	}
	if *controlURL != "" {
		loaded.ControlURL = *controlURL
	}

	client, err := control.New(loaded.ControlURL)
	if err != nil {
		return err
	}

	authConfig, err := client.AuthConfig(ctx)
	if err != nil {
		return err
	}

	device := &enroll.DeviceClient{
		AuthorityURL: authConfig.AuthorityURL,
		ClientID:     authConfig.ClientID,
		Scope:        authConfig.EnrollScope,
	}

	flow := &enroll.Flow{
		Device: device,
		Enroll: func(ctx context.Context, accessToken string) (*control.EnrollResult, error) {
			attrs := control.EnrollAttrs{
				InstanceKind:       instanceKind,
				Hostname:           host,
				OS:                 platformOS,
				Arch:               platformArch,
				MachineFingerprint: machineFingerprint(host, platformOS, platformArch),
			}
			if *reEnroll {
				return client.ReEnroll(ctx, targetInstanceID, accessToken, attrs)
			}
			return client.Enroll(ctx, accessToken, attrs)
		},
		Save: func(ctx context.Context, result *control.EnrollResult) error {
			secretStore := secrets.Default()
			reference := secrets.Ref(loaded.ControlURL, result.InstanceID)
			if err := secretStore.Set(ctx, reference, result.InstanceToken); err != nil {
				return fmt.Errorf("store instance credential: %w", err)
			}
			digest := sha256.Sum256([]byte(result.InstanceToken))

			return store.SaveEnrollment(ctx, state.Enrollment{
				InstanceID:   result.InstanceID,
				SecretRef:    reference,
				TokenSHA256:  digest[:],
				ExpiresAt:    result.TokenExpiresAt,
				ControlURL:   loaded.ControlURL,
				InstanceKind: instanceKind,
				EnrolledAt:   time.Now().UTC(),
			})
		},
		Out: stdout,
	}

	return flow.Run(ctx)
}

func runRecover(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("recover", flag.ContinueOnError)
	statePath := flags.String("state", "", "state database path")
	controlURL := flags.String("control", "", "control base URL")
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

	store, err := state.Open(loaded.StatePath)
	if err != nil {
		return err
	}
	defer store.Close()

	enrollment, err := store.Enrollment(ctx)
	if err != nil {
		return fmt.Errorf("read enrollment: %w", err)
	}
	if enrollment == nil {
		return errors.New("daemon is not enrolled")
	}
	if enrollment.ControlURL == "" {
		return errors.New("enrollment has no control URL")
	}

	enrolledURL := strings.TrimRight(enrollment.ControlURL, "/")
	requestedURL := strings.TrimRight(*controlURL, "/")
	if requestedURL == "" {
		requestedURL = strings.TrimRight(os.Getenv("SYMMETRY_CONTROL_URL"), "/")
	}
	if requestedURL != "" && requestedURL != enrolledURL {
		return fmt.Errorf("control URL %q does not match enrolled control URL %q", requestedURL, enrolledURL)
	}

	client, err := control.New(enrollment.ControlURL)
	if err != nil {
		return err
	}

	recoverBoundary := egress.New(scrubber.NewRegistry())
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := recoverBoundary.StructuredPayload(raw)
		return scrubbed, err
	})
	recoverRT := &daemonRuntime{
		store:      store,
		client:     client,
		enrollment: enrollment,
		boundary:   recoverBoundary,
	}

	runner := &replay.Runner{
		Store:                store,
		Secrets:              secrets.Default(),
		Client:               client,
		OnEffectDisposition:  settleGddEffectForRunner(recoverRT),
		OnEffectAcknowledged: completeGddSettlementAfterAck(recoverRT),
		OnReceiptAccepted:    settleSwitchStopProofReleaseForRunner(recoverRT),
		Out:                  stdout,
	}
	result, outboxErr := runner.Run(ctx)
	var writeErr error
	if outboxErr == nil || result.CheckpointBusy {
		_, writeErr = fmt.Fprintf(
			stdout,
			"recovered %d effect(s): %d replayed, %d still pending\n",
			result.Acknowledged,
			result.Replayed,
			result.Pending,
		)
	}

	// Always run local stopped run-env cleanup and worktree-release replay even
	// when generic outbox replay returns an error.
	// Verify enrollment scope non-destructively first so recover never silently
	// deletes pending worktree_releases / local_worktree_locks on an unscoped or
	// mismatched enrollment row.
	if scopeErr := store.VerifyAndBindEnrollmentScope(ctx, enrollment.Scope()); scopeErr != nil {
		return errors.Join(outboxErr, writeErr, scopeErr)
	}
	runtime, runtimeErr := openRuntimeAt(ctx, loaded.StatePath)
	if runtimeErr != nil {
		return errors.Join(outboxErr, writeErr, runtimeErr)
	}
	defer runtime.close()
	released, releaseErr := replayWorktreeReleases(ctx, runtime, stdout)
	if released > 0 {
		if _, relWriteErr := fmt.Fprintf(stdout, "replayed %d worktree release(s)\n", released); relWriteErr != nil {
			return errors.Join(outboxErr, writeErr, releaseErr, relWriteErr)
		}
	}
	collectorErr := recoverCollectorOutbox(ctx, loaded.StatePath, collectorRecoverFlags{
		ConfigPath: *configPath,
		Roots:      *roots,
		Repos:      repos,
	}, stdout)
	return errors.Join(outboxErr, writeErr, releaseErr, collectorErr)
}

func platform() (string, string, error) {
	switch runtime.GOOS {
	case "windows", "linux", "darwin":
	default:
		return "", "", fmt.Errorf("unsupported operating system %q", runtime.GOOS)
	}
	switch runtime.GOARCH {
	case "amd64", "arm64":
	default:
		return "", "", fmt.Errorf("unsupported architecture %q", runtime.GOARCH)
	}
	return runtime.GOOS, runtime.GOARCH, nil
}

func machineFingerprint(host, platformOS, platformArch string) string {
	digest := sha256.Sum256([]byte(host + "|" + platformOS + "|" + platformArch))
	return "fp:" + hex.EncodeToString(digest[:])
}

func versionText() string {
	text := "symmetryd " + version
	metadata := make([]string, 0, 2)
	if commit != "" && commit != "unknown" {
		metadata = append(metadata, "commit "+commit)
	}
	if buildDate != "" && buildDate != "unknown" {
		metadata = append(metadata, "built "+buildDate)
	}
	if len(metadata) > 0 {
		text += " (" + strings.Join(metadata, ", ") + ")"
	}
	return text
}

func printUsage(writer io.Writer) {
	fmt.Fprint(writer, `symmetryd `+version+`

Usage:
  symmetryd enroll [--re-enroll] [--instance-id ID] [--automation] [--hostname NAME] [--control URL] [--state PATH]
  symmetryd recover [--control URL] [--state PATH] [--config FILE] [--roots PATHS] [--repo slug=url[|root]]
  symmetryd cutover attest --drain-id UUID [--state PATH] [--control URL] [--out FILE]
  symmetryd cutover gate [--inventory FILE] [--control URL] [--control-cookie COOKIE] [--inventory-url URL] [--attestation FILE]... [--attestations-dir DIR] [--prior-verdict FILE] [--live-reverify] [--out FILE]
  symmetryd collect [--once] [--roots PATHS] [--repo slug=url[|root]] [--config FILE] [--interval 30s]
  symmetryd mcp-proxy [--state PATH] [--path /mcp/symmetry] [--token-ttl 3600]
  symmetryd status [--state PATH]
  symmetryd probe [--timeout 5s]
  symmetryd worktree status --path DIR
  symmetryd worktree register --path DIR
  symmetryd claim --path DIR --run ID --session ID
  symmetryd launch --path DIR --run ID --session ID --credential team|local [--credential-name NAME] [--claim ID --generation N --runtime-epoch N] -- COMMAND
  symmetryd release --path DIR --run ID --session ID
  symmetryd harness sync
  symmetryd harness status
  symmetryd harness apply-merge --proposal ID
  symmetryd heartbeat
  symmetryd serve [--interval 30s] [--config FILE] [--roots PATHS] [--repo slug=url[|root]]
  symmetryd gdd checkpoint|verify|post-reviews [flags]
  symmetryd version

Runtime subcommands execute inside the resident "symmetryd serve" process and
fail closed when it is not running. Pass absolute paths: they resolve against
the serve process's working directory, not the caller's.
`)
}

func hasIntervalFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--interval" || arg == "-interval" ||
			strings.HasPrefix(arg, "--interval=") || strings.HasPrefix(arg, "-interval=") {
			return true
		}
	}
	return false
}

func runServeRuntime(ctx context.Context, runtime *daemonRuntime, interval time.Duration, cfg collectorRecoverFlags, stdout io.Writer) error {
	var wg sync.WaitGroup
	if cfg.requested() {
		opts, err := collectorOptionsFromSources(ctx, cfg.ConfigPath, cfg.Roots, cfg.Repos)
		if err != nil {
			return err
		}
		if opts.RescanInterval <= 0 {
			opts.RescanInterval = defaultCollectorRescan
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := runCollectLoop(ctx, runtime, opts, stdout); err != nil && ctx.Err() == nil {
				fmt.Fprintf(stdout, "collector stopped: %v\n", err)
			}
		}()
	}

	syncErr := runSyncLoop(ctx, runtime, interval, stdout)
	wg.Wait()
	return syncErr
}
