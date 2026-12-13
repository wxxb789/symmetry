// Package claudecode adapts the Claude Code CLI (`claude`).
package claudecode

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the Claude Code adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the Claude Code integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.ClaudeCode,
		Binary:      "claude",
		AliasNames:  []string{"claude", "claude-code", "claude_code"},
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerNextTurn,
			Resume:              true,
			ReadonlyEnforcement: harness.ReadonlyToolFlag,
			UsageReporting:      harness.UsageUnknown,
		},
		CccName: "claude",
	}
}

// Start launches Claude's stream-json print transport.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// Invocation binds the canonical seed into `claude -p`.
func (Adapter) Invocation(req harness.InvocationRequest) (harness.Invocation, error) {
	args := append([]string(nil), req.Args...)
	if harness.HasAnyFlag(args, "-f", "--file", "--prompt-file", "-p", "--print", "--prompt") {
		return harness.Invocation{}, fmt.Errorf("conflicting prompt flag in argv for %s (daemon owns canonical turn seed injection)", harness.ClaudeCode)
	}
	if !harness.HasAnyFlag(args, "--output-format") {
		args = append(args, "--output-format", "stream-json", "--verbose")
	}
	args = append(args, "-p", seedPrompt(req))
	return harness.Invocation{
		Args:      args,
		SeedBound: true,
		SteerMode: harness.SteerUnsupported,
	}, nil
}

// BindNativeConfig projects frozen bundle settings via documented flags.
func (Adapter) BindNativeConfig(req harness.NativeConfigRequest) (harness.NativeConfigBinding, error) {
	directory := req.ProjectedDirs["CLAUDE_CONFIG_DIR"]
	var binding harness.NativeConfigBinding
	for _, file := range req.Files {
		if file.EnvKey != "CLAUDE_CONFIG_DIR" {
			continue
		}
		full := filepath.Join(directory, filepath.FromSlash(file.DestRel))
		lower := strings.ToLower(file.DestRel)
		switch {
		case lower == "settings.json":
			binding.ExtraArgs = append(binding.ExtraArgs, "--settings", full)
		case lower == "mcp.json" || strings.HasSuffix(lower, ".mcp.json"):
			binding.ExtraArgs = append(binding.ExtraArgs, "--mcp-config", full)
		case strings.HasSuffix(lower, ".md") && !strings.Contains(lower, "/skills/") && !strings.HasPrefix(lower, "skills/"):
			binding.ExtraArgs = append(binding.ExtraArgs, "--append-system-prompt-file", full)
		}
	}
	return binding, nil
}

func seedPrompt(req harness.InvocationRequest) string {
	return fmt.Sprintf("Read and execute strictly from the canonical Symmetry turn seed file at %s\n\nCanonical Turn Seed JSON:\n%s", req.SeedFile, string(req.Seed))
}

// Stdio reports Claude's documented stream-json print transport.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{
		Executable: "claude",
		Args:       []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose"},
		StdinPipe:  true,
	}, nil
}
