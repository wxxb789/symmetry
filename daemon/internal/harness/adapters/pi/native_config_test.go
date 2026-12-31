package pi_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/pi"
)

func bind(files ...harness.NativeConfigFile) (harness.NativeConfigBinding, error) {
	for i := range files {
		files[i].EnvKey = "PI_CODING_AGENT_DIR"
	}
	return pi.New().BindNativeConfig(harness.NativeConfigRequest{
		ProjectedDirs: map[string]string{"PI_CODING_AGENT_DIR": "projected"},
		Files:         files,
	})
}

func TestSettingsAndSkillsBindAsFlags(t *testing.T) {
	t.Parallel()
	binding, err := bind(
		harness.NativeConfigFile{DestRel: "settings.json", Content: []byte(`{"model":"team/model","thinking":"high","theme":"dark"}`)},
		// A skill asset may be called mcp.json.
		harness.NativeConfigFile{DestRel: "skills/a/mcp.json", Skill: true},
	)
	want := []string{"--model", "team/model", "--thinking", "high", "--use-theme", "dark", "--skill", filepath.Join("projected", "skills", "a")}
	if err != nil || !slices.Equal(binding.ExtraArgs, want) || len(binding.ExtraEnv) != 0 {
		t.Fatalf("binding = %+v, %v; want args %q", binding, err, want)
	}
}

func TestFrozenMCPConfigIsRefused(t *testing.T) {
	t.Parallel()
	if binding, err := bind(harness.NativeConfigFile{DestRel: "mcp.json", Content: []byte(`{}`)}); err == nil {
		t.Fatalf("mcp.json bound or dropped silently: %+v", binding)
	}
}
