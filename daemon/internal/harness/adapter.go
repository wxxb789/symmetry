package harness

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ErrSeedUnverified reports that a CLI has no verified canonical-seed delivery
// surface, so a seeded turn must not be launched on it.
var ErrSeedUnverified = errors.New("harness: no verified canonical seed delivery surface")

// Adapter is everything specific to one coding-agent CLI. Turn callers do not
// drive it: they ask PlanLaunch (through registry.Plan) for a Launch.
type Adapter interface {
	// Describe returns the adapter's identity and declared matrix.
	Describe() Spec
	// Probe runs the bounded discovery probe.
	Probe(ctx context.Context, config ProbeConfig) (ProbeReport, error)
	// ValidateReadOnly fails closed unless the exact caller argv stays inside a
	// restriction this CLI documents for read-only turns.
	ValidateReadOnly(argv []string) error
	// Invocation binds the canonical turn seed into the child argv.
	Invocation(req InvocationRequest) (Invocation, error)
	// ParseStreamEvent decodes one native provider frame.
	ParseStreamEvent(raw map[string]any) (StreamEvent, bool)
	// BindNativeConfig translates projected bundle files into CLI flags and env.
	BindNativeConfig(req NativeConfigRequest) (NativeConfigBinding, error)
}

// Spec is the declarative half of an adapter. Embedding it gives every adapter
// its identity, bounded probe, honest declared matrix, and fail-closed defaults;
// adapters override only the surfaces their CLI actually has.
type Spec struct {
	HarnessKind Kind
	// Binary is the PATH name the CLI installs.
	Binary string
	// AliasNames are additional executable basenames that identify this CLI.
	AliasNames []string
	ListArgs   []string
	// Declared is the design-target matrix: a claim, never a discovery result.
	Declared Capabilities
	// CccName is the provider token the external ccc binary documents for this
	// CLI. Empty means switching through ccc is not evidenced.
	CccName string
}

// Describe returns the declarative description.
func (spec Spec) Describe() Spec { return spec }

// Probe runs the bounded, shell-free discovery probe for this CLI.
func (spec Spec) Probe(ctx context.Context, config ProbeConfig) (ProbeReport, error) {
	return ProbeCLI(ctx, config, spec.Binary, []string{"--version"}, spec.ListArgs)
}

// ValidateReadOnly refuses read-only turns by default. Only adapters with a
// documented restriction override it.
func (spec Spec) ValidateReadOnly([]string) error {
	return fmt.Errorf("harness %q does not provide a documented OS-enforced read-only sandbox", spec.HarnessKind)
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

// InvocationRequest is one canonical-seed turn projection request. It carries
// the caller's argv (without argv[0]) so the adapter can reject conflicting
// prompt flags rather than silently override them.
type InvocationRequest struct {
	AccessMode string
	ExecDir    string
	SeedFile   string
	Seed       []byte
	Args       []string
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
