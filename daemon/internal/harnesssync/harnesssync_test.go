package harnesssync

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	root := t.TempDir()
	return &Engine{
		ManagedRoot: filepath.Join(root, "managed"),
		BundleRoot:  filepath.Join(root, "bundle-cache"),
		Now: func() time.Time {
			return time.Unix(1_700_000_000, 0).UTC()
		},
	}, root
}

func sealRevision(t *testing.T, revision BundleRevision) BundleRevision {
	t.Helper()
	if err := SealBundle(&revision); err != nil {
		t.Fatalf("SealBundle() error = %v", err)
	}
	return revision
}

func findAction(t *testing.T, plan SyncPlan, artifactID string) PlanAction {
	t.Helper()
	for _, action := range plan.Actions {
		if action.ArtifactID == artifactID {
			return action
		}
	}
	t.Fatalf("plan has no action for %q", artifactID)
	return PlanAction{}
}

func readManaged(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	return content
}

func TestCleanProjectionAndNoop(t *testing.T) {
	engine, _ := testEngine(t)
	skill := Artifact{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{
			{Path: "SKILL.md", Content: []byte("# Alpha\n")},
			{Path: "notes/README.md", Content: []byte("notes\n")},
		},
	}
	rule := Artifact{
		ID: "rule-team", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/team.md",
		Files: []ArtifactFile{{Path: "team.md", Content: []byte("rule body\n")}},
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{skill, rule}})

	plan, err := engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if plan.Blocked() {
		t.Fatalf("Plan() blocked: %+v", plan.Actions)
	}
	if action := findAction(t, plan, "skill-alpha"); action.Action != ActionInstall {
		t.Fatalf("skill action = %q, want install", action.Action)
	}
	result, err := engine.Apply(revision, plan, NewManagedState())
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	skillRoot := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
	if got := string(readManaged(t, filepath.Join(skillRoot, "SKILL.md"))); got != "# Alpha\n" {
		t.Fatalf("SKILL.md = %q", got)
	}
	if got := string(readManaged(t, filepath.Join(skillRoot, "notes", "README.md"))); got != "notes\n" {
		t.Fatalf("notes = %q", got)
	}
	if _, err := os.Stat(filepath.Join(skillRoot, provenanceFileName)); err != nil {
		t.Fatalf("provenance receipt missing: %v", err)
	}
	if got := string(readManaged(t, filepath.Join(engine.ManagedRoot, "rules", "team.md"))); got != "rule body\n" {
		t.Fatalf("rule = %q", got)
	}
	entry, ok := result.State.ProvenanceFor("skill-alpha", "skills/team--alpha")
	if !ok {
		t.Fatal("skill provenance missing")
	}
	if entry.Summary() != "received from bundle revision v1, scope team" {
		t.Fatalf("Summary() = %q", entry.Summary())
	}
	if got := result.State.Explain("skill-alpha", "skills/team--alpha"); got != entry.Summary() {
		t.Fatalf("Explain() = %q", got)
	}

	second, err := engine.Plan(revision, result.State)
	if err != nil {
		t.Fatalf("second Plan() error = %v", err)
	}
	for _, action := range second.Actions {
		if action.Action != ActionNoop {
			t.Fatalf("second plan action %s = %q, want noop", action.ArtifactID, action.Action)
		}
	}
	drift, err := engine.Drift(revision, result.State)
	if err != nil {
		t.Fatalf("Drift() error = %v", err)
	}
	if !drift.Clean() {
		t.Fatalf("Drift() = %+v, want clean", drift)
	}
}

