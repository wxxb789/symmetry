package copilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

type recordingSink struct {
	mu     sync.Mutex
	events []harness.Event
}

func (sink *recordingSink) Emit(event harness.Event) error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.events = append(sink.events, harness.Event{Kind: event.Kind, Line: append([]byte(nil), event.Line...)})
	return nil
}

func (sink *recordingSink) snapshot() []harness.Event {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return append([]harness.Event(nil), sink.events...)
}

func TestAdapterIdentityAndDeclaredMatrix(t *testing.T) {
	adapter := New()
	if adapter.Kind() != harness.Copilot {
		t.Fatalf("kind = %q", adapter.Kind())
	}
	if adapter.Executable() != "copilot" {
		t.Fatalf("executable = %q", adapter.Executable())
	}
	if !adapter.Discoverable() {
		t.Fatal("copilot must be discoverable after Goal 0031")
	}
	if _, ok := adapter.CccTarget(); ok {
		t.Fatal("copilot must not claim an evidenced ccc target")
	}
	declared := adapter.DeclaredCapabilities()
	if err := declared.Validate(); err != nil {
		t.Fatalf("declared matrix invalid: %v", err)
	}
	if declared.SteerMode != harness.SteerNextTurn {
		t.Fatalf("steer mode = %q, want next_turn until an ACP turn receipt exists", declared.SteerMode)
	}
	if declared.ReadonlyEnforcement != harness.ReadonlyToolFlag {
		t.Fatalf("readonly enforcement = %q", declared.ReadonlyEnforcement)
	}
	transport, err := adapter.Stdio()
	if err != nil {
		t.Fatalf("stdio: %v", err)
	}
	if transport.Executable != "copilot" || !transport.StdinPipe {
		t.Fatalf("stdio = %+v", transport)
	}
	if !containsArg(transport.Args, "--acp") {
		t.Fatalf("stdio args missing --acp: %v", transport.Args)
	}
}

func TestProbeReportsVersionAndSupportedFlags(t *testing.T) {
	report, err := New().Probe(context.Background(), probeConfig(t,
		string(fixture(t, "copilot-version-1.0.125.txt")),
		string(fixture(t, "copilot-help-1.0.125.txt")),
	))
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !report.Installed || !report.Verified.ExecutableResolved || !report.Verified.VersionResponded {
		t.Fatalf("probe did not establish an installed CLI: %+v", report)
	}
	if report.Version != "1.0.125" {
		t.Fatalf("version = %q, want 1.0.125", report.Version)
	}
	if report.VersionSource != harness.VersionSourceParsed {
		t.Fatalf("version source = %q", report.VersionSource)
	}
	if len(report.ProbeErrors) != 0 {
		t.Fatalf("unexpected probe errors: %+v", report.ProbeErrors)
	}
	if report.ModelSource != harness.ModelSourceNotAdvertised {
		t.Fatalf("model source = %q", report.ModelSource)
	}
}

func TestProbeDegradesForOldAndLimitedCLI(t *testing.T) {
	report, err := New().Probe(context.Background(), probeConfig(t, "GitHub Copilot CLI 0.9.0.", string(fixture(t, "copilot-help-limited.txt"))))
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if report.Version != "0.9.0" {
		t.Fatalf("version = %q", report.Version)
	}
	requireProbeError(t, report, "version_below_floor", "0.9.0")
	for _, flag := range []string{"--acp", "--deny-tool", "--no-auto-update", "--additional-mcp-config"} {
		requireProbeError(t, report, "missing_flag", flag)
	}
	for _, flag := range []string{"--prompt", "--output-format", "--allow-tool", "--resume"} {
		if probeHasDetail(report, "missing_flag", flag) {
			t.Fatalf("limited help unexpectedly lacks %s", flag)
		}
	}
}

