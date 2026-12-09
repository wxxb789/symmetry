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

func TestProjectNativeConfigEnvRejectsPiNamespaceCollisionsBeforeWriting(t *testing.T) {
	root := t.TempDir()
	revision := sealRevision(t, BundleRevision{
		ID:       "rev-pi-collision",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "pi-agent-settings",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".pi/agent/settings.json",
				Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(`{"theme":"dark"}`)}},
			},
			{
				ID:         "pi-root-settings",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".pi/settings.json",
				Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(`{"theme":"light"}`)}},
			},
		},
	})

	runEnvRoot := filepath.Join(root, "run-env", "scope-1", "run-collision")
	if _, err := ProjectNativeConfigEnv(runEnvRoot, revision); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("ProjectNativeConfigEnv colliding Pi targets = %v, want ErrUnsafePath", err)
	}
	// Nothing should have been written to pi/settings.json before rejection.
	if _, err := os.Stat(filepath.Join(runEnvRoot, "pi", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("colliding projection wrote file before validation: err=%v", err)
	}
}

func TestProjectNativeConfigEnvUnderRootRejectsSymlinkComponent(t *testing.T) {
	dataRoot := t.TempDir()
	outside := t.TempDir()
	runEnvParent := filepath.Join(dataRoot, "run-env", "scope-1")
	if err := os.MkdirAll(runEnvParent, 0o700); err != nil {
		t.Fatalf("mkdir parent: %v", err)
	}
	linkPath := filepath.Join(runEnvParent, "run-sym")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("symlink creation unavailable in this test environment: %v", err)
	}

	revision := sealRevision(t, BundleRevision{
		ID:       "rev-sym",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "codex-config",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".codex/config.toml",
				Files:      []ArtifactFile{{Path: "config.toml", Content: []byte("model = \"team\"\n")}},
			},
		},
	})

	if _, err := ProjectNativeConfigEnvUnderRoot(dataRoot, []string{"run-env", "scope-1", "run-sym"}, revision); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("ProjectNativeConfigEnvUnderRoot through symlink = %v, want ErrUnsafePath", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "codex", "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("symlink component redirected write outside dataRoot: err=%v", err)
	}
}

func TestBindInstanceLocalRunConsumesFrozenConfigWhilePreservingPersonalOAuth(t *testing.T) {
	dataRoot := t.TempDir()
	personalHome := t.TempDir()
	piPersonal := filepath.Join(personalHome, ".pi", "agent")
	if err := os.MkdirAll(piPersonal, 0o700); err != nil {
		t.Fatalf("mkdir personal pi: %v", err)
	}
	if err := os.WriteFile(filepath.Join(piPersonal, "auth.json"), []byte(`{"oauth":"personal-token"}`), 0o600); err != nil {
		t.Fatalf("write personal auth.json: %v", err)
	}

	revision := sealRevision(t, BundleRevision{
		ID:       "rev-local",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "codex-config",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".codex/config.toml",
				Files:      []ArtifactFile{{Path: "config.toml", Content: []byte("model = \"gpt-5.3-codex\"\n")}},
			},
			{
				ID:         "claude-settings",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".claude/settings.json",
				Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(`{"model":"claude-sonnet-4"}`)}},
			},
			{
				ID:         "opencode-config",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".config/opencode/opencode.json",
				Files:      []ArtifactFile{{Path: "opencode.json", Content: []byte(`{"model":"anthropic/claude-sonnet-4"}`)}},
			},
			{
				ID:         "pi-settings",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".pi/agent/settings.json",
				Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(`{"theme":"team-dark"}`)}},
			},
		},
	})
	baseEnv := []string{"HOME=" + personalHome, "USERPROFILE=" + personalHome}

	// 1. Codex: receives -c model="gpt-5.3-codex" without overriding CODEX_HOME.
	codexBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-codex"}, "codex", revision, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun codex: %v", err)
	}
	if strings.Join(codexBind.ExtraArgs, " ") != `-c model="gpt-5.3-codex"` {
		t.Fatalf("codex ExtraArgs = %v", codexBind.ExtraArgs)
	}
	for _, e := range codexBind.ExtraEnv {
		if strings.HasPrefix(e, "CODEX_HOME=") {
			t.Fatalf("instance_local codex must not clobber CODEX_HOME: %v", codexBind.ExtraEnv)
		}
	}

	// 2. Claude: receives --settings <projected> without overriding CLAUDE_CONFIG_DIR.
	claudeBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-claude"}, "claude", revision, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun claude: %v", err)
	}
	if len(claudeBind.ExtraArgs) != 2 || claudeBind.ExtraArgs[0] != "--settings" || !strings.HasSuffix(claudeBind.ExtraArgs[1], "settings.json") {
		t.Fatalf("claude ExtraArgs = %v", claudeBind.ExtraArgs)
	}
	for _, e := range claudeBind.ExtraEnv {
		if strings.HasPrefix(e, "CLAUDE_CONFIG_DIR=") {
			t.Fatalf("instance_local claude must not clobber CLAUDE_CONFIG_DIR: %v", claudeBind.ExtraEnv)
		}
	}

	// 3. OpenCode: receives OPENCODE_CONFIG=<projected opencode.json>.
	ocBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-oc"}, "opencode", revision, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun opencode: %v", err)
	}
	foundOC := false
	for _, e := range ocBind.ExtraEnv {
		if strings.HasPrefix(e, "OPENCODE_CONFIG=") && strings.HasSuffix(e, "opencode.json") {
			foundOC = true
		}
	}
	if !foundOC {
		t.Fatalf("opencode ExtraEnv missing OPENCODE_CONFIG: %v", ocBind.ExtraEnv)
	}

	// 4. Pi: receives PI_CODING_AGENT_DIR overlay containing BOTH frozen settings.json AND personal auth.json.
	piBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-pi"}, "pi", revision, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun pi: %v", err)
	}
	var piDir string
	for _, e := range piBind.ExtraEnv {
		if k, v, ok := strings.Cut(e, "="); ok && k == "PI_CODING_AGENT_DIR" {
			piDir = v
		}
	}
	if piDir == "" {
		t.Fatalf("pi ExtraEnv missing PI_CODING_AGENT_DIR: %v", piBind.ExtraEnv)
	}
	if got, err := os.ReadFile(filepath.Join(piDir, "settings.json")); err != nil || string(got) != `{"theme":"team-dark"}` {
		t.Fatalf("pi overlay settings.json = %q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(piDir, "auth.json")); err != nil || string(got) != `{"oauth":"personal-token"}` {
		t.Fatalf("pi overlay auth.json = %q err=%v", string(got), err)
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