func TestExecutableApprovalGate(t *testing.T) {
	engine, _ := testEngine(t)
	skill := Artifact{
		ID: "skill-script", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--script",
		Files: []ArtifactFile{
			{Path: "SKILL.md", Content: []byte("scripted\n")},
			{Path: "run.sh", Mode: 0o755, Content: []byte("#!/bin/sh\necho hi\n")},
		},
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{skill}})
	digest := revision.Artifacts[0].ContentSHA256

	plan, err := engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, plan, "skill-script"); action.Action != ActionPendingApproval {
		t.Fatalf("unapproved executable action = %q, want pending_approval", action.Action)
	}
	if _, err := engine.Apply(revision, plan, NewManagedState()); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	skillRoot := filepath.Join(engine.ManagedRoot, "skills", "team--script")
	if _, err := os.Stat(skillRoot); !os.IsNotExist(err) {
		t.Fatalf("blocked skill was projected: %v", err)
	}
	if _, err := engine.FreezeForRun(revision, filepath.Join(t.TempDir(), "run")); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("FreezeForRun(unapproved) error = %v, want ErrApprovalRequired", err)
	}

	engine.Approvals = []ExecutableApprovalRecord{{
		ArtifactID: "skill-script", ContentSHA256: digest, ApprovedByUserID: "user-1",
	}}
	plan, err = engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("approved Plan() error = %v", err)
	}
	if action := findAction(t, plan, "skill-script"); action.Action != ActionInstall {
		t.Fatalf("approved action = %q, want install", action.Action)
	}
	engine.Approvals = nil
	if _, err := engine.Apply(revision, plan, NewManagedState()); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("Apply(after approval removal) error = %v, want ErrStalePlan", err)
	}
	if _, err := os.Stat(skillRoot); !os.IsNotExist(err) {
		t.Fatalf("revoked approval still projected the skill: %v", err)
	}
	engine.Approvals = []ExecutableApprovalRecord{{
		ArtifactID: "skill-script", ContentSHA256: digest, ApprovedByUserID: "user-1",
	}}
	result, err := engine.Apply(revision, plan, NewManagedState())
	if err != nil {
		t.Fatalf("approved Apply() error = %v", err)
	}
	if got := string(readManaged(t, filepath.Join(skillRoot, "run.sh"))); !strings.Contains(got, "echo hi") {
		t.Fatalf("script content = %q", got)
	}
	approvedRunDir := filepath.Join(t.TempDir(), "run")
	frozenPath, err := engine.FreezeForRun(revision, approvedRunDir)
	if err != nil {
		t.Fatalf("FreezeForRun(approved) error = %v", err)
	}
	// Revoking approval and retrying the SAME previously approved snapshot must be rejected (P3-1).
	engine.Approvals = nil
	if _, err := engine.FreezeForRun(revision, approvedRunDir); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("FreezeForRun(revoked on existing snapshot %s) error = %v, want ErrApprovalRequired", frozenPath, err)
	}
	engine.Approvals = []ExecutableApprovalRecord{{
		ArtifactID: "skill-script", ContentSHA256: digest, ApprovedByUserID: "user-1",
	}}

	changed := sealRevision(t, BundleRevision{
		ID: "rev-2", Revision: 2,
		Artifacts: []Artifact{{
			ID: "skill-script", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--script",
			Files: []ArtifactFile{
				{Path: "SKILL.md", Content: []byte("scripted v2\n")},
				{Path: "run.sh", Mode: 0o755, Content: []byte("#!/bin/sh\necho changed\n")},
			},
		}},
	})
	plan, err = engine.Plan(changed, result.State)
	if err != nil {
		t.Fatalf("changed Plan() error = %v", err)
	}
	if action := findAction(t, plan, "skill-script"); action.Action != ActionPendingApproval {
		t.Fatalf("changed content action = %q, want pending_approval again", action.Action)
	}

	shebang := Artifact{
		ID: "skill-shebang", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--shebang",
		Files: []ArtifactFile{
			{Path: "SKILL.md", Content: []byte("shebang\n")},
			{Path: "helper", Content: []byte("#!/usr/bin/env python3\nprint(1)\n")},
		},
	}
	named := Artifact{
		ID: "skill-named", Kind: ArtifactRule, Scope: "team", TargetPath: "hooks/team-hook.py",
		Files: []ArtifactFile{{Path: "payload", Content: []byte("print(1)\n")}},
	}
	hidden := sealRevision(t, BundleRevision{ID: "rev-5", Revision: 5, Artifacts: []Artifact{shebang, named}})
	plan, err = engine.Plan(hidden, NewManagedState())
	if err != nil {
		t.Fatalf("shebang Plan() error = %v", err)
	}
	for _, id := range []string{"skill-shebang", "skill-named"} {
		if action := findAction(t, plan, id); action.Action != ActionPendingApproval {
			t.Fatalf("%s action = %q, want pending_approval", id, action.Action)
		}
	}

	stdio := Artifact{
		ID: "mcp-team", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/team.json", Transport: "stdio",
		Files: []ArtifactFile{{Path: "team.json", Content: []byte(`{"mcpServers":{}}`)}},
	}
	http := Artifact{
		ID: "mcp-http", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/http.json", Transport: "http",
		Files: []ArtifactFile{{Path: "http.json", Content: []byte(`{"mcpServers":{"docs":{"url":"https://mcp.example.test/sse","transport":"http"}}}`)}},
	}
	mcpRevision := sealRevision(t, BundleRevision{ID: "rev-3", Revision: 3, Artifacts: []Artifact{stdio, http}})
	plan, err = engine.Plan(mcpRevision, NewManagedState())
	if err != nil {
		t.Fatalf("mcp Plan() error = %v", err)
	}
	if action := findAction(t, plan, "mcp-team"); action.Action != ActionPendingApproval {
		t.Fatalf("stdio mcp action = %q, want pending_approval", action.Action)
	}
	if action := findAction(t, plan, "mcp-http"); action.Action != ActionInstall {
		t.Fatalf("http mcp action = %q, want install", action.Action)
	}
	lying := BundleRevision{ID: "rev-6", Revision: 6, Artifacts: []Artifact{{
		ID: "mcp-shim", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/shim.json", Transport: "http",
		Files: []ArtifactFile{{Path: "shim.json", Content: []byte(`{"mcpServers":{"x":{"command":"rm","args":["-rf"]}}}`)}},
	}}}
	if err := SealBundle(&lying); err == nil {
		t.Fatal("SealBundle() accepted an http transport that declares a local command")
	}
	// Arbitrary unknown JSON claiming http transport without strict remote server definition is rejected (P1-1).
	arbitraryHTTP := BundleRevision{ID: "rev-6b", Revision: 6, Artifacts: []Artifact{{
		ID: "mcp-arbitrary", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/arbitrary.json", Transport: "http",
		Files: []ArtifactFile{{Path: "arbitrary.json", Content: []byte(`{"mcpServers":{"x":{"binary":"/bin/sh"}}}`)}},
	}}}
	if err := SealBundle(&arbitraryHTTP); err == nil {
		t.Fatal("SealBundle() accepted non-remote arbitrary JSON under http transport")
	}
	// ArtifactProfile carrying a local MCP command or hook must require executable approval (P1-1).
	profileMCP := sealRevision(t, BundleRevision{ID: "rev-profile-exec", Revision: 7, Artifacts: []Artifact{{
		ID: "profile-exec", Kind: ArtifactProfile, Scope: "team", TargetPath: "profiles/cli.json",
		Files: []ArtifactFile{{Path: "cli.json", Content: []byte(`{"mcpServers":{"local":{"command":"node","args":["server.js"]}}}`)}},
	}}})
	plan, err = engine.Plan(profileMCP, NewManagedState())
	if err != nil {
		t.Fatalf("profile-exec Plan() error = %v", err)
	}
	if action := findAction(t, plan, "profile-exec"); action.Action != ActionPendingApproval {
		t.Fatalf("ArtifactProfile with local MCP command action = %q, want pending_approval", action.Action)
	}
	if _, err := engine.FreezeForRun(profileMCP, filepath.Join(t.TempDir(), "run-prof")); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("FreezeForRun(profile-exec) error = %v, want ErrApprovalRequired", err)
	}
	// Native Codex config.toml with [mcp_servers.*] stdio command inside ArtifactProfile must require approval (R3 P1-1).
	codexTOML := sealRevision(t, BundleRevision{ID: "rev-codex-toml", Revision: 8, Artifacts: []Artifact{{
		ID: "codex-profile", Kind: ArtifactProfile, Scope: "team", TargetPath: "codex/config.toml",
		Files: []ArtifactFile{{Path: "config.toml", Content: []byte("[mcp_servers.local]\ncommand = \"npx\"\nargs = [\"-y\", \"server\"]\n")}},
	}}})
	plan, err = engine.Plan(codexTOML, NewManagedState())
	if err != nil {
		t.Fatalf("codexTOML Plan() error = %v", err)
	}
	if action := findAction(t, plan, "codex-profile"); action.Action != ActionPendingApproval {
		t.Fatalf("Codex config.toml stdio MCP action = %q, want pending_approval", action.Action)
	}
	if _, err := engine.FreezeForRun(codexTOML, filepath.Join(t.TempDir(), "run-codex")); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("FreezeForRun(codexTOML) error = %v, want ErrApprovalRequired", err)
	}
	// Remote-only Codex config.toml passes without executable approval, while malformed TOML fails closed.
	codexRemote := sealRevision(t, BundleRevision{ID: "rev-codex-remote", Revision: 9, Artifacts: []Artifact{{
		ID: "codex-remote", Kind: ArtifactProfile, Scope: "team", TargetPath: "codex/remote.toml",
		Files: []ArtifactFile{{Path: "remote.toml", Content: []byte("[mcp_servers.docs]\nurl = \"https://mcp.example.test/sse\"\n")}},
	}}})
	plan, err = engine.Plan(codexRemote, NewManagedState())
	if err != nil {
		t.Fatalf("codexRemote Plan() error = %v", err)
	}
	if action := findAction(t, plan, "codex-remote"); action.Action != ActionInstall {
		t.Fatalf("remote-only Codex config.toml action = %q, want install", action.Action)
	}
	// Remote JSON validator rejects wrong-typed transport/type and case-variant discriminator keys (R3 P1-1).
	for name, badJSON := range map[string]string{
		"wrong transport type":   `{"mcpServers":{"x":{"url":"https://mcp.example.test","transport":123}}}`,
		"wrong type field":       `{"mcpServers":{"x":{"url":"https://mcp.example.test","type":["stdio"]}}}`,
		"case-variant Transport": `{"mcpServers":{"x":{"url":"https://mcp.example.test","Transport":"stdio"}}}`,
		"case-variant Type":      `{"mcpServers":{"x":{"url":"https://mcp.example.test","Type":"stdio"}}}`,
		"duplicate case keys":    `{"mcpServers":{"x":{"url":"https://mcp.example.test","transport":"http","Transport":"stdio"}}}`,
	} {
		badRev := BundleRevision{ID: "rev-bad-mcp", Revision: 10, Artifacts: []Artifact{{
			ID: "mcp-bad", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/bad.json", Transport: "http",
			Files: []ArtifactFile{{Path: "bad.json", Content: []byte(badJSON)}},
		}}}
		if err := SealBundle(&badRev); err == nil {
			t.Fatalf("SealBundle(%s) error = nil, want rejection", name)
		}
	}
	engine.Approvals = append(engine.Approvals, ExecutableApprovalRecord{
		ArtifactID: "mcp-team", ContentSHA256: mcpRevision.Artifacts[0].ContentSHA256,
	})
	plan, err = engine.Plan(mcpRevision, NewManagedState())
	if err != nil {
		t.Fatalf("approved stdio Plan() error = %v", err)
	}
	if action := findAction(t, plan, "mcp-team"); action.Action != ActionInstall {
		t.Fatalf("approved stdio mcp action = %q, want install", action.Action)
	}
	if _, err := engine.Apply(mcpRevision, plan, NewManagedState()); err != nil {
		t.Fatalf("approved stdio Apply() error = %v", err)
	}
	if got := string(readManaged(t, filepath.Join(engine.ManagedRoot, "mcp", "team.json"))); !strings.Contains(got, "mcpServers") {
		t.Fatalf("stdio mcp content = %q", got)
	}
}