func TestProbeHelpFailureIsNonFatal(t *testing.T) {
	config := probeConfig(t, fakeVersion, "")
	config.Probe = func(_ context.Context, spec harness.ProbeSpec) (harness.ProbeOutput, error) {
		if spec.Args[0] == "--version" {
			return harness.ProbeOutput{Stdout: []byte(fakeVersion)}, nil
		}
		return harness.ProbeOutput{Stderr: []byte("unknown option"), ExitCode: 2}, nil
	}
	report, err := New().Probe(context.Background(), config)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	requireProbeError(t, report, "help_probe_nonzero_exit", "")
	if report.Version != "1.0.125" {
		t.Fatalf("version = %q", report.Version)
	}
}

func TestProbeVersionTimeoutIsReported(t *testing.T) {
	config := probeConfig(t, fakeVersion, fakeHelp)
	config.Probe = func(_ context.Context, spec harness.ProbeSpec) (harness.ProbeOutput, error) {
		return harness.ProbeOutput{TimedOut: true}, nil
	}
	report, err := New().Probe(context.Background(), config)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !report.TimedOut {
		t.Fatal("timed-out probe not reported")
	}
	if report.Verified.VersionResponded {
		t.Fatal("timed-out version probe claimed a response")
	}
	requireProbeError(t, report, "probe_timeout", "")
}

func TestProbeProcessRunsLocalFakeCLI(t *testing.T) {
	config := harness.ProbeConfig{
		Lookup: func(name string) (string, bool) {
			return os.Args[0], name == "copilot"
		},
		Probe:    harness.RunProbe,
		Dir:      t.TempDir(),
		Env:      append(os.Environ(), "COPILOT_FAKE_CLI=1"),
		Timeout:  3 * time.Second,
		MaxBytes: 1 << 20,
	}
	report, err := New().Probe(context.Background(), config)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !report.Installed || report.Version != "1.0.125" {
		t.Fatalf("probe report = %+v", report)
	}
	if len(report.ProbeErrors) != 0 {
		t.Fatalf("fake CLI probe errors: %+v", report.ProbeErrors)
	}
}

func TestDiscoverDegradesStartForIncompatibleCLI(t *testing.T) {
	cases := []struct {
		name      string
		version   string
		help      string
		helpExit  int
		wantStart bool
	}{
		{
			name:      "compatible",
			version:   fakeVersion,
			help:      fakeHelp,
			wantStart: true,
		},
		{
			name:      "below version floor",
			version:   "GitHub Copilot CLI 0.9.0.",
			help:      fakeHelp,
			wantStart: false,
		},
		{
			name:      "missing required flags",
			version:   fakeVersion,
			help:      string(fixture(t, "copilot-help-limited.txt")),
			wantStart: false,
		},
		{
			name:      "help probe failed",
			version:   fakeVersion,
			help:      "unknown option",
			helpExit:  2,
			wantStart: false,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			options := harness.Options{
				Adapters:       []harness.Adapter{New()},
				Candidates:     []harness.Kind{harness.Copilot},
				WorkingDir:     t.TempDir(),
				Env:            []string{"HOME=" + t.TempDir()},
				Timeout:        3 * time.Second,
				MaxOutputBytes: 1 << 20,
				Lookup: func(name string) (string, bool) {
					return "copilot", name == copilotBinary
				},
				Probe: func(_ context.Context, spec harness.ProbeSpec) (harness.ProbeOutput, error) {
					switch spec.Args[0] {
					case "--version":
						return harness.ProbeOutput{Stdout: []byte(testCase.version)}, nil
					case "--help":
						if testCase.helpExit != 0 {
							return harness.ProbeOutput{Stderr: []byte(testCase.help), ExitCode: testCase.helpExit}, nil
						}
						return harness.ProbeOutput{Stdout: []byte(testCase.help)}, nil
					default:
						return harness.ProbeOutput{ExitCode: 2}, nil
					}
				},
			}
			reports, err := harness.Discover(context.Background(), options)
			if err != nil {
				t.Fatal(err)
			}
			if len(reports) != 1 {
				t.Fatalf("reports = %d, want 1", len(reports))
			}
			report := reports[0]
			if !report.Installed {
				t.Fatalf("report = %+v", report)
			}
			if report.Capabilities.Start != testCase.wantStart {
				t.Fatalf("Start = %v, want %v (probe errors %+v)", report.Capabilities.Start, testCase.wantStart, report.ProbeErrors)
			}
			if report.Verified.VersionResponded != testCase.wantStart {
				t.Fatalf("VersionResponded = %v, want %v", report.Verified.VersionResponded, testCase.wantStart)
			}
		})
	}
}

