package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestKindsExposeExecutableNames(t *testing.T) {
	expected := map[Kind]string{
		ClaudeCode:  "claude",
		Codex:       "codex",
		Omp:         "omp",
		Pi:          "pi",
		Omo:         "omo",
		Opencode:    "opencode",
		Dsh:         "dsh",
		Antigravity: "agy",
	}
	for _, kind := range Kinds() {
		if got := kind.Executable(); got != expected[kind] {
			t.Fatalf("%s executable = %q, want %q", kind, got, expected[kind])
		}
		if !kind.Valid() {
			t.Fatalf("%s should be valid", kind)
		}
	}
	if Kind("nope").Valid() {
		t.Fatal("unknown kind reported valid")
	}
}

func TestCapabilitiesNeverClaimUnprovenNativeMidTurn(t *testing.T) {
	for _, kind := range Kinds() {
		declared := kind.declaredCapabilities()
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
		if projected.LocalCccTarget {
			t.Fatalf("%s must not project a ccc target before the ccc probe", kind)
		}

		missing := effectiveCapabilities(declared, false, false)
		if missing.Start || missing.SteerMode != SteerUnsupported || missing.ReadonlyEnforcement != ReadonlyNone {
			t.Fatalf("%s absent projection is not honest: %+v", kind, missing)
		}
	}
}

func TestDeclaredNativeMidTurnIsReportedAsNextTurn(t *testing.T) {
	for _, kind := range []Kind{Codex, Omp} {
		declared := kind.declaredCapabilities()
		if declared.SteerMode != SteerNativeMidTurn {
			t.Fatalf("%s declared steer mode = %q, want native_mid_turn", kind, declared.SteerMode)
		}
		if got := effectiveCapabilities(declared, true, true).SteerMode; got != SteerNextTurn {
			t.Fatalf("%s effective steer mode = %q, want next_turn", kind, got)
		}
	}

	if got := effectiveCapabilities(Pi.declaredCapabilities(), true, true).SteerMode; got == SteerNativeMidTurn {
		t.Fatal("pi must not project native_mid_turn")
	}
	if got := effectiveCapabilities(Dsh.declaredCapabilities(), true, true).SteerMode; got != SteerUnsupported {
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

func TestParseModelsJSONAndHelp(t *testing.T) {
	jsonOutput := ProbeOutput{Stdout: []byte(`{
	  "models": [
	    {"id": "gpt-5.2-codex", "name": "GPT 5.2 Codex"},
	    {"id": "gpt-5.2-mini"}
	  ],
	  "profiles": ["team-default"]
	}`)}
	models := parseModels(jsonOutput, true)
	ids := modelIDs(models)
	if !contains(ids, "gpt-5.2-codex") || !contains(ids, "gpt-5.2-mini") || !contains(ids, "team-default") {
		t.Fatalf("json models = %v", ids)
	}
	for _, model := range models {
		if model.Source != "profile_list" {
			t.Fatalf("model %s source = %q", model.ID, model.Source)
		}
	}

	help := ProbeOutput{Stdout: []byte(strings.Join([]string{
		"--model <id>          Select a model (e.g. claude-opus-4-6, default)",
		"--profile <name>      Load a profile",
		"  provider/model      provider-scoped identifier",
		"  --tools             unrelated flag",
	}, "\n"))}
	helpModels := modelIDs(parseModels(help, false))
	if !contains(helpModels, "claude-opus-4-6") {
		t.Fatalf("help models = %v", helpModels)
	}
	if !contains(helpModels, "provider/model") {
		t.Fatalf("slash model missing: %v", helpModels)
	}
	for _, rejected := range []string{"default", "--model", "--tools", "<id>"} {
		if contains(helpModels, rejected) {
			t.Fatalf("help parsing accepted %q: %v", rejected, helpModels)
		}
	}
}

func TestParseModelsRejectsProseAndCapsList(t *testing.T) {
	prose := ProbeOutput{Stdout: []byte("Configure the model settings to pick a default model for the agent.\n")}
	if models := parseModels(prose, false); len(models) != 0 {
		t.Fatalf("prose produced models: %v", modelIDs(models))
	}

	var builder strings.Builder
	for i := range maxDiscoveredModels + 10 {
		fmt.Fprintf(&builder, "model-%03d\n", i)
	}
	models := parseModels(ProbeOutput{Stdout: []byte(builder.String())}, false)
	if len(models) != maxDiscoveredModels {
		t.Fatalf("model list not capped: %d", len(models))
	}
}

func TestDiscoverDegradesForAbsentCLI(t *testing.T) {
	reports, err := Discover(context.Background(), Options{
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
		"codex --version": {Stdout: []byte("codex-cli 0.52.1\n")},
		"codex --help":    {Stdout: []byte("--model <id>\n  gpt-5.2-codex\n")},
		"ccc --version":   {Stdout: []byte("ccc 1.4.0\n")},
		"ccc --help":      {Stdout: []byte("ccc continue --to codex|claude|omp\n")},
	}

	reports, err := Discover(context.Background(), Options{
		Candidates: []Kind{Codex},
		Lookup: func(name string) (string, bool) {
			switch name {
			case "codex", "ccc":
				return "/fake/" + name, true
			}
			return "", false
		},
		Probe: func(_ context.Context, spec ProbeSpec) (ProbeOutput, error) {
			key := strings.Join(append([]string{filepathBase(spec.Executable)}, spec.Args...), " ")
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
	if !report.Capabilities.Start || report.Capabilities.SteerMode != SteerNextTurn {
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
	if !contains(modelIDs(report.Models), "gpt-5.2-codex") || report.ModelSource != ModelSourceListed {
		t.Fatalf("models: %+v source %q", report.Models, report.ModelSource)
	}
	if len(report.Limitations) == 0 {
		t.Fatal("probe must publish its unproven guarantees")
	}
}

func TestDiscoverReportsTimeoutWithoutBlocking(t *testing.T) {
	reports, err := Discover(context.Background(), Options{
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
	reports, err := Discover(context.Background(), Options{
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
	if !report.Capabilities.Start {
		t.Fatalf("overflow after a successful version probe should still start: %+v", report)
	}
}

func TestDiscoverReportsStartFailure(t *testing.T) {
	reports, err := Discover(context.Background(), Options{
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

func TestDiscoverRejectsUnknownKind(t *testing.T) {
	_, err := Discover(context.Background(), Options{Candidates: []Kind{"unknown"}})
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
	reports, err := Discover(context.Background(), Options{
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
	reports, err := Discover(context.Background(), Options{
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

func filepathBase(path string) string {
	if index := strings.LastIndexAny(path, `/\`); index >= 0 {
		return path[index+1:]
	}
	return path
}

func modelIDs(models []Model) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func hasProbeError(errors []ProbeError, code string) bool {
	for _, probeError := range errors {
		if probeError.Code == code {
			return true
		}
	}
	return false
}
