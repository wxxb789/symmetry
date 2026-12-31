package codex_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
)

func seeded(mode string, args ...string) harness.InvocationRequest {
	return harness.InvocationRequest{AccessMode: mode, ExecDir: "/exec", SeedFile: "/seed.json", Seed: []byte(`{"turn":1}`), Args: args}
}

func TestInvocation(t *testing.T) {
	t.Parallel()
	prompt := harness.SeedPrompt(seeded("writer"))
	cases := []struct {
		name    string
		request harness.InvocationRequest
		want    []string
	}{
		{"writer default", seeded("writer"), []string{"exec", "--json", prompt}},
		{"writer keeps caller argv", seeded("writer", "exec", "--model", "m"), []string{"exec", "--model", "m", "--json", prompt}},
		{"read-only is fixed", seeded("readonly", "exec", "--model", "m", "--full-auto"), []string{"exec", "--sandbox", "read-only", "--json", "--cd", "/exec", "--model", "m", prompt}},
	}
	for _, c := range cases {
		got, err := codex.New().Invocation(c.request)
		if err != nil || !slices.Equal(got.Args, c.want) || !got.SeedBound || got.SteerMode != harness.SteerUnsupported {
			t.Errorf("%s: %+v, %v; want args %q", c.name, got, err, c.want)
		}
	}
	for _, flag := range []string{"-f", "--file", "--prompt-file", "-p", "--print", "--prompt=x"} {
		if _, err := codex.New().Invocation(seeded("writer", "exec", flag)); err == nil {
			t.Errorf("caller prompt flag %s accepted", flag)
		}
	}
}

func TestReadOnlyArgvAllowlist(t *testing.T) {
	t.Parallel()
	for argv, allowed := range map[string]bool{
		"codex exec --json --sandbox read-only --model m": true,
		"codex exec --sandbox=read-only --model=m":        true,
		"":                                     false,
		"codex resume":                         false,
		"codex --json exec":                    false,
		"codex exec --sandbox":                 false,
		"codex exec --sandbox danger-full":     false,
		"codex exec --sandbox=workspace-write": false,
		"codex exec --model":                   false,
		"codex exec --model --json":            false,
		"codex exec --model=-x":                false,
		"codex exec --full-auto":               false,
		"codex exec do-something":              false,
	} {
		err := codex.New().ValidateReadOnly(strings.Fields(argv))
		if (err == nil) != allowed {
			t.Errorf("ValidateReadOnly(%q) = %v, want allowed %v", argv, err, allowed)
		}
	}
}
