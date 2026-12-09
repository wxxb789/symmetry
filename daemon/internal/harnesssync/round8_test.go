package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestSwapBindsOldIdentityAtPlanDerivation covers R8 P1-2:
// Apply must capture the approved old directory's ExpectedOldFSIdentity ONCE
// during plan derivation (and keep that handle live through the captured-slot
// comparison) rather than sampling it late after staging. If a distinct copied
// directory carrying verbatim copied provenance replaces the live target right
// AFTER plan derivation (before staging/publish), Apply MUST reject the swap
// with ErrUnmanagedCollision and preserve the replacement's user file.
func TestSwapBindsOldIdentityAtPlanDerivation(t *testing.T) {
	engine, _ := testEngine(t)
	v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}}})
	plan1, err := engine.Plan(v1, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(v1) error = %v", err)
	}
	res1, err := engine.Apply(v1, plan1, NewManagedState())
	if err != nil {
		t.Fatalf("Apply(v1) error = %v", err)
	}

	v2 := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 2, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v2\n")}},
	}}})
	plan2, err := engine.Plan(v2, res1.State)
	if err != nil {
		t.Fatalf("Plan(v2) error = %v", err)
	}

	targetDir := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
	oldProvBytes, err := os.ReadFile(filepath.Join(targetDir, provenanceFileName))
	if err != nil {
		t.Fatalf("ReadFile(old prov) error = %v", err)
	}
	movedOriginal := filepath.Join(t.TempDir(), "original-moved-aside")
	userFile := filepath.Join(targetDir, "POST_PLAN_USER_FILE.txt")

	// Inject replacement RIGHT AFTER plan derivation, before writeArtifactDirectory
	// stages files or builds the swap receipt.
	engine.afterPlanDeriveHook = func() error {
		if err := os.Rename(targetDir, movedOriginal); err != nil {
			return err
		}
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(targetDir, provenanceFileName), oldProvBytes, 0o644); err != nil {
			return err
		}
		return os.WriteFile(userFile, []byte("post-plan-replacement-data\n"), 0o600)
	}
	defer func() { engine.afterPlanDeriveHook = nil }()

	if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("Apply(copied replacement after plan derivation) error = %v, want ErrUnmanagedCollision", err)
	}
	got, err := os.ReadFile(userFile)
	if err != nil || string(got) != "post-plan-replacement-data\n" {
		t.Fatalf("post-plan replacement user file was lost: got %q (err %v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged v2 SKILL.md was unexpectedly published over post-plan replacement: err = %v", err)
	}
}

