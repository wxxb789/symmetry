package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAdaptersExposeExecutableNames(t *testing.T) {
	expected := map[Kind]string{
		ClaudeCode:  "claude",
		Codex:       "codex",
		Omp:         "omp",
		Pi:          "pi",
		Omo:         "omo",
		Opencode:    "opencode",
		Dsh:         "dsh",
		Antigravity: "agy",
		Copilot:     "copilot",
	}
	for _, adapter := range testAdapters() {
		if got := adapter.Executable(); got != expected[adapter.Kind()] {
			t.Fatalf("%s executable = %q, want %q", adapter.Kind(), got, expected[adapter.Kind()])
		}
		if err := adapter.DeclaredCapabilities().Validate(); err != nil {
			t.Fatalf("%s declared capabilities invalid: %v", adapter.Kind(), err)
		}
	}
}

func TestCapabilitiesNeverClaimUnprovenNativeMidTurn(t *testing.T) {
	for _, adapter := range testAdapters() {
		kind := adapter.Kind()
		declared := adapter.DeclaredCapabilities()
		if err := declared.Validate(); err != nil {
			t.Fatalf("%s declared capabilities invalid: %v", kind, err)
		}

		projected := effectiveCapabilities(declared, true, true)
		if err := projected.Validate(); err != nil {
			t.Fatalf("%s projected capabilities invalid: %v", kind, err)
		}
		if projected.SteerMode == SteerNativeMidTurn {
			t.Fatalf("%s must not project native_mid_turn without a turn receipt", kind)
		}
		if !projected.Start {
			t.Fatalf("%s should project start after a successful probe", kind)
		}
		if projected.StreamEvents || projected.Cancel || projected.ApprovalBridge {
			t.Fatalf("%s projected unproven execution guarantees: %+v", kind, projected)
		}
		if projected.Resume || projected.ReadonlyEnforcement != ReadonlyNone || projected.UsageReporting != UsageUnknown {
			t.Fatalf("%s projected unproven resume/read-only/usage guarantees: %+v", kind, projected)
		}
		if projected.LocalCccTarget {
			t.Fatalf("%s must not project a ccc target before the ccc probe", kind)
		}

		missing := effectiveCapabilities(declared, false, false)
		if missing.Start || missing.SteerMode != SteerUnsupported || missing.ReadonlyEnforcement != ReadonlyNone {
			t.Fatalf("%s absent projection is not honest: %+v", kind, missing)
		}
	}
}

func TestDeclaredSteeringStaysDeclaredUntilVerified(t *testing.T) {
	for _, kind := range []Kind{Codex, Omp} {
		adapter, ok := testAdapterFor(kind)
		if !ok {
			t.Fatalf("missing test adapter for %s", kind)
		}
		declared := adapter.DeclaredCapabilities()
		if declared.SteerMode != SteerNativeMidTurn {
			t.Fatalf("%s declared steer mode = %q, want native_mid_turn", kind, declared.SteerMode)
		}
		if got := effectiveCapabilities(declared, true, true).SteerMode; got != SteerUnsupported {
			t.Fatalf("%s effective steer mode = %q, want unsupported without a turn receipt", kind, got)
		}
	}

	if got := effectiveCapabilities(mustAdapter(t, Pi).DeclaredCapabilities(), true, true).SteerMode; got == SteerNativeMidTurn {
		t.Fatal("pi must not project native_mid_turn")
	}
	if got := effectiveCapabilities(mustAdapter(t, Dsh).DeclaredCapabilities(), true, true).SteerMode; got != SteerUnsupported {
		t.Fatalf("dsh effective steer mode = %q, want unsupported", got)
	}
}

func TestCapabilitiesValidateRejectsUnknownEnums(t *testing.T) {
	cases := []Capabilities{
		{SteerMode: "native", ReadonlyEnforcement: ReadonlyNone, UsageReporting: UsageUnknown},
		{SteerMode: SteerNextTurn, ReadonlyEnforcement: "sandbox", UsageReporting: UsageUnknown},
		{SteerMode: SteerNextTurn, ReadonlyEnforcement: ReadonlyNone, UsageReporting: "sometimes"},
	}
	for _, candidate := range cases {
		if err := candidate.Validate(); err == nil {
			t.Fatalf("expected validation failure for %+v", candidate)
		}
	}
}

