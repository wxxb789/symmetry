// Package codex adapts the Codex CLI (`codex`).
package codex

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the Codex adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the Codex integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Codex,
		Binary:      "codex",
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerNativeMidTurn,
			Resume:              true,
			ReadonlyEnforcement: harness.ReadonlyOSSandbox,
			UsageReporting:      harness.UsageUnknown,
		},
		CccName: "codex",
	}
}

// Start launches Codex's stdio app-server JSON-RPC transport.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// Invocation binds the canonical seed into `codex exec` (writer) or a fixed
// read-only invocation (readonly).
func (Adapter) Invocation(req harness.InvocationRequest) (harness.Invocation, error) {
	args := append([]string(nil), req.Args...)
	if harness.HasAnyFlag(args, "-f", "--file", "--prompt-file", "-p", "--print", "--prompt") {
		return harness.Invocation{}, fmt.Errorf("conflicting prompt flag in argv for %s (daemon owns canonical turn seed injection)", harness.Codex)
	}
	prompt := seedPrompt(req)
	if req.AccessMode == "readonly" {
		fixedArgs := []string{"exec", "--sandbox", "read-only", "--json", "--cd", req.ExecDir}
		if model, ok := harness.ExtractModelFlag(args); ok {
			fixedArgs = append(fixedArgs, "--model", model)
		}
		fixedArgs = append(fixedArgs, prompt)
		return harness.Invocation{Args: fixedArgs, SeedBound: true, SteerMode: harness.SteerUnsupported}, nil
	}
	if len(args) == 0 {
		args = []string{"exec", "--json"}
	} else if !harness.HasAnyFlag(args, "--json") {
		args = append(args, "--json")
	}
	args = append(args, prompt)
	return harness.Invocation{Args: args, SeedBound: true, SteerMode: harness.SteerUnsupported}, nil
}

// ValidateReadOnly enforces Codex's documented OS sandbox allowlist.
func (Adapter) ValidateReadOnly(argv []string, liveWorktreeDir string) error {
	if len(argv) == 0 {
		return fmt.Errorf("readonly turn requires a non-empty command")
	}
	cleanLive := strings.ToLower(filepath.Clean(liveWorktreeDir))
	slashLive := strings.ToLower(filepath.ToSlash(filepath.Clean(liveWorktreeDir)))
	for _, arg := range argv {
		lower := strings.ToLower(strings.TrimSpace(arg))
		if cleanLive != "" && (strings.Contains(lower, cleanLive) || strings.Contains(strings.ToLower(filepath.ToSlash(arg)), slashLive)) {
			return fmt.Errorf("readonly boundary violation: argv %q references live checkout path", arg)
		}
	}
	for i := 1; i < len(argv); i++ {
		arg := strings.TrimSpace(argv[i])
		lower := strings.ToLower(arg)
		switch {
		case i == 1 && lower == "exec":
			continue
		case lower == "--json":
			continue
		case lower == "--sandbox=read-only":
			continue
		case lower == "--sandbox":
			if i+1 >= len(argv) || strings.ToLower(strings.TrimSpace(argv[i+1])) != "read-only" {
				return fmt.Errorf("readonly boundary violation: %s --sandbox must be read-only", harness.Codex)
			}
			i++
		case strings.HasPrefix(lower, "--model="):
			value := strings.TrimSpace(arg[len("--model="):])
			if value == "" || strings.HasPrefix(value, "-") {
				return fmt.Errorf("readonly boundary violation: invalid --model value %q", arg)
			}
		case lower == "--model":
			if i+1 >= len(argv) || strings.TrimSpace(argv[i+1]) == "" || strings.HasPrefix(strings.TrimSpace(argv[i+1]), "-") {
				return fmt.Errorf("readonly boundary violation: invalid --model argument")
			}
			i++
		default:
			return fmt.Errorf("readonly boundary violation: non-allowlisted argument %q disallowed on readonly turn", arg)
		}
	}
	return nil
}

// BindNativeConfig renders frozen Codex config.toml keys as `-c` overrides.
func (Adapter) BindNativeConfig(req harness.NativeConfigRequest) (harness.NativeConfigBinding, error) {
	var binding harness.NativeConfigBinding
	for _, file := range req.Files {
		if file.EnvKey != "CODEX_HOME" || !strings.EqualFold(file.DestRel, "config.toml") {
			continue
		}
		overrides, err := cliOverridesFromTOML(file.Content)
		if err != nil {
			return harness.NativeConfigBinding{}, fmt.Errorf("bind codex instance_local config.toml: %w", err)
		}
		for _, override := range overrides {
			binding.ExtraArgs = append(binding.ExtraArgs, "-c", override)
		}
	}
	return binding, nil
}

func seedPrompt(req harness.InvocationRequest) string {
	return fmt.Sprintf("Read and execute strictly from the canonical Symmetry turn seed file at %s\n\nCanonical Turn Seed JSON:\n%s", req.SeedFile, string(req.Seed))
}

// Stdio reports Codex's documented app-server transport.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{Executable: "codex", Args: []string{"app-server"}, StdinPipe: true}, nil
}
