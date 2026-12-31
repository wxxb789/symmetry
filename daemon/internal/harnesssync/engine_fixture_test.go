package harnesssync

import (
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// newEngine returns an engine over its own managed root and bundle cache.
func newEngine(t *testing.T) *Engine {
	t.Helper()
	root := t.TempDir()
	managed := filepath.Join(root, "managed")
	if err := os.Mkdir(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	return &Engine{
		ManagedRoot: managed,
		BundleRoot:  filepath.Join(root, "cache"),
		Now:         func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
	}
}

// textArtifact is a team artifact carrying one 0644 file named after its target.
func textArtifact(id string, kind ArtifactKind, target, content string) Artifact {
	return Artifact{
		ID: id, Kind: kind, Scope: "team", TargetPath: target,
		Files: []ArtifactFile{{Path: filepath.Base(target), Content: []byte(content)}},
	}
}

func skillArtifact(content string) Artifact {
	return Artifact{
		ID: "review", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/review",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte(content)}},
	}
}

func sealed(t *testing.T, id string, number int64, artifacts ...Artifact) BundleRevision {
	t.Helper()
	// Sealing normalises slices in place, and parallel tests share artifacts.
	revision := cloneRevision(BundleRevision{ID: id, Revision: number, Artifacts: artifacts})
	if err := SealBundle(&revision); err != nil {
		t.Fatalf("SealBundle: %v", err)
	}
	return revision
}

func approve(engine *Engine, revision BundleRevision) {
	for _, artifact := range revision.Artifacts {
		engine.Approvals = append(engine.Approvals, ExecutableApprovalRecord{
			ArtifactID: artifact.ID, ContentSHA256: artifact.ContentSHA256,
		})
	}
}

func mustPlan(t *testing.T, engine *Engine, revision BundleRevision, state ManagedState) SyncPlan {
	t.Helper()
	plan, err := engine.Plan(revision, state)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return plan
}

// mustApply plans and applies revision and returns the resulting state.
func mustApply(t *testing.T, engine *Engine, revision BundleRevision, state ManagedState) ManagedState {
	t.Helper()
	result, err := engine.Apply(revision, mustPlan(t, engine, revision, state), state)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return result.State
}

func actionFor(t *testing.T, plan SyncPlan, id string) PlanAction {
	t.Helper()
	for _, action := range plan.Actions {
		if action.ArtifactID == id {
			return action
		}
	}
	t.Fatalf("plan has no action for %q", id)
	return PlanAction{}
}

func assertActions(t *testing.T, plan SyncPlan, want ActionKind) {
	t.Helper()
	for _, action := range plan.Actions {
		if action.Action != want {
			t.Fatalf("artifact %q plans %s (%s), want %s", action.ArtifactID, action.Action, action.Reason, want)
		}
	}
}

func (engine *Engine) path(relative string) string {
	return filepath.Join(engine.ManagedRoot, filepath.FromSlash(relative))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	if got := read(t, path); got != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s must not exist (Lstat error = %v)", path, err)
	}
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// tree lists every entry below root with the content of regular files, so two
// snapshots are equal only if nothing was created, removed or rewritten.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		value := entry.Type().String()
		if entry.Type().IsRegular() {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value = string(content)
		}
		entries[filepath.ToSlash(relative)] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// linkKinds are the ways one directory entry can redirect to another.
var linkKinds = []string{"symlink", "junction"}

// link creates link pointing at the directory target, skipping the test where
// the platform or account cannot create that kind of link.
func link(t *testing.T, kind, target, link string) {
	t.Helper()
	switch {
	case kind == "symlink":
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks are not permitted here: %v", err)
		}
	case runtime.GOOS != "windows":
		t.Skip("junctions exist only on Windows")
	default:
		output, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J: %v: %s", err, strings.TrimSpace(string(output)))
		}
	}
}

func assertSameTree(t *testing.T, want, got map[string]string) {
	t.Helper()
	if !maps.Equal(want, got) {
		t.Fatalf("tree changed:\nbefore %q\nafter  %q", want, got)
	}
}