func TestParseVersionTokens(t *testing.T) {
	cases := map[string]string{
		"codex-cli 0.52.1\n":           "0.52.1",
		"claude 2.0.0 (Claude Code)\n": "2.0.0",
		"omp v1.27":                    "1.27",
		"no version here":              "",
		"build abc":                    "",
		"pi 0.9.0-beta.1\n":            "0.9.0-beta.1",
	}
	for input, expected := range cases {
		got := parseVersion(ProbeOutput{Stdout: []byte(input)})
		if got != expected {
			t.Fatalf("parseVersion(%q) = %q, want %q", input, got, expected)
		}
	}

	if got := parseVersion(ProbeOutput{Stderr: []byte("v1.2.3\n")}); got != "1.2.3" {
		t.Fatalf("stderr version = %q", got)
	}
}

func TestParseModelsReadsNativeShapesOnly(t *testing.T) {
	jsonOutput := ProbeOutput{Stdout: []byte(`{
	  "models": [
	    {"id": "gpt-5.2-codex", "provider": "openai", "name": "GPT 5.2 Codex"},
	    {"id": "gpt-5.2-mini", "provider_id": "openai"}
	  ],
	  "profiles": ["team-default"]
	}`)}
	models := parseModels(jsonOutput)
	ids := modelIDs(models)
	if !contains(ids, "gpt-5.2-codex") || !contains(ids, "gpt-5.2-mini") || !contains(ids, "team-default") {
		t.Fatalf("json models = %v", ids)
	}
	for _, model := range models {
		if model.Source != "listed" {
			t.Fatalf("model %s source = %q", model.ID, model.Source)
		}
	}
}

func TestParseModelsRejectsHelpExamplesAndProse(t *testing.T) {
	help := ProbeOutput{Stdout: []byte(strings.Join([]string{
		"--model <id>          Select a model (e.g. claude-opus-4-6, default)",
		"--profile <name>      Load a profile",
		"  provider/model      provider-scoped identifier",
		"  --tools             unrelated flag",
	}, "\n"))}
	if models := parseModels(help); len(models) != 0 {
		t.Fatalf("help text produced inventory: %v", modelIDs(models))
	}

	prose := ProbeOutput{Stdout: []byte("Configure the model settings to pick a default model for the agent.\n")}
	if models := parseModels(prose); len(models) != 0 {
		t.Fatalf("prose produced models: %v", modelIDs(models))
	}

	// An unrelated JSON array is not a model listing.
	unrelated := ProbeOutput{Stdout: []byte(`{"errors":["model-1","model-2"]}`)}
	if models := parseModels(unrelated); len(models) != 0 {
		t.Fatalf("unrelated JSON produced inventory: %v", modelIDs(models))
	}
}

func TestParseModelsCapsAListCommandOutput(t *testing.T) {
	var builder strings.Builder
	for i := range maxDiscoveredModels + 10 {
		fmt.Fprintf(&builder, "openai/model-%03d\n", i)
	}
	models := parseModels(ProbeOutput{Stdout: []byte(builder.String())})
	if len(models) != maxDiscoveredModels {
		t.Fatalf("model list not capped: %d", len(models))
	}
}

