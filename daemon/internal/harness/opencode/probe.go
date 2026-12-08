package opencode

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

const (
	DefaultExecutable = "opencode"
	TestedVersion     = "2.4.1"

	// TestedExecutableHash is the SHA-256 of the exact OpenCode 2.4.1 Windows PE this build
	// promotes; a same-version blob elsewhere must never promote an operation.
	TestedExecutableHash = "sha256:f3da11bf51ace25b86f52e20368d415451d200d6b48101d9f4e5d721b1d2020e"

	// testedLinuxExecutableHash is the recorded SHA-256 of the exact OpenCode 2.4.1 Linux ELF;
	// evidence-only, and Linux admission stays fail-closed until the dispatched owner row is green.
	testedLinuxExecutableHash = "sha256:ec93043f18f8a6b4d8e71ec9260e292ba6f91b66b142782135d40f0b58b0c152"

	// openCodeImplementationVersion is the promoted transport identity a runtime selects through adapter_version.
	openCodeImplementationVersion = "opencode-http-v2"

	// The pinned client answers --version and serve --help in ~0.2 s; five seconds keeps the
	// probe bounded without turning host contention into a daemon-startup failure (pi's bound).
	probeTimeout          = 5 * time.Second
	probeOutputLimitBytes = 64 << 10

	// openCodePlatformRefusalReason is the fail-closed Linux projection reason; it stays the
	// same reason class harness.NewOpenCodeAdapter reports so the compose rows see one refusal.
	openCodePlatformRefusalReason = "OpenCode V2 2.4.1 is promoted on Windows only: Linux admission stays fail-closed until the dispatched linux-native-v2-acceptance opencode_native_health row is green under the Linux v2 owner; V1 is not supported"

	// openCodeBlobRefusalReason names the exact-blob binding that a version line alone cannot satisfy.
	openCodeBlobRefusalReason = "opencode native support is bound to the exact tested executable blob; the resolved executable SHA-256 is unverified or does not match"
)

var (
	versionPattern        = regexp.MustCompile(`^(?:opencode v)?([0-9]+\.[0-9]+\.[0-9]+)$`)
	unsupportedOperations = "OpenCode V2 2.4.1 operation is not covered by the exact-blob promotion evidence"
)

// CommandRunner is the injection boundary for deterministic executable probes.
type CommandRunner interface {
	Run(context.Context, string, ...string) ([]byte, error)
}

type osCommandRunner struct{}

func (osCommandRunner) Run(ctx context.Context, executable string, args ...string) ([]byte, error) {
	return harness.RunProbeCommand(ctx, execution.Invocation{
		Program: executable,
		Args:    args,
	}, probeOutputLimitBytes, execution.RunBoundedCommand)
}

// ExecutableDigest implements harness.ExecutableHasher for the production probe path.
func (osCommandRunner) ExecutableDigest(ctx context.Context, executable string) (string, error) {
	return harness.HashExecutableFile(ctx, executable)
}

