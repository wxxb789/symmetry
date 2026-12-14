// Package copilot adapts the GitHub Copilot CLI (`copilot`).
//
// The adapter owns the CLI's bounded probe, honest capability matrix, ACP stdio
// transport, headless JSONL turn projection, read-only tool-rule restriction,
// and run-scoped MCP/skill projection. No caller outside this package branches on
// the Copilot kind.
package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

const (
	copilotBinary = "copilot"
	// probeBound is the single end-to-end bound for version and supported-flag
	// discovery. It matches the shared bounded-probe contract.
	probeBound = 3 * time.Second
	// minimumMajor is the first Copilot CLI major with the ACP, prompt-mode
	// JSONL, and tool-rule surfaces this adapter binds.
	minimumMajor = 1
)

// requiredHelpFlags are the documented surfaces this adapter projects. A CLI
// version that omits one is reported as a compatibility limitation instead of
// making discovery fail or crash.
var requiredHelpFlags = []string{
	"--acp",
	"--prompt",
	"--output-format",
	"--allow-tool",
	"--deny-tool",
	"--resume",
	"--no-auto-update",
	"--additional-mcp-config",
}

// New returns the active Copilot adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the Copilot integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Copilot,
		Binary:      copilotBinary,
		Transport: &harness.StdioConfig{
			Args:      []string{"--acp", "--no-auto-update"},
			StdinPipe: true,
		},
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerNextTurn,
			Resume:              true,
			ReadonlyEnforcement: harness.ReadonlyToolFlag,
			UsageReporting:      harness.UsageUnknown,
		},
	}
}

// Probe runs one three-second version and help probe. A missing, slow, old, or
// flag-limited CLI degrades to explicit probe errors rather than a crash or an
// unproven execution claim.
func (Adapter) Probe(ctx context.Context, config harness.ProbeConfig) (harness.ProbeReport, error) {
	if config.Probe == nil {
		config.Probe = harness.RunProbe
	}
	if config.Lookup == nil {
		config.Lookup = func(name string) (string, bool) { return harness.FindExecutable(name, nil) }
	}
	if config.Timeout <= 0 || config.Timeout > probeBound {
		config.Timeout = probeBound
	}
	probeCtx, cancel := context.WithTimeout(ctx, config.Timeout)
	defer cancel()

	// The version and help probes share one deadline and run concurrently so a
	// slow launcher cannot consume the whole bound with one stage before the
	// other starts. The help probe only runs for an executable discovery
	// already resolved.
	var helpCh chan helpProbeResult
	executable, found := config.Lookup(copilotBinary)
	if found {
		config.Lookup = func(name string) (string, bool) {
			if name == copilotBinary {
				return executable, true
			}
			return "", false
		}
		helpCh = make(chan helpProbeResult, 1)
		go func() {
			output, probeErr := config.Probe(probeCtx, harness.ProbeSpec{
				Executable: executable,
				Args:       []string{"--help"},
				Dir:        config.Dir,
				Env:        config.Env,
				Timeout:    config.Timeout,
				MaxBytes:   config.MaxBytes,
			})
			helpCh <- helpProbeResult{output: output, err: probeErr}
		}()
	}
	defer func() {
		if helpCh != nil {
			cancel()
			<-helpCh
		}
	}()

	report, err := harness.ProbeCLI(probeCtx, config, copilotBinary, []string{"--version"}, nil)
	report.Version = normalizeVersion(report.Version)
	if err != nil {
		return report, err
	}
	if !report.Installed || !report.Verified.VersionResponded {
		return report, nil
	}
	compatible := true
	if belowVersionFloor(report.Version) {
		report.ProbeErrors = append(report.ProbeErrors, harness.ProbeError{
			Stage:  "compatibility",
			Code:   "version_below_floor",
			Detail: report.Version,
		})
		compatible = false
	}
	if helpCh != nil {
		result := <-helpCh
		helpCh = nil
		if !appendFlagProbeResult(&report, result.output, result.err, config.Timeout) {
			compatible = false
		}
	} else {
		compatible = false
	}
	if !compatible {
		// A version response alone does not prove the ACP, prompt, JSONL, and
		// tool-rule surfaces this adapter binds. Degrade the verified handshake
		// so harness.Discover projects Capabilities.Start=false on an old or
		// flag-limited build instead of claiming execution support.
		report.Verified.VersionResponded = false
	}
	return report, nil
}

type helpProbeResult struct {
	output harness.ProbeOutput
	err    error
}

