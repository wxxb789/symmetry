package harness

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ErrTransportUnavailable reports that a CLI's native session transport is not
// implemented for this adapter yet. It fails closed instead of starting an
// unverified process shape.
var ErrTransportUnavailable = errors.New("harness: native session transport is not implemented")

// ErrSeedUnverified reports that a CLI has no verified canonical-seed delivery
// surface, so a seeded turn must not be launched on it.
var ErrSeedUnverified = errors.New("harness: no verified canonical seed delivery surface")

// Adapter is the complete integration surface for one coding-agent CLI.
// Probe, capability, session, argument-projection, and native-config knowledge
// live in the adapter package, never in a caller switch.
type Adapter interface {
	Kind() Kind
	Executable() string
	Aliases() []string
	DeclaredCapabilities() Capabilities
	CccTarget() (string, bool)
	Discoverable() bool
	Probe(ctx context.Context, config ProbeConfig) (ProbeReport, error)
	Start(ctx context.Context, req StartRequest, sink EventSink) (Session, error)
	Stdio() (StdioConfig, error)
	Invocation(req InvocationRequest) (Invocation, error)
	BindNativeConfig(req NativeConfigRequest) (NativeConfigBinding, error)
	ParseStreamEvent(raw map[string]any) (StreamEvent, bool)
	ProjectEnvAliases(env []string) []string
	ValidateReadOnly(args []string, liveWorktreeDir string) error
	DispatchReady() error
}

// Spec is the declarative half of an adapter. Embedding it gives every adapter
// its identity, bounded probe, and honest declared matrix; adapters override
// Start, Invocation, or BindNativeConfig only where the CLI has that surface.
type Spec struct {
	HarnessKind Kind
	Binary      string
	AliasNames  []string
	ListArgs    []string
	Declared    Capabilities
	CccName     string
	Hidden      bool
	VersionArgs []string
	Transport   *StdioConfig
}

// Kind returns the CLI family.
func (spec Spec) Kind() Kind { return spec.HarnessKind }

// Executable returns the PATH name the CLI installs.
func (spec Spec) Executable() string { return spec.Binary }

// Aliases returns additional executable basenames that identify this CLI.
func (spec Spec) Aliases() []string { return append([]string(nil), spec.AliasNames...) }

// DeclaredCapabilities returns the design-target matrix. It is a claim, never a
// discovery result.
func (spec Spec) DeclaredCapabilities() Capabilities { return spec.Declared }

// CccTarget reports the provider token the external ccc binary documents for
// this adapter, and whether switching through ccc is evidenced at all.
func (spec Spec) CccTarget() (string, bool) {
	if spec.CccName == "" {
		return "", false
	}
	return spec.CccName, true
}

// Discoverable reports whether heartbeat discovery advertises this adapter.
func (spec Spec) Discoverable() bool { return !spec.Hidden }

// Probe runs the bounded, shell-free discovery probe for this CLI.
func (spec Spec) Probe(ctx context.Context, config ProbeConfig) (ProbeReport, error) {
	versionArgs := spec.VersionArgs
	if len(versionArgs) == 0 {
		versionArgs = []string{"--version"}
	}
	return ProbeCLI(ctx, config, spec.Binary, versionArgs, spec.ListArgs)
}

// Start fails closed unless the adapter implements its verified native
// transport (either via Spec.Transport or by overriding Start).
func (spec Spec) Start(ctx context.Context, req StartRequest, sink EventSink) (Session, error) {
	config, err := spec.Stdio()
	if err != nil {
		return nil, err
	}
	return StartStdio(ctx, config, req, sink)
}

// Invocation fails closed unless the adapter implements canonical seed binding.
func (spec Spec) Invocation(InvocationRequest) (Invocation, error) {
	return Invocation{}, fmt.Errorf("%w: %s", ErrSeedUnverified, spec.HarnessKind)
}

// BindNativeConfig projects no documented non-auth CLI binding by default.
func (spec Spec) BindNativeConfig(NativeConfigRequest) (NativeConfigBinding, error) {
	return NativeConfigBinding{}, nil
}

// ParseStreamEvent recognizes no native provider frame by default: a CLI with
// no verified structured event stream contributes no turn telemetry.
func (spec Spec) ParseStreamEvent(map[string]any) (StreamEvent, bool) {
	return StreamEvent{}, false
}

// ProbeConfig carries bounded probe inputs with production defaults already
// resolved by Discover.
type ProbeConfig struct {
	Lookup   func(name string) (string, bool)
	Probe    ProbeFunc
	Dir      string
	Env      []string
	Timeout  time.Duration
	MaxBytes int
}

// ProbeReport is what one bounded CLI probe established. Missing fields are
// explicit unknowns, never assumed guarantees.
type ProbeReport struct {
	Executable    string
	Installed     bool
	Version       string
	VersionSource string
	Models        []Model
	ModelSource   string
	Verified      VerifiedCapabilities
	ProbeErrors   []ProbeError
	TimedOut      bool
	Overflow      bool
}

// StartRequest describes one native session launch.
type StartRequest struct {
	Dir        string
	Env        []string
	AccessMode string
	Executable string
	ExtraArgs  []string
	StopGrace  time.Duration
}

// StdioConfig is the adapter-specific process shape handed to the shared
// stdio session runner.
type StdioConfig struct {
	Executable string
	Args       []string
	StdinPipe  bool
}

