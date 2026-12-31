package codex_test

import (
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
)

func bind(config string) (harness.NativeConfigBinding, error) {
	return codex.New().BindNativeConfig(harness.NativeConfigRequest{Files: []harness.NativeConfigFile{
		{EnvKey: "CODEX_HOME", DestRel: "config.toml", Content: []byte(config)},
	}})
}

func TestConfigTOMLBindsAsSortedOverrides(t *testing.T) {
	t.Parallel()
	binding, err := bind(`
[model]
name = "gpt-5"
"weird.key" = true

[features]
"x y" = 1
big = 9007199254740993

[profiles."team.alpha"]
effort = "high"
`)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, override := range []string{
		"features.big=9007199254740993",
		`features."x y"=1`,
		`model.name="gpt-5"`,
		`model."weird.key"=true`,
		`profiles."team.alpha".effort="high"`,
	} {
		want = append(want, "-c", override)
	}
	if !slices.Equal(binding.ExtraArgs, want) || len(binding.ExtraEnv) != 0 {
		t.Fatalf("binding = %q, want %q", binding.ExtraArgs, want)
	}
}

func TestConfigTOMLOutsideTheSubsetIsRefused(t *testing.T) {
	t.Parallel()
	for _, config := range []string{"[[server]]", `a = """x"""`, "a = 1\na = 2"} {
		if _, err := bind(config); err == nil {
			t.Errorf("%q bound", config)
		}
	}
}