func TestDiscoverDegradesForAbsentCLI(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{ClaudeCode},
		Lookup:     func(string) (string, bool) { return "", false },
		Probe: func(context.Context, ProbeSpec) (ProbeOutput, error) {
			t.Fatal("absent CLI must not be probed")
			return ProbeOutput{}, nil
		},
		Now: func() time.Time { return time.Unix(0, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %d", len(reports))
	}
	report := reports[0]
	if report.Installed || report.Executable != "" {
		t.Fatalf("absent CLI reported installed: %+v", report)
	}
	if report.Capabilities.Start || report.Capabilities.SteerMode != SteerUnsupported {
		t.Fatalf("absent CLI capabilities: %+v", report.Capabilities)
	}
	if report.ModelSource != ModelSourceNotAdvertised || len(report.Models) != 0 {
		t.Fatalf("absent CLI models: %+v", report)
	}
	if report.VersionSource != VersionSourceUnparsed {
		t.Fatalf("absent CLI version source = %q", report.VersionSource)
	}
	if len(report.ProbeErrors) != 0 {
		t.Fatalf("absent CLI produced probe errors: %+v", report.ProbeErrors)
	}
}

func TestDiscoverProjectsProbedCapabilities(t *testing.T) {
	probes := map[string]ProbeOutput{
		"codex --version":         {Stdout: []byte("codex-cli 0.52.1\n")},
		"ccc --version":           {Stdout: []byte("ccc 1.4.0\n")},
		"ccc capabilities --json": {Stdout: []byte(`{"protocol_version":1,"directions":[{"from":"claude","to":"codex"}]}`)},
	}

	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Codex},
		Lookup: func(name string) (string, bool) {
			switch name {
			case "codex", "ccc":
				return "/fake/" + name, true
			}
			return "", false
		},
		Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
			key := strings.Join(append([]string{filepath.Base(spec.Executable)}, spec.Args...), " ")
			output, ok := probes[key]
			if !ok {
				t.Fatalf("unexpected probe %q", key)
			}
			return output, nil
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}

	report := reports[0]
	if !report.Installed || report.Executable != "/fake/codex" {
		t.Fatalf("installed report: %+v", report)
	}
	if report.Version != "0.52.1" || report.VersionSource != VersionSourceParsed {
		t.Fatalf("version: %q source %q", report.Version, report.VersionSource)
	}
	if !report.Capabilities.Start || report.Capabilities.SteerMode != SteerUnsupported {
		t.Fatalf("capabilities: %+v", report.Capabilities)
	}
	if !report.Capabilities.LocalCccTarget || !report.Verified.LocalCccResolved {
		t.Fatalf("ccc target not verified: %+v", report)
	}
	if !report.Verified.ExecutableResolved || !report.Verified.VersionResponded {
		t.Fatalf("verified flags: %+v", report.Verified)
	}
	if report.Declared.SteerMode != SteerNativeMidTurn {
		t.Fatalf("declared steer mode = %q", report.Declared.SteerMode)
	}
	if len(report.Models) != 0 || report.ModelSource != ModelSourceNotAdvertised {
		t.Fatalf("models: %+v source %q", report.Models, report.ModelSource)
	}
	if len(report.Limitations) == 0 {
		t.Fatal("probe must publish its unproven guarantees")
	}
}

func TestDiscoverReportsTimeoutWithoutBlocking(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Opencode},
		Lookup: func(name string) (string, bool) {
			if name == "opencode" {
				return "/fake/opencode", true
			}
			return "", false
		},
		Probe: func(context.Context, ProbeSpec) (ProbeOutput, error) {
			return ProbeOutput{TimedOut: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}

	report := reports[0]
	if !report.Installed || report.Capabilities.Start {
		t.Fatalf("timed-out CLI: %+v", report)
	}
	if !report.ProbeTimedOut || report.Capabilities.SteerMode != SteerUnsupported {
		t.Fatalf("timed-out projection: %+v", report)
	}
	if !hasProbeError(report.ProbeErrors, "probe_timeout") {
		t.Fatalf("probe errors: %+v", report.ProbeErrors)
	}
}