// StartStdio starts one adapter-declared stdio transport and streams its lines.
func StartStdio(ctx context.Context, config StdioConfig, req StartRequest, sink EventSink) (Session, error) {
	path := req.Executable
	if path == "" {
		path = config.Executable
	}
	return StartSession(ctx, SessionSpec{
		Path:      path,
		Args:      append(append([]string(nil), config.Args...), req.ExtraArgs...),
		Dir:       req.Dir,
		Env:       req.Env,
		StdinPipe: config.StdinPipe,
		StopGrace: req.StopGrace,
	}, sink)
}

// InvocationRequest is one canonical-seed turn projection request. It carries
// the caller's argv (without argv[0]) so the adapter can reject conflicting
// prompt flags rather than silently override them.
type InvocationRequest struct {
	AccessMode      string
	LiveWorktreeDir string
	ExecDir         string
	SeedFile        string
	Seed            []byte
	Args            []string
}

// Invocation is the exact child argv for one seeded turn.
type Invocation struct {
	Args      []string
	SeedBound bool
	SteerMode SteerMode
}

// NativeConfigFile is one projected bundle file. Skill and Rule are resolved by
// the bundle engine so adapters never import the harnesssync vocabulary.
type NativeConfigFile struct {
	EnvKey  string
	DestRel string
	Content []byte
	Skill   bool
	Rule    bool
}

// NativeConfigRequest asks an adapter to translate projected native files into
// its documented non-auth CLI flags and environment.
type NativeConfigRequest struct {
	RunRoot          string
	Files            []NativeConfigFile
	ProjectedDirs    map[string]string
	WriteFile        func(rel string, content []byte) error
	ContainsAtImport func([]byte) bool
}

// NativeConfigBinding is the argv/env binding an adapter computed.
type NativeConfigBinding struct {
	ExtraArgs []string
	ExtraEnv  []string
}

// HasNativeEnvKey reports whether any projected file targets envKey.
func HasNativeEnvKey(files []NativeConfigFile, envKey string) bool {
	for _, file := range files {
		if file.EnvKey == envKey {
			return true
		}
	}
	return false
}

// SeedPrompt formats the canonical Symmetry turn seed prompt bound into
// one-shot native CLI invocations.
func SeedPrompt(req InvocationRequest) string {
	return fmt.Sprintf("Read and execute strictly from the canonical Symmetry turn seed file at %s\n\nCanonical Turn Seed JSON:\n%s", req.SeedFile, string(req.Seed))
}

// CollectionDir resolves the top-level collection entry directory under base
// for a projected file (e.g. `<base>/skills/<slug>`), falling back to the
// file's parent directory.
func CollectionDir(base, destRel, prefix string) string {
	parts := strings.Split(strings.TrimPrefix(filepath.ToSlash(destRel), "/"), "/")
	if len(parts) >= 2 && strings.EqualFold(parts[0], prefix) {
		return filepath.Join(base, parts[0], parts[1])
	}
	return filepath.Dir(filepath.Join(base, filepath.FromSlash(destRel)))
}

// MergeEnv collapses duplicate environment keys last-wins and returns a
// deterministic, sorted child environment.
func MergeEnv(base, extra []string) []string {
	return normalizeEnv(append(append([]string(nil), base...), extra...))
}

// DispatchReady reports whether this adapter may launch turns at all.
func (spec Spec) DispatchReady() error { return nil }

// ValidateReadOnly rejects a read-only turn unless the adapter can enforce an
// OS sandbox over the exact caller argv. Only adapters with a documented OS
// sandbox override it.
func (spec Spec) ValidateReadOnly([]string, string) error {
	return fmt.Errorf("harness %q does not provide a documented OS-enforced read-only sandbox", spec.HarnessKind)
}

// HasAnyFlag reports whether args carries flag or flag=value.
func HasAnyFlag(args []string, flags ...string) bool {
	for _, arg := range args {
		for _, flag := range flags {
			if arg == flag || strings.HasPrefix(arg, flag+"=") {
				return true
			}
		}
	}
	return false
}

// ExtractModelFlag extracts an optional validated `--model <value>` from args.
func ExtractModelFlag(args []string) (string, bool) {
	for index := 0; index < len(args); index++ {
		if strings.HasPrefix(args[index], "--model=") {
			value := strings.TrimSpace(strings.TrimPrefix(args[index], "--model="))
			if value != "" && !strings.HasPrefix(value, "-") {
				return value, true
			}
		} else if args[index] == "--model" && index+1 < len(args) {
			value := strings.TrimSpace(args[index+1])
			if value != "" && !strings.HasPrefix(value, "-") {
				return value, true
			}
		}
	}
	return "", false
}

// ProjectEnvAliases maps one projected native config environment to additional
// names a CLI resolves for the same state directory. The base adapter adds none.
func (spec Spec) ProjectEnvAliases([]string) []string { return nil }

// Stdio reports the adapter's verified native stdio transport shape.
func (spec Spec) Stdio() (StdioConfig, error) {
	if spec.Transport == nil {
		return StdioConfig{}, fmt.Errorf("%w: %s", ErrTransportUnavailable, spec.HarnessKind)
	}
	config := *spec.Transport
	if config.Executable == "" {
		config.Executable = spec.Binary
	}
	config.Args = append([]string(nil), config.Args...)
	return config, nil
}