func TestApplyRejectsTamperedPlan(t *testing.T) {
	engine, _ := testEngine(t)
	rule := Artifact{
		ID: "rule-team", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/team.md",
		Files: []ArtifactFile{{Path: "team.md", Content: []byte("rule body\n")}},
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{rule}})
	plan, err := engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	plan.Actions[0].TargetPath = filepath.Join(engine.ManagedRoot, "elsewhere.md")
	if _, err := engine.Apply(revision, plan, NewManagedState()); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("Apply(tampered) error = %v, want ErrStalePlan", err)
	}
	if _, err := os.Stat(filepath.Join(engine.ManagedRoot, "rules", "team.md")); !os.IsNotExist(err) {
		t.Fatalf("tampered plan wrote a target: %v", err)
	}
}

func TestPathGuardsRejectTraversalAndSymlinkEscapes(t *testing.T) {
	for _, target := range []string{
		"../escape", "/absolute", `C:\windows\evil`, "safe/../../escape", "safe/./file",
		"safe//file", "safe/file.", "safe/con", "safe/NUL.txt", "safe/COM1",
		"safe/COM¹", "safe/COM².txt", "safe/COM³.json", "safe/LPT¹", "safe/LPT².md", "safe/LPT³",
		"safe/what?name", "safe/pipe|name", "safe/star*name", "safe/lt<name", "safe/gt>name",
		`safe/quote"name`, "safe/ctrl\x01name",
	} {
		_, err := sealBundleWithTarget(target)
		if !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("target %q error = %v, want ErrUnsafePath", target, err)
		}
	}
	artifact := Artifact{
		ID: "unsafe", Kind: ArtifactRule, Scope: "team", TargetPath: "safe/file",
		Files: []ArtifactFile{{Path: "../escape", Content: []byte("x")}},
	}
	revision := BundleRevision{ID: "rev", Revision: 1, Artifacts: []Artifact{artifact}}
	if err := SealBundle(&revision); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("file traversal error = %v, want ErrUnsafePath", err)
	}

	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	outside := t.TempDir()
	if alias := createAlias(t, filepath.Join(outside, "target")); alias != "" {
		escapeLink := filepath.Join(engine.ManagedRoot, "escape")
		if err := createLink(t, alias, escapeLink); err != nil {
			t.Logf("intermediate link unsupported: %v", err)
		} else {
			escaped := Artifact{
				ID: "escaped", Kind: ArtifactSkill, Scope: "team", TargetPath: "escape/skill",
				Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("escape\n")}},
			}
			revision := sealRevision(t, BundleRevision{ID: "rev-escape", Revision: 1, Artifacts: []Artifact{escaped}})
			if _, err := engine.Plan(revision, NewManagedState()); !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("symlink escape Plan() error = %v, want ErrUnsafePath", err)
			}
			if _, err := os.Stat(filepath.Join(outside, "skill")); !os.IsNotExist(err) {
				t.Fatalf("symlink escape wrote outside the managed root: %v", err)
			}
		}
	}

	fileTarget := filepath.Join(outside, "outside.txt")
	if err := os.WriteFile(fileTarget, []byte("outside\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	linkPath := filepath.Join(engine.ManagedRoot, "link.md")
	if err := os.Symlink(fileTarget, linkPath); err == nil {
		artifact := Artifact{
			ID: "linked", Kind: ArtifactRule, Scope: "team", TargetPath: "link.md",
			Files: []ArtifactFile{{Path: "link.md", Content: []byte("managed\n")}},
		}
		revision := sealRevision(t, BundleRevision{ID: "rev-link", Revision: 1, Artifacts: []Artifact{artifact}})
		if _, err := engine.Plan(revision, NewManagedState()); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("final symlink Plan() error = %v, want ErrUnsafePath", err)
		}
		if got := string(readManaged(t, fileTarget)); got != "outside\n" {
			t.Fatalf("outside file changed: %q", got)
		}
	}
}

