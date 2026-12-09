package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	entry, ok := result.State.ProvenanceFor("skill-alpha")
	if !ok {
		t.Fatal("skill provenance missing")
	}
	if entry.Summary() != "received from bundle revision v1, scope team" {
		t.Fatalf("Summary() = %q", entry.Summary())
	}
	if got := result.State.Explain("skill-alpha"); got != entry.Summary() {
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

func TestMixedConfigNonDestructiveMerge(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	settingsPath := filepath.Join(engine.ManagedRoot, "settings.json")
	original := []byte(`{
  "userTheme": "dark",
  "userSecret": "UNMANAGED-UPSTREAM-SECRET",
  "nested": {"keep": 1}
}
`)
	if err := os.WriteFile(settingsPath, original, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	desired := []byte(`{"teamHarness":{"enabled":true,"apiToken":"CANARY-TOKEN","nested":{"secretValue":"NESTED-CANARY"}}}`)
	artifact := Artifact{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: desired}},
		MixedConfig: true,
		ManagedKeys: []string{"teamHarness"},
		CredentialReferences: map[string]string{
			"teamHarness.apiToken":           "cred-1",
			"teamHarness.nested.secretValue": "cred-2",
		},
	}
	revision := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 2, Artifacts: []Artifact{artifact}})
	state := NewManagedState()

	plan, err := engine.Plan(revision, state)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	action := findAction(t, plan, "settings")
	if action.Action != ActionMergeRequired || action.Merge == nil {
		t.Fatalf("action = %+v, want merge_required with proposal", action)
	}
	if got := readManaged(t, settingsPath); !bytes.Equal(got, original) {
		t.Fatalf("Plan() mutated the mixed config: %s", got)
	}
	secondPlan, err := engine.Plan(revision, state)
	if err != nil {
		t.Fatalf("second Plan() error = %v", err)
	}
	secondAction := findAction(t, secondPlan, "settings")
	if secondAction.Merge.UnifiedDiff != action.Merge.UnifiedDiff ||
		!bytes.Equal(secondAction.Merge.ManagedPatch, action.Merge.ManagedPatch) {
		t.Fatal("merge proposals are not deterministic")
	}
	var patch map[string]any
	if err := json.Unmarshal(action.Merge.ManagedPatch, &patch); err != nil {
		t.Fatalf("ManagedPatch is not JSON: %v", err)
	}
	if _, ok := patch["teamHarness"]; !ok || len(patch) != 1 {
		t.Fatalf("ManagedPatch = %s, want only teamHarness", action.Merge.ManagedPatch)
	}
	for _, line := range strings.Split(action.Merge.UnifiedDiff, "\n") {
		if strings.HasPrefix(line, "-") && (strings.Contains(line, "userSecret") || strings.Contains(line, "userTheme")) {
			t.Fatalf("merge diff removes an unmanaged key: %s", line)
		}
	}

	applied, err := engine.Apply(revision, plan, state)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if len(applied.Skipped) != 1 || len(applied.Applied) != 0 {
		t.Fatalf("Apply() = %+v, want the merge skipped", applied)
	}
	if got := readManaged(t, settingsPath); !bytes.Equal(got, original) {
		t.Fatalf("Apply() mutated the mixed config: %s", got)
	}

	merged, err := engine.ApplyMerge(*action.Merge, applied.State)
	if err != nil {
		t.Fatalf("ApplyMerge() error = %v", err)
	}
	var fileContent map[string]any
	if err := json.Unmarshal(readManaged(t, settingsPath), &fileContent); err != nil {
		t.Fatalf("merged config is not JSON: %v", err)
	}
	if fileContent["userTheme"] != "dark" || fileContent["userSecret"] != "UNMANAGED-UPSTREAM-SECRET" {
		t.Fatalf("unmanaged keys lost: %v", fileContent)
	}
	harness, ok := fileContent["teamHarness"].(map[string]any)
	if !ok || harness["enabled"] != true {
		t.Fatalf("managed key not merged: %v", fileContent["teamHarness"])
	}
	if harness["apiToken"] != "CANARY-TOKEN" {
		t.Fatalf("explicit apply did not project the managed value: %v", harness)
	}
	if _, ok := merged.State.ProvenanceFor("settings"); !ok {
		t.Fatal("merge provenance missing")
	}
	encodedState, err := json.Marshal(merged.State)
	if err != nil {
		t.Fatalf("Marshal(state) error = %v", err)
	}
	for _, forbidden := range []string{"UNMANAGED-UPSTREAM-SECRET", "CANARY-TOKEN", "NESTED-CANARY"} {
		if bytes.Contains(encodedState, []byte(forbidden)) {
			t.Fatalf("managed state persisted secret %q: %s", forbidden, encodedState)
		}
	}
	for _, required := range []string{"cred-1", "cred-2", "team_credential_id"} {
		if !bytes.Contains(encodedState, []byte(required)) {
			t.Fatalf("managed state missing %q: %s", required, encodedState)
		}
	}
	drift, err := engine.Drift(revision, merged.State)
	if err != nil {
		t.Fatalf("Drift() error = %v", err)
	}
	if !drift.Clean() {
		t.Fatalf("Drift() = %+v, want clean after merge", drift)
	}
	replan, err := engine.Plan(revision, merged.State)
	if err != nil {
		t.Fatalf("Plan(after merge) error = %v", err)
	}
	if action := findAction(t, replan, "settings"); action.Action != ActionNoop {
		t.Fatalf("after-merge action = %q, want noop", action.Action)
	}
	if _, err := engine.ApplyMerge(*action.Merge, applied.State); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("ApplyMerge(stale) error = %v, want ErrStaleMergeProposal", err)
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
	result, err := engine.Apply(revision, plan, NewManagedState())
	if err != nil {
		t.Fatalf("approved Apply() error = %v", err)
	}
	if got := string(readManaged(t, filepath.Join(skillRoot, "run.sh"))); !strings.Contains(got, "echo hi") {
		t.Fatalf("script content = %q", got)
	}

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

	stdio := Artifact{
		ID: "mcp-team", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/team.json", Transport: "stdio",
		Files: []ArtifactFile{{Path: "team.json", Content: []byte(`{"mcpServers":{}}`)}},
	}
	http := Artifact{
		ID: "mcp-http", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/http.json", Transport: "http",
		Files: []ArtifactFile{{Path: "http.json", Content: []byte(`{"mcpServers":{}}`)}},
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
	changedStdio := sealRevision(t, BundleRevision{
		ID: "rev-4", Revision: 4,
		Artifacts: []Artifact{{
			ID: "mcp-team", Kind: ArtifactMCPServer, Scope: "team", TargetPath: "mcp/team.json", Transport: "stdio",
			Files: []ArtifactFile{{Path: "team.json", Content: []byte(`{"mcpServers":{"changed":{}}}`)}},
		}},
	})
	plan, err = engine.Plan(changedStdio, NewManagedState())
	if err != nil {
		t.Fatalf("changed stdio Plan() error = %v", err)
	}
	if action := findAction(t, plan, "mcp-team"); action.Action != ActionPendingApproval {
		t.Fatalf("changed stdio mcp action = %q, want pending_approval", action.Action)
	}
}