// appendFlagProbeResult records every documented flag this build lacks. The
// probe stays classification-only: no help text escapes discovery. It returns
// true only when the complete required surface was observed.
func appendFlagProbeResult(report *harness.ProbeReport, output harness.ProbeOutput, err error, timeout time.Duration) bool {
	switch {
	case err != nil:
		report.ProbeErrors = append(report.ProbeErrors, harness.ProbeError{
			Stage: "compatibility", Code: "help_probe_failed", Detail: truncateDetail(err.Error()),
		})
		return false
	case output.TimedOut:
		report.TimedOut = true
		report.ProbeErrors = append(report.ProbeErrors, harness.ProbeError{
			Stage: "compatibility", Code: "help_probe_timeout", Detail: timeout.String(),
		})
		return false
	case output.Truncated:
		report.Overflow = true
		report.ProbeErrors = append(report.ProbeErrors, harness.ProbeError{
			Stage: "compatibility", Code: "help_probe_truncated",
		})
		return false
	case output.ExitCode != 0:
		report.ProbeErrors = append(report.ProbeErrors, harness.ProbeError{
			Stage: "compatibility", Code: "help_probe_nonzero_exit",
		})
		return false
	}
	help := string(output.Stdout) + "\n" + string(output.Stderr)
	compatible := true
	for _, flag := range requiredHelpFlags {
		if !strings.Contains(help, flag) {
			report.ProbeErrors = append(report.ProbeErrors, harness.ProbeError{
				Stage: "compatibility", Code: "missing_flag", Detail: flag,
			})
			compatible = false
		}
	}
	return compatible
}

func normalizeVersion(version string) string {
	return strings.TrimRight(strings.TrimSpace(version), ".")
}

// belowVersionFloor reports only a proven lower version. An unparsable version
// stays unknown instead of being treated as too old.
func belowVersionFloor(version string) bool {
	parts := strings.SplitN(normalizeVersion(version), ".", 2)
	if len(parts) != 2 {
		return false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	return major < minimumMajor
}

func truncateDetail(detail string) string {
	const limit = 200
	detail = strings.TrimSpace(detail)
	if len(detail) <= limit {
		return detail
	}
	return detail[:limit]
}

// Invocation binds the canonical seed into headless prompt mode. Copilot's
// prompt mode is one-shot: it has no turn-bound receipt for mid-turn steering,
// so the dispatch reports steering unsupported rather than claiming a channel
// the daemon cannot prove. The declared matrix still records next_turn because
// ACP documents `_session/steering`; `native_mid_turn` stays unclaimed until a
// turn-bound `{ "outcome": "injected" }` receipt exists.
func (Adapter) Invocation(req harness.InvocationRequest) (harness.Invocation, error) {
	args := append([]string(nil), req.Args...)
	if harness.HasAnyFlag(args, "-p", "--prompt", "-i", "--interactive") {
		return harness.Invocation{}, fmt.Errorf(
			"conflicting prompt flag in argv for %s (daemon owns canonical turn seed injection)",
			harness.Copilot,
		)
	}
	if harness.HasAnyFlag(args, "-s", "--silent") {
		return harness.Invocation{}, fmt.Errorf(
			"conflicting silent output flag in argv for %s (structured JSONL telemetry is required)",
			harness.Copilot,
		)
	}
	prompt := harness.SeedPrompt(req)
	if req.AccessMode == "readonly" {
		return harness.Invocation{
			Args:      readonlyArgs(args, prompt),
			SeedBound: true,
			SteerMode: harness.SteerUnsupported,
		}, nil
	}
	hasOutputFormat, err := validateOutputFormatFlags(args)
	if err != nil {
		return harness.Invocation{}, err
	}
	if !hasOutputFormat {
		args = append(args, "--output-format", "json")
	}
	if !harness.HasAnyFlag(args, "--no-auto-update") {
		args = append(args, "--no-auto-update")
	}
	args = append(args, "-p", prompt)
	return harness.Invocation{Args: args, SeedBound: true, SteerMode: harness.SteerUnsupported}, nil
}

// readonlyArgs is the fixed read-only projection: the caller cannot widen the
// tool set, and deny rules win over every allow rule.
func readonlyArgs(caller []string, prompt string) []string {
	args := []string{
		"--no-auto-update",
		"--output-format", "json",
		"--allow-tool", "read",
		"--deny-tool", "write",
		"--deny-tool", "shell",
		"--deny-tool", "url",
		"--deny-tool", "memory",
	}
	if model, ok := harness.ExtractModelFlag(caller); ok {
		args = append(args, "--model", model)
	}
	return append(args, "-p", prompt)
}

func validateOutputFormatFlags(args []string) (bool, error) {
	found := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		var value string
		switch {
		case strings.HasPrefix(arg, "--output-format="):
			value = strings.TrimSpace(strings.TrimPrefix(arg, "--output-format="))
		case arg == "--output-format":
			if index+1 >= len(args) {
				return false, fmt.Errorf("conflicting --output-format for %s (JSONL output is required)", harness.Copilot)
			}
			index++
			value = strings.TrimSpace(args[index])
		default:
			continue
		}
		if !strings.EqualFold(value, "json") {
			return false, fmt.Errorf(
				"conflicting --output-format %q for %s (JSONL output is required)",
				value, harness.Copilot,
			)
		}
		found = true
	}
	return found, nil
}

