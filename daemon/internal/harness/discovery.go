package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Model is one model or profile a CLI advertised from its own listing surface.
type Model struct {
	ID     string `json:"id"`
	Source string `json:"source"`
}

// ProbeError records a non-fatal discovery failure. Details are truncated
// output-free classifications, never captured CLI bytes.
type ProbeError struct {
	Stage  string `json:"stage"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// Report is the discovery result for one CLI family.
type Report struct {
	Kind           Kind                 `json:"kind"`
	Executable     string               `json:"executable,omitempty"`
	Installed      bool                 `json:"installed"`
	Version        string               `json:"version,omitempty"`
	VersionSource  string               `json:"version_source"`
	Capabilities   Capabilities         `json:"capabilities"`
	Declared       Capabilities         `json:"declared_capabilities"`
	Verified       VerifiedCapabilities `json:"verified"`
	Limitations    []string             `json:"limitations,omitempty"`
	Models         []Model              `json:"models"`
	ModelSource    string               `json:"model_source"`
	ProbeErrors    []ProbeError         `json:"probe_errors,omitempty"`
	ProbedAt       time.Time            `json:"probed_at"`
	ProbeTimedOut  bool                 `json:"probe_timed_out"`
	OutputOverflow bool                 `json:"output_overflow"`
}

// Model sources.
const (
	ModelSourceListed        = "listed"
	ModelSourceNotAdvertised = "not_advertised"
	ModelSourceFailed        = "failed"
)

// Version sources.
const (
	VersionSourceParsed   = "executable_probe"
	VersionSourceUnparsed = "unparsed"
)

// Options selects discovery inputs. Every field has a production default.
type Options struct {
	PathDirs       []string
	WorkingDir     string
	Env            []string
	Timeout        time.Duration
	MaxOutputBytes int
	Now            func() time.Time
	Candidates     []Kind
	Lookup         func(name string) (string, bool)
	Probe          ProbeFunc
	CCCExecutable  string
}

func (options Options) withDefaults() Options {
	if options.Timeout <= 0 {
		options.Timeout = DefaultProbeTimeout
	}
	if options.MaxOutputBytes <= 0 {
		options.MaxOutputBytes = DefaultMaxOutputBytes
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Now().UTC() }
	}
	if options.Lookup == nil {
		dirs := options.PathDirs
		options.Lookup = func(name string) (string, bool) { return FindExecutable(name, dirs) }
	}
	if options.Probe == nil {
		options.Probe = RunProbe
	}
	if options.CCCExecutable == "" {
		options.CCCExecutable = "ccc"
	}
	if len(options.Candidates) == 0 {
		options.Candidates = Kinds()
	}
	if options.WorkingDir == "" {
		options.WorkingDir = os.TempDir()
	}
	if options.Env == nil {
		options.Env = MinimalEnv(os.Environ())
	}
	return options
}

// Discover probes each candidate CLI without hashing its executable and
// without claiming execution guarantees the probe did not establish. A CLI
// that is absent or slow degrades to an explicit report, never an error.
func Discover(ctx context.Context, options Options) ([]Report, error) {
	if ctx == nil {
		return nil, fmt.Errorf("harness: discovery requires a context")
	}
	options = options.withDefaults()

	cccPath, cccFound := options.Lookup(options.CCCExecutable)
	cccDirections := map[Kind]bool{}
	if cccFound {
		cccDirections = probeCCCDirections(ctx, options, cccPath)
	}

	reports := make([]Report, 0, len(options.Candidates))
	for _, kind := range options.Candidates {
		if !kind.Valid() {
			return nil, fmt.Errorf("harness: unsupported kind %q", kind)
		}
		reports = append(reports, discoverOne(ctx, options, kind, cccFound, cccDirections[kind]))
	}
	return reports, nil
}

func discoverOne(
	ctx context.Context,
	options Options,
	kind Kind,
	cccInstalled bool,
	cccDirection bool,
) Report {
	declared := kind.declaredCapabilities()
	report := Report{
		Kind:          kind,
		Declared:      declared,
		Capabilities:  effectiveCapabilities(declared, false, false),
		Models:        []Model{},
		ModelSource:   ModelSourceNotAdvertised,
		VersionSource: VersionSourceUnparsed,
		ProbedAt:      options.Now(),
	}

	executable, found := options.Lookup(kind.Executable())
	if !found {
		report.Limitations = []string{"executable is not on PATH; only the declared matrix is projected"}
		return report
	}
	report.Installed = true
	report.Executable = executable

	versionOutput, probed := runDiscoveryProbe(ctx, options, report.Kind, "version", executable, []string{"--version"}, &report)
	if probed {
		report.Verified.ExecutableResolved = true
		report.Verified.VersionResponded = true
		if version := parseVersion(versionOutput); version != "" {
			report.Version = version
			report.VersionSource = VersionSourceParsed
		}
	}

	report.Capabilities = effectiveCapabilities(declared, true, probed)
	if probed && cccDirection {
		report.Capabilities.LocalCccTarget = true
		report.Verified.LocalCccResolved = true
	}
	report.Limitations = limitationsFor(declared, probed, cccInstalled, cccDirection)

	if !probed {
		return report
	}

	args := kind.ModelProbeArgs()
	if len(args) == 0 {
		return report
	}
	modelOutput, ok := runDiscoveryProbe(ctx, options, kind, "models", executable, args, &report)
	if !ok {
		report.ModelSource = ModelSourceFailed
		return report
	}
	models := parseModels(modelOutput, args[0] == "models")
	if len(models) == 0 {
		return report
	}
	report.Models = models
	report.ModelSource = ModelSourceListed
	return report
}

func runDiscoveryProbe(
	ctx context.Context,
	options Options,
	kind Kind,
	stage string,
	executable string,
	args []string,
	report *Report,
) (ProbeOutput, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()

	output, err := options.Probe(probeCtx, ProbeSpec{
		Executable: executable,
		Args:       args,
		Dir:        options.WorkingDir,
		Env:        options.Env,
		Timeout:    options.Timeout,
		MaxBytes:   options.MaxOutputBytes,
	})
	report.OutputOverflow = report.OutputOverflow || output.Truncated
	report.ProbeTimedOut = report.ProbeTimedOut || output.TimedOut

	switch {
	case err != nil:
		report.ProbeErrors = append(report.ProbeErrors, ProbeError{Stage: stage, Code: "start_failed", Detail: truncateDetail(err.Error())})
		return ProbeOutput{}, false
	case output.TimedOut:
		report.ProbeErrors = append(report.ProbeErrors, ProbeError{
			Stage:  stage,
			Code:   "probe_timeout",
			Detail: fmt.Sprintf("%s exceeded %s", kind.Executable(), options.Timeout),
		})
		return ProbeOutput{}, false
	case output.Truncated:
		report.ProbeErrors = append(report.ProbeErrors, ProbeError{
			Stage: stage,
			Code:  "probe_output_truncated",
		})
	}
	return output, true
}

func limitationsFor(declared Capabilities, probed, cccInstalled, cccDirection bool) []string {
	var limitations []string
	if !probed {
		return []string{"version probe did not complete; execution guarantees are unprojected"}
	}
	if declared.SteerMode == SteerNativeMidTurn {
		limitations = append(limitations, "native_mid_turn is declared but unproven until a turn-bound command receipt exists")
	}
	limitations = append(limitations, "stream_events, cancel, and approval bridging require a verified session probe")
	if declared.ReadonlyEnforcement != ReadonlyNone {
		limitations = append(limitations,
			fmt.Sprintf("readonly_enforcement %s is CLI-declared, never proof of OS isolation against untrusted inputs", declared.ReadonlyEnforcement))
	}
	switch {
	case !cccInstalled:
		limitations = append(limitations, "local ccc is not installed; switching must use constructed context")
	case !cccDirection:
		limitations = append(limitations, "local ccc does not advertise this harness as a switch target")
	}
	return limitations
}

func probeCCCDirections(ctx context.Context, options Options, cccPath string) map[Kind]bool {
	probeCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()

	output, err := options.Probe(probeCtx, ProbeSpec{
		Executable: cccPath,
		Args:       []string{"--help"},
		Dir:        options.WorkingDir,
		Env:        options.Env,
		Timeout:    options.Timeout,
		MaxBytes:   options.MaxOutputBytes,
	})
	if err != nil || output.TimedOut {
		return nil
	}

	help := strings.ToLower(string(output.Stdout) + "\n" + string(output.Stderr))
	if !strings.Contains(help, "--to") {
		return nil
	}

	directions := make(map[Kind]bool)
	for _, kind := range Kinds() {
		name := kind.Executable()
		if name == "" || name == "agy" {
			continue
		}
		if strings.Contains(help, name) {
			directions[kind] = true
		}
	}
	return directions
}

func truncateDetail(detail string) string {
	const limit = 200
	detail = strings.TrimSpace(detail)
	if len(detail) <= limit {
		return detail
	}
	return detail[:limit]
}

func parseVersion(output ProbeOutput) string {
	combined := string(output.Stdout) + "\n" + string(output.Stderr)
	for _, line := range strings.Split(combined, "\n") {
		if version := versionToken(line); version != "" {
			return version
		}
	}
	return ""
}

func versionToken(line string) string {
	for _, field := range strings.Fields(line) {
		token := strings.Trim(field, "()[]{},;:\"'`")
		token = strings.TrimPrefix(token, "v")
		if token == "" || token[0] < '0' || token[0] > '9' {
			continue
		}
		parts := strings.SplitN(token, ".", 3)
		if len(parts) < 2 {
			continue
		}
		if digits(parts[0]) && digits(parts[1]) {
			return token
		}
	}
	return ""
}