func TestStartStreamsFakeACPAndProvesStop(t *testing.T) {
	sink := &recordingSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	session, err := New().Start(ctx, harness.StartRequest{
		Dir:        t.TempDir(),
		Env:        append(os.Environ(), "COPILOT_FAKE_CLI=1"),
		Executable: os.Args[0],
		StopGrace:  2 * time.Second,
	}, sink)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if session.Pid() <= 0 {
		t.Fatalf("pid = %d", session.Pid())
	}
	if err := session.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	proof, err := session.WaitStopped(ctx, 2*time.Second)
	if err != nil {
		t.Fatalf("wait stopped: %v", err)
	}
	if !proof.Proven {
		t.Fatalf("stop proof = %+v", proof)
	}
	var lines []string
	for _, event := range sink.snapshot() {
		if event.Kind == harness.EventLine {
			lines = append(lines, string(event.Line))
		}
	}
	if len(lines) == 0 || !strings.Contains(lines[0], `"session/update"`) {
		t.Fatalf("ACP stdout lines = %v", lines)
	}
}

func TestInvocationBindsSeedAndRejectsConflicts(t *testing.T) {
	adapter := New()
	request := harness.InvocationRequest{
		AccessMode: "writer",
		SeedFile:   "/tmp/seed.json",
		Seed:       []byte(`{"seed":true}`),
		Args:       []string{"--model", "gpt-6.2-sol"},
	}
	invocation, err := adapter.Invocation(request)
	if err != nil {
		t.Fatalf("writer invocation: %v", err)
	}
	if !invocation.SeedBound || invocation.SteerMode != harness.SteerUnsupported {
		t.Fatalf("writer invocation = %+v", invocation)
	}
	if !containsArg(invocation.Args, "--output-format") || argValue(invocation.Args, "--output-format") != "json" {
		t.Fatalf("writer output format: %v", invocation.Args)
	}
	if !containsArg(invocation.Args, "--no-auto-update") {
		t.Fatalf("writer args missing --no-auto-update: %v", invocation.Args)
	}
	prompt := harness.SeedPrompt(request)
	if len(invocation.Args) < 2 || invocation.Args[len(invocation.Args)-2] != "-p" || invocation.Args[len(invocation.Args)-1] != prompt {
		t.Fatalf("writer prompt binding: %v", invocation.Args)
	}

	for _, args := range [][]string{
		{"-p", "already"},
		{"--prompt=already"},
		{"-i", "already"},
		{"--interactive", "already"},
		{"-s"},
		{"--silent"},
		{"--output-format", "text"},
		{"--output-format", "json", "--output-format", "text"},
		{"--output-format=json", "--output-format=text"},
		{"--output-format", "json", "--output-format"},
	} {
		if _, err := adapter.Invocation(harness.InvocationRequest{Args: args, SeedFile: "/tmp/seed.json", Seed: []byte(`{}`)}); err == nil {
			t.Fatalf("conflicting args accepted: %v", args)
		}
	}

	readonly, err := adapter.Invocation(harness.InvocationRequest{
		AccessMode: "readonly",
		SeedFile:   "/tmp/seed.json",
		Seed:       []byte(`{}`),
		Args:       []string{"--model", "gpt-6.2-sol", "--allow-all-tools", "--yolo", "--add-dir", "/live"},
	})
	if err != nil {
		t.Fatalf("readonly invocation: %v", err)
	}
	if containsArg(readonly.Args, "--allow-all-tools") || containsArg(readonly.Args, "--yolo") || containsArg(readonly.Args, "--add-dir") {
		t.Fatalf("readonly invocation inherited caller permissions: %v", readonly.Args)
	}
	if argValue(readonly.Args, "--allow-tool") != "read" {
		t.Fatalf("readonly allow rule: %v", readonly.Args)
	}
	for _, denied := range []string{"write", "shell", "url", "memory"} {
		if !containsPair(readonly.Args, "--deny-tool", denied) {
			t.Fatalf("readonly deny rule %s missing: %v", denied, readonly.Args)
		}
	}
	if argValue(readonly.Args, "--model") != "gpt-6.2-sol" {
		t.Fatalf("readonly model: %v", readonly.Args)
	}
	if !readonly.SeedBound || readonly.SteerMode != harness.SteerUnsupported {
		t.Fatalf("readonly invocation = %+v", readonly)
	}
}