func TestDiscoverFlagsOutputOverflow(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Omp},
		Lookup: func(name string) (string, bool) {
			if name == "omp" {
				return "/fake/omp", true
			}
			return "", false
		},
		Probe: func(context.Context, ProbeSpec) (ProbeOutput, error) {
			return ProbeOutput{Stdout: []byte("omp 1.0.0\n"), Truncated: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	report := reports[0]
	if !report.OutputOverflow || !hasProbeError(report.ProbeErrors, "probe_output_truncated") {
		t.Fatalf("overflow not reported: %+v", report)
	}
	if report.Capabilities.Start {
		t.Fatalf("a truncated version response must not promote start: %+v", report)
	}
}

func TestDiscoverReportsStartFailure(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Dsh},
		Lookup:     func(string) (string, bool) { return "/fake/dsh", true },
		Probe: func(context.Context, ProbeSpec) (ProbeOutput, error) {
			return ProbeOutput{}, fmt.Errorf("exec format error")
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	report := reports[0]
	if report.Capabilities.Start || !hasProbeError(report.ProbeErrors, "start_failed") {
		t.Fatalf("start failure: %+v", report)
	}
	if report.ModelSource != ModelSourceNotAdvertised {
		t.Fatalf("model source = %q", report.ModelSource)
	}
}

func TestDiscoverReportsFailedModelProbeHonestly(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Opencode},
		Lookup:     func(string) (string, bool) { return "/fake/opencode", true },
		Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
			if len(spec.Args) > 0 && spec.Args[0] == "models" {
				return ProbeOutput{Stdout: []byte("model list unavailable\n"), ExitCode: 2}, nil
			}
			return ProbeOutput{Stdout: []byte("opencode 0.3.1\n")}, nil
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	report := reports[0]
	if report.ModelSource != ModelSourceFailed || len(report.Models) != 0 {
		t.Fatalf("failed model probe reported inventory: %+v", report)
	}
	if !hasProbeError(report.ProbeErrors, "model_probe_nonzero_exit") {
		t.Fatalf("probe errors: %+v", report.ProbeErrors)
	}
}

func TestDiscoverRequiresSuccessfulVersionBeforePromotingStart(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Omp},
		Lookup:     func(string) (string, bool) { return "/fake/omp", true },
		Probe: func(context.Context, ProbeSpec) (ProbeOutput, error) {
			// Help-like output with a version-shaped token but a failing exit code.
			return ProbeOutput{Stdout: []byte("omp 1.0.0\n"), ExitCode: 1}, nil
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	report := reports[0]
	if report.Capabilities.Start || report.Verified.VersionResponded {
		t.Fatalf("nonzero exit promoted capabilities: %+v", report)
	}
	if report.Version != "" || report.VersionSource != VersionSourceUnparsed {
		t.Fatalf("nonzero exit promoted a version: %q %q", report.Version, report.VersionSource)
	}
	if !hasProbeError(report.ProbeErrors, "version_probe_nonzero_exit") {
		t.Fatalf("probe errors: %+v", report.ProbeErrors)
	}
}

func TestDiscoverRequiresStructuredCCCVersionBeforeTargets(t *testing.T) {
	probes := map[string]ProbeOutput{
		"codex --version":         {Stdout: []byte("codex-cli 0.52.1\n")},
		"ccc --version":           {Stdout: []byte("ccc 1.4.0\n")},
		"ccc capabilities --json": {Stdout: []byte("ccc continue --to codex\n")},
	}

	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Codex},
		Lookup: func(name string) (string, bool) {
			if name == "codex" || name == "ccc" {
				return "/fake/" + name, true
			}
			return "", false
		},
		Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
			key := strings.Join(append([]string{filepath.Base(spec.Executable)}, spec.Args...), " ")
			if output, ok := probes[key]; ok {
				return output, nil
			}
			return ProbeOutput{}, fmt.Errorf("unexpected probe %q", key)
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	report := reports[0]
	if report.Capabilities.LocalCccTarget || report.Verified.LocalCccResolved {
		t.Fatalf("ccc targets resolved without structured evidence: %+v", report)
	}
}