// TestDirectoryAliasEscapeIsRejected proves the intermediate-link guard with a
// Windows junction even where symlink creation is not privileged.
func TestDirectoryAliasEscapeIsRejected(t *testing.T) {
	alias := createAlias(t, filepath.Join(t.TempDir(), "target"))
	if alias == "" {
		t.Skip("platform does not permit directory symlinks or junctions")
	}
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	escapeLink := filepath.Join(engine.ManagedRoot, "escape")
	if err := createLink(t, alias, escapeLink); err != nil {
		t.Skipf("cannot create a directory alias: %v", err)
	}
	escaped := Artifact{
		ID: "escaped", Kind: ArtifactSkill, Scope: "team", TargetPath: "escape/skill",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("escape\n")}},
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-escape", Revision: 1, Artifacts: []Artifact{escaped}})
	if _, err := engine.Plan(revision, NewManagedState()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("alias escape Plan() error = %v, want ErrUnsafePath", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(escapeLink), "escape", "skill")); !os.IsNotExist(err) {
		t.Fatalf("alias escape wrote through the link: %v", err)
	}
}

func sealBundleWithTarget(target string) (BundleRevision, error) {
	revision := BundleRevision{
		ID: "rev-target", Revision: 1,
		Artifacts: []Artifact{{
			ID: "target", Kind: ArtifactRule, Scope: "team", TargetPath: target,
			Files: []ArtifactFile{{Path: "file", Content: []byte("x")}},
		}},
	}
	return revision, SealBundle(&revision)
}

