// Package opencode adapts the OpenCode CLI (`opencode`).
package opencode

import (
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
		if hasConfigFile {
			break
		}
	}
	if directory != "" && (hasConfigFile || harness.HasNativeEnvKey(req.Files, "OPENCODE_CONFIG_DIR")) {
		binding.ExtraEnv = append(binding.ExtraEnv, "OPENCODE_CONFIG_DIR="+directory)
	}
	return binding, nil
}