func TestValidateReadOnlyAllowlist(t *testing.T) {
	adapter := New()
	live := filepath.Join(t.TempDir(), "live")
	allowed := []string{"copilot", "--model", "gpt-x", "--output-format", "json", "--no-color", "--no-auto-update", "--log-level", "error", "--stream", "on"}
	if err := adapter.ValidateReadOnly(allowed, live); err != nil {
		t.Fatalf("allowed readonly argv rejected: %v", err)
	}
	cases := map[string][]string{
		"empty":                {},
		"other executable":     {"codex", "--model", "gpt-x"},
		"live path":            {"copilot", "--model", filepath.Join(live, "checkout")},
		"allow all tools":      {"copilot", "--allow-all-tools"},
		"yolo":                 {"copilot", "--yolo"},
		"tool allow":           {"copilot", "--allow-tool", "shell"},
		"prompt":               {"copilot", "-p", "hello"},
		"positional":           {"copilot", "hello"},
		"text output":          {"copilot", "--output-format", "text"},
		"resume":               {"copilot", "--resume", "session"},
		"session id":           {"copilot", "--session-id", "0c0a0000-0000-4000-8000-000000000051"},
		"add dir":              {"copilot", "--add-dir", "/tmp"},
		"missing model value":  {"copilot", "--model"},
		"invalid stream value": {"copilot", "--stream", "maybe"},
		"invalid log level":    {"copilot", "--log-level", "verbose"},
	}
	for name, argv := range cases {
		if err := adapter.ValidateReadOnly(argv, live); err == nil {
			t.Fatalf("%s: readonly argv accepted: %v", name, argv)
		}
	}
	if err := adapter.ValidateReadOnly([]string{"copilot.exe", "--model", "gpt-x"}, live); err != nil {
		t.Fatalf("copilot.exe rejected: %v", err)
	}
}

