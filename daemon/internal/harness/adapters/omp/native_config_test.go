package omp_test

import (
	"os"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
)

// bind runs through harnesssync, which supplies the @-import detector.
func bind(t *testing.T, artifacts ...harnesssync.Artifact) (harnesssync.LocalRunBinding, error) {
	t.Helper()
	revision := harnesssync.BundleRevision{ID: "rev", Revision: 1, Artifacts: artifacts}
	if err := harnesssync.SealBundle(&revision); err != nil {
		t.Fatal(err)
	}
	return harnesssync.BindInstanceLocalRun(t.TempDir(), []string{"run-env", "run"}, "omp", revision, nil)
}

func artifact(kind harnesssync.ArtifactKind, name, content string) harnesssync.Artifact {
	return harnesssync.Artifact{
		ID: strings.ReplaceAll(name, "/", "-"), Kind: kind, Scope: "team", TargetPath: ".omp/agent/" + name,
		Files: []harnesssync.ArtifactFile{{Path: "SKILL.md", Content: []byte(content)}},
	}
}

func rule(name, content string) harnesssync.Artifact {
	return artifact(harnesssync.ArtifactRule, name, content)
}

// flagValues returns the values of every occurrence of flag.
func flagValues(args []string, flag string) []string {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			values = append(values, args[i+1])
		}
	}
	return values
}

func appended(t *testing.T, binding harnesssync.LocalRunBinding) (path, content string) {
	t.Helper()
	paths := flagValues(binding.ExtraArgs, "--append-system-prompt")
	if len(paths) != 1 {
		t.Fatalf("--append-system-prompt values = %q", paths)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	return paths[0], string(raw)
}

func TestSingleRuleBindsInPlaceWithConfigAndSkills(t *testing.T) {
	t.Parallel()
	const content = "Read @./notes.md first.\n"
	binding, err := bind(t,
		artifact(harnesssync.ArtifactProfile, "config.yml", "model: team\n"),
		artifact(harnesssync.ArtifactSkill, "skills/a", "skill"),
		rule("style.md", content),
	)
	if err != nil {
		t.Fatal(err)
	}
	// Its own path keeps relative imports resolvable.
	path, got := appended(t, binding)
	if !strings.HasSuffix(path, "style.md") || got != content {
		t.Errorf("rule bound at %q with %q", path, got)
	}
	if config := flagValues(binding.ExtraArgs, "--config"); len(config) != 1 || !strings.HasSuffix(config[0], "config.yml") {
		t.Errorf("--config = %q", config)
	}
	if skills := flagValues(binding.ExtraArgs, "--skill"); len(skills) != 1 {
		t.Errorf("--skill = %q", skills)
	}
}

func TestPlainRulesConcatenateLosslessly(t *testing.T) {
	t.Parallel()
	binding, err := bind(t, rule("b.md", "second\n"), rule("a.md", "first\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, got := appended(t, binding); got != "first\n\n\n---\n\nsecond\n" {
		t.Fatalf("combined rules = %q", got)
	}
}

func TestRulesExposingAnImportAreNotConcatenated(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"a rule imports":                     {"plain", "see @./x.md"},
		"an unclosed fence unmasks the next": {"```\nopen", "```\n@./x.md\n```"},
		"a BOM stops opening a fence":        {"plain", "\ufeff```\n@./x.md\n```"},
	}
	for name, contents := range cases {
		rules := []harnesssync.Artifact{rule("a.md", contents[0]), rule("b.md", contents[1])}
		binding, err := bind(t, rules...)
		if err == nil || !strings.Contains(err.Error(), "@-import") {
			t.Errorf("%s: binding %q, error %v", name, binding.ExtraArgs, err)
		}
	}
}
