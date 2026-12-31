package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
)

// fakeCLIs answers discovery probes by "binary args". A binary is installed when
// the table holds its version probe.
type fakeCLIs map[string]harness.ProbeOutput

func (clis fakeCLIs) options(kinds ...harness.Kind) harness.Options {
	return harness.Options{
		Candidates: kinds,
		Env:        []string{},
		Lookup: func(name string) (string, bool) {
			_, installed := clis[name+" --version"]
			return filepath.Join("bin", name), installed
		},
		Probe: func(_ context.Context, spec harness.ProbeSpec) (harness.ProbeOutput, error) {
			key := filepath.Base(spec.Executable) + " " + strings.Join(spec.Args, " ")
			output, ok := clis[key]
			if !ok {
				return harness.ProbeOutput{}, errors.New("unexpected probe " + key)
			}
			return output, nil
		},
	}
}

func discover(t *testing.T, options harness.Options) []harness.Report {
	t.Helper()
	reports, err := registry.Default().Discover(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	return reports
}

var nothingProjected = harness.Capabilities{
	SteerMode:           harness.SteerUnsupported,
	ReadonlyEnforcement: harness.ReadonlyNone,
	UsageReporting:      harness.UsageUnknown,
}

const copilotHelp = "--acp --prompt --output-format --allow-tool --deny-tool --resume --no-auto-update --additional-mcp-config"

func TestACompleteVersionProbeProjectsOnlyStart(t *testing.T) {
	t.Parallel()
	want := nothingProjected
	want.Start = true
	for _, installed := range discover(t, fakeCLIs{}.options()) {
		t.Run(string(installed.Kind), func(t *testing.T) {
			t.Parallel()
			adapter, _ := registry.Default().Adapter(installed.Kind)
			spec := adapter.Describe()
			clis := fakeCLIs{
				spec.Binary + " --version": stdout(spec.Binary + " 1.2.3\n"),
				spec.Binary + " --help":    stdout(copilotHelp),
				spec.Binary + " models":    stdout("vendor/model-1\n"),
			}
			report := discover(t, clis.options(installed.Kind))[0]
			if report.Capabilities != want {
				t.Errorf("capabilities = %+v, want %+v", report.Capabilities, want)
			}
			if report.Declared != spec.Declared {
				t.Errorf("declared = %+v, want %+v", report.Declared, spec.Declared)
			}
		})
	}
}

func TestDiscoveryReportsWhatAGoodProbeVerified(t *testing.T) {
	t.Parallel()
	report := discover(t, fakeCLIs{"codex --version": stdout("codex-cli 0.52.1\n")}.options(harness.Codex))[0]
	verified := harness.VerifiedCapabilities{ExecutableResolved: true, VersionResponded: true}
	if !report.Installed || report.Executable != filepath.Join("bin", "codex") || report.Version != "0.52.1" ||
		report.VersionSource != harness.VersionSourceParsed || report.Verified != verified ||
		len(report.Limitations) == 0 || len(report.ProbeErrors) != 0 {
		t.Fatalf("report = %+v", report)
	}
}

func TestAnAbsentCLIIsAReportNotAnError(t *testing.T) {
	t.Parallel()
	for _, report := range discover(t, fakeCLIs{}.options()) {
		if report.Installed || report.Executable != "" || report.Verified != (harness.VerifiedCapabilities{}) ||
			report.Capabilities != nothingProjected || len(report.ProbeErrors) != 0 ||
			report.VersionSource != harness.VersionSourceUnparsed || report.ModelSource != harness.ModelSourceNotAdvertised {
			t.Errorf("%s: report = %+v", report.Kind, report)
		}
	}
}

func TestAFailedVersionProbeProjectsNothing(t *testing.T) {
	t.Parallel()
	version := []byte("opencode 0.3.1\n")
	tests := []struct {
		name               string
		output             harness.ProbeOutput
		startErr           error
		code               string
		timedOut, overflow bool
	}{
		{name: "timeout", output: harness.ProbeOutput{Stdout: version, TimedOut: true}, code: "probe_timeout", timedOut: true},
		{name: "start failure", startErr: errors.New("exec format error"), code: "start_failed"},
		{name: "non-zero exit", output: harness.ProbeOutput{Stdout: version, ExitCode: 2}, code: "version_probe_nonzero_exit"},
		{name: "truncated output", output: harness.ProbeOutput{Stdout: version, Truncated: true}, code: "probe_output_truncated", overflow: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			options := fakeCLIs{"opencode --version": {}}.options(harness.Opencode)
			options.Probe = func(context.Context, harness.ProbeSpec) (harness.ProbeOutput, error) {
				return test.output, test.startErr
			}
			report := discover(t, options)[0]
			if !report.Installed || report.Capabilities != nothingProjected || report.Version != "" ||
				report.ProbeTimedOut != test.timedOut || report.OutputOverflow != test.overflow {
				t.Errorf("report = %+v", report)
			}
			if got := errorCodes(report.ProbeErrors); !slices.Equal(got, []string{test.code}) {
				t.Errorf("probe errors = %q, want %q", got, test.code)
			}
		})
	}
}

