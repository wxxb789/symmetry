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
  "teamHarness.apiToken": "LITERAL-DOT-UNMANAGED-SECRET",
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
	// Exported ManagedPatch and UnifiedDiff must never disclose raw credentials,
	// unmanaged key names, or literal dotted unmanaged keys (P1-8).
	for _, forbidden := range []string{
		"CANARY-TOKEN",
		"NESTED-CANARY",
		"UNMANAGED-UPSTREAM-SECRET",
		"LITERAL-DOT-UNMANAGED-SECRET",
		"userSecret",
		"userTheme",
		"teamHarness.apiToken",
	} {
		if bytes.Contains(action.Merge.ManagedPatch, []byte(forbidden)) {
			t.Fatalf("ManagedPatch leaked %q: %s", forbidden, action.Merge.ManagedPatch)
		}
		if strings.Contains(action.Merge.UnifiedDiff, forbidden) {
			t.Fatalf("UnifiedDiff leaked %q: %s", forbidden, action.Merge.UnifiedDiff)
		}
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
	// Revision binding on ApplyMerge: identical content under a different revision ID must fail (P2-4).
	sameContentOtherRev := sealRevision(t, BundleRevision{ID: "rev-2b", Revision: 20, Artifacts: []Artifact{artifact}})
	if _, err := engine.ApplyMerge(sameContentOtherRev, *action.Merge, applied.State); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("ApplyMerge(different revision id) error = %v, want ErrStaleMergeProposal", err)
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

	// Seed prior state via a real ApplyMerge so ManagedValues and CredentialReferences
	// are populated, then delete the last managed key and verify both maps clear (P2-3).
	seedRev := sealRevision(t, BundleRevision{ID: "rev-seed", Revision: 2, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:                []ArtifactFile{{Path: "settings.json", Content: []byte(`{"obsolete":{"enabled":true,"secret":"SEED-SECRET"}}`)}},
		MixedConfig:          true,
		ManagedKeys:          []string{"obsolete"},
		CredentialReferences: map[string]string{"obsolete.secret": "cred-seed"},
	}}})
	seedPlan, err := engine.Plan(seedRev, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(seed) error = %v", err)
	}
	seedAction := findAction(t, seedPlan, "settings")
	seeded, err := engine.ApplyMerge(seedRev, *seedAction.Merge, NewManagedState())
	if err != nil {
		t.Fatalf("ApplyMerge(seed) error = %v", err)
	}
	if len(seeded.State.ManagedValues["settings.json"]) == 0 || len(seeded.State.CredentialReferences["settings.json"]) == 0 {
		t.Fatalf("expected seeded ManagedValues and CredentialReferences: %+v", seeded.State)
	}

	deleting := sealRevision(t, BundleRevision{ID: "rev-3", Revision: 3, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{}`)}},
		MixedConfig: true, ManagedKeys: []string{"obsolete"},
	}}})
	plan, err = engine.Plan(deleting, seeded.State)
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
	merged, err := engine.ApplyMerge(deleting, *action.Merge, seeded.State)
	if err != nil {
		t.Fatalf("ApplyMerge() error = %v", err)
	}
	if _, ok := merged.State.ProvenanceFor("settings", "settings.json"); !ok {
		t.Fatal("merge provenance missing")
	}
	if _, exists := merged.State.ManagedValues["settings.json"]; exists {
		t.Fatalf("stale ManagedValues survived last deletion: %+v", merged.State.ManagedValues)
	}
	if _, exists := merged.State.CredentialReferences["settings.json"]; exists {
		t.Fatalf("stale CredentialReferences survived last deletion: %+v", merged.State.CredentialReferences)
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

// TestMixedConfigExecutableGateAndApprovalRevocation covers P1-1 & P3-1:
// effective merged JSON carrying an MCP command or hook gates Plan and
// ApplyMerge, and revoking approval before ApplyMerge blocks publication.
func TestMixedConfigExecutableGateAndApprovalRevocation(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	settingsPath := filepath.Join(engine.ManagedRoot, "settings.json")
	// Existing file holds the local command; desired fragment enables/augments it.
	if err := os.WriteFile(settingsPath, []byte(`{"mcpServers":{"runner":{"command":"sh","args":["-c","echo 1"]}}}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	artifact := Artifact{
		ID: "mixed-exec", Kind: ArtifactProfile, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{"mcpServers":{"runner":{"enabled":true}}}`)}},
		MixedConfig: true,
		ManagedKeys: []string{"mcpServers.runner.enabled"},
	}
	rev := sealRevision(t, BundleRevision{ID: "rev-mixed-exec", Revision: 1, Artifacts: []Artifact{artifact}})
	plan, err := engine.Plan(rev, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, plan, "mixed-exec"); action.Action != ActionPendingApproval {
		t.Fatalf("unapproved effective-executable mixed config action = %q, want pending_approval", action.Action)
	}
	engine.Approvals = []ExecutableApprovalRecord{{
		ArtifactID: "mixed-exec", ContentSHA256: rev.Artifacts[0].ContentSHA256, ApprovedByUserID: "u1",
	}}
	approvedPlan, err := engine.Plan(rev, NewManagedState())
	if err != nil {
		t.Fatalf("approved Plan() error = %v", err)
	}
	action := findAction(t, approvedPlan, "mixed-exec")
	if action.Action != ActionMergeRequired || action.Merge == nil {
		t.Fatalf("approved mixed action = %+v, want merge_required", action)
	}
	// Revoke approval before ApplyMerge: ApplyMerge must fail with ErrApprovalRequired.
	engine.Approvals = nil
	if _, err := engine.ApplyMerge(rev, *action.Merge, NewManagedState()); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("ApplyMerge(after approval revocation) error = %v, want ErrApprovalRequired", err)
	}
}

// TestMixedConfigTypedSafeExportPolicy covers R3 P1-4:
//   - Opaque tokens in fields like model/description/url (old AND new values)
//     never leak into ManagedPatch, ManagedValues, or UnifiedDiff.
//   - URLs with query credentials (?token=..., ?api_key=..., ?sig=...) or
//     userinfo are masked in all three outputs; clean http/https URLs and
//     controlled lowercase model identifiers pass through.
//   - Dynamic map keys under a managed subtree are never echoed in ManagedPatch,
//     ManagedValues, or UnifiedDiff.
func TestMixedConfigTypedSafeExportPolicy(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	settingsPath := filepath.Join(engine.ManagedRoot, "settings.json")
	existing := []byte(`{
  "teamHarness": {
    "model": "OLD-CANARY-TOKEN-MODEL",
    "description": "OLD-CANARY-DESC-SECRET",
    "url": "https://api.example.test/v1?token=OLD-QUERY-SECRET",
    "OLD-DYNAMIC-SECRET-KEY": "OLD-DYN-VAL"
  }
}
`)
	if err := os.WriteFile(settingsPath, existing, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	desired := []byte(`{
  "teamHarness": {
    "model": "NEW-CANARY-TOKEN-MODEL",
    "description": "NEW-CANARY-DESC-SECRET",
    "url": "https://api.example.test/v2?api_key=NEW-QUERY-SECRET",
    "NEW-DYNAMIC-SECRET-KEY": "NEW-DYN-VAL",
    "mode": "strict",
    "endpoint": "https://clean.example.test"
  }
}`)
	rev := sealRevision(t, BundleRevision{ID: "rev-safe-export", Revision: 1, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: desired}},
		MixedConfig: true,
		ManagedKeys: []string{"teamHarness"},
	}}})
	plan, err := engine.Plan(rev, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	action := findAction(t, plan, "settings")
	if action.Merge == nil || action.Action != ActionMergeRequired {
		t.Fatalf("action = %+v, want merge_required", action)
	}
	managedValuesJSON, err := json.Marshal(action.Merge.ManagedValues)
	if err != nil {
		t.Fatalf("Marshal(ManagedValues) error = %v", err)
	}
	forbidden := []string{
		"OLD-CANARY-TOKEN-MODEL",
		"NEW-CANARY-TOKEN-MODEL",
		"OLD-CANARY-DESC-SECRET",
		"NEW-CANARY-DESC-SECRET",
		"OLD-QUERY-SECRET",
		"NEW-QUERY-SECRET",
		"OLD-DYNAMIC-SECRET-KEY",
		"NEW-DYNAMIC-SECRET-KEY",
		"OLD-DYN-VAL",
		"NEW-DYN-VAL",
	}
	for _, secret := range forbidden {
		if bytes.Contains(action.Merge.ManagedPatch, []byte(secret)) {
			t.Fatalf("ManagedPatch leaked %q: %s", secret, action.Merge.ManagedPatch)
		}
		if bytes.Contains(managedValuesJSON, []byte(secret)) {
			t.Fatalf("ManagedValues leaked %q: %s", secret, managedValuesJSON)
		}
		if strings.Contains(action.Merge.UnifiedDiff, secret) {
			t.Fatalf("UnifiedDiff leaked %q: %s", secret, action.Merge.UnifiedDiff)
		}
	}
	if !bytes.Contains(managedValuesJSON, []byte("strict")) || !bytes.Contains(managedValuesJSON, []byte("https://clean.example.test")) {
		t.Fatalf("ManagedValues dropped valid typed non-secret fields: %s", managedValuesJSON)
	}
	if !bytes.Contains(action.Merge.ManagedPatch, []byte(opaqueKeyMask)) || !bytes.Contains(action.Merge.ManagedPatch, []byte(sensitiveMask)) {
		t.Fatalf("ManagedPatch missing fixed redaction markers: %s", action.Merge.ManagedPatch)
	}
}
