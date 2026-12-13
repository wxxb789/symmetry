// Package pi adapts the Pi CLI (`pi`).
package pi

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the Pi adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the Pi integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Pi,
		Binary:      "pi",
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerNextTurn,
			Resume:              true,
			ReadonlyEnforcement: harness.ReadonlyToolFlag,
			UsageReporting:      harness.UsageUnknown,
		},
		CccName: "pi",
	}
}

// Start launches Pi's JSONL RPC transport.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// BindNativeConfig binds frozen Pi artifacts through documented non-auth flags.
func (Adapter) BindNativeConfig(req harness.NativeConfigRequest) (harness.NativeConfigBinding, error) {
	directory := req.ProjectedDirs["PI_CODING_AGENT_DIR"]
	if !hasEnvKey(req.Files, "PI_CODING_AGENT_DIR") {
		return harness.NativeConfigBinding{}, nil
	}
	args, err := instanceLocalArgs(directory, req.Files)
	if err != nil {
		return harness.NativeConfigBinding{}, err
	}
	return harness.NativeConfigBinding{ExtraArgs: args}, nil
}

func instanceLocalArgs(directory string, files []harness.NativeConfigFile) ([]string, error) {
	var args []string
	skillRoots := map[string]struct{}{}
	templateRoots := map[string]struct{}{}
	themeRoots := map[string]struct{}{}
	var rules []string

	for _, file := range files {
		if file.EnvKey != "PI_CODING_AGENT_DIR" {
			continue
		}
		full := filepath.Join(directory, filepath.FromSlash(file.DestRel))
		lower := strings.ToLower(file.DestRel)
		switch {
		case lower == "settings.json":
			settings, err := settingsArgs(file.Content)
			if err != nil {
				return nil, fmt.Errorf("bind pi instance_local settings.json: %w", err)
			}
			args = append(args, settings...)
		case file.Skill || strings.HasPrefix(lower, "skills/"):
			skillRoots[collectionDir(directory, file.DestRel, "skills")] = struct{}{}
		case lower == "mcp.json":
			return nil, fmt.Errorf(
				"bind pi instance_local %s: Pi 1.8.0 has no non-auth CLI flag to bind frozen mcp.json without overriding PI_CODING_AGENT_DIR; use team_credential mode or a consented project/user mcp.json flow",
				file.DestRel,
			)
		case strings.HasPrefix(lower, "prompts/") || strings.HasPrefix(lower, "prompt-templates/"):
			templateRoots[filepath.Dir(full)] = struct{}{}
		case strings.HasPrefix(lower, "themes/"):
			themeRoots[filepath.Dir(full)] = struct{}{}
		case file.Rule || strings.HasSuffix(lower, ".md"):
			rules = append(rules, full)
		}
	}

	for _, directory := range sortedKeys(skillRoots) {
		args = append(args, "--skill", directory)
	}
	for _, directory := range sortedKeys(templateRoots) {
		args = append(args, "--prompt-template", directory)
	}
	for _, directory := range sortedKeys(themeRoots) {
		args = append(args, "--theme", directory)
	}
	sort.Strings(rules)
	for _, path := range rules {
		args = append(args, "--append-system-prompt", path)
	}
	return args, nil
}

func settingsArgs(raw []byte) ([]string, error) {
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	var args []string
	provider, _ := config["defaultProvider"].(string)
	if provider == "" {
		provider, _ = config["provider"].(string)
	}
	model, _ := config["defaultModel"].(string)
	if model == "" {
		model, _ = config["model"].(string)
	}
	if provider != "" && model != "" && !strings.Contains(model, "/") {
		args = append(args, "--provider", provider, "--model", model)
	} else if model != "" {
		args = append(args, "--model", model)
	}
	thinking, _ := config["defaultThinkingLevel"].(string)
	if thinking == "" {
		thinking, _ = config["thinking"].(string)
	}
	if thinking != "" {
		args = append(args, "--thinking", thinking)
	}
	if theme, _ := config["theme"].(string); theme != "" {
		args = append(args, "--use-theme", theme)
	}
	if rawModels, ok := config["enabledModels"].([]any); ok && len(rawModels) > 0 {
		patterns := make([]string, 0, len(rawModels))
		for _, entry := range rawModels {
			if text, ok := entry.(string); ok && strings.TrimSpace(text) != "" {
				patterns = append(patterns, strings.TrimSpace(text))
			}
		}
		if len(patterns) > 0 {
			args = append(args, "--models", strings.Join(patterns, ","))
		}
	}
	return args, nil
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

// Stdio reports Pi's documented JSONL RPC transport.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{Executable: "pi", Args: []string{"--mode", "rpc"}, StdinPipe: true}, nil
}
