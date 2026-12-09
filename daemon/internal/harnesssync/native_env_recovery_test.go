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

	// 4. Pi: keeps personal PI_CODING_AGENT_DIR / ~/.pi/agent untouched (NEVER
	// overriding PI_CODING_AGENT_DIR or copying auth.json into disposable
	// run-env) and binds frozen settings via documented non-auth CLI flags.
	piBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-pi"}, "pi", revision, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun pi: %v", err)
	}
	for _, e := range piBind.ExtraEnv {
		if strings.HasPrefix(e, "PI_CODING_AGENT_DIR=") || strings.HasPrefix(e, "PI_CONFIG_DIR=") {
			t.Fatalf("instance_local pi must not override personal auth root: %v", piBind.ExtraEnv)
		}
	}
	if strings.Join(piBind.ExtraArgs, " ") != "--use-theme team-dark" {
		t.Fatalf("pi ExtraArgs = %v, want [--use-theme team-dark]", piBind.ExtraArgs)
	}
	// Zero personal auth copies exist in run-env.
	if _, err := os.Stat(filepath.Join(dataRoot, "run-env", "scope-1", "run-pi", "pi", "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("instance_local pi must NEVER copy personal auth.json into run-env: err=%v", err)
	}
}

// P1-6: OMP in instance_local mode MUST preserve the member's native profile
// and SQLite `agent.db` root (both default profile and named `OMP_PROFILE`)
// without overriding `PI_CONFIG_DIR` or `PI_CODING_AGENT_DIR` and without
// copying personal auth files into `run-env`, while binding frozen team
// `config.yml`, skills, and rules via documented `--config`, `--skill`, and
// `--append-system-prompt` CLI flags. OpenCode skills-only bundles bind
// `OPENCODE_CONFIG_DIR` while keeping personal data/auth untouched.
func TestBindInstanceLocalRunOMPAndOpenCodeSkillsOnly(t *testing.T) {
	dataRoot := t.TempDir()
	personalHome := t.TempDir()
	ompDefaultAgent := filepath.Join(personalHome, ".omp", "agent")
	ompNamedProfile := filepath.Join(personalHome, ".omp", "profiles", "work", "agent")
	for _, dir := range []string{ompDefaultAgent, ompNamedProfile} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.db"), []byte("SQLite format 3\x00native-oauth"), 0o600); err != nil {
			t.Fatalf("write native agent.db in %s: %v", dir, err)
		}
	}

	ompRev := sealRevision(t, BundleRevision{
		ID:       "rev-omp-local",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-config",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".omp/agent/config.yml",
				Files:      []ArtifactFile{{Path: "config.yml", Content: []byte("model: omp-team-model\n")}},
			},
			{
				ID:         "omp-skill-review",
				Kind:       ArtifactSkill,
				Scope:      "team",
				TargetPath: ".omp/agent/skills/team--review",
				Files:      []ArtifactFile{{Path: "SKILL.md", Content: []byte("# Team Review Skill\n")}},
			},
			{
				ID:         "omp-rules",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/TEAM_RULES.md",
				Files:      []ArtifactFile{{Path: "TEAM_RULES.md", Content: []byte("# Team Rules\n")}},
			},
		},
	})
	baseEnv := []string{"HOME=" + personalHome, "USERPROFILE=" + personalHome}

	for _, tc := range []struct {
		name    string
		baseEnv []string
		launch  string
	}{
		{
			name:    "default-profile",
			baseEnv: baseEnv,
			launch:  "launch-omp-default",
		},
		{
			name:    "named-profile",
			baseEnv: []string{"HOME=" + personalHome, "USERPROFILE=" + personalHome, "OMP_PROFILE=work", "PI_CONFIG_DIR=.omp"},
			launch:  "launch-omp-named",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segs := []string{"run-env", "scope-1", "run-omp", "instance_local", tc.launch}
			ompBind, err := BindInstanceLocalRun(dataRoot, segs, "omp", ompRev, tc.baseEnv)
			if err != nil {
				t.Fatalf("BindInstanceLocalRun omp (%s): %v", tc.name, err)
			}
			for _, entry := range ompBind.ExtraEnv {
				if k, _, ok := strings.Cut(entry, "="); ok {
					switch k {
					case "OMP_CONFIG_DIR", "PI_CONFIG_DIR", "PI_CODING_AGENT_DIR", "OMP_PROFILE":
						t.Fatalf("OMP instance_local (%s) must not override native profile/auth env %q: %v", tc.name, k, ompBind.ExtraEnv)
					}
				}
			}
			var cfgArg, skillArg, ruleArg string
			for i := 0; i+1 < len(ompBind.ExtraArgs); i += 2 {
				switch ompBind.ExtraArgs[i] {
				case "--config":
					cfgArg = ompBind.ExtraArgs[i+1]
				case "--skill":
					skillArg = ompBind.ExtraArgs[i+1]
				case "--append-system-prompt":
					ruleArg = ompBind.ExtraArgs[i+1]
				}
			}
			if got, err := os.ReadFile(cfgArg); err != nil || string(got) != "model: omp-team-model\n" {
				t.Fatalf("omp --config file %q = %q err=%v", cfgArg, string(got), err)
			}
			if got, err := os.ReadFile(filepath.Join(skillArg, "SKILL.md")); err != nil || string(got) != "# Team Review Skill\n" {
				t.Fatalf("omp --skill dir %q SKILL.md = %q err=%v", skillArg, string(got), err)
			}
			if got, err := os.ReadFile(ruleArg); err != nil || string(got) != "# Team Rules\n" {
				t.Fatalf("omp --append-system-prompt %q = %q err=%v", ruleArg, string(got), err)
			}
			ompProjDir := filepath.Join(dataRoot, "run-env", "scope-1", "run-omp", "instance_local", tc.launch, "omp")
			for _, forbidden := range []string{"agent.db", "auth.json", "oauth.json", "credentials.json"} {
				if _, err := os.Stat(filepath.Join(ompProjDir, forbidden)); !os.IsNotExist(err) {
					t.Fatalf("OMP run-env must never contain copied personal auth %q: err=%v", forbidden, err)
				}
			}
		})
	}

	// OpenCode skills-only bundle (no opencode.json / config.json).
	ocSkillsRev := sealRevision(t, BundleRevision{
		ID:       "rev-oc-skills-only",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "oc-skill-foo",
				Kind:       ArtifactSkill,
				Scope:      "team",
				TargetPath: ".config/opencode/skills/team--foo",
				Files:      []ArtifactFile{{Path: "SKILL.md", Content: []byte("# Team Foo Skill\n")}},
			},
		},
	})
	ocBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-oc-skills", "instance_local", "launch-2"}, "opencode", ocSkillsRev, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun opencode skills-only: %v", err)
	}
	ocEnv := map[string]string{}
	for _, entry := range ocBind.ExtraEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			ocEnv[k] = v
		}
	}
	ocConfigDir := ocEnv["OPENCODE_CONFIG_DIR"]
	if ocConfigDir == "" {
		t.Fatalf("OpenCode skills-only bundle must bind OPENCODE_CONFIG_DIR: %v", ocBind.ExtraEnv)
	}
	skillPath := filepath.Join(ocConfigDir, "skills", "team--foo", "SKILL.md")
	if got, err := os.ReadFile(skillPath); err != nil || string(got) != "# Team Foo Skill\n" {
		t.Fatalf("projected OpenCode skill %s = %q err=%v", skillPath, string(got), err)
	}
}

