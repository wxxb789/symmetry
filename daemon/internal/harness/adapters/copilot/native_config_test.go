package copilot_test

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
)

// bind returns the binding and the files written into the run root.
func bind(files ...harness.NativeConfigFile) (harness.NativeConfigBinding, map[string]string, error) {
	for i := range files {
		files[i].EnvKey = "COPILOT_HOME"
	}
	written := map[string]string{}
	binding, err := copilot.New().BindNativeConfig(harness.NativeConfigRequest{
		RunRoot:       "run",
		ProjectedDirs: map[string]string{"COPILOT_HOME": "projected"},
		Files:         files,
		WriteFile: func(rel string, content []byte) error {
			written[rel] = string(content)
			return nil
		},
	})
	return binding, written, err
}

func file(path, content string) harness.NativeConfigFile {
	return harness.NativeConfigFile{DestRel: path, Content: []byte(content)}
}

func TestBindNativeConfigStaysRunScoped(t *testing.T) {
	t.Parallel()
	binding, written, err := bind(
		file("mcp-config.json", "{\n  \"mcpServers\": {\"local\": {\"command\": \"node\"}}\n}\n"),
		file("skills/team/SKILL.md", "# skill"),
		file("skills/team/helper.txt", "helper"),
	)
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{
		"--additional-mcp-config", "@" + filepath.Join("projected", "mcp-config.json"),
		"--add-dir", filepath.Join("run", "copilot-skills"),
	}
	// COPILOT_HOME holds personal authentication and is never exported.
	if !slices.Equal(binding.ExtraArgs, wantArgs) || !slices.Equal(binding.ExtraEnv, []string{"COPILOT_AUTO_UPDATE=false"}) {
		t.Fatalf("binding = %+v", binding)
	}
	// Only skills are copied: the MCP file is passed through unmodified.
	want := map[string]string{
		"copilot-skills/.github/skills/team/SKILL.md":   "# skill",
		"copilot-skills/.github/skills/team/helper.txt": "helper",
	}
	if !maps.Equal(written, want) {
		t.Fatalf("written = %v", written)
	}

	empty, _, err := bind()
	if err != nil || len(empty.ExtraArgs)+len(empty.ExtraEnv) != 0 {
		t.Fatalf("empty binding = %+v, %v", empty, err)
	}
}

func TestBindNativeConfigFailsClosed(t *testing.T) {
	t.Parallel()
	for _, bad := range []harness.NativeConfigFile{
		file("mcp-config.json", `{"mcpServers":[]}`),
		file("copilot-instructions.md", "rules"),
		file("instructions/team.md", "rules"),
		file("config.json", `{}`),
		file("skills/../../escape/SKILL.md", "x"),
		file(`skills\..\..\escape\SKILL.md`, "x"),
	} {
		if binding, written, err := bind(bad); err == nil || len(written) != 0 {
			t.Errorf("%s: bound %+v, wrote %v, error %v", bad.DestRel, binding, written, err)
		}
	}
}
