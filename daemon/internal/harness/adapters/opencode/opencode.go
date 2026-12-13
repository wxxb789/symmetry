// Package opencode adapts the OpenCode CLI (`opencode`).
//
// Start launches OpenCode's headless JSONL turn surface (`opencode run
// --format json`). The loopback HTTP+SSE server transport remains a separate
// driver outside this adapter and is not silently substituted.
package opencode

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the OpenCode adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the OpenCode integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Opencode,
		Binary:      "opencode",
		ListArgs:    []string{"models"},
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerNextTurn,
			Resume:              true,
			ReadonlyEnforcement: harness.ReadonlyToolFlag,
			UsageReporting:      harness.UsageUnknown,
		},
		CccName: "opencode",
	}
}

// Start launches OpenCode's headless JSONL turn surface.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// BindNativeConfig binds the frozen OpenCode config through documented env.
func (Adapter) BindNativeConfig(req harness.NativeConfigRequest) (harness.NativeConfigBinding, error) {
	directory := req.ProjectedDirs["OPENCODE_CONFIG_DIR"]
	var binding harness.NativeConfigBinding
	hasConfigFile := false
	for _, file := range req.Files {
		if file.EnvKey != "OPENCODE_CONFIG_DIR" {
			continue
		}
		switch strings.ToLower(file.DestRel) {
		case "opencode.json", "opencode.jsonc", "config.json":
			binding.ExtraEnv = append(binding.ExtraEnv, "OPENCODE_CONFIG="+filepath.Join(directory, filepath.FromSlash(file.DestRel)))
			hasConfigFile = true
		}
	}
	if directory != "" && (hasConfigFile || hasEnvKey(req.Files, "OPENCODE_CONFIG_DIR")) {
		binding.ExtraEnv = append(binding.ExtraEnv, "OPENCODE_CONFIG_DIR="+directory)
	}
	return binding, nil
}

func hasEnvKey(files []harness.NativeConfigFile, key string) bool {
	for _, file := range files {
		if file.EnvKey == key {
			return true
		}
	}
	return false
}

// Stdio reports OpenCode's headless JSONL turn surface.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{Executable: "opencode", Args: []string{"run", "--format", "json"}}, nil
}
