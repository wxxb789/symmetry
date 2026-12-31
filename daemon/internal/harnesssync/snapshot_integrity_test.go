package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFreezeForRunKeepsOneImmutableSnapshotPerRevision(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	snapshots := t.TempDir()
	freeze := func(id string, body string) string {
		t.Helper()
		directory, err := engine.FreezeForRun(sealed(t, id, 1, skillArtifact(body)), snapshots)
		if err != nil {
			t.Fatalf("FreezeForRun(%s): %v", id, err)
		}
		return filepath.FromSlash(directory)
	}
	first := freeze("rev-a", "one")
	before := tree(t, first)
	if again := freeze("rev-a", "one"); again != first {
		t.Fatalf("refreeze moved the snapshot: %s != %s", again, first)
	}
	seen := map[string]string{}
	for name, directory := range map[string]string{
		"first":             first,
		"identical content": freeze("rev-b", "one"),
		"case-only id":      freeze("REV-A", "one"),
		"changed content":   freeze("rev-c", "two"),
	} {
		info, err := os.Stat(directory)
		if err != nil {
			t.Fatal(err)
		}
		for other, previous := range seen {
			previousInfo, err := os.Stat(previous)
			if err != nil || os.SameFile(info, previousInfo) {
				t.Fatalf("%s and %s share a snapshot (%v)", name, other, err)
			}
		}
		seen[name] = directory
	}
	assertSameTree(t, before, tree(t, first))
}

func TestModifiedSnapshotOrCacheIsRejected(t *testing.T) {
	t.Parallel()
	for name, tamper := range map[string]func(*testing.T, string){
		"content":    func(t *testing.T, dir string) { write(t, filepath.Join(dir, "artifacts/review/SKILL.md"), "evil") },
		"extra file": func(t *testing.T, dir string) { write(t, filepath.Join(dir, "artifacts/review/extra"), "evil") },
		"missing":    func(t *testing.T, dir string) { remove(t, filepath.Join(dir, "artifacts/review/SKILL.md")) },
		"manifest":   func(t *testing.T, dir string) { write(t, filepath.Join(dir, "manifest.json"), "{}") },
		"mode": func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "artifacts/review/SKILL.md"), 0o400); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			engine := newEngine(t)
			revision := sealed(t, "rev-1", 1, skillArtifact("body"))
			snapshots := t.TempDir()
			snapshot, err := engine.FreezeForRun(revision, snapshots)
			if err != nil {
				t.Fatal(err)
			}
			if err := VerifyStagedBundle(engine.BundleRoot, revision); err != nil {
				t.Fatalf("pristine cache: %v", err)
			}
			staged, err := engine.Stage(revision)
			if err != nil {
				t.Fatal(err)
			}

			tamper(t, filepath.FromSlash(snapshot))
			if _, err := engine.FreezeForRun(revision, snapshots); !errors.Is(err, ErrBundleIntegrity) {
				t.Errorf("refreeze error = %v, want ErrBundleIntegrity", err)
			}
			tamper(t, filepath.FromSlash(staged.Root))
			if _, err := engine.Stage(revision); !errors.Is(err, ErrBundleIntegrity) {
				t.Errorf("restage error = %v, want ErrBundleIntegrity", err)
			}
			if err := VerifyStagedBundle(engine.BundleRoot, revision); !errors.Is(err, ErrBundleIntegrity) {
				t.Errorf("VerifyStagedBundle error = %v, want ErrBundleIntegrity", err)
			}
		})
	}
}
