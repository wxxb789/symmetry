package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNativeProjectionCollisionsAreRejectedBeforeWriting(t *testing.T) {
	t.Parallel()
	for name, targets := range map[string][2]string{
		"two prefixes, one file":   {".pi/agent/settings.json", ".pi/settings.json"},
		"case alias":               {".omp/agent/Rules.md", ".omp/rules.md"},
		"file used as parent":      {".opencode/agents", ".config/opencode/agents/a.md"},
		"directory spelling":       {".pi/agent/Sub/a.md", ".pi/sub/b.md"},
		"shared and harness files": {".agents/settings.json", ".copilot/settings.json"},
	} {
		revision := sealed(t, "rev-1", 1,
			textArtifact("first", ArtifactProfile, targets[0], "a"),
			textArtifact("second", ArtifactProfile, targets[1], "b"))
		if _, err := planNativeConfigFiles(revision); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("%s: error = %v, want ErrUnsafePath", name, err)
		}
		dataRoot := t.TempDir()
		if _, err := BindInstanceLocalRun(dataRoot, []string{"run"}, "pi", revision, nil); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("%s: bind error = %v, want ErrUnsafePath", name, err)
		}
		if written := tree(t, filepath.Join(dataRoot, "run")); len(written) != 1 {
			t.Errorf("%s: wrote before rejecting: %v", name, written)
		}
	}
}

func TestNativeTargetMapping(t *testing.T) {
	t.Parallel()
	var artifacts []Artifact
	for index, target := range []string{
		".claude/c", ".codex/x", ".config/opencode/o1", ".opencode/o2", ".pi/agent/p1", ".pi/p2",
		".omp/agent/m1", ".omp/m2", ".copilot/g", ".agents/shared", "unrelated/file",
	} {
		artifacts = append(artifacts, textArtifact(string(rune('a'+index)), ArtifactProfile, target, "x"))
	}
	planned, err := planNativeConfigFiles(sealed(t, "rev-1", 1, artifacts...))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, file := range planned {
		got = append(got, file.envKey+":"+file.destRel)
	}
	want := []string{
		"CLAUDE_CONFIG_DIR:c", "CODEX_HOME:x", "OPENCODE_CONFIG_DIR:o1", "OPENCODE_CONFIG_DIR:o2",
		"PI_CODING_AGENT_DIR:p1", "PI_CODING_AGENT_DIR:p2", "PI_CONFIG_DIR:m1", "PI_CONFIG_DIR:m2", "COPILOT_HOME:g",
	}
	for _, spec := range nativeTargetSpecs {
		want = append(want, spec.envKey+":shared")
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("planned = %v\nwant %v", got, want)
	}
}

func teamRevision(t *testing.T) BundleRevision {
	t.Helper()
	return sealed(t, "rev-local", 1,
		textArtifact("codex", ArtifactProfile, ".codex/config.toml", "model = \"gpt-5\"\n"),
		textArtifact("claude", ArtifactProfile, ".claude/settings.json", `{"model":"claude-sonnet-4"}`),
		textArtifact("opencode", ArtifactProfile, ".config/opencode/opencode.json", `{"model":"anthropic/claude-sonnet-4"}`),
		textArtifact("pi", ArtifactProfile, ".pi/agent/settings.json", `{"defaultModel":"openai/gpt-5.2"}`),
		textArtifact("omp", ArtifactProfile, ".omp/agent/config.yml", "model: team\n"),
		textArtifact("omp-rule", ArtifactRule, ".omp/agent/TEAM_RULES.md", "# Rules\n"),
	)
}

