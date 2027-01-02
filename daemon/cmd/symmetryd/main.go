// Command symmetryd supervises local coding-agent CLIs for one Symmetry instance.
package main

import (
	"cmp"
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/enroll"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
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
		return runViaResident(sigCtx, args, os.Stdin, stdout, stderr)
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
	if err := writeResidentStatus(ctx, loaded.StatePath, stdout); err != nil {
		return err
	}
	stranded, err := execution.StrandedWriters(ctx, store)
	if err != nil {
		return err
	}
	for _, writer := range stranded {
		if _, err := fmt.Fprintln(stdout, writer); err != nil {
			return err
		}
	}
	return nil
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
	var automation *bool // nil unless --automation is passed
	flags.BoolFunc("automation", "enroll a dedicated automation instance", func(value string) error {
		passed, err := strconv.ParseBool(value)
		automation = &passed
		return err
	})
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

	var targetInstanceID string
	instanceKind := kindFor(automation, "")
	requestedControl := *controlURL
	if *reEnroll {
		existing, err := store.Enrollment(ctx)
		if err != nil {
			return fmt.Errorf("read existing enrollment for --re-enroll: %w", err)
		}
		targetInstanceID, instanceKind, requestedControl, err = reEnrollDefaults(existing, *instanceIDFlag, automation, requestedControl)
		if err != nil {
			return err
		}
	}
	if requestedControl != "" {
		loaded.ControlURL = requestedControl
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

// reEnrollDefaults fills each value --re-enroll left empty from the persisted
// enrollment, which may be absent when --instance-id names the identity. A nil
// automation means the operator did not pass --automation.
func reEnrollDefaults(existing *state.Enrollment, instanceID string, automation *bool, controlURL string) (string, string, string, error) {
	instanceID = strings.TrimSpace(instanceID)
	var persistedKind string
	if existing != nil {
		instanceID = cmp.Or(instanceID, existing.InstanceID)
		persistedKind = existing.InstanceKind
		controlURL = cmp.Or(controlURL, existing.ControlURL)
	}
	if instanceID == "" {
		return "", "", "", errors.New("--re-enroll requires --instance-id or an existing local enrollment")
	}
	return instanceID, kindFor(automation, persistedKind), controlURL, nil
}

// kindFor lets a passed --automation decide the instance kind; without it the
// persisted kind stands, and a new identity is a member.
func kindFor(automation *bool, persisted string) string {
	switch {
	case automation == nil:
		return cmp.Or(persisted, "member")
	case *automation:
		return "automation"
	default:
		return "member"
	}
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
	recoverRT := &daemonRuntime{
		store:      store,
		client:     client,
		enrollment: enrollment,
		boundary:   recoverBoundary,
	}
	store.SetOutboxScrubber(recoverRT.scrubStructured)

	var report outbox.Report
	token, outboxErr := enrollmentToken(ctx, enrollment)
	if outboxErr == nil {
		recoverRT.token = token
		receipts := recoverRT.outbox()
		receipts.Out = stdout
		report, outboxErr = receipts.Drain(ctx, outbox.HaltOnFailure)
	}
	var writeErr error
	if outboxErr == nil || report.CheckpointBusy {
		_, writeErr = fmt.Fprintf(
			stdout,
			"recovered %d effect(s): %d replayed, %d still pending\n",
			report.Acknowledged,
			report.Replayed,
			report.Pending,
		)
	}

	// Always replay worktree releases, even when generic outbox replay returns
	// an error.
	runtime, runtimeErr := openRuntimeAt(ctx, loaded.StatePath)
	if runtimeErr != nil {
		return errors.Join(outboxErr, writeErr, runtimeErr)
	}
	defer runtime.close()
	released, releaseErr := runtime.execution().ReplayReleases(ctx, stdout, 0)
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
  symmetryd collect [--once] [--roots PATHS] [--repo slug=url[|root]] [--config FILE] [--interval 30s]
  symmetryd mcp-proxy [--state PATH] [--path /mcp/symmetry] [--token-ttl 3600]
  symmetryd status [--state PATH]
  symmetryd probe [--timeout 5s]
  symmetryd worktree status --path DIR
  symmetryd worktree register --path DIR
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
