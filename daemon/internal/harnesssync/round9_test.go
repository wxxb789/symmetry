package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestReplayRestoresCapturedSymlink covers R9 P2-2:
// If a symlink (or Windows directory junction) is substituted at the live target
// during staging, captured by the first rename into the private backup slot,
// and interrupted before immediate mismatch rollback completes, replay MUST
// restore the captured link via an opaque no-replace rename when valid
// transaction evidence exists (matching receipt + staged slot + vacant target),
// NEVER following the link, NEVER opening it as a directory, and NEVER
// recursively deleting it or its target.
func TestReplayRestoresCapturedSymlink(t *testing.T) {
	t.Run("crash_after_capturing_symlink_restores_on_replay_without_touching_target", func(t *testing.T) {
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

		outsideDir := filepath.Join(t.TempDir(), "outside-target")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("MkdirAll(outsideDir) error = %v", err)
		}
		sentinelFile := filepath.Join(outsideDir, "SENTINEL.txt")
		if err := os.WriteFile(sentinelFile, []byte("must-never-be-deleted\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(sentinel) error = %v", err)
		}

		targetPath := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
		movedOriginal := filepath.Join(t.TempDir(), "orig-dir")
		simCrash := errors.New("simulated crash right after capturing symlink")
		linkSkipped := false
		engine.swapHook = func(stage string) error {
			switch stage {
			case "before_first_rename":
				if err := os.Rename(targetPath, movedOriginal); err != nil {
					return err
				}
				if err := createLink(t, outsideDir, targetPath); err != nil {
					linkSkipped = true
					return err
				}
				return nil
			case "after_first_rename":
				return simCrash
			}
			return nil
		}
		defer func() { engine.swapHook = nil }()

		if _, err := engine.Apply(v2, plan2, res1.State); linkSkipped {
			t.Skip("platform does not permit directory symlinks or junctions")
		} else if !errors.Is(err, simCrash) {
			t.Fatalf("Apply(crash after capturing symlink) error = %v, want %v", err, simCrash)
		}
		engine.swapHook = nil

		// Live target is currently absent; the captured symlink sits in the
		// private backup slot. Replay MUST restore it opaquely via no-replace
		// rename, remove the receipt + staged slot, and leave outsideDir intact.
		if err := engine.ReconcileInterruptedSwaps(v2); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(captured symlink) error = %v", err)
		}

		root, err := engine.managedRoot()
		if err != nil {
			t.Fatalf("managedRoot() error = %v", err)
		}
		defer root.Close()
		parentRoot, baseName, err := openNonReparseParent(root, "skills/team--alpha", false)
		if err != nil {
			t.Fatalf("openNonReparseParent() error = %v", err)
		}
		defer parentRoot.Close()
		info, err := parentRoot.Lstat(baseName)
		if err != nil {
			t.Fatalf("Lstat(restored link) error = %v", err)
		}
		reparse, rErr := isPlatformReparsePoint(parentRoot, baseName)
		if info.Mode()&os.ModeSymlink == 0 && (rErr != nil || !reparse) {
			t.Fatalf("restored target is not a symlink or reparse point (mode=%v, reparse=%v, err=%v)", info.Mode(), reparse, rErr)
		}
		got, err := os.ReadFile(sentinelFile)
		if err != nil || string(got) != "must-never-be-deleted\n" {
			t.Fatalf("outside link target was modified or deleted: got %q (err %v)", got, err)
		}

		txnRoot, exists, err := openTxnRootIfExists(root)
		if err != nil || !exists {
			t.Fatalf("openTxnRootIfExists() = (%v, %v)", exists, err)
		}
		defer txnRoot.Close()
		if _, err := txnRoot.Lstat(txnReceiptName("skills/team--alpha")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("swap receipt remained after restoring captured symlink: err = %v", err)
		}
	})

	t.Run("captured_symlink_preserved_during_live_collision_then_restored", func(t *testing.T) {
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

		outsideDir := filepath.Join(t.TempDir(), "outside-target-2")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("MkdirAll(outsideDir) error = %v", err)
		}
		sentinelFile := filepath.Join(outsideDir, "SENTINEL2.txt")
		if err := os.WriteFile(sentinelFile, []byte("still-here\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(sentinel) error = %v", err)
		}

		targetPath := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
		movedOriginal := filepath.Join(t.TempDir(), "orig-dir-2")
		linkSkipped := false
		engine.swapHook = func(stage string) error {
			switch stage {
			case "before_first_rename":
				if err := os.Rename(targetPath, movedOriginal); err != nil {
					return err
				}
				if err := createLink(t, outsideDir, targetPath); err != nil {
					linkSkipped = true
					return err
				}
				return nil
			case "after_first_rename":
				// Drop a live blocker so synchronous mismatch rollback fails.
				return os.WriteFile(targetPath, []byte("live-blocker\n"), 0o600)
			}
			return nil
		}
		defer func() { engine.swapHook = nil }()

		if _, err := engine.Apply(v2, plan2, res1.State); linkSkipped {
			t.Skip("platform does not permit directory symlinks or junctions")
		} else if !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("Apply(blocked symlink rollback) error = %v, want ErrUnmanagedCollision", err)
		}
		engine.swapHook = nil

		// While live blocker exists, replay MUST preserve the captured link
		// and return ErrUnmanagedCollision (never deleting the link or target).
		if err := engine.ReconcileInterruptedSwaps(v2); !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("ReconcileInterruptedSwaps(with live blocker) error = %v, want ErrUnmanagedCollision", err)
		}
		// Remove blocker, then replay MUST restore the captured link cleanly.
		if err := os.Remove(targetPath); err != nil {
			t.Fatalf("Remove(blocker) error = %v", err)
		}
		if err := engine.ReconcileInterruptedSwaps(v2); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(after clearing blocker) error = %v", err)
		}
		got, err := os.ReadFile(sentinelFile)
		if err != nil || string(got) != "still-here\n" {
			t.Fatalf("outside link target was modified or deleted: got %q (err %v)", got, err)
		}
	})

	t.Run("second_crash_after_opaque_link_restore_retires_receipt_and_stage_cleanly", func(t *testing.T) {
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

		outsideDir := filepath.Join(t.TempDir(), "outside-target-3")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("MkdirAll(outsideDir) error = %v", err)
		}
		sentinelFile := filepath.Join(outsideDir, "SENTINEL3.txt")
		if err := os.WriteFile(sentinelFile, []byte("untouched-after-second-crash\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(sentinel) error = %v", err)
		}

		targetPath := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
		movedOriginal := filepath.Join(t.TempDir(), "orig-dir-3")
		simCrash := errors.New("simulated crash right after capturing symlink")
		linkSkipped := false
		engine.swapHook = func(stage string) error {
			switch stage {
			case "before_first_rename":
				if err := os.Rename(targetPath, movedOriginal); err != nil {
					return err
				}
				if err := createLink(t, outsideDir, targetPath); err != nil {
					linkSkipped = true
					return err
				}
				return nil
			case "after_first_rename":
				return simCrash
			}
			return nil
		}
		defer func() { engine.swapHook = nil }()

		if _, err := engine.Apply(v2, plan2, res1.State); linkSkipped {
			t.Skip("platform does not permit directory symlinks or junctions")
		} else if !errors.Is(err, simCrash) {
			t.Fatalf("Apply(crash after capturing symlink) error = %v, want %v", err, simCrash)
		}
		engine.swapHook = nil

		// Simulate the exact post-restore crash state: opaque no-replace
		// restore has reinstated the live link and removed the backup slot,
		// while the transaction-private staged slot and swap receipt remain.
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
		receipt, ok, err := readSwapReceipt(txnRoot, "skills/team--alpha")
		if err != nil || !ok {
			t.Fatalf("readSwapReceipt() = (%v, %v)", ok, err)
		}
		parentRoot, baseName, err := openNonReparseParent(root, "skills/team--alpha", false)
		if err != nil {
			t.Fatalf("openNonReparseParent() error = %v", err)
		}
		defer parentRoot.Close()
		backupName := txnBackupName("skills/team--alpha", receipt.TxnID)
		stagedName := txnStagedName("skills/team--alpha", receipt.TxnID)
		if err := renameNoReplaceBetweenRoots(txnRoot, backupName, parentRoot, baseName); err != nil {
			t.Fatalf("renameNoReplaceBetweenRoots(simulate opaque restore) error = %v", err)
		}

		// Second replay MUST finish retiring transaction-private stage + receipt
		// cleanly without returning ErrUnsafePath or touching the live link.
		if err := engine.ReconcileInterruptedSwaps(v2); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(after second crash post-restore) error = %v", err)
		}

		if _, err := txnRoot.Lstat(txnReceiptName("skills/team--alpha")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("swap receipt remained after post-restore replay: err = %v", err)
		}
		if _, err := txnRoot.Lstat(stagedName); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged slot remained after post-restore replay: err = %v", err)
		}
		info, err := parentRoot.Lstat(baseName)
		if err != nil {
			t.Fatalf("Lstat(restored link) error = %v", err)
		}
		reparse, rErr := isPlatformReparsePoint(parentRoot, baseName)
		if info.Mode()&os.ModeSymlink == 0 && (rErr != nil || !reparse) {
			t.Fatalf("restored target is no longer a symlink or reparse point (mode=%v, reparse=%v, err=%v)", info.Mode(), reparse, rErr)
		}
		got, err := os.ReadFile(sentinelFile)
		if err != nil || string(got) != "untouched-after-second-crash\n" {
			t.Fatalf("outside link target was modified or deleted: got %q (err %v)", got, err)
		}
		// Apply's own live-path guard MUST still reject the live symlink/reparse point.
		if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("Apply(live restored symlink) error = %v, want ErrUnsafePath", err)
		}
	})
}
