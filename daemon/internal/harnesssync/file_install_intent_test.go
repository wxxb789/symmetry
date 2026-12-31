package harnesssync

import (
	"os"
	"path/filepath"
	"testing"
)

func intents(t *testing.T, engine *Engine) int {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(engine.path(txnNamespaceDir), fileIntentPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return len(found)
}

func reconcile(t *testing.T, engine *Engine, state ManagedState) ManagedState {
	t.Helper()
	next, err := engine.ReconcileInterruptedFileInstalls(state)
	if err != nil {
		t.Fatalf("ReconcileInterruptedFileInstalls: %v", err)
	}
	return next
}

// Apply publishes the file, then the daemon dies before saving the state.
func TestInterruptedFileInstallIsAdopted(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	revision := sealed(t, "rev-1", 1, textArtifact("style", ArtifactRule, "style.md", "rule"))
	saved := NewManagedState()
	mustApply(t, engine, revision, saved)
	assertActions(t, mustPlan(t, engine, revision, saved), ActionConflict)

	adopted := reconcile(t, engine, saved)
	assertActions(t, mustPlan(t, engine, revision, adopted), ActionNoop)
	if len(saved.Entries) != 0 {
		t.Fatal("reconciliation mutated its input")
	}
	// The intent survives until a saved state records the projection.
	if intents(t, engine) != 1 {
		t.Fatal("intent was retired before the state was saved")
	}
	result, err := engine.Apply(revision, mustPlan(t, engine, revision, adopted), saved)
	if err != nil {
		t.Fatalf("Apply with the old state: %v", err)
	}
	reconcile(t, engine, result.State)
	if intents(t, engine) != 0 {
		t.Fatal("recorded intent was not retired")
	}
}

func TestMismatchedIntentIsDiscarded(t *testing.T) {
	t.Parallel()
	for name, diverge := range map[string]func(*testing.T, string){
		"content": func(t *testing.T, path string) { write(t, path, "user") },
		"mode": func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o444); err != nil {
				t.Fatal(err)
			}
		},
		"removed": func(t *testing.T, path string) { remove(t, path) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			engine := newEngine(t)
			revision := sealed(t, "rev-1", 1, textArtifact("style", ArtifactRule, "style.md", "rule"))
			mustApply(t, engine, revision, NewManagedState())
			diverge(t, engine.path("style.md"))
			if adopted := reconcile(t, engine, NewManagedState()); len(adopted.Entries) != 0 || intents(t, engine) != 0 {
				t.Fatalf("adopted %v with %d intents left", adopted.Entries, intents(t, engine))
			}
		})
	}
}
