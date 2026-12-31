package harness_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
)

// installCLIs makes every registered adapter binary the only content of PATH and
// returns its path by name, so no refusal is caused by a missing binary.
func installCLIs(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	installed := map[string]string{}
	for _, name := range []string{"claude", "codex", "omp", "pi", "omo", "opencode", "dsh", "agy", "copilot"} {
		installed[name] = installEmpty(t, dir, name)
	}
	t.Setenv("PATH", dir)
	return installed
}

const seedFile = "/run/seed.json"

var seed = []byte(`{"seed":"canary"}`)

func plan(t *testing.T, access string, argv ...string) *harness.Launch {
	t.Helper()
	launch, err := registry.Default().Plan(harness.LaunchRequest{Argv: argv, AccessMode: access})
	if err != nil {
		t.Fatal(err)
	}
	return launch
}

func childArgs(t *testing.T, launch *harness.Launch, execDir, file string, content []byte) []string {
	t.Helper()
	args, err := launch.ChildArgs(execDir, file, content)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func TestOnlyCLIsWithASeedContractCanBePlanned(t *testing.T) {
	installCLIs(t)
	for _, name := range []string{"claude", "codex", "copilot"} {
		launch := plan(t, "writer", name)
		// One-shot prompt delivery: the seed is in argv and cannot be steered.
		if !launch.SeedBound || launch.SteerMode != harness.SteerUnsupported {
			t.Errorf("%s: seed bound = %t, steer = %s", name, launch.SeedBound, launch.SteerMode)
		}
		args := childArgs(t, launch, "/work", seedFile, seed)
		if prompt := args[len(args)-1]; !strings.Contains(prompt, seedFile) || !strings.Contains(prompt, string(seed)) {
			t.Errorf("%s: args %q do not carry the seed", name, args)
		}
	}
	for _, name := range []string{"omp", "pi", "omo", "opencode", "dsh", "agy"} {
		_, err := registry.Default().Plan(harness.LaunchRequest{Argv: []string{name}, AccessMode: "writer"})
		if !errors.Is(err, harness.ErrSeedUnverified) {
			t.Errorf("%s: err = %v, want ErrSeedUnverified", name, err)
		}
	}
}

func TestOnlyThePATHBinaryIsTrusted(t *testing.T) {
	installed := installCLIs(t)
	codex := installed["codex"]
	other := installEmpty(t, t.TempDir(), "codex")
	frame := map[string]any{"type": "thread.started", "thread_id": "thread-1"}
	tests := []struct {
		name, command string
		trusted       bool
	}{
		{"bare name", "codex", true},
		{"PATH binary by path", codex, true},
		{"PATH binary in another case", strings.ToUpper(codex), true},
		{"same basename elsewhere", other, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			launch := plan(t, "writer", test.command)
			executable := test.command
			if test.trusted {
				executable = codex
			}
			if launch.Trusted != test.trusted || launch.SeedBound != test.trusted || !strings.EqualFold(launch.Executable, executable) {
				t.Fatalf("trusted = %t, seed bound = %t, executable = %q", launch.Trusted, launch.SeedBound, launch.Executable)
			}
			if _, decoded := launch.Decode(frame); decoded != test.trusted {
				t.Fatalf("native frame decoded = %t", decoded)
			}
		})
	}
	t.Run("bare name missing from PATH", func(t *testing.T) {
		if err := os.Remove(codex); err != nil {
			t.Fatal(err)
		}
		if launch, err := registry.Default().Plan(harness.LaunchRequest{Argv: []string{"codex"}}); err == nil {
			t.Fatalf("planned %+v", launch)
		}
	})
}

func TestACommandNoAdapterOwnsPassesThroughUnverified(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"my-agent", "claude-code", "claude_code"} {
		caller := []string{"--flag", "value"}
		launch := plan(t, "writer", append([]string{command}, caller...)...)
		if launch.Trusted || launch.SeedBound || launch.SteerMode != harness.SteerUnsupported || launch.Executable != command {
			t.Errorf("%s: launch = %+v", command, launch)
		}
		if args := childArgs(t, launch, "/work", seedFile, seed); !slices.Equal(args, caller) {
			t.Errorf("%s: args = %q, want %q", command, args, caller)
		}
		if _, decoded := launch.Decode(map[string]any{"type": "thread.started"}); decoded {
			t.Errorf("%s: decoded a frame", command)
		}
	}
}