func digits(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

const maxDiscoveredModels = 64

func parseModels(output ProbeOutput, jsonPreferred bool) []Model {
	if models := parseModelsJSON(output.Stdout); len(models) > 0 {
		return models
	}
	if !jsonPreferred {
		if models := parseModelsJSON(output.Stderr); len(models) > 0 {
			return models
		}
	}
	return parseModelsHelp(append(append([]byte(nil), output.Stdout...), output.Stderr...))
}

func parseModelsJSON(raw []byte) []Model {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(trimmed), &value); err != nil {
		return nil
	}
	found := map[string]string{}
	collectModels(value, "root", found)
	return sortedModels(found)
}

func collectModels(value any, key string, found map[string]string) {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			collectModels(child, name, found)
		}
	case []any:
		for _, child := range typed {
			if text, ok := child.(string); ok {
				if modelToken(text) {
					found[text] = "profile_list"
				}
				continue
			}
			collectModels(child, key, found)
		}
	case string:
		if !modelKey(key) || !modelToken(typed) {
			return
		}
		found[typed] = "profile_list"
	}
}

func modelKey(key string) bool {
	switch strings.ToLower(key) {
	case "id", "model", "model_id", "models", "profile", "profiles", "name", "slug":
		return true
	}
	return false
}

func parseModelsHelp(raw []byte) []Model {
	found := map[string]string{}
	inSection := false
	for _, line := range strings.Split(string(raw), "\n") {
		lower := strings.ToLower(line)
		marked := strings.Contains(lower, "model") || strings.Contains(lower, "profile") || strings.Contains(lower, "preset")
		switch {
		case marked:
			inSection = true
		case strings.HasPrefix(line, "  ") && inSection:
		default:
			inSection = false
			continue
		}
		for _, field := range strings.Fields(line) {
			token := strings.Trim(field, "()[]{},;:\"'`<>|*")
			token = strings.TrimSuffix(token, ".")
			if !modelToken(token) {
				continue
			}
			found[token] = "help_text"
		}
	}
	return sortedModels(found)
}

