package harnesssync

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

func assertDrift(t *testing.T, engine *Engine, revision BundleRevision, state ManagedState, want DriftReport) {
	t.Helper()
	got, err := engine.Drift(revision, state)
	if err != nil {
		t.Fatalf("Drift: %v", err)
	}
	for name, lists := range map[string][2][]string{
		"Missing":   {got.Missing, want.Missing},
		"Modified":  {got.Modified, want.Modified},
		"Untracked": {got.Untracked, want.Untracked},
	} {
		if !slices.Equal(lists[0], lists[1]) {
			t.Fatalf("%s = %v, want %v", name, lists[0], lists[1])
		}
	}
}

func TestDriftCategories(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	skill := skillArtifact("body")
	rule := textArtifact("style", ArtifactRule, "style.md", "rule")
	revision := sealed(t, "rev-1", 1, skill, rule)
	state := mustApply(t, engine, revision, NewManagedState())

	write(t, engine.path("style.md"), "edited")
	write(t, engine.path("skills/review/SKILL.md"), "edited")
	assertDrift(t, engine, revision, state, DriftReport{Modified: []string{"review", "style"}})

	remove(t, engine.path("style.md"))
	remove(t, engine.path("skills/review"))
	assertDrift(t, engine, revision, state, DriftReport{Missing: []string{"review", "style"}})

	moved := rule
	moved.TargetPath = "moved.md"
	added := textArtifact("added", ArtifactRule, "added.md", "new")
	next := sealed(t, "rev-2", 2, moved, added)
	assertDrift(t, engine, next, state, DriftReport{
		Missing:   []string{"added", "style"},
		Untracked: []string{"skills/review", "style.md"},
	})
	if entry, ok := state.ProvenanceFor("style", "moved.md"); ok {
		t.Fatalf("ProvenanceFor resolved through the stale target: %+v", entry)
	}
}

func TestDriftBindsRevisionIDAndDirectoryReceipt(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	artifacts := []Artifact{skillArtifact("body"), textArtifact("style", ArtifactRule, "style.md", "rule")}
	revision := sealed(t, "rev-1", 1, artifacts...)
	state := mustApply(t, engine, revision, NewManagedState())

	assertDrift(t, engine, sealed(t, "rev-2", 1, artifacts...), state, DriftReport{Modified: []string{"review", "style"}})
	remove(t, engine.path("skills/review/"+provenanceFileName))
	assertDrift(t, engine, revision, state, DriftReport{Modified: []string{"review"}})
}

// The write bit is the one permission every platform enforces.
func TestModeOnlyDriftIsRepaired(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	revision := sealed(t, "rev-1", 1, skillArtifact("body"), textArtifact("style", ArtifactRule, "style.md", "rule"))
	state := mustApply(t, engine, revision, NewManagedState())
	files := []string{"style.md", "skills/review/SKILL.md"}
	for _, file := range files {
		if err := os.Chmod(engine.path(file), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	assertDrift(t, engine, revision, state, DriftReport{Modified: []string{"review", "style"}})
	plan := mustPlan(t, engine, revision, state)
	assertActions(t, plan, ActionUpdate)
	if _, err := engine.Apply(revision, plan, state); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	for _, file := range files {
		info, err := os.Stat(engine.path(file))
		if err != nil || !modeEquivalent(0o644, info.Mode()) {
			t.Fatalf("%s mode = %v, %v; want 0644", file, info.Mode(), err)
		}
	}
}

func TestManagedStateCloneIsIndependent(t *testing.T) {
	t.Parallel()
	original := NewManagedState()
	original.setEntry(ProvenanceEntry{ArtifactID: "a", TargetPath: "t"})
	original.setManagedValues("t", map[string]json.RawMessage{"k": json.RawMessage(`true`)})
	original.setCredentialReferences("t", map[string]string{"k": "cred"})

	cloned := original.Clone()
	cloned.Entries["t"] = ProvenanceEntry{ArtifactID: "b"}
	cloned.ManagedValues["t"]["k"][0] = 'X'
	cloned.CredentialReferences["t"]["k"] = "other"

	if original.Entries["t"].ArtifactID != "a" || string(original.ManagedValues["t"]["k"]) != "true" ||
		original.CredentialReferences["t"]["k"] != "cred" {
		t.Fatalf("original mutated through clone: %+v", original)
	}
}
