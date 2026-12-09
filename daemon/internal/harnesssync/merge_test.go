package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
	if bytes.Contains([]byte(action.Merge.UnifiedDiff), []byte("UNMANAGED-UPSTREAM-SECRET")) ||
		bytes.Contains(action.Merge.ManagedPatch, []byte("UNMANAGED-UPSTREAM-SECRET")) {
		t.Fatalf("proposal exposed unmanaged content: %s", action.Merge.UnifiedDiff)
	}
	if !strings.Contains(action.Merge.UnifiedDiff, unmanagedMask) {
		t.Fatalf("proposal diff does not mask unmanaged values: %s", action.Merge.UnifiedDiff)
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
	var patch struct {
		Set    map[string]any `json:"set"`
		Delete []string       `json:"delete,omitempty"`
	}
	if err := json.Unmarshal(action.Merge.ManagedPatch, &patch); err != nil {
		t.Fatalf("ManagedPatch is not JSON: %v", err)
	}
	if _, ok := patch.Set["teamHarness"]; !ok || len(patch.Set) != 1 || len(patch.Delete) != 0 {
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

	merged, err := engine.ApplyMerge(revision, *action.Merge, applied.State)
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
	if info, err := os.Stat(settingsPath); err != nil || info.Mode().Perm()&0o200 == 0 {
		t.Fatalf("ApplyMerge() changed the file permission policy: %v", err)
	}
	if _, ok := merged.State.ProvenanceFor("settings", "settings.json"); !ok {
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
	if _, err := engine.ApplyMerge(revision, *action.Merge, applied.State); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("ApplyMerge(stale) error = %v, want ErrStaleMergeProposal", err)
	}
}

func TestMixedConfigRejectsShapeConflictAndReportsDeletions(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	settingsPath := filepath.Join(engine.ManagedRoot, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"teamHarness":"user-scalar","obsolete":{"value":1}}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	conflicting := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 2, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{"teamHarness":{"enabled":true}}`)}},
		MixedConfig: true, ManagedKeys: []string{"teamHarness.enabled"},
	}}})
	plan, err := engine.Plan(conflicting, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(conflict) error = %v", err)
	}
	if action := findAction(t, plan, "settings"); action.Action != ActionConflict {
		t.Fatalf("action = %q, want conflict for an unmanaged scalar ancestor", action.Action)
	}
	if got := readManaged(t, settingsPath); strings.Contains(string(got), "enabled") {
		t.Fatalf("conflicting plan wrote the file: %s", got)
	}

	deleting := sealRevision(t, BundleRevision{ID: "rev-3", Revision: 3, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{}`)}},
		MixedConfig: true, ManagedKeys: []string{"obsolete"},
	}}})
	plan, err = engine.Plan(deleting, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(deletion) error = %v", err)
	}
	action := findAction(t, plan, "settings")
	if action.Merge == nil || action.Action != ActionMergeRequired {
		t.Fatalf("action = %+v, want a merge proposal", action)
	}
	var patch struct {
		Set    map[string]any `json:"set"`
		Delete []string       `json:"delete,omitempty"`
	}
	if err := json.Unmarshal(action.Merge.ManagedPatch, &patch); err != nil {
		t.Fatalf("ManagedPatch is not JSON: %v", err)
	}
	if len(patch.Delete) != 1 || patch.Delete[0] != "obsolete" {
		t.Fatalf("ManagedPatch = %s, want an obsolete deletion", action.Merge.ManagedPatch)
	}
	merged, err := engine.ApplyMerge(deleting, *action.Merge, NewManagedState())
	if err != nil {
		t.Fatalf("ApplyMerge() error = %v", err)
	}
	if _, ok := merged.State.ProvenanceFor("settings", "settings.json"); !ok {
		t.Fatal("merge provenance missing")
	}
	var fileContent map[string]any
	if err := json.Unmarshal(readManaged(t, settingsPath), &fileContent); err != nil {
		t.Fatalf("merged config is not JSON: %v", err)
	}
	if _, ok := fileContent["obsolete"]; ok {
		t.Fatalf("managed deletion was not applied: %v", fileContent)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(settingsPath); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("ApplyMerge() relaxed a private config: %v %v", info, err)
		}
	}
}
