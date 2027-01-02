package harnesssync

import (
	"errors"
	"path/filepath"
	"testing"
)

// assertEntryRefused plants a special entry at each place a managed or staged
// tree is read and expects a refusal, never a blocking open.
func assertEntryRefused(t *testing.T, plant func(t *testing.T, path string)) {
	t.Helper()
	artifacts := []Artifact{skillArtifact("body"), textArtifact("style", ArtifactRule, "style.md", "rule")}
	managed := map[string]string{
		"owned file":              "style.md",
		"inside owned directory":  "skills/review/planted",
		"directory receipt":       "skills/review/" + provenanceFileName,
		"file of owned directory": "skills/review/SKILL.md",
	}
	for name, at := range managed {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			engine := newEngine(t)
			revision := sealed(t, "rev-1", 1, artifacts...)
			state := mustApply(t, engine, revision, NewManagedState())
			remove(t, engine.path(at))
			plant(t, engine.path(at))
			if _, err := engine.Plan(revision, state); !errors.Is(err, ErrUnsafePath) {
				t.Errorf("Plan error = %v, want ErrUnsafePath", err)
			}
			if _, err := engine.Drift(revision, state); !errors.Is(err, ErrUnsafePath) {
				t.Errorf("Drift error = %v, want ErrUnsafePath", err)
			}
		})
	}
	for _, at := range []string{"manifest.json", "artifacts/style/style.md", "artifacts/style/planted"} {
		t.Run("staged "+at, func(t *testing.T) {
			t.Parallel()
			engine := newEngine(t)
			revision := sealed(t, "rev-1", 1, artifacts...)
			staged, err := engine.Stage(revision)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(staged.Root, filepath.FromSlash(at))
			remove(t, path)
			plant(t, path)
			if err := VerifyStagedBundle(engine.BundleRoot, revision); !errors.Is(err, ErrBundleIntegrity) {
				t.Errorf("verify error = %v, want ErrBundleIntegrity", err)
			}
		})
	}
}

func TestLinksInsideManagedTreesAreRefused(t *testing.T) {
	t.Parallel()
	for _, kind := range linkKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			assertEntryRefused(t, func(t *testing.T, path string) { link(t, kind, t.TempDir(), path) })
		})
	}
}
