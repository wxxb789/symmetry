package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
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
	Adapters       []Adapter
	Candidates     []Kind
	Lookup         func(name string) (string, bool)
	Probe          ProbeFunc
	CCCExecutable  string
}

func (options Options) withDefaults() Options {
	if options.Timeout <= 0 || options.Timeout > MaxProbeTimeout {
		options.Timeout = DefaultProbeTimeout
	}
	if options.MaxOutputBytes <= 0 || options.MaxOutputBytes > MaxOutputBytes {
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
	if len(options.Adapters) == 0 {
		return nil, fmt.Errorf("harness: discovery requires registered adapters")
	}

	byKind := make(map[Kind]Adapter, len(options.Adapters))
	for _, adapter := range options.Adapters {
		if adapter == nil {
			return nil, fmt.Errorf("harness: discovery adapter is nil")
		}
		kind := adapter.Describe().HarnessKind
		if _, exists := byKind[kind]; exists {
			return nil, fmt.Errorf("harness: duplicate adapter for kind %q", kind)
		}
		byKind[kind] = adapter
	}
	if len(options.Candidates) == 0 {
		options.Candidates = make([]Kind, 0, len(options.Adapters))
		for _, adapter := range options.Adapters {
			options.Candidates = append(options.Candidates, adapter.Describe().HarnessKind)
		}
	}

	cccPath, cccFound := options.Lookup(options.CCCExecutable)
	cccDirections := map[Kind]bool{}
	if cccFound {
		cccDirections = probeCCCDirections(ctx, options, options.Adapters, cccPath)
	}

	reports := make([]Report, 0, len(options.Candidates))
	for _, kind := range options.Candidates {
		adapter, ok := byKind[kind]
		if !ok {
			return nil, fmt.Errorf("harness: unsupported kind %q", kind)
		}
		reports = append(reports, discoverOne(ctx, options, adapter, cccFound, cccDirections[kind]))
	}
	return reports, nil
}

func discoverOne(
	ctx context.Context,
	options Options,
	adapter Adapter,
	cccInstalled bool,
	cccDirection bool,
) Report {
	spec := adapter.Describe()
	declared := spec.Declared
	report := Report{
		Kind:          spec.HarnessKind,
		Declared:      declared,
		Capabilities:  effectiveCapabilities(declared, false, false),
		Models:        []Model{},
		ModelSource:   ModelSourceNotAdvertised,
		VersionSource: VersionSourceUnparsed,
		ProbedAt:      options.Now(),
	}

	probe, err := adapter.Probe(ctx, ProbeConfig{
		Lookup:   options.Lookup,
		Probe:    options.Probe,
		Dir:      options.WorkingDir,
		Env:      options.Env,
		Timeout:  options.Timeout,
		MaxBytes: options.MaxOutputBytes,
	})
	if err != nil {
		report.ProbeErrors = append(report.ProbeErrors, ProbeError{Stage: "adapter", Code: "probe_failed", Detail: truncateDetail(err.Error())})
		return report
	}
	report.Executable = probe.Executable
	report.Installed = probe.Installed
	report.Version = probe.Version
	report.VersionSource = probe.VersionSource
	report.Models = probe.Models
	report.ModelSource = probe.ModelSource
	report.Verified = probe.Verified
	report.ProbeErrors = probe.ProbeErrors
	report.ProbeTimedOut = probe.TimedOut
	report.OutputOverflow = probe.Overflow
	if !probe.Installed {
		report.Limitations = []string{"executable is not on PATH; only the declared matrix is projected"}
		return report
	}

	complete := report.Verified.ExecutableResolved && report.Verified.VersionResponded
	report.Capabilities = effectiveCapabilities(declared, true, complete)
	if complete && cccDirection {
		report.Capabilities.LocalCccTarget = true
		report.Verified.LocalCccResolved = true
	}
	report.Limitations = limitationsFor(declared, complete, cccInstalled, cccDirection)
	return report
}

// ProbeCLI runs the bounded version handshake and optional documented model
// listing for one executable. It returns classifications only: no CLI bytes
// escape the probe.
func ProbeCLI(
	ctx context.Context,
	config ProbeConfig,
	executableName string,
	versionArgs []string,
	modelArgs []string,
) (ProbeReport, error) {
	report := ProbeReport{
		Models:        []Model{},
		ModelSource:   ModelSourceNotAdvertised,
		VersionSource: VersionSourceUnparsed,
	}
	executable, found := config.Lookup(executableName)
	if !found {
		return report, nil
	}
	report.Installed = true
	report.Executable = executable

	versionOutput, probed := runProbeStage(ctx, config, executableName, "version", executable, versionArgs, &report)
	complete := probed && !versionOutput.Truncated && versionOutput.ExitCode == 0
	if complete {
		report.Verified.ExecutableResolved = true
		report.Verified.VersionResponded = true
		if version := parseVersion(versionOutput); version != "" {
			report.Version = version
			report.VersionSource = VersionSourceParsed
		}
	} else if probed && !versionOutput.Truncated {
		report.ProbeErrors = append(report.ProbeErrors, ProbeError{Stage: "version", Code: "version_probe_nonzero_exit"})
	}
	if !complete || len(modelArgs) == 0 {
		return report, nil
	}

	modelOutput, ok := runProbeStage(ctx, config, executableName, "models", executable, modelArgs, &report)
	if !ok || modelOutput.Truncated || modelOutput.ExitCode != 0 {
		if ok && !modelOutput.Truncated {
			report.ProbeErrors = append(report.ProbeErrors, ProbeError{Stage: "models", Code: "model_probe_nonzero_exit"})
		}
		report.ModelSource = ModelSourceFailed
		return report, nil
	}
	models := parseModels(modelOutput)
	if len(models) == 0 {
		return report, nil
	}
	report.Models = models
	report.ModelSource = ModelSourceListed
	return report, nil
}

func runProbeStage(
	ctx context.Context,
	config ProbeConfig,
	label string,
	stage string,
	executable string,
	args []string,
	report *ProbeReport,
) (ProbeOutput, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, config.Timeout)
	defer cancel()

	output, err := config.Probe(probeCtx, ProbeSpec{
		Executable: executable,
		Args:       args,
		Dir:        config.Dir,
		Env:        config.Env,
		Timeout:    config.Timeout,
		MaxBytes:   config.MaxBytes,
	})
	report.Overflow = report.Overflow || output.Truncated
	report.TimedOut = report.TimedOut || output.TimedOut

	switch {
	case err != nil:
		report.ProbeErrors = append(report.ProbeErrors, ProbeError{Stage: stage, Code: "start_failed", Detail: truncateDetail(err.Error())})
		return ProbeOutput{}, false
	case output.TimedOut:
		report.ProbeErrors = append(report.ProbeErrors, ProbeError{
			Stage:  stage,
			Code:   "probe_timeout",
			Detail: fmt.Sprintf("%s exceeded %s", label, config.Timeout),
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
	limitations = append(limitations,
		fmt.Sprintf("resume=%t, steer_mode=%s, and readonly_enforcement=%s are declared only; a version response cannot verify them",
			declared.Resume, declared.SteerMode, declared.ReadonlyEnforcement))
	limitations = append(limitations, "stream_events, cancel, and approval bridging require a verified session probe")
	if declared.SteerMode == SteerNativeMidTurn {
		limitations = append(limitations, "native_mid_turn is declared but unproven until a turn-bound command receipt exists")
	}
	switch {
	case !cccInstalled:
		limitations = append(limitations, "local ccc is not installed; switching must use constructed context")
	case !cccDirection:
		limitations = append(limitations, "local ccc does not advertise this harness as a switch target")
	}
	return limitations
}

// probeCCCDirections resolves switch targets only from non-truncated,
// structured CCC protocol/direction evidence (`ccc capabilities --json`).
// Free-form `--help` text is never sufficient to claim `local_ccc_target`.
func probeCCCDirections(ctx context.Context, options Options, adapters []Adapter, cccPath string) map[Kind]bool {
	versionCtx, cancelVersion := context.WithTimeout(ctx, options.Timeout)
	defer cancelVersion()
	version, err := options.Probe(versionCtx, ProbeSpec{
		Executable: cccPath,
		Args:       []string{"--version"},
		Dir:        options.WorkingDir,
		Env:        options.Env,
		Timeout:    options.Timeout,
		MaxBytes:   options.MaxOutputBytes,
	})
	if err != nil || version.TimedOut || version.Truncated || version.ExitCode != 0 || len(version.Stdout) == 0 || parseVersion(version) == "" {
		return nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()

	output, err := options.Probe(probeCtx, ProbeSpec{
		Executable: cccPath,
		Args:       []string{"capabilities", "--json"},
		Dir:        options.WorkingDir,
		Env:        options.Env,
		Timeout:    options.Timeout,
		MaxBytes:   options.MaxOutputBytes,
	})
	if err != nil || output.TimedOut || output.Truncated || output.ExitCode != 0 {
		return nil
	}

	var caps struct {
		ProtocolVersion int `json:"protocol_version"`
		Directions      []struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"directions"`
	}
	if err := json.Unmarshal(output.Stdout, &caps); err != nil {
		return nil
	}
	// Accept ONLY the exact documented CCC protocol version (1). Unknown or
	// future incompatible protocol versions leave local_ccc_target false.
	if caps.ProtocolVersion != 1 || len(caps.Directions) == 0 {
		return nil
	}

	// Only adapters that publish an evidenced ccc target name participate.
	targetByName := make(map[string]Kind, len(adapters)*3)
	for _, adapter := range adapters {
		spec := adapter.Describe()
		if spec.CccName == "" {
			continue
		}
		kind := spec.HarnessKind
		targetByName[strings.ToLower(spec.CccName)] = kind
		targetByName[strings.ToLower(spec.Binary)] = kind
		targetByName[strings.ToLower(string(kind))] = kind
	}

	directions := make(map[Kind]bool)
	for _, dir := range caps.Directions {
		from := strings.ToLower(strings.TrimSpace(dir.From))
		to := strings.ToLower(strings.TrimSpace(dir.To))
		if from == "" || to == "" || from == to {
			continue
		}
		if _, ok := targetByName[from]; !ok {
			continue
		}
		if kind, ok := targetByName[to]; ok {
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
			// The wire caps a version at 128 bytes; a longer suffix is not a
			// version identity and must not invalidate the whole heartbeat.
			if len(version) > maxVersionLength {
				return ""
			}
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

const maxVersionLength = 128

// parseModels accepts only a documented listing command's own output: a native
// model JSON document, or one model identity per line. Help text and option
// examples are never treated as inventory.
func parseModels(output ProbeOutput) []Model {
	if output.Truncated {
		return nil
	}
	trimmed := strings.TrimSpace(string(output.Stdout))
	if trimmed == "" {
		return nil
	}
	// Check JSON syntax BEFORE line-based parsing using json.Valid (which
	// recognizes every syntactically valid JSON scalar including large numbers
	// like `1e999` that overflow float64 in json.Unmarshal into `any`), plus
	// leading JSON container/string delimiters so malformed or scalar JSON
	// never falls back to line-based text parsing.
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"' || json.Valid([]byte(trimmed)) {
		return parseModelsJSON([]byte(trimmed))
	}
	return parseModelsLines(output.Stdout)
}

func parseModelsJSON(raw []byte) []Model {
	value, ok := decodeStrictJSON(raw)
	if !ok {
		return nil
	}
	found := map[string]string{}
	collectNativeModels(value, found)
	return sortedModels(found)
}

// decodeStrictJSON parses a single JSON value using json.Decoder while
// rejecting duplicate object keys at any nesting depth (and trailing tokens),
// preventing lossy map overwrites such as
// `[{"id":"job-42","provider":null,"provider":"openai"}]`.
func decodeStrictJSON(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, ok := decodeStrictJSONValue(dec, 0)
	if !ok {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return val, true
}

const maxStrictJSONDepth = 32

func decodeStrictJSONValue(dec *json.Decoder, depth int) (any, bool) {
	if depth > maxStrictJSONDepth {
		return nil, false
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	return decodeStrictJSONToken(dec, tok, depth)
}

func decodeStrictJSONToken(dec *json.Decoder, tok json.Token, depth int) (any, bool) {
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, true
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, false
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, false
			}
			if _, dup := obj[key]; dup {
				return nil, false
			}
			val, ok := decodeStrictJSONValue(dec, depth+1)
			if !ok {
				return nil, false
			}
			obj[key] = val
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return nil, false
		}
		return obj, true
	case '[':
		var arr []any
		for dec.More() {
			val, ok := decodeStrictJSONValue(dec, depth+1)
			if !ok {
				return nil, false
			}
			arr = append(arr, val)
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return nil, false
		}
		return arr, true
	default:
		return nil, false
	}
}

// collectNativeModels accepts ONLY native model-listing shapes:
//   - top-level object with explicit "models" or "profiles" array
//   - top-level array of OpenCode native model objects (must identify a model
//     via "provider"/"provider_id"/"model"/"model_id" or explicit provider/model
//     "id" shape), NOT arbitrary generic [{"id":"job-42"}] arrays.
//
// Generic "data"/"items" envelopes or top-level {"id": ...} objects are rejected.
func collectNativeModels(value any, found map[string]string) {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			lower := strings.ToLower(name)
			if lower == "models" || lower == "profiles" {
				collectModelArray(child, found, true)
			}
		}
	case []any:
		collectModelArray(typed, found, false)
	}
}

func collectModelArray(value any, found map[string]string, insideExplicitModelsKey bool) {
	entries, ok := value.([]any)
	if !ok {
		return
	}
	for _, entry := range entries {
		switch item := entry.(type) {
		case string:
			if insideExplicitModelsKey && modelToken(item) {
				found[item] = "listed"
			}
		case map[string]any:
			if !isOpenCodeModelObject(item, insideExplicitModelsKey) {
				continue
			}
			fields := []string{"id", "model_id"}
			if insideExplicitModelsKey {
				fields = []string{"id", "model_id", "model"}
			}
			for _, field := range fields {
				if text, ok := item[field].(string); ok && modelToken(text) {
					found[text] = "listed"
					break
				}
			}
		}
	}
}

// isOpenCodeModelObject validates OpenCode's native model object schema across
// every object form (both top-level arrays and explicit "models"/"profiles"
// envelopes): every object form MUST supply a non-empty string provider
// (`provider`, `provider_id`, or `providerID`) and must not carry an explicit
// null/empty/non-string provider field.
func isOpenCodeModelObject(item map[string]any, insideExplicitModelsKey bool) bool {
	for _, key := range []string{"provider", "provider_id", "providerID"} {
		if raw, exists := item[key]; exists {
			if text, ok := raw.(string); !ok || strings.TrimSpace(text) == "" {
				return false
			}
		}
	}
	hasProvider := nonEmptyStringField(item, "provider") ||
		nonEmptyStringField(item, "provider_id") ||
		nonEmptyStringField(item, "providerID")
	if !hasProvider {
		return false
	}
	fields := []string{"id", "model_id"}
	if insideExplicitModelsKey {
		fields = []string{"id", "model_id", "model"}
	}
	for _, field := range fields {
		if text, ok := item[field].(string); ok && modelToken(text) {
			return true
		}
	}
	return false
}

func nonEmptyStringField(item map[string]any, key string) bool {
	text, ok := item[key].(string)
	return ok && strings.TrimSpace(text) != ""
}

// openCodeProviderID matches OpenCode's native `providerID` prefix before the
// first `/` in `opencode models` line output.
var openCodeProviderID = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// openCodeModelSuffix matches OpenCode's opaque model ID suffix after the
// first `/` (which explicitly permits nested `/` segments such as
// `openrouter/anthropic/claude-sonnet-5.5` and optional `:variant` suffixes).
var openCodeModelSuffix = regexp.MustCompile(`^[a-zA-Z0-9._:@+/-]+$`)

// numericLikeScalar matches bare numbers and malformed/incomplete scientific
// notation fragments (e.g. `1e+`, `1e999`, `-3.14`, `0.5e-`) that must never
// be misclassified as model identifiers in JSON or line-mode outputs.
var numericLikeScalar = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]*)?$`)

// parseModelsLines reads one `providerID/id` identity per line from OpenCode's
// dedicated `opencode models` command. Prose, flags, option examples, and
// non-native scalars are rejected by splitting on the first `/` and validating
// both providerID and the (possibly nested) model suffix.
func parseModelsLines(raw []byte) []Model {
	found := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, " ") || strings.Contains(line, "\t") {
			continue
		}
		if len(line) < 3 || len(line) > 64 {
			continue
		}
		provider, id, ok := strings.Cut(line, "/")
		if !ok || provider == "" || id == "" || strings.HasPrefix(provider, "-") || strings.HasPrefix(provider, ".") || strings.HasPrefix(id, "-") || strings.HasPrefix(id, ".") {
			continue
		}
		if !openCodeProviderID.MatchString(provider) || !openCodeModelSuffix.MatchString(id) {
			continue
		}
		if strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") || strings.Contains(id, "//") {
			continue
		}
		if !modelToken(line) {
			continue
		}
		found[line] = "listed"
	}
	return sortedModels(found)
}

// modelToken accepts structured model identifiers and rejects prose words,
// flags, placeholders, bare/malformed numeric scalars, and values that cannot
// be model identities.
func modelToken(token string) bool {
	if len(token) < 3 || len(token) > 64 {
		return false
	}
	if strings.HasPrefix(token, "-") || strings.HasPrefix(token, "/") || strings.HasPrefix(token, "+") {
		return false
	}
	if strings.ContainsAny(token, " \t\r\n\\") {
		return false
	}
	if numericLikeScalar.MatchString(token) {
		return false
	}
	hasLetter, hasDigit, hasSeparator := false, false, false
	for _, char := range token {
		switch {
		case char >= '0' && char <= '9':
			hasDigit = true
		case char == '/' || char == '.' || char == ':' || char == '-' || char == '_' || char == '@' || char == '+':
			hasSeparator = true
		case char >= 'a' && char <= 'z':
			hasLetter = true
		case char >= 'A' && char <= 'Z':
			hasLetter = true
		default:
			return false
		}
	}
	if !hasLetter {
		return false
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