func TestPathGuardsRejectTraversalAndSymlinkEscapes(t *testing.T) {
	for _, target := range []string{"../escape", "/absolute", `C:\windows\evil`, "safe/../../escape", "safe/./file", "safe//file", "safe/file."} {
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
	alias := createDirectoryAlias(t, filepath.Join(outside, "target"))
	if alias != "" {
		escapeLink := filepath.Join(engine.ManagedRoot, "escape")
		if err := os.Symlink(alias, escapeLink); err != nil {
			if junctionErr := createJunction(alias, escapeLink); junctionErr != nil {
				t.Logf("symlink and junction unsupported: %v / %v", err, junctionErr)
				alias = ""
			}
		}
	}
	if alias != "" {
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
	if filepath.Base(firstSnapshot) != "bundle-"+first.ManifestSHA256 {
		t.Fatalf("snapshot base = %q", filepath.Base(firstSnapshot))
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
	if got := string(readManaged(t, filepath.Join(secondSnapshot, "artifacts", "skill-alpha", "SKILL.md"))); got != "v2\n" {
		t.Fatalf("second snapshot = %q", got)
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
	if got := result.State.Explain("rule-team"); got != "received from bundle revision v1, scope team" {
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

func createDirectoryAlias(t *testing.T, target string) string {
	t.Helper()
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(target, alias); err == nil {
		return alias
	}
	return ""
}

func createJunction(target, link string) error {
	if runtime.GOOS != "windows" {
		return errors.New("junctions are Windows-only")
	}
	return exec.Command("cmd", "/c", "mklink", "/J", link, target).Run()
}
