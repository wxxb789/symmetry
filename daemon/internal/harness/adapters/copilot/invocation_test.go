package copilot_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
)

func seeded(mode string, args ...string) harness.InvocationRequest {
	return harness.InvocationRequest{AccessMode: mode, ExecDir: "/exec", SeedFile: "/seed.json", Seed: []byte(`{}`), Args: args}
}

func TestInvocation(t *testing.T) {
	t.Parallel()
	prompt := harness.SeedPrompt(seeded("writer"))
	cases := []struct {
		name    string
		request harness.InvocationRequest
		want    []string
	}{
		{"writer", seeded("writer", "--model", "m"),
			[]string{"--model", "m", "--output-format", "json", "--no-auto-update", "-p", prompt}},
		{"writer with the flags already set", seeded("writer", "--output-format=json", "--no-auto-update"),
			[]string{"--output-format=json", "--no-auto-update", "-p", prompt}},
		{"read-only drops caller permissions", seeded("readonly", "--allow-all-tools", "--allow-tool", "write", "--model", "m"),
			[]string{"--no-auto-update", "--output-format", "json", "--allow-tool", "read",
				"--deny-tool", "write", "--deny-tool", "shell", "--deny-tool", "url", "--deny-tool", "memory",
				"--model", "m", "-p", prompt}},
	}
	for _, c := range cases {
		got, err := copilot.New().Invocation(c.request)
		if err != nil || !slices.Equal(got.Args, c.want) || !got.SeedBound || got.SteerMode != harness.SteerUnsupported {
			t.Errorf("%s: %+v, %v; want args %q", c.name, got, err, c.want)
		}
	}
	for _, args := range []string{
		"-p x", "--prompt x", "-i x", "--interactive", "-s", "--silent",
		"--output-format text", "--output-format=text", "--output-format",
	} {
		if _, err := copilot.New().Invocation(seeded("writer", strings.Fields(args)...)); err == nil {
			t.Errorf("caller argv %q accepted", args)
		}
	}
}

func TestReadOnlyArgvAllowlist(t *testing.T) {
	t.Parallel()
	allowed := []string{
		"--model gpt-x --output-format json --no-color --no-auto-update --log-level error --stream on",
		"--model=gpt-x --output-format=json --log-level=debug --stream=off",
	}
	refused := []string{
		"--allow-all", "--yolo", "--allow-tool read", "-p hi", "do-something", "--resume", "--session-id x", "--add-dir /tmp",
		"--model", "--model -x", "--model=", "--output-format text", "--output-format=text",
		"--log-level loud", "--log-level=loud", "--stream maybe", "--stream=maybe",
	}
	for _, args := range allowed {
		if err := copilot.New().ValidateReadOnly(append([]string{"copilot"}, strings.Fields(args)...)); err != nil {
			t.Errorf("%q refused: %v", args, err)
		}
	}
	for _, args := range refused {
		if err := copilot.New().ValidateReadOnly(append([]string{"copilot"}, strings.Fields(args)...)); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	if err := copilot.New().ValidateReadOnly(nil); err == nil {
		t.Error("empty argv accepted")
	}
}