func TestSwitchTargetNeedsStructuredCCCEvidence(t *testing.T) {
	t.Parallel()
	direction := func(version int, from, to string) harness.ProbeOutput {
		raw, _ := json.Marshal(map[string]any{
			"protocol_version": version,
			"directions":       []map[string]string{{"from": from, "to": to}},
		})
		return harness.ProbeOutput{Stdout: raw}
	}
	good := direction(1, "claude", "codex")
	failed, truncated := good, good
	failed.ExitCode, truncated.Truncated = 1, true
	ccc := stdout("ccc 1.4.0\n")
	tests := []struct {
		name                  string
		target                harness.Kind
		version, capabilities harness.ProbeOutput
		want                  bool
	}{
		{"protocol 1 direction", harness.Codex, ccc, good, true},
		{"unparsed ccc version", harness.Codex, stdout("ccc dev\n"), good, false},
		{"help text", harness.Codex, ccc, stdout("ccc continue --to codex\n"), false},
		{"protocol 2", harness.Codex, ccc, direction(2, "claude", "codex"), false},
		{"non-zero exit", harness.Codex, ccc, failed, false},
		{"truncated", harness.Codex, ccc, truncated, false},
		{"omo as target", harness.Omo, ccc, direction(1, "claude", "omo"), false},
		{"omo as source", harness.Codex, ccc, direction(1, "omo", "codex"), false},
		{"direction onto itself", harness.Codex, ccc, direction(1, "codex", "codex"), false},
		{"direction towards another CLI", harness.Codex, ccc, direction(1, "codex", "claude"), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			clis := fakeCLIs{
				string(test.target) + " --version": stdout("cli 1.0.0\n"),
				"ccc --version":                    test.version,
				"ccc capabilities --json":          test.capabilities,
			}
			report := discover(t, clis.options(test.target))[0]
			if report.Capabilities.LocalCccTarget != test.want || report.Verified.LocalCccResolved != test.want {
				t.Fatalf("local_ccc_target = %t, resolved = %t, want %t",
					report.Capabilities.LocalCccTarget, report.Verified.LocalCccResolved, test.want)
			}
		})
	}
}

func TestReportsCarryNoCLIOutput(t *testing.T) {
	t.Parallel()
	const canary = "sk-canary-7731"
	noisy := harness.ProbeOutput{
		Stdout: []byte("cli 1.0.0\ntoken: " + canary + "\n"),
		Stderr: []byte("warning " + canary + "\n"),
	}
	broken := noisy
	broken.ExitCode = 1
	clis := fakeCLIs{
		"opencode --version":      noisy,
		"opencode models":         noisy,
		"codex --version":         broken,
		"ccc --version":           noisy,
		"ccc capabilities --json": noisy,
	}
	encoded, err := json.Marshal(discover(t, clis.options(harness.Opencode, harness.Codex)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), canary) {
		t.Fatalf("report leaks CLI output: %s", encoded)
	}
}

func TestDiscoveryRejectsAKindWithoutAnAdapter(t *testing.T) {
	t.Parallel()
	if reports, err := registry.Default().Discover(context.Background(), fakeCLIs{}.options("unknown")); err == nil {
		t.Fatalf("reports = %+v", reports)
	}
}

func TestCapabilitiesRejectValuesOutsideTheProtocolEnums(t *testing.T) {
	t.Parallel()
	if err := nothingProjected.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"SteerMode", "ReadonlyEnforcement", "UsageReporting"} {
		capabilities := nothingProjected
		reflect.ValueOf(&capabilities).Elem().FieldByName(field).SetString("maybe")
		if capabilities.Validate() == nil {
			t.Errorf("unknown %s accepted", field)
		}
	}
}
