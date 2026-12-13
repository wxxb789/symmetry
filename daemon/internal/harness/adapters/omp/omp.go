// Package omp adapts the OMP CLI (`omp`).
package omp

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the OMP adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the OMP integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Omp,
		Binary:      "omp",
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerNativeMidTurn,
			Resume:              true,
			ReadonlyEnforcement: harness.ReadonlyToolFlag,
			UsageReporting:      harness.UsageUnknown,
		},
		CccName: "omp",
	}
}

// Start launches OMP's JSONL RPC transport.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// BindNativeConfig binds frozen OMP artifacts through documented non-auth flags.
func (Adapter) BindNativeConfig(req harness.NativeConfigRequest) (harness.NativeConfigBinding, error) {
	directory := req.ProjectedDirs["PI_CONFIG_DIR"]
	if !hasEnvKey(req.Files, "PI_CONFIG_DIR") {
		return harness.NativeConfigBinding{}, nil
	}
	args, err := instanceLocalArgs(req, directory)
	if err != nil {
		return harness.NativeConfigBinding{}, err
	}
	return harness.NativeConfigBinding{ExtraArgs: args}, nil
}

func instanceLocalArgs(req harness.NativeConfigRequest, directory string) ([]string, error) {
	var configPaths []string
	skillRoots := map[string]struct{}{}
	var rules []harness.NativeConfigFile

	for _, file := range req.Files {
		if file.EnvKey != "PI_CONFIG_DIR" {
			continue
		}
		full := filepath.Join(directory, filepath.FromSlash(file.DestRel))
		lower := strings.ToLower(file.DestRel)
		switch {
		case lower == "config.yml" || lower == "config.yaml" || lower == "settings.json":
			configPaths = append(configPaths, full)
		case file.Skill || strings.HasPrefix(lower, "skills/"):
			skillRoots[collectionDir(directory, file.DestRel, "skills")] = struct{}{}
		case file.Rule || strings.HasSuffix(lower, ".md"):
			rules = append(rules, file)
		}
	}

	sort.Strings(configPaths)
	var args []string
	for _, path := range configPaths {
		args = append(args, "--config", path)
	}
	for _, directory := range sortedKeys(skillRoots) {
		args = append(args, "--skill", directory)
	}
	if len(rules) == 0 {
		return args, nil
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].DestRel < rules[j].DestRel })
	if len(rules) == 1 {
		return append(args, "--append-system-prompt", filepath.Join(directory, filepath.FromSlash(rules[0].DestRel))), nil
	}
	const combinedRel = "omp-combined-append-system.md"
	var combined strings.Builder
	for i, rule := range rules {
		if req.ContainsAtImport != nil && req.ContainsAtImport(rule.Content) {
			return nil, fmt.Errorf("bind omp instance_local rule %q: multi-rule OMP bundles containing @-import directives cannot be losslessly combined under OMP's scalar --append-system-prompt flag", rule.DestRel)
		}
		if i > 0 {
			combined.WriteString("\n\n---\n\n")
		}
		combined.Write(rule.Content)
	}
	combinedBytes := []byte(combined.String())
	if req.ContainsAtImport != nil && req.ContainsAtImport(combinedBytes) {
		return nil, fmt.Errorf("bind omp instance_local combined rules: concatenated multi-rule OMP prompt introduces @-import directives under OMP's scalar --append-system-prompt flag")
	}
	if req.WriteFile == nil {
		return nil, fmt.Errorf("bind omp instance_local combined rules: no confined writer available")
	}
	if err := req.WriteFile(combinedRel, combinedBytes); err != nil {
		return nil, fmt.Errorf("write combined OMP append-system-prompt: %w", err)
	}
	return append(args, "--append-system-prompt", filepath.Join(req.RunRoot, combinedRel)), nil
}

func collectionDir(base, destRel, prefix string) string {
	parts := strings.Split(strings.TrimPrefix(filepath.ToSlash(destRel), "/"), "/")
	if len(parts) >= 2 && strings.EqualFold(parts[0], prefix) {
		return filepath.Join(base, parts[0], parts[1])
	}
	return filepath.Dir(filepath.Join(base, filepath.FromSlash(destRel)))
}

func sortedKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func hasEnvKey(files []harness.NativeConfigFile, key string) bool {
	for _, file := range files {
		if file.EnvKey == key {
			return true
		}
	}
	return false
}

// ProjectEnvAliases mirrors OMP's projected PI_CONFIG_DIR into
// PI_CODING_AGENT_DIR because OMP resolves both names for the same state root.
func (Adapter) ProjectEnvAliases(env []string) []string {
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok && key == "PI_CONFIG_DIR" {
			return []string{"PI_CODING_AGENT_DIR=" + value}
		}
	}
	return nil
}

// Stdio reports OMP's documented JSONL RPC transport.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{Executable: "omp", Args: []string{"--mode", "rpc"}, StdinPipe: true}, nil
}
