package copilot_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
)

// discover probes a fake CLI that answers --version and --help.
func discover(t *testing.T, version, help harness.ProbeOutput) harness.Report {
	t.Helper()
	reports, err := harness.Discover(context.Background(), harness.Options{
		Adapters: []harness.Adapter{copilot.New()},
		Lookup:   func(name string) (string, bool) { return "/bin/" + name, name == "copilot" },
		Probe: func(_ context.Context, spec harness.ProbeSpec) (harness.ProbeOutput, error) {
			if slices.Equal(spec.Args, []string{"--help"}) {
				return help, nil
			}
			return version, nil
		},
	})
	if err != nil || len(reports) != 1 {
		t.Fatalf("discover = %+v, %v", reports, err)
	}
	return reports[0]
}

func output(t *testing.T, name string) harness.ProbeOutput {
	t.Helper()
	return harness.ProbeOutput{Stdout: []byte(strings.Join(fixture(t, name), "\n"))}
}

func problems(report harness.Report) []string {
	var out []string
	for _, probeError := range report.ProbeErrors {
		if probeError.Code == "probe_timeout" {
			out = append(out, probeError.Code)
		} else {
			out = append(out, strings.TrimSpace(probeError.Code+" "+probeError.Detail))
		}
	}
	return out
}

func TestProbeStartsOnlyACompatibleCLI(t *testing.T) {
	t.Parallel()
	good := output(t, "copilot-version-1.0.125.txt")
	help := output(t, "copilot-help-1.0.125.txt")
	cases := []struct {
		name          string
		version, help harness.ProbeOutput
		reported      string
		problems      []string
	}{
		{"compatible", good, help, "1.0.125", nil},
		{"below the floor", harness.ProbeOutput{Stdout: []byte("GitHub Copilot CLI 0.9.0.")}, help,
			"0.9.0", []string{"version_below_floor 0.9.0"}},
		{"missing flags", good, output(t, "copilot-help-limited.txt"), "1.0.125", []string{
			"missing_flag --acp", "missing_flag --deny-tool", "missing_flag --no-auto-update", "missing_flag --additional-mcp-config",
		}},
		{"help fails", good, harness.ProbeOutput{ExitCode: 1}, "1.0.125", []string{"help_probe_nonzero_exit"}},
		{"version times out", harness.ProbeOutput{TimedOut: true}, help, "", []string{"probe_timeout"}},
	}
	for _, c := range cases {
		report := discover(t, c.version, c.help)
		compatible := c.problems == nil
		timedOut := c.version.TimedOut
		if !report.Installed || report.Capabilities.Start != compatible || report.Verified.VersionResponded != compatible ||
			report.Version != c.reported || report.ProbeTimedOut != timedOut || !slices.Equal(problems(report), c.problems) {
			t.Errorf("%s: start=%v responded=%v version=%q timedOut=%v problems=%q",
				c.name, report.Capabilities.Start, report.Verified.VersionResponded, report.Version, report.ProbeTimedOut, problems(report))
		}
		if report.ModelSource != harness.ModelSourceNotAdvertised {
			t.Errorf("%s: model source = %q", c.name, report.ModelSource)
		}
	}
}