func TestChildArgsAreIndependentOfTheCallerAndEarlierCalls(t *testing.T) {
	installCLIs(t)
	argv := make([]string, 0, 8)
	argv = append(argv, "codex", "exec")
	launch := plan(t, "writer", argv...)
	argv[1] = "mutated"

	first := childArgs(t, launch, "/work", "/run/first.json", []byte("first"))
	kept := slices.Clone(first)
	second := childArgs(t, launch, "/work", "/run/second.json", []byte("second"))

	if !slices.Equal(argv, []string{"codex", "mutated"}) {
		t.Fatalf("caller argv = %q", argv)
	}
	if !slices.Equal(first, kept) || first[0] != "exec" || second[0] != "exec" {
		t.Fatalf("first = %q (was %q), second = %q", first, kept, second)
	}
	if prompt := second[len(second)-1]; !strings.Contains(prompt, "/run/second.json") || !strings.HasSuffix(prompt, "second") {
		t.Fatalf("second prompt = %q", prompt)
	}
}

func TestReadOnlyTurnsRunCodexWithAFixedSandboxedArgv(t *testing.T) {
	installCLIs(t)
	fixed := []string{"exec", "--sandbox", "read-only", "--json", "--cd", "/snapshot"}
	prompt := harness.SeedPrompt(harness.InvocationRequest{SeedFile: seedFile, Seed: seed})
	for _, test := range []struct{ argv, extra []string }{
		{argv: []string{"codex"}},
		{argv: []string{"codex", "exec", "--sandbox=read-only", "--json"}},
		{argv: []string{"codex", "exec", "--sandbox", "read-only", "--model", "m-1"}, extra: []string{"--model", "m-1"}},
	} {
		launch := plan(t, "readonly", test.argv...)
		want := slices.Concat(fixed, test.extra, []string{prompt})
		if got := childArgs(t, launch, "/snapshot", seedFile, seed); !launch.SeedBound || !slices.Equal(got, want) {
			t.Errorf("%q: args = %q, want %q", test.argv, got, want)
		}
	}
}

func TestReadOnlyTurnsRefuseAnythingThatCouldWrite(t *testing.T) {
	installed := installCLIs(t)
	live := filepath.Join(t.TempDir(), "checkout")
	const unsupported = "does not provide a documented OS-enforced read-only sandbox"
	type refusal struct {
		name   string
		argv   []string
		reason string
	}
	tests := []refusal{
		{"empty argv", nil, "non-empty command"},
		{"unknown binary", []string{"my-agent"}, "arbitrary unrestricted binary"},
		{"untrusted path", []string{installEmpty(t, t.TempDir(), "codex")}, "untrusted/unresolved path"},
		{"live checkout", []string{"codex", "exec", "--model", filepath.Join(live, "f")}, "live checkout"},
		{"live checkout with slashes", []string{"codex", "exec", "--model=" + filepath.ToSlash(live)}, "live checkout"},
		{"write sandbox", []string{"codex", "exec", "--sandbox", "workspace-write"}, "--sandbox must be read-only"},
		{"joined write sandbox", []string{"codex", "exec", "--sandbox=danger-full-access"}, "non-allowlisted"},
		{"codex bypass flag", []string{"codex", "exec", "--dangerously-bypass-approvals-and-sandbox"}, "non-allowlisted"},
		{"codex subcommand", []string{"codex", "apply"}, "non-allowlisted"},
		{"copilot bypass flag", []string{"copilot", "--allow-all-tools"}, "non-allowlisted"},
		{"copilot extra tool", []string{"copilot", "--allow-tool", "write"}, "non-allowlisted"},
	}
	for _, name := range []string{"claude", "pi", "omp", "omo", "opencode", "dsh", "agy"} {
		tests = append(tests, refusal{name + " has no sandbox", []string{name}, unsupported})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			launch, err := registry.Default().Plan(harness.LaunchRequest{Argv: test.argv, AccessMode: "readonly", LiveWorktreeDir: live})
			if err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("launch = %+v, err = %v, want %q", launch, err, test.reason)
			}
		})
	}
	t.Run("trusted copilot by path is allowed", func(t *testing.T) {
		if launch := plan(t, "readonly", installed["copilot"]); !launch.Trusted || !launch.SeedBound {
			t.Fatalf("launch = %+v", launch)
		}
	})
}