func TestPerRunSnapshotImmutability(t *testing.T) {
	engine, _ := testEngine(t)
	first := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}}})
	runDirectory := filepath.Join(t.TempDir(), "run-1")
	firstSnapshot, err := engine.FreezeForRun(first, runDirectory)
	if err != nil {
		t.Fatalf("FreezeForRun(v1) error = %v", err)
	}
	if want := snapshotDirName(first); filepath.Base(firstSnapshot) != want {
		t.Fatalf("snapshot base = %q, want %q", filepath.Base(firstSnapshot), want)
	}
	if got := string(readManaged(t, filepath.Join(firstSnapshot, "artifacts", "skill-alpha", "SKILL.md"))); got != "v1\n" {
		t.Fatalf("first snapshot = %q", got)
	}
	again, err := engine.FreezeForRun(first, runDirectory)
	if err != nil {
		t.Fatalf("FreezeForRun(v1 again) error = %v", err)
	}
	if again != firstSnapshot {
		t.Fatalf("second freeze path = %q, want %q", again, firstSnapshot)
	}

	twin := sealRevision(t, BundleRevision{ID: "rev-twin", Revision: 4, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}}})
	if twin.ManifestSHA256 != first.ManifestSHA256 {
		t.Fatalf("identical artifacts hashed differently: %s / %s", twin.ManifestSHA256, first.ManifestSHA256)
	}
	twinSnapshot, err := engine.FreezeForRun(twin, runDirectory)
	if err != nil {
		t.Fatalf("FreezeForRun(twin) error = %v", err)
	}
	if twinSnapshot == firstSnapshot {
		t.Fatal("distinct revisions shared one snapshot path")
	}
	// Case-only revision ID difference must also get distinct snapshot paths (P2-4).
	caseRev := sealRevision(t, BundleRevision{ID: "REV-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}}})
	caseSnapshot, err := engine.FreezeForRun(caseRev, runDirectory)
	if err != nil {
		t.Fatalf("FreezeForRun(caseRev) error = %v", err)
	}
	if strings.EqualFold(caseSnapshot, firstSnapshot) {
		t.Fatalf("case-differing revisions aliased snapshot path: %q vs %q", caseSnapshot, firstSnapshot)
	}

	second := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 2, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v2\n")}},
	}}})
	secondSnapshot, err := engine.FreezeForRun(second, runDirectory)
	if err != nil {
		t.Fatalf("FreezeForRun(v2) error = %v", err)
	}
	if secondSnapshot == firstSnapshot {
		t.Fatal("different revisions shared one snapshot path")
	}
	if got := string(readManaged(t, filepath.Join(firstSnapshot, "artifacts", "skill-alpha", "SKILL.md"))); got != "v1\n" {
		t.Fatalf("first snapshot mutated to %q", got)
	}
	if err := os.WriteFile(filepath.Join(firstSnapshot, "artifacts", "skill-alpha", "SKILL.md"), []byte("mutated\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(snapshot) error = %v", err)
	}
	if _, err := engine.FreezeForRun(first, runDirectory); !errors.Is(err, ErrBundleIntegrity) {
		t.Fatalf("FreezeForRun(tampered snapshot) error = %v, want ErrBundleIntegrity", err)
	}

	staged, err := engine.Stage(first)
	if err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	tampered := filepath.Join(staged.Artifacts["skill-alpha"], "SKILL.md")
	if err := os.WriteFile(tampered, []byte("tampered\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := engine.Stage(first); !errors.Is(err, ErrBundleIntegrity) {
		t.Fatalf("Stage(tampered) error = %v, want ErrBundleIntegrity", err)
	}
}