// TestReplayRestoresCapturedRegularFile covers R8 P2-1:
// If an unmanaged regular file races in at a directory target just before the
// first rename, gets captured into the private backup slot, and the daemon
// crashes before immediate mismatch rollback runs, replay recovery MUST
// restore that captured regular file no-replace back to the live target (rather
// than failing with ErrUnsafePath), preserve it if a live collision temporarily
// blocks restoration, and never delete it.
func TestReplayRestoresCapturedRegularFile(t *testing.T) {
	t.Run("crash_after_capturing_regular_file_restores_on_replay", func(t *testing.T) {
		engine, _ := testEngine(t)
		v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
			ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
			Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
		}}})
		plan1, err := engine.Plan(v1, NewManagedState())
		if err != nil {
			t.Fatalf("Plan(v1) error = %v", err)
		}
		res1, err := engine.Apply(v1, plan1, NewManagedState())
		if err != nil {
			t.Fatalf("Apply(v1) error = %v", err)
		}

		v2 := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 2, Artifacts: []Artifact{{
			ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
			Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v2\n")}},
		}}})
		plan2, err := engine.Plan(v2, res1.State)
		if err != nil {
			t.Fatalf("Plan(v2) error = %v", err)
		}

		targetPath := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
		movedOriginal := filepath.Join(t.TempDir(), "orig-dir")
		simCrash := errors.New("simulated crash right after capturing regular file")
		engine.swapHook = func(stage string) error {
			switch stage {
			case "before_first_rename":
				// Move the approved directory aside (cannot delete while live
				// handle is held on Windows, and moving aside cleanly simulates
				// an external rename + regular file creation at the target).
				if err := os.Rename(targetPath, movedOriginal); err != nil {
					return err
				}
				return os.WriteFile(targetPath, []byte("precious-user-regular-file\n"), 0o600)
			case "after_first_rename":
				return simCrash
			}
			return nil
		}
		defer func() { engine.swapHook = nil }()

		if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, simCrash) {
			t.Fatalf("Apply(crash after capturing regular file) error = %v, want %v", err, simCrash)
		}
		engine.swapHook = nil

		// Target is currently absent because the regular file sits in the
		// private backup slot. Replay MUST restore the regular file cleanly!
		if err := engine.ReconcileInterruptedSwaps(v2); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(captured regular file) error = %v", err)
		}
		info, err := os.Lstat(targetPath)
		if err != nil {
			t.Fatalf("Lstat(restored regular file) error = %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("restored target mode = %v, want regular file", info.Mode())
		}
		got, err := os.ReadFile(targetPath)
		if err != nil || string(got) != "precious-user-regular-file\n" {
			t.Fatalf("restored regular file contents = %q (err %v), want %q", got, err, "precious-user-regular-file\n")
		}
		// Swap receipt must be cleaned up after successful replay.
		root, err := engine.managedRoot()
		if err != nil {
			t.Fatalf("managedRoot() error = %v", err)
		}
		defer root.Close()
		txnRoot, exists, err := openTxnRootIfExists(root)
		if err != nil || !exists {
			t.Fatalf("openTxnRootIfExists() = (%v, %v)", exists, err)
		}
		defer txnRoot.Close()
		if _, err := txnRoot.Lstat(txnReceiptName("skills/team--alpha")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("swap receipt remained after restoring captured regular file: err = %v", err)
		}
	})

	t.Run("captured_regular_file_preserved_during_live_collision_then_restored", func(t *testing.T) {
		engine, _ := testEngine(t)
		v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
			ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
			Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
		}}})
		plan1, err := engine.Plan(v1, NewManagedState())
		if err != nil {
			t.Fatalf("Plan(v1) error = %v", err)
		}
		res1, err := engine.Apply(v1, plan1, NewManagedState())
		if err != nil {
			t.Fatalf("Apply(v1) error = %v", err)
		}

		v2 := sealRevision(t, BundleRevision{ID: "rev-2", Revision: 2, Artifacts: []Artifact{{
			ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
			Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v2\n")}},
		}}})
		plan2, err := engine.Plan(v2, res1.State)
		if err != nil {
			t.Fatalf("Plan(v2) error = %v", err)
		}

		targetPath := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
		movedOriginal := filepath.Join(t.TempDir(), "orig-dir-2")
		engine.swapHook = func(stage string) error {
			switch stage {
			case "before_first_rename":
				if err := os.Rename(targetPath, movedOriginal); err != nil {
					return err
				}
				return os.WriteFile(targetPath, []byte("regular-file-survives-collision\n"), 0o600)
			case "after_first_rename":
				// Drop a live blocker so synchronous mismatch rollback fails.
				return os.WriteFile(targetPath, []byte("live-blocker\n"), 0o600)
			}
			return nil
		}
		defer func() { engine.swapHook = nil }()

		if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("Apply(blocked regular-file rollback) error = %v, want ErrUnmanagedCollision", err)
		}
		engine.swapHook = nil

		// While live blocker exists, replay MUST preserve the captured file and
		// return ErrUnmanagedCollision (not ErrUnsafePath, and never delete it).
		if err := engine.ReconcileInterruptedSwaps(v2); !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("ReconcileInterruptedSwaps(with live blocker) error = %v, want ErrUnmanagedCollision", err)
		}
		// Remove blocker, then replay MUST restore the captured regular file.
		if err := os.Remove(targetPath); err != nil {
			t.Fatalf("Remove(blocker) error = %v", err)
		}
		if err := engine.ReconcileInterruptedSwaps(v2); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(after clearing blocker) error = %v", err)
		}
		got, err := os.ReadFile(targetPath)
		if err != nil || string(got) != "regular-file-survives-collision\n" {
			t.Fatalf("restored regular file contents = %q (err %v), want %q", got, err, "regular-file-survives-collision\n")
		}
	})
}
