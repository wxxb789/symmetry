package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectNativeConfigEnvLeavesFrozenSnapshotImmutableAndUsesPiCodingAgentDir(t *testing.T) {
	engine, root := testEngine(t)
	revision := sealRevision(t, BundleRevision{
		ID:       "rev-native",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "pi-settings",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".pi/agent/settings.json",
				Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(`{"theme":"dark"}`)}},
			},
			{
				ID:         "codex-config",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".codex/config.toml",
				Files:      []ArtifactFile{{Path: "config.toml", Content: []byte("model = \"team\"\n")}},
			},
			{
				ID:         "shared-skill",
				Kind:       ArtifactSkill,
				Scope:      "team",
				TargetPath: ".agents/skills/review",
				Files:      []ArtifactFile{{Path: "SKILL.md", Content: []byte("# Review\n")}},
			},
		},
	})

	runSnapDir := filepath.Join(root, "runs", "scope-1", "run-1")
	snap1, err := engine.FreezeForRun(revision, runSnapDir)
	if err != nil {
		t.Fatalf("first FreezeForRun: %v", err)
	}

	runEnvRoot := filepath.Join(root, "run-env", "scope-1", "run-1")
	env, err := ProjectNativeConfigEnv(runEnvRoot, revision)
	if err != nil {
		t.Fatalf("ProjectNativeConfigEnv: %v", err)
	}

	envMap := map[string]string{}
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			envMap[k] = v
		}
	}
	if _, hasOld := envMap["PI_AGENT_DIR"]; hasOld {
		t.Fatalf("deprecated PI_AGENT_DIR must not be emitted: %v", env)
	}
	piDir := envMap["PI_CODING_AGENT_DIR"]
	if piDir == "" {
		t.Fatalf("PI_CODING_AGENT_DIR missing: %v", env)
	}
	// `.pi/agent/settings.json` must map directly to `<PI_CODING_AGENT_DIR>/settings.json`
	// without a spurious nested `agent/` prefix.
	if got, err := os.ReadFile(filepath.Join(piDir, "settings.json")); err != nil || string(got) != `{"theme":"dark"}` {
		t.Fatalf("pi settings.json = %q err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(piDir, "agent", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("spurious agent/ prefix retained under PI_CODING_AGENT_DIR: err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(envMap["CODEX_HOME"], "config.toml")); err != nil || string(got) != "model = \"team\"\n" {
		t.Fatalf("codex config.toml = %q err=%v", string(got), err)
	}

	// Re-running FreezeForRun MUST succeed because the frozen snapshot dir was
	// never written into.
	snap2, err := engine.FreezeForRun(revision, runSnapDir)
	if err != nil {
		t.Fatalf("second FreezeForRun failed after ProjectNativeConfigEnv: %v", err)
	}
	if snap1 != snap2 {
		t.Fatalf("snapshot paths differ: %q vs %q", snap1, snap2)
	}
}

func TestRecoverMergedManagedStateRejectsRevisionMismatch(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(filepath.Join(engine.ManagedRoot, ".codex"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	baseBytes := []byte("{\"local\":true,\"model\":\"personal\"}\n")
	if err := os.WriteFile(filepath.Join(engine.ManagedRoot, ".codex", "settings.json"), baseBytes, 0o600); err != nil {
		t.Fatalf("write base: %v", err)
	}

	rev1 := sealRevision(t, BundleRevision{
		ID:       "rev-1",
		Revision: 1,
		Artifacts: []Artifact{{
			ID:          "codex-settings",
			Kind:        ArtifactProfile,
			Scope:       "team",
			TargetPath:  ".codex/settings.json",
			MixedConfig: true,
			ManagedKeys: []string{"model"},
			Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{"model":"team-v1"}`)}},
		}},
	})
	rev2 := sealRevision(t, BundleRevision{
		ID:       "rev-2",
		Revision: 2,
		Artifacts: []Artifact{{
			ID:          "codex-settings",
			Kind:        ArtifactProfile,
			Scope:       "team",
			TargetPath:  ".codex/settings.json",
			MixedConfig: true,
			ManagedKeys: []string{"model"},
			Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{"model":"team-v2"}`)}},
		}},
	})

	plan1, err := engine.Plan(rev1, NewManagedState())
	if err != nil {
		t.Fatalf("plan rev1: %v", err)
	}
	prop1 := findAction(t, plan1, "codex-settings").Merge
	if prop1 == nil {
		t.Fatal("expected merge proposal for rev1")
	}
	expectedSHA, _, err := engine.PreviewMergeResult(rev1, *prop1, NewManagedState())
	if err != nil {
		t.Fatalf("PreviewMergeResult rev1: %v", err)
	}
	if _, err := engine.ApplyMerge(rev1, *prop1, NewManagedState()); err != nil {
		t.Fatalf("ApplyMerge rev1: %v", err)
	}

	// Attempting to recover rev1's proposal using rev2 MUST fail closed instead
	// of recording rev2's provenance and values.
	if _, err := engine.RecoverMergedManagedState(rev2, *prop1, NewManagedState(), expectedSHA); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("RecoverMergedManagedState(rev2, prop1) = %v, want ErrStaleMergeProposal", err)
	}

	// Recovering with exact rev1 succeeds and records rev1 provenance.
	recovered, err := engine.RecoverMergedManagedState(rev1, *prop1, NewManagedState(), expectedSHA)
	if err != nil {
		t.Fatalf("RecoverMergedManagedState(rev1, prop1): %v", err)
	}
	entry, ok := recovered.ProvenanceFor("codex-settings", ".codex/settings.json")
	if !ok || entry.BundleRevisionID != "rev-1" {
		t.Fatalf("recovered provenance = %+v ok=%v, want rev-1", entry, ok)
	}
}