func TestDiscoverRejectsTruncatedCCCAndModelOutputs(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Opencode},
		Lookup: func(name string) (string, bool) {
			if name == "opencode" || name == "ccc" {
				return "/fake/" + name, true
			}
			return "", false
		},
		Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
			key := strings.Join(append([]string{filepath.Base(spec.Executable)}, spec.Args...), " ")
			switch key {
			case "opencode --version":
				return ProbeOutput{Stdout: []byte("opencode 0.3.1\n")}, nil
			case "opencode models":
				return ProbeOutput{Stdout: []byte("gpt-5.2-codex\n"), Truncated: true}, nil
			case "ccc --version":
				return ProbeOutput{Stdout: []byte("ccc 1.4.0\n")}, nil
			case "ccc capabilities --json":
				return ProbeOutput{Stdout: []byte(`{"protocol_version":1,"directions":[{"from":"claude","to":"opencode"}]}`), Truncated: true}, nil
			default:
				return ProbeOutput{}, fmt.Errorf("unexpected probe %q", key)
			}
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	report := reports[0]
	if report.ModelSource != ModelSourceFailed || len(report.Models) != 0 {
		t.Fatalf("truncated model output must be failed, got %+v", report)
	}
	if report.Capabilities.LocalCccTarget || report.Verified.LocalCccResolved {
		t.Fatalf("truncated ccc capabilities must not claim local_ccc_target: %+v", report)
	}
}

func TestParseModelsRejectsGenericDataItemsAndTopLevelID(t *testing.T) {
	for _, raw := range []string{
		`{"data":[{"id":"gpt-5.2-codex"}]}`,
		`{"items":[{"id":"gpt-5.2-codex"}]}`,
		`{"id":"gpt-5.2-codex","status":"ok"}`,
		`[{"id":"job-42"}]`,
		"{\"errors\":[\n\"gpt-5.2-codex\"\n]}",
		"{\n\"status\": \"error\",\n\"gpt-5.2-codex\"\n}",
		`[{"id":"job-42","provider":null}]`,
		`[{"model":"gpt-5.2-codex"}]`,
		`[{"id":"anthropic/claude-sonnet-4","provider":null}]`,
		`"provider/model-1"`,
		`[{"model_id":"vendor/model-1","provider":null}]`,
		`[{"model_id":"vendor/model-1"}]`,
		`{"models":[{"id":"job-42","provider":null}]}`,
		`{"models":[{"id":"job-42"}]}`,
		`1e999`,
		`1e+`,
		`1e++`,
		`1e-`,
		`3.14`,
		`123-456`,
		`bare-token-without-provider`,
		`/missing-provider`,
		`missing-id/`,
		`openrouter//claude-sonnet-5.5`,
		`openrouter/anthropic/`,
		`{"models":["1e999","1e+","3.14"]}`,
		`[{"id":"job-42","provider":null,"provider":"openai"}]`,
		`{"models":[{"id":"job-42","provider":null,"provider":"openai"}]}`,
	} {
		if models := parseModels(ProbeOutput{Stdout: []byte(raw)}); len(models) != 0 {
			t.Fatalf("generic JSON %s produced inventory: %v", raw, modelIDs(models))
		}
	}
	// Native `opencode models` providerID/id lines (including nested model IDs
	// such as `openrouter/anthropic/claude-sonnet-5.5`) ARE accepted.
	lineOutput := "openai/gpt-5.2\nanthropic/claude-sonnet-4:thinking\nopenrouter/anthropic/claude-sonnet-5.5\n1e++\nnot-a-model\n"
	gotLines := modelIDs(parseModels(ProbeOutput{Stdout: []byte(lineOutput)}))
	if !slices.Equal(gotLines, []string{"anthropic/claude-sonnet-4:thinking", "openai/gpt-5.2", "openrouter/anthropic/claude-sonnet-5.5"}) {
		t.Fatalf("native line output = %v, want [anthropic/claude-sonnet-4:thinking openai/gpt-5.2 openrouter/anthropic/claude-sonnet-5.5]", gotLines)
	}
	// Native OpenCode model array with provider metadata IS accepted.
	native := `[{"id":"anthropic/claude-sonnet-4","provider":"anthropic"}]`
	if models := parseModels(ProbeOutput{Stdout: []byte(native)}); len(models) != 1 || models[0].ID != "anthropic/claude-sonnet-4" {
		t.Fatalf("native OpenCode model array = %+v", models)
	}
}

