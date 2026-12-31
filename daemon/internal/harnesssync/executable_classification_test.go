package harnesssync

import (
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// The corpus is shared with control/test/harness_artifacts_test.exs: Control's
// publisher gate and this engine must agree on every case.
func TestExecutableMatchesSharedCorpus(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "fixtures", "executable", "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Cases []struct {
			Name     string `json:"name"`
			Expected bool   `json:"expected_executable"`
			Artifact struct {
				ID          string       `json:"id"`
				Kind        ArtifactKind `json:"kind"`
				TargetPath  string       `json:"target_path"`
				Transport   string       `json:"transport"`
				MixedConfig bool         `json:"mixed_config"`
				Files       []struct {
					Path    string      `json:"path"`
					Mode    fs.FileMode `json:"mode"`
					Content string      `json:"content_base64"`
				} `json:"files"`
			} `json:"artifact"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	if len(corpus.Cases) < 34 {
		t.Fatalf("shared corpus shrank to %d cases", len(corpus.Cases))
	}
	for _, test := range corpus.Cases {
		t.Run(test.Name, func(t *testing.T) {
			t.Parallel()
			in := test.Artifact
			artifact := Artifact{ID: in.ID, Kind: in.Kind, TargetPath: in.TargetPath, Transport: in.Transport, MixedConfig: in.MixedConfig}
			for _, file := range in.Files {
				content, err := base64.StdEncoding.DecodeString(file.Content)
				if err != nil {
					t.Fatal(err)
				}
				artifact.Files = append(artifact.Files, ArtifactFile{Path: file.Path, Mode: file.Mode, Content: content})
			}
			if got := artifact.Executable(); got != test.Expected {
				t.Fatalf("Executable() = %t, want %t", got, test.Expected)
			}
		})
	}
}

// Rules that the shared corpus does not exercise.
func TestExecutableBeyondSharedCorpus(t *testing.T) {
	t.Parallel()
	artifact := func(kind ArtifactKind, target, content string) Artifact {
		return textArtifact("a", kind, target, content)
	}
	execBit := artifact(ArtifactRule, "notes.md", "plain")
	execBit.Files[0].Mode = 0o700
	sse := artifact(ArtifactMCPServer, "mcp.json", `{"url":"https://mcp.example.com"}`)
	sse.Transport = "sse"
	nestedOverlay := Artifact{ID: "a", Kind: ArtifactSkill, TargetPath: ".omp/agent/skills", Files: []ArtifactFile{
		{Path: "settings.json", Content: []byte("extensions: []\n")},
	}}
	for name, test := range map[string]struct {
		artifact Artifact
		want     bool
	}{
		"exec bit alone":               {execBit, true},
		"script-named target":          {artifact(ArtifactRule, "hooks/pre-commit.sh", "plain"), true},
		"rule JSON with local server":  {artifact(ArtifactRule, "x.json", `{"mcpServers":{"a":{"command":"srv"}}}`), true},
		"TOML servers without suffix":  {artifact(ArtifactRule, "conf", "[mcp_servers.a]\ncommand = \"x\"\n"), true},
		"duplicate key in any kind":    {artifact(ArtifactRule, "x.json", `{"a":1,"a":2}`), true},
		"malformed profile JSON":       {artifact(ArtifactProfile, "x.json", `{oops`), true},
		"brace-leading rule text":      {artifact(ArtifactRule, "x.md", `{oops`), false},
		"remote sse server":            {sse, false},
		"overlay under .agents":        {artifact(ArtifactRule, ".agents/settings.json", "extensions: []\n"), true},
		"settings.json below a subdir": {nestedOverlay, false},
	} {
		if got := test.artifact.Executable(); got != test.want {
			t.Errorf("%s: Executable() = %t, want %t", name, got, test.want)
		}
	}
}

// An OMP overlay is parsed as YAML whatever its extension, so it is inert only
// inside a deliberately narrow subset.
func TestOMPOverlayIsInertOnlyAsFlatAllowlistedScalars(t *testing.T) {
	t.Parallel()
	inert := map[string]string{
		"empty":                        "",
		"comment only":                 "# team config\n# extensions: []\n",
		"every allowlisted key":        "model: a\ndefault_model: b\nprovider: c\nthinking: d\nthinkingLevel: e\ntheme: f\nserviceTier: g\nhideThinking: true\nmaxFps: 60\nmotion: h\nprepaint: i\nnoTitle: false\nspinnerInterval: 1.5\n",
		"CRLF and blank lines":         "model: a\r\n\r\nprovider: b\r\n",
		"inline comment":               "model: dark # comment\n",
		"indented comment":             "model: don't\n  # explanation\n",
		"double quoted colon and hash": "theme: \"a: b # c\"\n",
		"escaped quote":                "model: \"a\\\"b\"\n",
		"doubled single quote":         "model: 'it''s'\n",
		"quoted then comment":          "model: \"a\" # comment\n",
		"empty quoted":                 "provider: \"\"\n",
		"plain brackets":               "model: a[b]\n",
		"flat JSON":                    "{\n  \"model\": \"a\",\n  \"hideThinking\": true,\n  \"maxFps\": 60\n}",
	}
	executable := map[string]string{
		"unknown key":                    "extensions: none\n",
		"unknown second key":             "model: a\nhooks: none\n",
		"duplicate key":                  "model: a\nmodel: b\n",
		"duplicate normalised key":       "default_model: a\ndefault-model: b\n",
		"nested mapping":                 "model:\n  theme: dark\n",
		"block sequence":                 "model:\n  - a\n",
		"flow sequence":                  "model: [a]\n",
		"flow mapping value":             "model: {theme: dark}\n",
		"flow root":                      "{model: dark}\n",
		"root sequence":                  "- model\n",
		"root scalar":                    "model\n",
		"malformed":                      "model: [unclosed\n",
		"anchor":                         "model: &a dark\n",
		"alias":                          "model: &a dark\ntheme: *a\n",
		"merge key":                      "model: &a dark\n<<: *a\n",
		"custom tag":                     "model: !custom dark\n",
		"explicit standard tag":          "model: !!str dark\n",
		"literal block":                  "model: |\n  dark\n",
		"folded block":                   "model: >\n  dark\n",
		"value on next line":             "model:\n  dark\n",
		"multiline plain":                "model: foo\n  bar\n",
		"multiline double quoted":        "model: \"foo\n  bar\"\n",
		"multiline quoted pseudo-note":   "model: 'foo\n  # bar'\n",
		"tab continuation":               "model: foo\n\tbar\n",
		"missing value":                  "model:\n",
		"null":                           "model: null\n",
		"tilde":                          "model: ~\n",
		"null tag":                       "model: !!null\n",
		"timestamp":                      "model: 2024-01-01\n",
		"document start":                 "---\nmodel: a\n",
		"document end":                   "model: a\n...\n",
		"multiple documents":             "model: a\n---\nmodel: b\n",
		"directive":                      "%YAML 1.1\n---\nmodel: a\n",
		"UTF-8 BOM":                      "\xef\xbb\xbfmodel: a\n",
		"UTF-16 BOM":                     "\xff\xfemodel: a\n",
		"invalid UTF-8":                  "model: \xc3\x28\n",
		"NUL byte":                       "model: a\x00\n",
		"lone CR hides a key":            "# comment\rextensions: []\n",
		"NEL hides a key":                "# comment\u0085extensions: []\n",
		"line separator":                 "# comment\u2028extensions: []\n",
		"paragraph separator":            "# comment\u2029extensions: []\n",
		"JSON unknown key":               `{"model":"a","customHook":"run"}`,
		"JSON null":                      `{"model":null}`,
		"JSON nested":                    `{"model":{"theme":"a"}}`,
		"JSON duplicate key":             `{"model":"a","model":"b"}`,
		"JSON escaped duplicate key":     `{"model":"a","m\u006fdel":"b"}`,
		"JSON duplicate after normalise": `{"default_model":"a","defaultModel":"b"}`,
	}
	for want, cases := range map[bool]map[string]string{false: inert, true: executable} {
		for name, content := range cases {
			if got := ompOverlayCanExecute([]byte(content)); got != want {
				t.Errorf("%s: ompOverlayCanExecute(%q) = %t, want %t", name, content, got, want)
			}
		}
	}
}
