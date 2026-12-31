package harness_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// probeListing runs the version and model handshake against canned outputs.
func probeListing(t *testing.T, version, models harness.ProbeOutput, listArgs []string) harness.ProbeReport {
	t.Helper()
	report, err := harness.ProbeCLI(context.Background(), harness.ProbeConfig{
		Lookup: func(name string) (string, bool) { return "/bin/" + name, true },
		Probe: func(_ context.Context, spec harness.ProbeSpec) (harness.ProbeOutput, error) {
			if spec.Args[0] == "--version" {
				return version, nil
			}
			return models, nil
		},
		Timeout: harness.DefaultProbeTimeout,
	}, "cli", []string{"--version"}, listArgs)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func stdout(text string) harness.ProbeOutput { return harness.ProbeOutput{Stdout: []byte(text)} }

func TestProbeReportsTheFirstVersionToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		output harness.ProbeOutput
		want   string
	}{
		{"name then version", stdout("codex-cli 0.52.1\n"), "0.52.1"},
		{"v prefix and suffix", stdout("tool v2.0.0-beta.1+build\n"), "2.0.0-beta.1+build"},
		{"punctuation", stdout("tool (1.4), stable\n"), "1.4"},
		{"stderr", harness.ProbeOutput{Stderr: []byte("tool 3.1.4\n")}, "3.1.4"},
		{"first of several", stdout("tool 1.0.0\nnode 22.3.0\n"), "1.0.0"},
		{"bare integer", stdout("tool 7\n"), ""},
		{"no digits", stdout("tool version unknown\n"), ""},
		{"longer than the wire allows", stdout("tool 1.0." + strings.Repeat("9", 200)), ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := probeListing(t, test.output, harness.ProbeOutput{}, nil)
			source := harness.VersionSourceParsed
			if test.want == "" {
				source = harness.VersionSourceUnparsed
			}
			if report.Version != test.want || report.VersionSource != source {
				t.Fatalf("version = %q (%s), want %q (%s)", report.Version, report.VersionSource, test.want, source)
			}
		})
	}
}

func modelIDs(models []harness.Model) []string {
	var ids []string
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func TestModelsComeOnlyFromNativeListingShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		output string
		want   []string
	}{
		{"openai/gpt-5.2\nanthropic/claude-sonnet-4:thinking\nopenrouter/anthropic/claude-sonnet-5.5\n1e++\nnot-a-model\n",
			[]string{"anthropic/claude-sonnet-4:thinking", "openai/gpt-5.2", "openrouter/anthropic/claude-sonnet-5.5"}},
		{`{"models":["gpt-5.2-codex","default","1e999","3.14"]}`, []string{"gpt-5.2-codex"}},
		{`{"profiles":[{"model":"gpt-5.2","provider":"openai"}]}`, []string{"gpt-5.2"}},
		{`[{"id":"anthropic/claude-sonnet-4","provider":"anthropic"}]`, []string{"anthropic/claude-sonnet-4"}},

		// Help text and prose.
		{"Usage: opencode models [provider]\n  --model openai/gpt-5.2   select a model\n", nil},
		{"gpt-5.2-codex\n/missing-provider\nmissing-id/\nopenrouter//claude\nopenrouter/anthropic/\n", nil},
		// Generic JSON envelopes and objects.
		{`{"data":[{"id":"gpt-5.2-codex"}]}`, nil},
		{`{"items":[{"id":"gpt-5.2-codex"}]}`, nil},
		{`{"id":"gpt-5.2-codex","status":"ok"}`, nil},
		{`{"errors":["gpt-5.2-codex"]}`, nil},
		{"{\n\"status\": \"error\",\nopenai/gpt-5.2\n}", nil},
		// Entries without a usable provider.
		{`[{"id":"job-42"}]`, nil},
		{`[{"model":"gpt-5.2-codex"}]`, nil},
		{`[{"model_id":"vendor/model-1"}]`, nil},
		{`[{"id":"anthropic/claude-sonnet-4","provider":null}]`, nil},
		{`{"models":[{"id":"job-42"}]}`, nil},
		// Duplicate keys.
		{`[{"id":"job-42","provider":null,"provider":"openai"}]`, nil},
		{`{"models":[{"id":"job-42","provider":null,"provider":"openai"}]}`, nil},
		// Scalars and numeric fragments.
		{`"provider/model-1"`, nil},
		{"1e999", nil},
		{"1e+", nil},
		{"123-456", nil},
	}
	for _, test := range tests {
		report := probeListing(t, stdout("cli 1.0.0"), stdout(test.output), []string{"models"})
		source := harness.ModelSourceListed
		if test.want == nil {
			source = harness.ModelSourceNotAdvertised
		}
		if got := modelIDs(report.Models); !slices.Equal(got, test.want) || report.ModelSource != source {
			t.Errorf("%q: models = %q (%s), want %q (%s)", test.output, got, report.ModelSource, test.want, source)
		}
	}
}

func TestModelInventoryIsCappedAndNeverPartial(t *testing.T) {
	t.Parallel()
	var many strings.Builder
	for index := range 70 {
		fmt.Fprintf(&many, "vendor/model-%02d\n", index)
	}
	list := []string{"models"}
	listing := "vendor/model-1\n"
	tests := []struct {
		name     string
		models   harness.ProbeOutput
		listArgs []string
		source   string
		count    int
		code     string
	}{
		{"capped at 64", stdout(many.String()), list, harness.ModelSourceListed, 64, ""},
		{"command failed", harness.ProbeOutput{Stdout: []byte(listing), ExitCode: 1}, list, harness.ModelSourceFailed, 0, "model_probe_nonzero_exit"},
		{"output truncated", harness.ProbeOutput{Stdout: []byte(listing), Truncated: true}, list, harness.ModelSourceFailed, 0, "probe_output_truncated"},
		{"no list command", stdout(listing), nil, harness.ModelSourceNotAdvertised, 0, ""},
		{"nothing parsed", stdout("no models configured\n"), list, harness.ModelSourceNotAdvertised, 0, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := probeListing(t, stdout("cli 1.0.0"), test.models, test.listArgs)
			if report.ModelSource != test.source || len(report.Models) != test.count {
				t.Fatalf("models = %d (%s), want %d (%s)", len(report.Models), report.ModelSource, test.count, test.source)
			}
			var want []string
			if test.code != "" {
				want = []string{test.code}
			}
			if got := errorCodes(report.ProbeErrors); !slices.Equal(got, want) {
				t.Fatalf("probe errors = %q, want %q", got, want)
			}
		})
	}
}

func errorCodes(probeErrors []harness.ProbeError) []string {
	var codes []string
	for _, probeError := range probeErrors {
		codes = append(codes, probeError.Code)
	}
	return codes
}