func TestDiscoverRejectsUnsupportedCCCProtocolVersionAndOmoTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target Kind
		caps   string
	}{
		{
			name:   "future protocol version 2",
			target: Codex,
			caps:   `{"protocol_version":2,"directions":[{"from":"claude","to":"codex"}]}`,
		},
		{
			name:   "omo is not a supported ccc target",
			target: Omo,
			caps:   `{"protocol_version":1,"directions":[{"from":"claude","to":"omo"}]}`,
		},
		{
			name:   "omo is not a supported ccc source",
			target: Codex,
			caps:   `{"protocol_version":1,"directions":[{"from":"omo","to":"codex"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
				Candidates: []Kind{tc.target},
				Lookup: func(name string) (string, bool) {
					if name == testBinary(tc.target) || name == "ccc" {
						return "/fake/" + name, true
					}
					return "", false
				},
				Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
					key := strings.Join(append([]string{filepath.Base(spec.Executable)}, spec.Args...), " ")
					switch key {
					case testBinary(tc.target) + " --version":
						return ProbeOutput{Stdout: []byte(testBinary(tc.target) + " 1.0.0\n")}, nil
					case "ccc --version":
						return ProbeOutput{Stdout: []byte("ccc 1.4.0\n")}, nil
					case "ccc capabilities --json":
						return ProbeOutput{Stdout: []byte(tc.caps)}, nil
					default:
						return ProbeOutput{}, fmt.Errorf("unexpected probe %q", key)
					}
				},
			})
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			if reports[0].Capabilities.LocalCccTarget || reports[0].Verified.LocalCccResolved {
				t.Fatalf("%s must not claim local_ccc_target: %+v", tc.name, reports[0])
			}
		})
	}
}

func TestDiscoverRejectsUnknownKind(t *testing.T) {
	_, err := Discover(context.Background(), Options{Adapters: testAdapters(), Candidates: []Kind{"unknown"}})
	if err == nil {
		t.Fatal("expected an error for an unsupported kind")
	}
}

func TestMinimalEnvDropsCredentialVariables(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HOME=/home/dev",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"OPENAI_API_KEY=sk-openai-secret",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"LD_PRELOAD=/tmp/evil.so",
		"NODE_OPTIONS=--require=/tmp/evil.js",
	}
	env := MinimalEnv(base)
	joined := strings.Join(env, "\n")
	for _, forbidden := range []string{"sk-ant-secret", "sk-openai-secret", "aws-secret", "evil"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("minimal env leaked %q: %v", forbidden, env)
		}
	}
	if !contains(env, "PATH=/usr/bin") || !contains(env, "HOME=/home/dev") {
		t.Fatalf("minimal env dropped start-up variables: %v", env)
	}
}

func TestDiscoverDoesNotAdvertiseModelsUnlisted(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Pi},
		Lookup: func(name string) (string, bool) {
			if name == "pi" {
				return "/fake/pi", true
			}
			return "", false
		},
		Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
			return ProbeOutput{Stdout: []byte("usage: pi --mode rpc\n")}, nil
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	report := reports[0]
	if report.ModelSource != ModelSourceNotAdvertised || len(report.Models) != 0 {
		t.Fatalf("unlisted models: %+v", report)
	}
}

func TestReportJSONCarriesNoSecretMaterial(t *testing.T) {
	reports, err := Discover(context.Background(), Options{Adapters: testAdapters(),
		Candidates: []Kind{Omp},
		Lookup:     func(string) (string, bool) { return "/fake/omp", true },
		Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
			return ProbeOutput{Stdout: []byte("omp 1.0.0\n")}, nil
		},
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	encoded, err := json.Marshal(reports)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if strings.Contains(string(encoded), "secret") {
		t.Fatalf("report JSON carried secret material: %s", encoded)
	}
}

func modelIDs(models []Model) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func contains(values []string, wanted string) bool {
	return slices.Contains(values, wanted)
}

func hasProbeError(errors []ProbeError, code string) bool {
	for _, probeError := range errors {
		if probeError.Code == code {
			return true
		}
	}
	return false
}