// ValidateReadOnly accepts only the non-auth argument surface that cannot widen
// a read-only turn, and rejects every live-checkout path reference.
func (Adapter) ValidateReadOnly(argv []string, liveWorktreeDir string) error {
	if len(argv) == 0 {
		return fmt.Errorf("readonly turn requires a non-empty command")
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(argv[0]), ".exe"))
	if base != copilotBinary {
		return fmt.Errorf("readonly boundary violation: executable %q is not %s", argv[0], copilotBinary)
	}
	cleanLive := ""
	slashLive := ""
	if strings.TrimSpace(liveWorktreeDir) != "" {
		cleanLive = strings.ToLower(filepath.Clean(liveWorktreeDir))
		slashLive = strings.ToLower(filepath.ToSlash(filepath.Clean(liveWorktreeDir)))
	}
	for _, arg := range argv[1:] {
		if cleanLive == "" {
			continue
		}
		lower := strings.ToLower(arg)
		if strings.Contains(lower, cleanLive) || strings.Contains(strings.ToLower(filepath.ToSlash(arg)), slashLive) {
			return fmt.Errorf("readonly boundary violation: argv %q references live checkout path", arg)
		}
	}
	for index := 1; index < len(argv); index++ {
		arg := argv[index]
		lower := strings.ToLower(strings.TrimSpace(arg))
		switch {
		case lower == "--no-color", lower == "--no-auto-update":
		case strings.HasPrefix(lower, "--model="):
			if !validFlagValue(strings.TrimPrefix(lower, "--model=")) {
				return fmt.Errorf("readonly boundary violation: invalid --model value %q", arg)
			}
		case lower == "--model":
			if index+1 >= len(argv) || !validFlagValue(argv[index+1]) {
				return fmt.Errorf("readonly boundary violation: invalid --model argument")
			}
			index++
		case strings.HasPrefix(lower, "--output-format="):
			if strings.ToLower(strings.TrimPrefix(lower, "--output-format=")) != "json" {
				return fmt.Errorf("readonly boundary violation: --output-format must be json")
			}
		case lower == "--output-format":
			if index+1 >= len(argv) || !strings.EqualFold(strings.TrimSpace(argv[index+1]), "json") {
				return fmt.Errorf("readonly boundary violation: --output-format must be json")
			}
			index++
		case strings.HasPrefix(lower, "--log-level="):
			if !validLogLevel(strings.TrimPrefix(lower, "--log-level=")) {
				return fmt.Errorf("readonly boundary violation: invalid --log-level value %q", arg)
			}
		case lower == "--log-level":
			if index+1 >= len(argv) || !validLogLevel(argv[index+1]) {
				return fmt.Errorf("readonly boundary violation: invalid --log-level argument")
			}
			index++
		case strings.HasPrefix(lower, "--stream="):
			if !validStream(strings.TrimPrefix(lower, "--stream=")) {
				return fmt.Errorf("readonly boundary violation: invalid --stream value %q", arg)
			}
		case lower == "--stream":
			if index+1 >= len(argv) || !validStream(argv[index+1]) {
				return fmt.Errorf("readonly boundary violation: invalid --stream argument")
			}
			index++
		default:
			return fmt.Errorf("readonly boundary violation: non-allowlisted argument %q disallowed on readonly turn", arg)
		}
	}
	return nil
}

func validFlagValue(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.HasPrefix(value, "-")
}

func validLogLevel(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "none", "error", "warning", "info", "debug", "all", "default":
		return true
	default:
		return false
	}
}

func validStream(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "off":
		return true
	default:
		return false
	}
}