// P1-R6-1 & P2-R7-1: Pi instance_local MUST preserve ONE writable native
// personal auth.json across stop/restart (so OAuth refresh-token rotation
// persists directly to the native store, with ZERO personal auth copies in
// run-env), while team_credential mode stays strictly isolated in its own
// per-launch run-env directory and NEVER inherits personal auth.json.
func TestPiInstanceLocalToTeamCredentialSameRunNeverLeaksPersonalAuth(t *testing.T) {
	dataRoot := t.TempDir()
	personalHome := t.TempDir()
	piPersonal := filepath.Join(personalHome, ".pi", "agent")
	if err := os.MkdirAll(piPersonal, 0o700); err != nil {
		t.Fatalf("mkdir personal pi: %v", err)
	}
	nativeAuthPath := filepath.Join(piPersonal, "auth.json")
	if err := os.WriteFile(nativeAuthPath, []byte(`{"refresh_token":"token-v1"}`), 0o600); err != nil {
		t.Fatalf("write personal auth.json: %v", err)
	}

	revision := sealRevision(t, BundleRevision{
		ID:       "rev-pi-iso",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "pi-settings",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".pi/agent/settings.json",
				Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(`{"defaultModel":"openai/gpt-5.2","defaultThinkingLevel":"high","theme":"team"}`)}},
			},
			{
				ID:         "pi-skill",
				Kind:       ArtifactSkill,
				Scope:      "team",
				TargetPath: ".pi/agent/skills/team--check",
				Files:      []ArtifactFile{{Path: "SKILL.md", Content: []byte("# Team Check\n")}},
			},
		},
	})
	baseEnv := []string{"HOME=" + personalHome, "USERPROFILE=" + personalHome, "PI_CODING_AGENT_DIR=" + piPersonal}

	// Step 1: Pi instance_local launch #1 on run-same keeps PI_CODING_AGENT_DIR
	// untouched, writes ZERO auth.json copies into run-env, and binds frozen
	// settings + skills via documented CLI flags.
	localSegments := []string{"run-env", "scope-1", "run-same", "instance_local", "launch-local-1"}
	localBind, err := BindInstanceLocalRun(dataRoot, localSegments, "pi", revision, baseEnv)
	if err != nil {
		t.Fatalf("instance_local bind: %v", err)
	}
	for _, e := range localBind.ExtraEnv {
		if strings.HasPrefix(e, "PI_CODING_AGENT_DIR=") || strings.HasPrefix(e, "PI_CONFIG_DIR=") {
			t.Fatalf("instance_local pi must preserve native PI_CODING_AGENT_DIR, got %v", localBind.ExtraEnv)
		}
	}
	localPiDir := filepath.Join(dataRoot, "run-env", "scope-1", "run-same", "instance_local", "launch-local-1", "pi")
	if _, err := os.Stat(filepath.Join(localPiDir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("instance_local run-env must NEVER hold a copied auth.json: err=%v", err)
	}
	joinedArgs := strings.Join(localBind.ExtraArgs, " ")
	for _, want := range []string{"--model openai/gpt-5.2", "--thinking high", "--use-theme team", "--skill "} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("pi ExtraArgs %q missing %q", joinedArgs, want)
		}
	}

	// Simulate Pi rotating its OAuth refresh token in its single native store
	// during launch #1, then stopping and purging run-env.
	if err := os.WriteFile(nativeAuthPath, []byte(`{"refresh_token":"token-v2-rotated"}`), 0o600); err != nil {
		t.Fatalf("rotate native auth.json: %v", err)
	}

	// Step 2: Stop/release purges the per-launch run-env overlay.
	if err := PurgeRunEnvUnderRoot(dataRoot, localSegments); err != nil {
		t.Fatalf("PurgeRunEnvUnderRoot: %v", err)
	}
	if _, err := os.Stat(localPiDir); !os.IsNotExist(err) {
		t.Fatalf("instance_local overlay directory survived purge: err=%v", err)
	}
	// Step 2b: After stop + purge, launch #2 sees the rotated refresh token
	// directly in the single native auth.json (never reset to stale v1).
	if got, err := os.ReadFile(nativeAuthPath); err != nil || string(got) != `{"refresh_token":"token-v2-rotated"}` {
		t.Fatalf("native auth.json after stop/purge = %q err=%v, want rotated token-v2", string(got), err)
	}
	localSegments2 := []string{"run-env", "scope-1", "run-same", "instance_local", "launch-local-2"}
	if _, err := BindInstanceLocalRun(dataRoot, localSegments2, "pi", revision, baseEnv); err != nil {
		t.Fatalf("second instance_local bind: %v", err)
	}
	if got, err := os.ReadFile(nativeAuthPath); err != nil || string(got) != `{"refresh_token":"token-v2-rotated"}` {
		t.Fatalf("native auth.json after restart bind = %q err=%v", string(got), err)
	}

	// Step 3: Fresh team_credential launch on the SAME run-same.
	teamSegments := []string{"run-env", "scope-1", "run-same", "team_credential", "launch-team-2"}
	teamEnv, err := ProjectNativeConfigEnvUnderRoot(dataRoot, teamSegments, revision)
	if err != nil {
		t.Fatalf("team_credential ProjectNativeConfigEnvUnderRoot: %v", err)
	}
	var teamPiDir string
	for _, e := range teamEnv {
		if k, v, ok := strings.Cut(e, "="); ok && k == "PI_CODING_AGENT_DIR" {
			teamPiDir = v
		}
	}
	if teamPiDir == "" {
		t.Fatalf("missing PI_CODING_AGENT_DIR in team_credential env: %v", teamEnv)
	}
	if _, err := os.Stat(filepath.Join(teamPiDir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("team_credential pi dir leaked personal auth.json: err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(teamPiDir, "settings.json")); err != nil || !strings.Contains(string(got), `"theme":"team"`) {
		t.Fatalf("team_credential pi settings.json = %q err=%v", string(got), err)
	}

	// Step 4: Defense-in-depth — even if a caller somehow projected team_credential
	// into a directory that previously held a stale auth.json, ProjectNativeConfigEnvUnderRoot
	// purges it before writing bundle files so NO auth.json survives.
	if err := os.WriteFile(filepath.Join(teamPiDir, "auth.json"), []byte(`{"oauth":"stale"}`), 0o600); err != nil {
		t.Fatalf("plant stale auth.json: %v", err)
	}
	if _, err := ProjectNativeConfigEnvUnderRoot(dataRoot, teamSegments, revision); err != nil {
		t.Fatalf("re-project team_credential: %v", err)
	}
	if _, err := os.Stat(filepath.Join(teamPiDir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("ProjectNativeConfigEnvUnderRoot failed to purge pre-existing auth.json: err=%v", err)
	}
}

// P2-R8-2: Pi 1.8.0 has no non-auth CLI flag to bind frozen `.pi/agent/mcp.json`
// without overriding PI_CODING_AGENT_DIR. instance_local MUST explicitly refuse
// frozen Pi mcp.json rather than silently dropping it and pretending it is active.
// P2-R9-1: Ordinary skill assets named `mcp.json` under `skills/<name>/...`
// MUST NOT be refused; only Pi's native MCP configuration destination is refused.
func TestBindInstanceLocalRunPiRefusesFrozenMCPJSONInsteadOfDropping(t *testing.T) {
	dataRoot := t.TempDir()
	personalHome := t.TempDir()
	revision := sealRevision(t, BundleRevision{
		ID:       "rev-pi-mcp-local",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "pi-mcp",
				Kind:       ArtifactMCPServer,
				Scope:      "team",
				TargetPath: ".pi/agent/mcp.json",
				Transport:  "http",
				Files: []ArtifactFile{
					{
						Path:    "mcp.json",
						Content: []byte(`{"mcpServers":{"docs":{"url":"https://mcp.example.test/mcp"}}}`),
					},
				},
			},
		},
	})
	baseEnv := []string{"HOME=" + personalHome, "USERPROFILE=" + personalHome}
	_, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-pi-mcp", "instance_local", "launch-1"}, "pi", revision, baseEnv)
	if err == nil {
		t.Fatal("BindInstanceLocalRun unexpectedly succeeded while silently dropping .pi/agent/mcp.json")
	}
	if !strings.Contains(err.Error(), "mcp.json") {
		t.Fatalf("expected explicit mcp.json refusal error, got: %v", err)
	}

	// A frozen Pi skill carrying an asset named `assets/mcp.json` MUST succeed
	// and expose the skill directory via `--skill`.
	skillRevision := sealRevision(t, BundleRevision{
		ID:       "rev-pi-skill-asset-mcp",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "pi-skill-with-mcp-asset",
				Kind:       ArtifactSkill,
				Scope:      "team",
				TargetPath: ".pi/agent/skills/team--foo",
				Files: []ArtifactFile{
					{Path: "SKILL.md", Content: []byte("# Foo Skill\n")},
					{Path: "assets/mcp.json", Content: []byte(`{"example":true}`)},
				},
			},
		},
	})
	bind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-pi-skill-asset", "instance_local", "launch-1"}, "pi", skillRevision, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun refused valid Pi skill asset mcp.json: %v", err)
	}
	if len(bind.ExtraArgs) != 2 || bind.ExtraArgs[0] != "--skill" || !strings.HasSuffix(filepath.ToSlash(bind.ExtraArgs[1]), "/skills/team--foo") {
		t.Fatalf("unexpected Pi ExtraArgs for skill with assets/mcp.json: %v", bind.ExtraArgs)
	}
	if _, err := os.Stat(filepath.Join(bind.ExtraArgs[1], "assets", "mcp.json")); err != nil {
		t.Fatalf("projected skill asset assets/mcp.json missing: %v", err)
	}
}

