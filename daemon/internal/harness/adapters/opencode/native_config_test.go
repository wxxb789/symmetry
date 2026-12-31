package opencode_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/opencode"
)

func TestConfigBindsThroughEnvironment(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		file string
		want []string
	}{
		{"config file", "opencode.json", []string{"OPENCODE_CONFIG=" + filepath.Join("projected", "opencode.json"), "OPENCODE_CONFIG_DIR=projected"}},
		{"skills only", "skills/a/SKILL.md", []string{"OPENCODE_CONFIG_DIR=projected"}},
	}
	for _, c := range cases {
		binding, err := opencode.New().BindNativeConfig(harness.NativeConfigRequest{
			ProjectedDirs: map[string]string{"OPENCODE_CONFIG_DIR": "projected"},
			Files:         []harness.NativeConfigFile{{EnvKey: "OPENCODE_CONFIG_DIR", DestRel: c.file}},
		})
		if err != nil || !slices.Equal(binding.ExtraEnv, c.want) || len(binding.ExtraArgs) != 0 {
			t.Errorf("%s: %+v, %v; want env %q", c.name, binding, err, c.want)
		}
	}
}