// BindNativeConfig projects the frozen run bundle without touching the user's
// `~/.copilot` state:
//   - `mcp-config.json` is passed through the documented per-run
//     `--additional-mcp-config @file` flag (never merged into the user file).
//   - projected skills are copied into a run-private `.github/skills` tree and
//     exposed with the documented `--add-dir` trusted-configuration flag.
//   - instruction files that only have a user-home write surface fail closed
//     rather than overwriting a mixed personal file.
//
// COPILOT_HOME is deliberately never exported: personal authentication lives in
// the native config directory, and a disposable run root must not shadow it.
func (Adapter) BindNativeConfig(req harness.NativeConfigRequest) (harness.NativeConfigBinding, error) {
	directory := req.ProjectedDirs["COPILOT_HOME"]
	var binding harness.NativeConfigBinding
	var mcpConfig string
	skillRoot := ""
	for _, file := range req.Files {
		if file.EnvKey != "COPILOT_HOME" {
			continue
		}
		if directory == "" {
			return harness.NativeConfigBinding{}, fmt.Errorf("bind copilot instance_local %s: missing COPILOT_HOME projection root", file.DestRel)
		}
		lower := strings.ToLower(filepath.ToSlash(file.DestRel))
		switch {
		case lower == "mcp-config.json":
			if err := validateMCPConfig(file.Content); err != nil {
				return harness.NativeConfigBinding{}, fmt.Errorf("bind copilot instance_local %s: %w", file.DestRel, err)
			}
			mcpConfig = filepath.Join(directory, filepath.FromSlash(file.DestRel))
		case lower == "copilot-instructions.md", strings.HasPrefix(lower, "instructions/"):
			return harness.NativeConfigBinding{}, fmt.Errorf(
				"bind copilot instance_local %s: Copilot has no non-auth per-run instruction flag; project skills or MCP config instead of overwriting the user instruction file",
				file.DestRel,
			)
		case file.Skill || strings.HasPrefix(lower, "skills/"):
			clean, ok := cleanSkillRelPath(file.DestRel)
			if !ok {
				return harness.NativeConfigBinding{}, fmt.Errorf("bind copilot instance_local: unsafe skill path %q", file.DestRel)
			}
			if req.WriteFile == nil {
				return harness.NativeConfigBinding{}, fmt.Errorf("bind copilot instance_local: skill projection requires a run-scoped writer")
			}
			dest := path.Join("copilot-skills", ".github", "skills", clean)
			if err := req.WriteFile(dest, file.Content); err != nil {
				return harness.NativeConfigBinding{}, fmt.Errorf("bind copilot instance_local skill %s: %w", file.DestRel, err)
			}
			skillRoot = filepath.Join(req.RunRoot, "copilot-skills")
		default:
			return harness.NativeConfigBinding{}, fmt.Errorf(
				"bind copilot instance_local %s: Copilot has no non-auth per-run CLI flag for this projected file",
				file.DestRel,
			)
		}
	}
	if mcpConfig != "" {
		binding.ExtraArgs = append(binding.ExtraArgs, "--additional-mcp-config", "@"+mcpConfig)
	}
	if skillRoot != "" {
		binding.ExtraArgs = append(binding.ExtraArgs, "--add-dir", skillRoot)
	}
	if len(binding.ExtraArgs) > 0 {
		binding.ExtraEnv = append(binding.ExtraEnv, "COPILOT_AUTO_UPDATE=false")
	}
	return binding, nil
}

func cleanSkillRelPath(destRel string) (string, bool) {
	if destRel == "" || strings.ContainsRune(destRel, 0) {
		return "", false
	}
	normalized := strings.ReplaceAll(destRel, "\\", "/")
	if strings.HasPrefix(normalized, "/") || filepath.IsAbs(destRel) || filepath.VolumeName(destRel) != "" {
		return "", false
	}
	if len(normalized) >= len("skills/") && strings.EqualFold(normalized[:len("skills/")], "skills/") {
		normalized = normalized[len("skills/"):]
	}
	if normalized == "" {
		return "", false
	}
	segments := strings.Split(normalized, "/")
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsRune(segment, ':') {
			return "", false
		}
	}
	clean := path.Clean(normalized)
	if clean != normalized || clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") {
		return "", false
	}
	return clean, true
}

// validateMCPConfig rejects a malformed projected MCP file before the CLI sees
// it. Server entries stay opaque so the adapter never rewrites user content.
func validateMCPConfig(content []byte) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(content, &object); err != nil {
		return fmt.Errorf("mcp-config.json is not a JSON object: %w", err)
	}
	raw, ok := object["mcpServers"]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	var servers map[string]json.RawMessage
	if err := json.Unmarshal(raw, &servers); err != nil {
		return fmt.Errorf("mcp-config.json mcpServers must be an object")
	}
	for name, server := range servers {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("mcp-config.json has an empty server name")
		}
		trimmed := bytes.TrimSpace(server)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return fmt.Errorf("mcp-config.json server %q must be an object", name)
		}
	}
	return nil
}