// Probe records version, serve-help and exact-blob transport evidence, then
// projects only the operations the Windows 2.4.1 evidence binds to this blob.
func (adapter *Adapter) Probe(ctx context.Context) (harness.Capabilities, error) {
	if adapter == nil {
		return harness.Capabilities{}, errors.New("opencode adapter is nil")
	}
	if ctx == nil {
		return harness.Capabilities{}, errors.New("opencode probe context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return harness.Capabilities{}, err
	}
	capabilities := harness.UnsupportedCapabilities(harness.KindOpenCode, unsupportedOperations)
	runner := adapter.runner
	if runner == nil {
		runner = osCommandRunner{}
	}
	versionOutput, err := harness.RunBoundedProbe(ctx, probeTimeout, func(probeContext context.Context) ([]byte, error) {
		return runner.Run(probeContext, adapter.executable, "--version")
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return openCodeProbeDidNotFinish(capabilities, "version", err)
		}
		capabilities.Unsupported[string(harness.CapabilityStart)] = "opencode version probe failed"
		return capabilities, fmt.Errorf("%w: opencode --version: %v", harness.ErrHarnessUnavailable, err)
	}
	version := parseVersion(string(versionOutput))
	capabilities.NativeVersion = version
	capabilities.VersionKnown = version != ""
	if version == "" {
		return openCodeVersionRefusal(runtime.GOOS, capabilities, fmt.Errorf("%w: unable to parse OpenCode version from %q", harness.ErrUnsupportedVersion, strings.TrimSpace(string(versionOutput))))
	}
	if version != TestedVersion {
		return openCodeVersionRefusal(runtime.GOOS, capabilities, fmt.Errorf("%w: OpenCode %s is not in the tested version set", harness.ErrUnsupportedVersion, version))
	}
	helpOutput, err := harness.RunBoundedProbe(ctx, probeTimeout, func(probeContext context.Context) ([]byte, error) {
		return runner.Run(probeContext, adapter.executable, "serve", "--help")
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return openCodeProbeDidNotFinish(capabilities, "serve help", err)
		}
		return capabilities, fmt.Errorf("%w: OpenCode serve help probe failed: %v", harness.ErrNativeUnverified, err)
	}
	if !hasServeHelp(string(helpOutput)) {
		return capabilities, fmt.Errorf("%w: OpenCode serve help does not advertise required loopback options", harness.ErrNativeUnverified)
	}
	capabilities.TransportVerified = true
	if err := ctx.Err(); err != nil {
		return openCodeProbeDidNotFinish(capabilities, "serve help", err)
	}
	digest, hashKnown := openCodeExecutableDigest(ctx, adapter.executable, runner)
	if err := ctx.Err(); err != nil {
		return openCodeProbeDidNotFinish(capabilities, "digest", err)
	}
	return openCodeCapabilitiesForPlatform(runtime.GOOS, capabilities, hashKnown && digest == TestedExecutableHash)
}

// openCodeProbeDidNotFinish keeps a canceled or expired probe inside the tolerated
// ErrHarnessUnavailable class while errors.Is still reaches the context sentinel.
func openCodeProbeDidNotFinish(capabilities harness.Capabilities, step string, err error) (harness.Capabilities, error) {
	return capabilities, &probeNotFinishedError{step: step, cause: err}
}

// probeNotFinishedError unwraps to the tolerated class and exposes the bounded probe's
// context sentinel through Is, not as an independent joined failure.
type probeNotFinishedError struct {
	step  string
	cause error
}

func (err *probeNotFinishedError) Error() string {
	return fmt.Sprintf("%v: opencode %s probe did not finish: %v", harness.ErrHarnessUnavailable, err.step, err.cause)
}

func (err *probeNotFinishedError) Unwrap() error { return harness.ErrHarnessUnavailable }

func (err *probeNotFinishedError) Is(target error) bool { return errors.Is(err.cause, target) }

// openCodeExecutableDigest returns the SHA-256 of the exact executable bytes, or false when the
// bytes cannot be verified; a hasher-less fixture runner stays unverifiable, never host-hashed.
func openCodeExecutableDigest(ctx context.Context, executable string, runner CommandRunner) (string, bool) {
	hasher, ok := runner.(harness.ExecutableHasher)
	if !ok {
		return "", false
	}
	return harness.ResolveExecutableDigest(ctx, executable, hasher)
}

// openCodeVersionRefusal keeps the Linux refusal class the unavailable adapter already
// produced; only Windows keeps the ErrUnsupportedVersion daemon-startup contract.
func openCodeVersionRefusal(platform string, capabilities harness.Capabilities, versionErr error) (harness.Capabilities, error) {
	if platform == "windows" {
		return capabilities, versionErr
	}
	return rejectOpenCode(capabilities, openCodePlatformRefusalReason, harness.ErrHarnessUnavailable)
}

// openCodeCapabilitiesForPlatform promotes start/events/cancel only for the exact tested Windows
// blob; Linux keeps the compose rows' ErrHarnessUnavailable and a foreign blob ErrNativeUnverified.
func openCodeCapabilitiesForPlatform(platform string, capabilities harness.Capabilities, executableHashMatched bool) (harness.Capabilities, error) {
	if platform != "windows" {
		return rejectOpenCode(capabilities, openCodePlatformRefusalReason, harness.ErrHarnessUnavailable)
	}
	if !executableHashMatched {
		return rejectOpenCode(capabilities, openCodeBlobRefusalReason, harness.ErrNativeUnverified)
	}
	capabilities.Verified = true
	capabilities.ImplementationVersion = openCodeImplementationVersion
	capabilities.ProtocolVersion = 1
	capabilities.Start = true
	capabilities.Events = true
	capabilities.Cancel = true
	for _, capability := range []harness.Capability{harness.CapabilityStart, harness.CapabilityEvents, harness.CapabilityCancel} {
		delete(capabilities.Unsupported, string(capability))
	}
	capabilities.Unsupported[string(harness.CapabilityHandoff)] = "OpenCode native handoff is not verified"
	capabilities.Unsupported[string(harness.CapabilityGuidance)] = "OpenCode native steer application is not verified as guidance"
	capabilities.Unsupported[string(harness.CapabilityPause)] = "OpenCode interruption is cancellation, not safe pause"
	capabilities.Unsupported[string(harness.CapabilityApprovalResponse)] = "OpenCode permission prompts have no verified response path"
	capabilities.Unsupported[string(harness.CapabilityProviderAccess)] = "OpenCode provider broker bridge is not verified"
	capabilities.Unsupported[string(harness.CapabilityResume)] = "OpenCode native resume is not verified"
	capabilities.Unsupported[string(harness.CapabilityUsage)] = "OpenCode native usage counters are not reconciled against provider billing"
	capabilities.Unsupported[string(harness.CapabilityHardCostLimit)] = "OpenCode provider-enforced hard cost limit is not verified"
	if err := capabilities.Validate(); err != nil {
		return harness.Capabilities{}, fmt.Errorf("opencode capability contract: %w", err)
	}
	return capabilities, nil
}

// rejectOpenCode fails the four staged operations closed under one reason and validates the
// projection, so no caller observes a partially promoted or malformed capability map.
func rejectOpenCode(capabilities harness.Capabilities, reason string, sentinel error) (harness.Capabilities, error) {
	for _, capability := range []harness.Capability{
		harness.CapabilityStart, harness.CapabilityEvents, harness.CapabilityCancel, harness.CapabilityResume,
	} {
		capabilities.Unsupported[string(capability)] = reason
	}
	if err := capabilities.Validate(); err != nil {
		return harness.Capabilities{}, fmt.Errorf("opencode capability contract: %w", err)
	}
	return capabilities, fmt.Errorf("%w: %s", sentinel, reason)
}

func parseVersion(output string) string {
	match := versionPattern.FindStringSubmatch(strings.TrimSpace(output))
	if len(match) == 2 {
		return match[1]
	}
	return ""
}

func hasServeHelp(output string) bool {
	value := strings.ToLower(output)
	return strings.Contains(value, "opencode serve") &&
		strings.Contains(value, "--hostname") &&
		strings.Contains(value, "--port")
}