func TestInstanceLocalBindingPreservesPersonalLogin(t *testing.T) {
	t.Parallel()
	revision := teamRevision(t)
	for name, test := range map[string]struct {
		command string
		env     []string
		args    []string // flags the adapter binds, in order
		envKeys []string // non-auth variables it may set
	}{
		"codex":             {command: "codex", args: []string{"-c", `model="gpt-5"`}},
		"claude by path":    {command: "/opt/bin/claude.exe", args: []string{"--settings", "claude/settings.json"}},
		"opencode":          {command: "opencode", envKeys: []string{"OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR"}},
		"pi":                {command: "pi", args: []string{"--model", "openai/gpt-5.2"}},
		"omp":               {command: "omp", args: []string{"--config", "omp/config.yml", "--append-system-prompt", "omp/TEAM_RULES.md"}},
		"omp named profile": {command: "omp", env: []string{"OMP_PROFILE=work", "PI_CONFIG_DIR=.omp"}, args: []string{"--config", "omp/config.yml", "--append-system-prompt", "omp/TEAM_RULES.md"}},
		"unknown wrapper":   {command: "team-wrapper", envKeys: []string{"OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dataRoot, home := t.TempDir(), t.TempDir()
			for _, auth := range []string{".codex/auth.json", ".claude/.credentials.json", ".pi/agent/auth.json", ".omp/agent/agent.db", ".omp/profiles/work/agent/agent.db"} {
				write(t, filepath.Join(home, auth), "rotated-token")
			}
			personal := tree(t, home)
			env := append([]string{"HOME=" + home, "USERPROFILE=" + home, "PI_CODING_AGENT_DIR=" + filepath.Join(home, ".pi", "agent")}, test.env...)

			binding, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope", "run"}, test.command, revision, env)
			if err != nil {
				t.Fatal(err)
			}
			runRoot := filepath.ToSlash(filepath.Join(dataRoot, "run-env", "scope", "run")) + "/"
			var args []string
			for _, arg := range binding.ExtraArgs {
				args = append(args, strings.TrimPrefix(filepath.ToSlash(arg), runRoot))
			}
			if !slices.Equal(args, test.args) {
				t.Errorf("args = %q, want %q", args, test.args)
			}
			var keys []string
			for _, pair := range binding.ExtraEnv {
				key, value, _ := strings.Cut(pair, "=")
				keys = append(keys, key)
				if !strings.HasPrefix(filepath.ToSlash(value)+"/", runRoot) {
					t.Errorf("%s points outside the run-env: %s", key, value)
				}
			}
			slices.Sort(keys)
			if want := append(slices.Clone(test.envKeys), "SYMMETRY_HARNESS_RUN_ENV"); !slices.Equal(keys, want) {
				t.Errorf("env keys = %v, want %v", keys, want)
			}
			assertSameTree(t, personal, tree(t, home))
			for path := range tree(t, dataRoot) {
				if path != "." && !strings.HasPrefix("run-env/scope/run", path) && !strings.HasPrefix(path, "run-env/scope/run/") {
					t.Errorf("wrote outside the run-env: %s", path)
				}
				if base := filepath.Base(path); base == "auth.json" || base == "agent.db" || base == ".credentials.json" {
					t.Errorf("auth store copied into the run-env: %s", path)
				}
			}
		})
	}
}

func TestBindingLeavesFrozenSnapshotVerifiable(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	revision, snapshots := teamRevision(t), t.TempDir()
	snapshot, err := engine.FreezeForRun(revision, snapshots)
	if err != nil {
		t.Fatal(err)
	}
	dataRoot := t.TempDir()
	if _, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "run"}, "pi", revision, nil); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(dataRoot, "run-env/run/pi/settings.json"), `{"defaultModel":"openai/gpt-5.2"}`)
	assertAbsent(t, filepath.Join(dataRoot, "run-env/run/pi/agent"))
	if again, err := engine.FreezeForRun(revision, snapshots); err != nil || again != snapshot {
		t.Fatalf("snapshot no longer verifies: %s, %v", again, err)
	}
}

func TestBindingPurgesAnExistingRunEnv(t *testing.T) {
	t.Parallel()
	dataRoot := t.TempDir()
	write(t, filepath.Join(dataRoot, "run-env/run/pi/auth.json"), "stale")
	write(t, filepath.Join(dataRoot, "run-env/run/leftover"), "stale")
	if _, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "run"}, "pi", teamRevision(t), nil); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, filepath.Join(dataRoot, "run-env/run/pi/auth.json"))
	assertAbsent(t, filepath.Join(dataRoot, "run-env/run/leftover"))
}

func TestLinkedRunEnvSegmentIsRejected(t *testing.T) {
	t.Parallel()
	segments := []string{"run-env", "scope", "run"}
	for _, kind := range linkKinds {
		for depth := range segments {
			t.Run(kind+"/"+segments[depth], func(t *testing.T) {
				t.Parallel()
				dataRoot, outside := t.TempDir(), t.TempDir()
				write(t, filepath.Join(outside, "keep"), "untouched")
				linked := filepath.Join(dataRoot, filepath.Join(segments[:depth+1]...))
				if err := os.MkdirAll(filepath.Dir(linked), 0o700); err != nil {
					t.Fatal(err)
				}
				link(t, kind, outside, linked)
				before := tree(t, outside)
				_, err := BindInstanceLocalRun(dataRoot, segments, "codex", teamRevision(t), nil)
				if !errors.Is(err, ErrUnsafePath) {
					t.Errorf("error = %v, want ErrUnsafePath", err)
				}
				assertSameTree(t, before, tree(t, outside))
			})
		}
	}
}