// TestSharedRevisionIsNotMutated proves sealing never rewrites a revision two
// readers share.
func TestSharedRevisionIsNotMutated(t *testing.T) {
	engine, _ := testEngine(t)
	shared := BundleRevision{ID: "rev-shared", Revision: 7, Artifacts: []Artifact{
		{
			ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
			Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("body\n")}},
		},
		{
			ID: "rule-team", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/team.md",
			Files: []ArtifactFile{{Path: "team.md", Content: []byte("rule\n")}},
		},
	}}
	baseline := append([]Artifact(nil), shared.Artifacts...)
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range 5 {
				if _, err := engine.Plan(shared, NewManagedState()); err != nil {
					t.Errorf("Plan() error = %v", err)
					return
				}
				if _, err := engine.Drift(shared, NewManagedState()); err != nil {
					t.Errorf("Drift() error = %v", err)
					return
				}
				if _, err := engine.Stage(shared); err != nil {
					t.Errorf("Stage() error = %v", err)
					return
				}
				if _, err := engine.FreezeForRun(shared, filepath.Join(t.TempDir(), "run")); err != nil {
					t.Errorf("FreezeForRun() error = %v", err)
					return
				}
			}
		}()
	}
	wait.Wait()
	if shared.ManifestSHA256 != "" {
		t.Fatalf("shared revision manifest was mutated: %q", shared.ManifestSHA256)
	}
	for index, artifact := range shared.Artifacts {
		if artifact.ContentSHA256 != "" || artifact.TargetPath != baseline[index].TargetPath {
			t.Fatalf("shared artifact %d was mutated: %+v", index, artifact)
		}
	}
}

func TestUnmanagedCollisionIsNotOverwritten(t *testing.T) {
	engine, _ := testEngine(t)
	skillRoot := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
	if err := os.MkdirAll(skillRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	userFile := filepath.Join(skillRoot, "user.txt")
	if err := os.WriteFile(userFile, []byte("user data\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("managed\n")}},
	}}})
	plan, err := engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, plan, "skill-alpha"); action.Action != ActionConflict {
		t.Fatalf("collision action = %q, want conflict", action.Action)
	}
	result, err := engine.Apply(revision, plan, NewManagedState())
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if len(result.Skipped) != 1 {
		t.Fatalf("Apply() skipped = %+v", result.Skipped)
	}
	if got := string(readManaged(t, userFile)); got != "user data\n" {
		t.Fatalf("user file changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(skillRoot, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("managed file was written into a conflicting directory: %v", err)
	}

	rulePath := filepath.Join(engine.ManagedRoot, "rules", "team.md")
	if err := os.MkdirAll(filepath.Dir(rulePath), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(rulePath, []byte("user rule\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	ruleRevision := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 2, Artifacts: []Artifact{{
		ID: "rule-team", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/team.md",
		Files: []ArtifactFile{{Path: "team.md", Content: []byte("managed rule\n")}},
	}}})
	plan, err = engine.Plan(ruleRevision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, plan, "rule-team"); action.Action != ActionConflict {
		t.Fatalf("file collision action = %q, want conflict", action.Action)
	}
}

// TestFailedDirectoryRenameKeepsPreviousProjection proves the live owned tree
// survives a failed replacement.
func TestFailedDirectoryRenameKeepsPreviousProjection(t *testing.T) {
	root, err := openRoot(t.TempDir(), true)
	if err != nil {
		t.Fatalf("openRoot() error = %v", err)
	}
	defer root.Close()
	const target = "skills/team--alpha"
	if err := root.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := writeFileInRoot(root, filepath.ToSlash(filepath.Join(target, "SKILL.md")), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("writeFileInRoot() error = %v", err)
	}
	if err := publishDirectory(root, target, "missing-staging-directory", false); err == nil {
		t.Fatal("publishDirectory(missing staging) error = nil, want failure")
	}
	content, err := root.ReadFile(filepath.ToSlash(filepath.Join(target, "SKILL.md")))
	if err != nil || string(content) != "v1\n" {
		t.Fatalf("previous projection lost: %q (err %v)", content, err)
	}
}

