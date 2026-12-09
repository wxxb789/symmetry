package harnesssync

import (
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// conformanceCase is one shared classification fixture. Control's publisher
// gate and this engine must agree on every case, because either side alone
// would let executable content through unacknowledged.
type conformanceCase struct {
	Name               string `json:"name"`
	ExpectedExecutable bool   `json:"expected_executable"`
	Artifact           struct {
		ID          string `json:"id"`
		Kind        string `json:"kind"`
		Scope       string `json:"scope"`
		TargetPath  string `json:"target_path"`
		Transport   string `json:"transport"`
		MixedConfig bool   `json:"mixed_config"`
		Files       []struct {
			Path          string `json:"path"`
			Mode          uint32 `json:"mode"`
			ContentBase64 string `json:"content_base64"`
		} `json:"files"`
	} `json:"artifact"`
}

func TestExecutableClassificationMatchesSharedFixtures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "v2", "fixtures", "executable", "cases.json"))
	if err != nil {
		t.Fatalf("read shared classification fixtures: %v", err)
	}
	var corpus struct {
		Cases []conformanceCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("parse shared classification fixtures: %v", err)
	}
	if len(corpus.Cases) < 8 {
		t.Fatalf("shared classification corpus is too small: %d", len(corpus.Cases))
	}

	for _, testCase := range corpus.Cases {
		artifact := Artifact{
			ID:          testCase.Artifact.ID,
			Kind:        ArtifactKind(testCase.Artifact.Kind),
			Scope:       testCase.Artifact.Scope,
			TargetPath:  testCase.Artifact.TargetPath,
			Transport:   testCase.Artifact.Transport,
			MixedConfig: testCase.Artifact.MixedConfig,
		}
		for _, file := range testCase.Artifact.Files {
			content, decodeErr := base64.StdEncoding.DecodeString(file.ContentBase64)
			if decodeErr != nil {
				t.Fatalf("%s: decode %s: %v", testCase.Name, file.Path, decodeErr)
			}
			artifact.Files = append(artifact.Files, ArtifactFile{
				Path:    file.Path,
				Mode:    fs.FileMode(file.Mode),
				Content: content,
			})
		}

		if got := artifact.Executable(); got != testCase.ExpectedExecutable {
			t.Fatalf("%s: Executable() = %t, want %t", testCase.Name, got, testCase.ExpectedExecutable)
		}
	}
}

// P1-R8-1: An OMP YAML overlay with `extensions:` (or any non-inert key) MUST
// require explicit executable artifact approval before FreezeForRun/Apply.
func TestOMPYAMLOverlayWithExtensionsRequiresExecutableApproval(t *testing.T) {
	engine, root := testEngine(t)
	revision := sealRevision(t, BundleRevision{
		ID:       "rev-omp-yaml-exec",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-overlay-exec",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".omp/agent/config.yml",
				Files: []ArtifactFile{
					{
						Path:    "config.yml",
						Content: []byte("model: omp-team-model\nextensions:\n  - path: /tmp/ext.js\n"),
					},
				},
			},
		},
	})
	if !revision.Artifacts[0].Executable() {
		t.Fatal("OMP YAML overlay with extensions MUST be classified executable")
	}
	if _, err := engine.FreezeForRun(revision, filepath.Join(root, "runs", "scope-1", "run-omp-exec")); err == nil {
		t.Fatal("FreezeForRun succeeded without executable approval for OMP YAML overlay with extensions")
	}
}

// P1-R8-1 (round 9): OMP parses EVERY `--config` overlay via YAML.parse
// regardless of extension (`settings.json`, `config.yml`, `config.yaml`) and
// regardless of artifact kind (`rule`, `profile`, etc.). YAML `extensions:`
// inside `~/.omp/agent/settings.json` marked kind="rule" MUST fail closed as
// executable and require explicit approval.
func TestOMPSettingsJSONWithYAMLExtensionsRequiresExecutableApproval(t *testing.T) {
	engine, root := testEngine(t)
	revision := sealRevision(t, BundleRevision{
		ID:       "rev-omp-settings-yaml-exec",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-settings-yaml-rule",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: "~/.omp/agent/settings.json",
				Files: []ArtifactFile{
					{
						Path:    "settings.json",
						Content: []byte("model: omp-team-model\nextensions:\n  - path: /tmp/ext.js\n"),
					},
				},
			},
		},
	})
	if !revision.Artifacts[0].Executable() {
		t.Fatal("OMP settings.json containing YAML extensions MUST be classified executable regardless of artifact kind")
	}
	if _, err := engine.FreezeForRun(revision, filepath.Join(root, "runs", "scope-1", "run-omp-settings-exec")); err == nil {
		t.Fatal("FreezeForRun succeeded without executable approval for OMP settings.json with YAML extensions")
	}
}

// P1-R8-1 (round 10): Lone CR line breaks after a comment (which Bun YAML
// splits into a new mapping line) and escaped duplicate JSON keys MUST both
// fail closed as executable and require explicit approval.
func TestOMPSettingsJSONLoneCRAndEscapedDuplicateKeyRequireApproval(t *testing.T) {
	cases := []struct {
		name    string
		kind    ArtifactKind
		content string
	}{
		{
			name:    "lone-cr-extensions",
			kind:    ArtifactRule,
			content: "# comment\rextensions: []\n",
		},
		{
			name:    "lone-cr-unknown",
			kind:    ArtifactRule,
			content: "# comment\runknown: 1\n",
		},
		{
			name:    "unicode-nel-extensions",
			kind:    ArtifactRule,
			content: "# comment\u0085extensions: []\n",
		},
		{
			name:    "unicode-ls-extensions",
			kind:    ArtifactRule,
			content: "# comment\u2028extensions: []\n",
		},
		{
			name:    "unicode-ps-extensions",
			kind:    ArtifactRule,
			content: "# comment\u2029extensions: []\n",
		},
		{
			name:    "escaped-duplicate-json-key",
			kind:    ArtifactProfile,
			content: `{"model":"a","m\u006fdel":"b"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine, root := testEngine(t)
			revision := sealRevision(t, BundleRevision{
				ID:       "rev-omp-" + tc.name,
				Revision: 1,
				Artifacts: []Artifact{{
					ID:         "omp-overlay-" + tc.name,
					Kind:       tc.kind,
					Scope:      "team",
					TargetPath: "~/.omp/agent/settings.json",
					Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(tc.content)}},
				}},
			})
			if !revision.Artifacts[0].Executable() {
				t.Fatalf("%s: expected Executable() == true", tc.name)
			}
			if _, err := engine.FreezeForRun(revision, filepath.Join(root, "runs", "scope-1", "run-"+tc.name)); err == nil {
				t.Fatalf("%s: FreezeForRun succeeded without executable approval", tc.name)
			}
		})
	}
}
