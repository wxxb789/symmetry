package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLinkedPathComponentsAreRejected(t *testing.T) {
	t.Parallel()
	rule := textArtifact("style", ArtifactRule, "a/b/style.md", "body")
	places := map[string]struct {
		artifact Artifact
		at       string
	}{
		"intermediate component":       {rule, "a"},
		"deeper component":             {rule, "a/b"},
		"final file component":         {rule, "a/b/style.md"},
		"final directory component":    {skillArtifact("body"), "skills/review"},
		"parent of directory artifact": {skillArtifact("body"), "skills"},
	}
	for _, kind := range linkKinds {
		for name, place := range places {
			for _, inside := range []bool{false, true} {
				where := "outside"
				if inside {
					where = "inside"
				}
				t.Run(kind+"/"+name+"/pointing "+where, func(t *testing.T) {
					t.Parallel()
					engine := newEngine(t)
					destination := t.TempDir()
					if inside {
						destination = engine.path("real")
					}
					write(t, filepath.Join(destination, "keep"), "untouched")
					if parent := filepath.Dir(engine.path(place.at)); parent != engine.ManagedRoot {
						if err := os.MkdirAll(parent, 0o700); err != nil {
							t.Fatal(err)
						}
					}
					link(t, kind, destination, engine.path(place.at))
					before := tree(t, destination)

					revision := sealed(t, "rev-1", 1, place.artifact)
					if _, err := engine.Plan(revision, NewManagedState()); !errors.Is(err, ErrUnsafePath) {
						t.Errorf("Plan error = %v, want ErrUnsafePath", err)
					}
					assertSameTree(t, before, tree(t, destination))
				})
			}
		}
		t.Run(kind+"/bundle cache directory", func(t *testing.T) {
			t.Parallel()
			engine := newEngine(t)
			outside := t.TempDir()
			if err := os.Mkdir(engine.BundleRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			link(t, kind, outside, filepath.Join(engine.BundleRoot, bundleManifestsDir))
			if _, err := engine.Stage(sealed(t, "rev-1", 1, rule)); !errors.Is(err, ErrUnsafePath) {
				t.Errorf("Stage error = %v, want ErrUnsafePath", err)
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Errorf("wrote through the link: %v, %v", entries, err)
			}
		})
	}
}

// Once the parent is opened, swapping an ancestor cannot redirect publication:
// POSIX keeps writing into the original directory, Windows refuses the swap.
func TestPublicationStaysAnchoredWhenAncestorIsExchanged(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	if err := os.MkdirAll(engine.path("a/b"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(engine.ManagedRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	parent, base, err := openNonReparseParent(root, "a/b/file", false)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()

	moveErr := os.Rename(engine.path("a"), engine.path("moved"))
	landed := "a/b/file"
	if runtime.GOOS == "windows" {
		if moveErr == nil {
			t.Fatal("ancestor rename succeeded while the parent handle was open")
		}
	} else {
		if moveErr != nil {
			t.Fatal(moveErr)
		}
		if err := os.MkdirAll(engine.path("a/b"), 0o700); err != nil {
			t.Fatal(err)
		}
		landed = "moved/b/file"
	}
	if err := createExclusiveFileAtomically(parent, base, []byte("body"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertContent(t, engine.path(landed), "body")
	if runtime.GOOS != "windows" {
		assertAbsent(t, engine.path("a/b/file"))
	}
}