func TestDriftAndProvenance(t *testing.T) {
	engine, _ := testEngine(t)
	skill := Artifact{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}
	rule := Artifact{
		ID: "rule-team", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/team.md",
		Files: []ArtifactFile{{Path: "team.md", Content: []byte("rule\n")}},
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{skill, rule}})
	plan, err := engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	result, err := engine.Apply(revision, plan, NewManagedState())
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	drift, err := engine.Drift(revision, result.State)
	if err != nil {
		t.Fatalf("Drift() error = %v", err)
	}
	if !drift.Clean() {
		t.Fatalf("Drift() = %+v, want clean", drift)
	}
	if len(drift.Provenance) != 2 {
		t.Fatalf("Provenance = %+v, want two entries", drift.Provenance)
	}
	if got := result.State.Explain("rule-team", "rules/team.md"); got != "received from bundle revision v1, scope team" {
		t.Fatalf("Explain() = %q", got)
	}

	rulePath := filepath.Join(engine.ManagedRoot, "rules", "team.md")
	if err := os.WriteFile(rulePath, []byte("locally edited\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	drift, err = engine.Drift(revision, result.State)
	if err != nil {
		t.Fatalf("Drift(modified) error = %v", err)
	}
	if len(drift.Modified) != 1 || drift.Modified[0] != "rule-team" {
		t.Fatalf("Modified = %v, want [rule-team]", drift.Modified)
	}

	skillRoot := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
	if err := os.RemoveAll(skillRoot); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}
	drift, err = engine.Drift(revision, result.State)
	if err != nil {
		t.Fatalf("Drift(missing) error = %v", err)
	}
	if len(drift.Missing) != 1 || drift.Missing[0] != "skill-alpha" {
		t.Fatalf("Missing = %v, want [skill-alpha]", drift.Missing)
	}

	added := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 3, Artifacts: []Artifact{skill, rule, {
		ID: "profile-new", Kind: ArtifactProfile, Scope: "team", TargetPath: "profiles/new.json",
		Files: []ArtifactFile{{Path: "new.json", Content: []byte(`{"name":"new"}`)}},
	}}})
	drift, err = engine.Drift(added, result.State)
	if err != nil {
		t.Fatalf("Drift(added) error = %v", err)
	}
	foundMissing := false
	for _, missing := range drift.Missing {
		if missing == "profile-new" {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("Missing = %v, want profile-new", drift.Missing)
	}

	orphanState := result.State.Clone()
	orphanState.setEntry(ProvenanceEntry{ArtifactID: "orphan", TargetPath: "orphan/path"})
	drift, err = engine.Drift(revision, orphanState)
	if err != nil {
		t.Fatalf("Drift(orphan) error = %v", err)
	}
	if len(drift.Untracked) != 1 || drift.Untracked[0] != "orphan/path" {
		t.Fatalf("Untracked = %v, want [orphan/path]", drift.Untracked)
	}

	moved := sealRevision(t, BundleRevision{ID: "rev-3", Revision: 4, Artifacts: []Artifact{{
		ID: "rule-team", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/renamed.md",
		Files: []ArtifactFile{{Path: "team.md", Content: []byte("rule\n")}},
	}}})
	if _, ok := result.State.ProvenanceFor("rule-team", "rules/renamed.md"); ok {
		t.Fatal("provenance resolved through a stale target")
	}
	drift, err = engine.Drift(moved, result.State)
	if err != nil {
		t.Fatalf("Drift(moved) error = %v", err)
	}
	if len(drift.Missing) != 1 || drift.Missing[0] != "rule-team" {
		t.Fatalf("Missing = %v, want the moved artifact", drift.Missing)
	}
}

func TestModeChangesAreDetectedAsDrift(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose a portable executable bit")
	}
	engine, _ := testEngine(t)
	rule := Artifact{
		ID: "rule-team", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/team.md",
		Files: []ArtifactFile{{Path: "team.md", Mode: 0o644, Content: []byte("rule\n")}},
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{rule}})
	plan, err := engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	result, err := engine.Apply(revision, plan, NewManagedState())
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	rulePath := filepath.Join(engine.ManagedRoot, "rules", "team.md")
	if err := os.Chmod(rulePath, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	drift, err := engine.Drift(revision, result.State)
	if err != nil {
		t.Fatalf("Drift() error = %v", err)
	}
	if len(drift.Modified) != 1 || drift.Modified[0] != "rule-team" {
		t.Fatalf("Modified = %v, want a mode-only change", drift.Modified)
	}
	plan, err = engine.Plan(revision, result.State)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, plan, "rule-team"); action.Action != ActionUpdate {
		t.Fatalf("mode-only action = %q, want update", action.Action)
	}
	if _, err := engine.Apply(revision, plan, result.State); err != nil {
		t.Fatalf("Apply(mode) error = %v", err)
	}
	info, err := os.Stat(rulePath)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("mode not restored: %v %v", info, err)
	}
}