func TestBindNativeConfigProjectsRunScopedMCPAndSkills(t *testing.T) {
	runRoot := t.TempDir()
	projected := filepath.Join(runRoot, "copilot")
	mcpPath := filepath.Join(projected, "mcp-config.json")
	if err := os.MkdirAll(projected, 0o755); err != nil {
		t.Fatal(err)
	}
	mcpContent := []byte(`{"mcpServers":{"local":{"command":"node","args":["server.js"]}}}`)
	if err := os.WriteFile(mcpPath, mcpContent, 0o600); err != nil {
		t.Fatal(err)
	}
	var written []string
	writeFile := func(rel string, content []byte) error {
		written = append(written, rel)
		dest := filepath.Join(runRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dest, content, 0o600)
	}
	binding, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
		Files: []harness.NativeConfigFile{
			{EnvKey: "COPILOT_HOME", DestRel: "mcp-config.json", Content: mcpContent},
			{EnvKey: "COPILOT_HOME", DestRel: "skills/team--alpha/SKILL.md", Content: []byte("# skill"), Skill: true},
			{EnvKey: "COPILOT_HOME", DestRel: "skills/team--alpha/helper.txt", Content: []byte("helper"), Skill: true},
		},
	})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if argValue(binding.ExtraArgs, "--additional-mcp-config") != "@"+mcpPath {
		t.Fatalf("mcp binding = %v", binding.ExtraArgs)
	}
	if argValue(binding.ExtraArgs, "--add-dir") != filepath.Join(runRoot, "copilot-skills") {
		t.Fatalf("skill binding = %v", binding.ExtraArgs)
	}
	if len(binding.ExtraEnv) != 1 || binding.ExtraEnv[0] != "COPILOT_AUTO_UPDATE=false" {
		t.Fatalf("extra env = %v", binding.ExtraEnv)
	}
	for _, env := range binding.ExtraEnv {
		if strings.HasPrefix(env, "COPILOT_HOME=") {
			t.Fatal("bind must never override COPILOT_HOME")
		}
	}
	got, err := os.ReadFile(filepath.Join(runRoot, "copilot-skills", ".github", "skills", "team--alpha", "SKILL.md"))
	if err != nil || string(got) != "# skill" {
		t.Fatalf("copied skill = %q, %v", got, err)
	}
	after, err := os.ReadFile(mcpPath)
	if err != nil || string(after) != string(mcpContent) {
		t.Fatalf("user MCP file mutated: %q, %v", after, err)
	}
	if len(written) != 2 {
		t.Fatalf("written files = %v", written)
	}

	if _, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
		Files:         []harness.NativeConfigFile{{EnvKey: "COPILOT_HOME", DestRel: "mcp-config.json", Content: []byte(`{"mcpServers":[]}`)}},
	}); err == nil {
		t.Fatal("malformed mcp-config.json accepted")
	}
	if _, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
		Files:         []harness.NativeConfigFile{{EnvKey: "COPILOT_HOME", DestRel: "copilot-instructions.md", Content: []byte("rules"), Rule: true}},
	}); err == nil {
		t.Fatal("unbindable instruction file accepted")
	}
	if _, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
		Files:         []harness.NativeConfigFile{{EnvKey: "COPILOT_HOME", DestRel: "skills/../../escape/SKILL.md", Content: []byte("x"), Skill: true}},
	}); err == nil {
		t.Fatal("traversal skill path accepted")
	}
	if _, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
		Files:         []harness.NativeConfigFile{{EnvKey: "COPILOT_HOME", DestRel: "skills\\..\\..\\escape\\SKILL.md", Content: []byte("x"), Skill: true}},
	}); err == nil {
		t.Fatal("backslash traversal skill path accepted")
	}
	if _, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
		Files:         []harness.NativeConfigFile{{EnvKey: "COPILOT_HOME", DestRel: "config.json", Content: []byte(`{"theme":"dark"}`)}},
	}); err == nil {
		t.Fatal("unsupported projected copilot config file silently ignored")
	}
	prettyMCP := []byte("{\n  \"mcpServers\": {\n    \"local\": {\n      \"command\": \"node\"\n    }\n  }\n}\n")
	if _, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
		Files:         []harness.NativeConfigFile{{EnvKey: "COPILOT_HOME", DestRel: "mcp-config.json", Content: prettyMCP}},
	}); err != nil {
		t.Fatalf("pretty-printed mcp-config.json rejected: %v", err)
	}
	empty, err := New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       runRoot,
		ProjectedDirs: map[string]string{"COPILOT_HOME": projected},
		WriteFile:     writeFile,
	})
	if err != nil || len(empty.ExtraArgs) != 0 || len(empty.ExtraEnv) != 0 {
		t.Fatalf("empty binding = %+v, %v", empty, err)
	}
}

func probeHasDetail(report harness.ProbeReport, code, detail string) bool {
	for _, probeErr := range report.ProbeErrors {
		if probeErr.Code == code && probeErr.Detail == detail {
			return true
		}
	}
	return false
}

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func containsPair(args []string, flag, value string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == flag && args[index+1] == value {
			return true
		}
	}
	return false
}

func argValue(args []string, flag string) string {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == flag {
			return args[index+1]
		}
	}
	return ""
}