// modelToken accepts provider/model identifiers and rejects prose words, flags,
// placeholders, and values that cannot be model identities.
func modelToken(token string) bool {
	if len(token) < 3 || len(token) > 64 {
		return false
	}
	if strings.HasPrefix(token, "-") || strings.HasPrefix(token, "/") {
		return false
	}
	if strings.ContainsAny(token, " \t\r\n\\") {
		return false
	}
	hasDigit, hasSeparator := false, false
	for _, char := range token {
		switch {
		case char >= '0' && char <= '9':
			hasDigit = true
		case char == '/' || char == '.' || char == ':' || char == '-' || char == '_' || char == '@' || char == '+':
			hasSeparator = true
		case char >= 'a' && char <= 'z':
		case char >= 'A' && char <= 'Z':
		default:
			return false
		}
	}
	lower := strings.ToLower(token)
	switch lower {
	case "model", "models", "profile", "profiles", "preset", "presets", "default", "name", "string", "id":
		return false
	}
	return hasDigit || hasSeparator
}

func sortedModels(found map[string]string) []Model {
	if len(found) == 0 {
		return []Model{}
	}
	ids := make([]string, 0, len(found))
	for id := range found {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) > maxDiscoveredModels {
		ids = ids[:maxDiscoveredModels]
	}
	models := make([]Model, 0, len(ids))
	for _, id := range ids {
		models = append(models, Model{ID: id, Source: found[id]})
	}
	return models
}