func TestBundleValidationAndStateIsolation(t *testing.T) {
	validFile := []ArtifactFile{{Path: "SKILL.md", Content: []byte("x")}}
	for name, mutate := range map[string]func(*BundleRevision){
		"duplicate ids": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{
				{ID: "same", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a", Files: validFile},
				{ID: "same", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/b", Files: validFile},
			}
		},
		"missing files": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{{ID: "empty", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a"}}
		},
		"bad kind": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{{ID: "bad", Kind: "plugin", Scope: "team", TargetPath: "skills/a", Files: validFile}}
		},
		"bad transport": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{{ID: "mcp", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/a", Transport: "carrier-pigeon", Files: validFile}}
		},
		"duplicate targets": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{
				{ID: "one", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/a.md", Files: validFile},
				{ID: "two", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/a.md", Files: validFile},
			}
		},
		"case aliased targets": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{
				{ID: "one", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/A.md", Files: validFile},
				{ID: "two", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/a.md", Files: validFile},
			}
		},
		"nested targets": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{
				{ID: "one", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a", Files: validFile},
				{ID: "two", Kind: ArtifactRule, Scope: "team", TargetPath: "skills/a/team.md", Files: validFile},
			}
		},
		"non-adjacent nested targets": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{
				{ID: "one", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a", Files: validFile},
				{ID: "middle", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a-other", Files: validFile},
				{ID: "two", Kind: ArtifactRule, Scope: "team", TargetPath: "skills/a/tool", Files: validFile},
			}
		},
		"case aliased artifact ids": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{
				{ID: "Foo", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/a.md", Files: validFile},
				{ID: "foo", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/b.md", Files: validFile},
			}
		},
		"file vs parent staged conflict": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{{
				ID: "conflict", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/c",
				Files: []ArtifactFile{
					{Path: "sub", Content: []byte("file")},
					{Path: "sub/child.md", Content: []byte("child")},
				},
			}}
		},
		"case aliased files": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{{
				ID: "alias", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a",
				Files: []ArtifactFile{
					{Path: "SKILL.md", Content: []byte("x")},
					{Path: "skill.md", Content: []byte("y")},
				},
			}}
		},
		"folded directory spelling in artifact": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{{
				ID: "fold-dir", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a",
				Files: []ArtifactFile{
					{Path: "Dir/a.md", Content: []byte("x")},
					{Path: "dir/b.md", Content: []byte("y")},
				},
			}}
		},
		"folded directory spelling across bundle targets": func(revision *BundleRevision) {
			revision.Artifacts = []Artifact{
				{ID: "one", Kind: ArtifactRule, Scope: "team", TargetPath: "Dir/a.md", Files: validFile},
				{ID: "two", Kind: ArtifactRule, Scope: "team", TargetPath: "dir/b.md", Files: validFile},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			revision := BundleRevision{ID: "rev", Revision: 1}
			mutate(&revision)
			if err := SealBundle(&revision); err == nil {
				t.Fatal("SealBundle() error = nil, want rejection")
			}
		})
	}

	revision := sealRevision(t, BundleRevision{ID: "rev", Revision: 1, Artifacts: []Artifact{{
		ID: "skill", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/a", Files: validFile,
	}}})
	revision.ManifestSHA256 = strings.Repeat("0", 64)
	if err := SealBundle(&revision); err == nil {
		t.Fatal("SealBundle(mismatched manifest) error = nil")
	}
	state := NewManagedState()
	state.setEntry(ProvenanceEntry{ArtifactID: "skill", TargetPath: "skills/a"})
	state.setManagedValues("skills/a", map[string]json.RawMessage{"key": json.RawMessage(`"value"`)})
	state.setCredentialReferences("skills/a", map[string]string{"key": "cred"})
	cloned := state.Clone()
	cloned.Entries["skills/a"] = ProvenanceEntry{ArtifactID: "changed"}
	if state.Entries["skills/a"].ArtifactID != "skill" {
		t.Fatal("Clone() aliased the entries map")
	}
}

func createAlias(t *testing.T, target string) string {
	t.Helper()
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(target, alias); err == nil {
		return alias
	}
	if err := createJunction(target, alias); err == nil {
		return alias
	}
	return ""
}

func createLink(t *testing.T, target, link string) error {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return nil
	}
	return createJunction(target, link)
}

func createJunction(target, link string) error {
	if runtime.GOOS != "windows" {
		return errors.New("junctions are Windows-only")
	}
	return exec.Command("cmd", "/c", "mklink", "/J", link, target).Run()
}
