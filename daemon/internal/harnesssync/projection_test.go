package harnesssync

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func TestApplyProjectsBundleThenPlansNoop(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	revision := sealed(t, "rev-1", 7, skillArtifact("skill body"), textArtifact("style", ArtifactRule, "rules/style.md", "rule body"))
	state := mustApply(t, engine, revision, NewManagedState())

	assertContent(t, engine.path("skills/review/SKILL.md"), "skill body")
	assertContent(t, engine.path("rules/style.md"), "rule body")
	var receipt ProvenanceEntry
	if err := json.Unmarshal([]byte(read(t, engine.path("skills/review/"+provenanceFileName))), &receipt); err != nil {
		t.Fatal(err)
	}
	entry, ok := state.ProvenanceFor("review", "skills/review")
	if !ok || receipt != entry {
		t.Fatalf("receipt %+v does not match recorded provenance %+v", receipt, entry)
	}
	if got, want := entry.Summary(), "received from bundle revision v7, scope team"; got != want {
		t.Fatalf("Summary() = %q, want %q", got, want)
	}
	assertActions(t, mustPlan(t, engine, revision, state), ActionNoop)
	report, err := engine.Drift(revision, state)
	if err != nil || !report.Clean() || len(report.Provenance) != 2 {
		t.Fatalf("Drift = %+v, %v; want clean with two provenance entries", report, err)
	}
}

func TestApplyRejectsStaleOrTamperedPlan(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	artifact := textArtifact("style", ArtifactRule, "rules/style.md", "body")
	revision := sealed(t, "rev-1", 1, artifact)
	for name, mutate := range map[string]func(*SyncPlan){
		"action":   func(plan *SyncPlan) { plan.Actions[0].Action = ActionUpdate },
		"target":   func(plan *SyncPlan) { plan.Actions[0].TargetPath = engine.path("elsewhere") },
		"digest":   func(plan *SyncPlan) { plan.Actions[0].ContentSHA256 = "" },
		"dropped":  func(plan *SyncPlan) { plan.Actions = nil },
		"revision": func(plan *SyncPlan) { *plan = mustPlan(t, engine, sealed(t, "rev-2", 1, artifact), NewManagedState()) },
	} {
		plan := mustPlan(t, engine, revision, NewManagedState())
		mutate(&plan)
		if _, err := engine.Apply(revision, plan, NewManagedState()); !errors.Is(err, ErrStalePlan) {
			t.Errorf("%s: Apply error = %v, want ErrStalePlan", name, err)
		}
		assertAbsent(t, engine.path("rules"))
	}
}

func TestUnmanagedEntriesAreNeverOverwritten(t *testing.T) {
	t.Parallel()
	rule := textArtifact("style", ArtifactRule, "rules/style.md", "body")
	for name, test := range map[string]struct {
		artifact Artifact
		occupy   func(*testing.T, *Engine)
	}{
		"file with identical bytes": {rule, func(t *testing.T, e *Engine) { write(t, e.path("rules/style.md"), "body") }},
		"directory at file target":  {rule, func(t *testing.T, e *Engine) { write(t, e.path("rules/style.md/own"), "user") }},
		"populated directory":       {skillArtifact("body"), func(t *testing.T, e *Engine) { write(t, e.path("skills/review/SKILL.md"), "body") }},
		"empty directory": {skillArtifact("body"), func(t *testing.T, e *Engine) {
			if err := os.MkdirAll(e.path("skills/review"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		"file at directory target": {skillArtifact("body"), func(t *testing.T, e *Engine) { write(t, e.path("skills/review"), "user") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			engine := newEngine(t)
			test.occupy(t, engine)
			before := tree(t, engine.ManagedRoot)
			revision := sealed(t, "rev-1", 1, test.artifact)
			plan := mustPlan(t, engine, revision, NewManagedState())
			assertActions(t, plan, ActionConflict)
			result, err := engine.Apply(revision, plan, NewManagedState())
			if err != nil || len(result.Skipped) != 1 || len(result.State.Entries) != 0 {
				t.Fatalf("Apply = %+v, %v; want the artifact skipped", result, err)
			}
			assertSameTree(t, before, tree(t, engine.ManagedRoot))
		})
	}
}