// P2-R8-3 / P2-R9-2 (round 10): OMP v19.4.9 registers `--append-system-prompt`
// as a scalar string flag (last flag wins) and expands `@` imports with fixed
// depth/budget limits and token rules:
//   - 1 rule: pass the original projected path directly (preserving relative
//     `@` imports, 5-hop depth, and 256-expansion budget).
//   - 2+ plain rules (no `@` imports), including filenames with `!` and NBSP:
//     concatenate their exact contents losslessly into one combined file.
//   - 2+ rules where any rule contains an `@` import: refuse explicitly rather
//     than silently dropping imports, burning hops, or starving later rules.
func TestBindInstanceLocalRunOMPConcatenatesMultipleRulesIntoSingleAppendFlag(t *testing.T) {
	dataRoot := t.TempDir()
	personalHome := t.TempDir()
	baseEnv := []string{"HOME=" + personalHome, "USERPROFILE=" + personalHome}

	// Case 1: Single OMP rule passes its original projected path directly so
	// OMP resolves relative `@` imports against its native parent directory at
	// full depth and budget.
	singleRev := sealRevision(t, BundleRevision{
		ID:       "rev-omp-single-rule-exact",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-single-rule",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/main.md",
				Files:      []ArtifactFile{{Path: "main.md", Content: []byte("# Main Rule\n@./sibling.txt\n")}},
			},
			{
				ID:         "omp-single-sibling",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/sibling.txt",
				Files:      []ArtifactFile{{Path: "sibling.txt", Content: []byte("SIBLING_SINGLE_CONTENT\n")}},
			},
		},
	})
	singleBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-omp-single", "instance_local", "launch-1"}, "omp", singleRev, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun omp single rule: %v", err)
	}
	var singleAppend []string
	for i := 0; i+1 < len(singleBind.ExtraArgs); i += 2 {
		if singleBind.ExtraArgs[i] == "--append-system-prompt" {
			singleAppend = append(singleAppend, singleBind.ExtraArgs[i+1])
		}
	}
	if len(singleAppend) != 1 {
		t.Fatalf("single rule: expected 1 --append-system-prompt, got %v", singleBind.ExtraArgs)
	}
	if !strings.HasSuffix(filepath.ToSlash(singleAppend[0]), "/omp/rules/main.md") {
		t.Fatalf("single rule MUST pass original projected path directly, got %q", singleAppend[0])
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(singleAppend[0]), "sibling.txt")); err != nil {
		t.Fatalf("sibling.txt missing next to direct rule path %q: %v", singleAppend[0], err)
	}

	// Case 2: Multiple plain OMP rules (including filenames with trailing `!`
	// and NBSP U+00A0, ordinary email text `ops@example.com`, and `@` tokens
	// inside fenced or inline code blocks such as `npm install @types/node`)
	// are concatenated losslessly by content into a single combined file.
	rule1Content := "# Bang Rule\nContact ops@example.com for help.\n\n```sh\nnpm install @types/node\n```\n\nAlso run `npm install @types/node`, mention @?not-a-path, or Note @.\u00a0next.\n"
	rule2Content := "# NBSP Rule\nPreserve all team instructions.\n"
	plainRev := sealRevision(t, BundleRevision{
		ID:       "rev-omp-multi-plain-rules",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-rule-bang",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/a-rule!",
				Files:      []ArtifactFile{{Path: "a-rule!", Content: []byte(rule1Content)}},
			},
			{
				ID:         "omp-rule-nbsp",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/b\u00a0rule.md",
				Files:      []ArtifactFile{{Path: "b\u00a0rule.md", Content: []byte(rule2Content)}},
			},
		},
	})
	plainBind, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-omp-plain", "instance_local", "launch-1"}, "omp", plainRev, baseEnv)
	if err != nil {
		t.Fatalf("BindInstanceLocalRun omp multi plain rules: %v", err)
	}
	var plainAppend []string
	for i := 0; i+1 < len(plainBind.ExtraArgs); i += 2 {
		if plainBind.ExtraArgs[i] == "--append-system-prompt" {
			plainAppend = append(plainAppend, plainBind.ExtraArgs[i+1])
		}
	}
	if len(plainAppend) != 1 {
		t.Fatalf("multi plain rules: expected 1 --append-system-prompt, got %d (%v)", len(plainAppend), plainBind.ExtraArgs)
	}
	combinedBytes, err := os.ReadFile(plainAppend[0])
	if err != nil {
		t.Fatalf("read combined append-system-prompt %q: %v", plainAppend[0], err)
	}
	wantCombined := rule1Content + "\n\n---\n\n" + rule2Content
	if string(combinedBytes) != wantCombined {
		t.Fatalf("combined plain OMP rules mismatch:\ngot:\n%q\nwant:\n%q", string(combinedBytes), wantCombined)
	}

	// Case 3: Multiple OMP rules where any rule contains a relative `@` import
	// MUST fail closed with an explicit error instead of silently losing hops,
	// expansion budget, or relative resolution.
	revision := sealRevision(t, BundleRevision{
		ID:       "rev-omp-multi-rules-with-import",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-append-system",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/APPEND_SYSTEM.md",
				Files:      []ArtifactFile{{Path: "APPEND_SYSTEM.md", Content: []byte("# Base Append System\n@./base-inc.txt\n")}},
			},
			{
				ID:         "omp-team-rule",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/team.md",
				Files:      []ArtifactFile{{Path: "team.md", Content: []byte("# Team Rule Two\nPlain content.\n")}},
			},
		},
	})
	if _, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-omp-rules-refused", "instance_local", "launch-1"}, "omp", revision, baseEnv); err == nil {
		t.Fatal("expected BindInstanceLocalRun to explicitly refuse multi-rule OMP bundle containing @-import directives")
	}

	// Case 4 (P2-R9-2): Rule A ends inside an unclosed triple-backtick fence and
	// rule B opens a triple-backtick fence around `@./extra.md`. Each rule alone
	// has zero active imports, but concatenating them closes A's fence at B's
	// opener and exposes `@./extra.md` to OMP's expander -> MUST fail closed.
	crossFenceRev := sealRevision(t, BundleRevision{
		ID:       "rev-omp-cross-fence-import",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-rule-unclosed-fence",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/a-unclosed.md",
				Files:      []ArtifactFile{{Path: "a-unclosed.md", Content: []byte("# Rule A\n```sh\necho hi\n")}},
			},
			{
				ID:         "omp-rule-fenced-import",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/b-fenced.md",
				Files:      []ArtifactFile{{Path: "b-fenced.md", Content: []byte("# Rule B\n```\n@./extra.md\n```\n")}},
			},
		},
	})
	if _, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-omp-cross-fence", "instance_local", "launch-1"}, "omp", crossFenceRev, baseEnv); err == nil {
		t.Fatal("expected BindInstanceLocalRun to refuse multi-rule OMP bundle whose concatenation exposes an @-import across an unclosed fence")
	}

	// Case 4b (P2-R9-2): Rule A starts with a leading UTF-8 BOM followed by an
	// unclosed triple-backtick fence (`\uFEFF```) and rule B wraps `@./extra.md`
	// in a fence. OMP reads the joined file via `Bun.file(input).text()`, which
	// strips the document-start UTF-8 BOM before tracking fences, so rule A's
	// fence opens, rule B's opener closes it, and `@./extra.md` is exposed ->
	// MUST fail closed.
	bomCrossFenceRev := sealRevision(t, BundleRevision{
		ID:       "rev-omp-bom-cross-fence-import",
		Revision: 1,
		Artifacts: []Artifact{
			{
				ID:         "omp-rule-bom-unclosed-fence",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/a-bom-unclosed.md",
				Files:      []ArtifactFile{{Path: "a-bom-unclosed.md", Content: []byte("\uFEFF```\necho hi\n")}},
			},
			{
				ID:         "omp-rule-bom-fenced-import",
				Kind:       ArtifactRule,
				Scope:      "team",
				TargetPath: ".omp/agent/rules/b-bom-fenced.md",
				Files:      []ArtifactFile{{Path: "b-bom-fenced.md", Content: []byte("# Rule B\n```\n@./extra.md\n```\n")}},
			},
		},
	})
	if _, err := BindInstanceLocalRun(dataRoot, []string{"run-env", "scope-1", "run-omp-bom-cross-fence", "instance_local", "launch-1"}, "omp", bomCrossFenceRev, baseEnv); err == nil {
		t.Fatal("expected BindInstanceLocalRun to refuse multi-rule OMP bundle whose leading UTF-8 BOM unclosed fence exposes an @-import")
	}

	// Case 5 (P3-R12-1): Punctuation-only `@.` terminated by ECMAScript `\s`
	// whitespace (NBSP, ideographic space, BOM, etc.) is NOT an active import,
	// while a genuine token before Unicode whitespace still counts and Unicode
	// whitespace does not widen the ASCII-only leading boundary.
	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		{name: "nbsp after dot", in: "Note @.\u00a0next\n", want: false},
		{name: "ideographic space after dot", in: "Note @.\u3000next\n", want: false},
		{name: "bom after dot", in: "Note @.\ufeffnext\n", want: false},
		{name: "line separator after dot", in: "Note @.\u2028next\n", want: false},
		{name: "nbsp leading boundary not widened", in: "Note\u00a0@./secret.md\n", want: false},
		{name: "valid path before nbsp", in: "Note @./secret.md\u00a0next\n", want: true},
		{name: "leading bom before import", in: "\ufeff@./secret.md\n", want: true},
		{name: "mid-document bom not stripped before import", in: "Note\ufeff@./secret.md\n", want: false},
	} {
		if got := ompRuleContainsAtImport([]byte(tc.in)); got != tc.want {
			t.Errorf("ompRuleContainsAtImport(%s: %q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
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
