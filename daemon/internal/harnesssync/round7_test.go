package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSwapRejectsCopiedProvenanceReplacementByFSIdentity covers R7 P1-3:
// if an editor or sync restore replaces the approved old managed directory
// with a distinct physical directory carrying a verbatim COPY of the old
// directory's provenance receipt (same revision, digest, AND SwapToken),
// verifyCapturedBackup MUST detect the filesystem-identity mismatch, refuse to
// publish the staged tree or delete the captured directory, restore the
// replacement no-replace back to the live target, and abort with
// ErrUnmanagedCollision.
func TestSwapRejectsCopiedProvenanceReplacementByFSIdentity(t *testing.T) {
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
		t.Fatalf("ReadFile(old provenance) error = %v", err)
	}

	// Replace targetDir right before the first rename with a brand-new
	// physical directory carrying a verbatim COPY of oldProvBytes plus
	// distinct user files. Keep the original directory alive in a sibling temp
	// folder so its inode/file-index cannot be recycled by the OS!
	keepOriginalAlive := filepath.Join(t.TempDir(), "original-alive")
	userFile := filepath.Join(targetDir, "USER_COPIED_TREE.txt")
	engine.swapHook = func(stage string) error {
		if stage == "before_first_rename" {
			if err := os.Rename(targetDir, keepOriginalAlive); err != nil {
				return err
			}
			if err := os.MkdirAll(targetDir, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(targetDir, provenanceFileName), oldProvBytes, 0o644); err != nil {
				return err
			}
			return os.WriteFile(userFile, []byte("precious-copied-provenance-data\n"), 0o600)
		}
		return nil
	}
	defer func() { engine.swapHook = nil }()

	if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("Apply(v2 with copied-provenance distinct physical dir) error = %v, want ErrUnmanagedCollision", err)
	}
	got, err := os.ReadFile(userFile)
	if err != nil || string(got) != "precious-copied-provenance-data\n" {
		t.Fatalf("distinct replacement directory with copied provenance was lost: got %q (err %v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged v2 SKILL.md was unexpectedly published over replacement: err = %v", err)
	}
}

// TestInterruptedMismatchRollbackIsReplayable covers R7 P2-2:
// if a replacement directory (without provenance OR with copied provenance)
// is captured into the private backup slot and the process crashes before
// verification — OR an immediate mismatch rollback is blocked by a temporary
// live collision — replay recovery MUST:
//  1. NEVER delete the captured directory while the live collision exists
//     (returning ErrUnmanagedCollision and preserving the backup), and
//  2. Restore the demonstrably transaction-captured directory no-replace back
//     to the live target once the live target path is clear, clean up staging,
//     and remove the swap receipt so subsequent Apply is unblocked.
func TestInterruptedMismatchRollbackIsReplayable(t *testing.T) {
	t.Run("crash_after_first_rename_with_unmanaged_replacement", func(t *testing.T) {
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
		simCrash := errors.New("simulated crash right after capturing replacement")
		engine.swapHook = func(stage string) error {
			switch stage {
			case "before_first_rename":
				if err := os.RemoveAll(targetDir); err != nil {
					return err
				}
				if err := os.MkdirAll(targetDir, 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(targetDir, "USER_CRASHED.txt"), []byte("survive-crash\n"), 0o600)
			case "after_first_rename":
				return simCrash
			}
			return nil
		}
		defer func() { engine.swapHook = nil }()

		if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, simCrash) {
			t.Fatalf("Apply(crash after capturing replacement) error = %v, want %v", err, simCrash)
		}
		engine.swapHook = nil

		// Live target is currently absent; replay MUST restore the captured
		// replacement directory back to targetDir and remove the stale receipt.
		if err := engine.ReconcileInterruptedSwaps(v2); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(after crash) error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(targetDir, "USER_CRASHED.txt"))
		if err != nil || string(got) != "survive-crash\n" {
			t.Fatalf("captured replacement was not restored by replay: got %q (err %v)", got, err)
		}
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
			t.Fatalf("stale swap receipt remained after replay: err = %v", err)
		}
	})

	t.Run("temporary_live_collision_blocks_immediate_rollback_then_replay_restores", func(t *testing.T) {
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
		keepOriginalAlive := filepath.Join(t.TempDir(), "orig-alive")
		oldProvBytes, err := os.ReadFile(filepath.Join(targetDir, provenanceFileName))
		if err != nil {
			t.Fatalf("ReadFile(old prov) error = %v", err)
		}
		engine.swapHook = func(stage string) error {
			switch stage {
			case "before_first_rename":
				// Swap in a distinct directory carrying copied provenance.
				if err := os.Rename(targetDir, keepOriginalAlive); err != nil {
					return err
				}
				if err := os.MkdirAll(targetDir, 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(targetDir, provenanceFileName), oldProvBytes, 0o644); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(targetDir, "CAPTURED_DATA.txt"), []byte("must-recover\n"), 0o600)
			case "after_first_rename":
				// Drop a temporary live collision so immediate mismatch rollback
				// inside publishDirectoryUpdateOwned cannot restore yet.
				if err := os.MkdirAll(targetDir, 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(targetDir, "TEMP_COLLISION.txt"), []byte("blocker\n"), 0o600)
			}
			return nil
		}
		defer func() { engine.swapHook = nil }()

		if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("Apply(blocked mismatch rollback) error = %v, want ErrUnmanagedCollision", err)
		}
		engine.swapHook = nil

		// While the live collision exists, replay MUST preserve the captured
		// backup and return ErrUnmanagedCollision (never delete it!).
		if err := engine.ReconcileInterruptedSwaps(v2); !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("ReconcileInterruptedSwaps(with live blocker) error = %v, want ErrUnmanagedCollision", err)
		}

		// Clear the temporary live collision, then replay MUST restore the
		// captured directory cleanly and remove the receipt + staged tree.
		if err := os.RemoveAll(targetDir); err != nil {
			t.Fatalf("RemoveAll(blocker) error = %v", err)
		}
		if err := engine.ReconcileInterruptedSwaps(v2); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(after clearing blocker) error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(targetDir, "CAPTURED_DATA.txt"))
		if err != nil || string(got) != "must-recover\n" {
			t.Fatalf("captured directory was not restored after clearing blocker: got %q (err %v)", got, err)
		}
		if _, err := os.Stat(filepath.Join(targetDir, "TEMP_COLLISION.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("blocker unexpectedly survived: err = %v", err)
		}
		// Verify receipt and backup/staged slots are all gone.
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
			t.Fatalf("swap receipt still exists after replay restore: err = %v", err)
		}
	})
}

// TestMixedConfigRejectsNestedPathsUnderDeclaredScalars covers R7 P2-1:
//   - CredentialReferences and ManagedKeys that descend beneath a declared
//     scalar schema field (e.g. "teamHarness.timeout.secret" or
//     "teamHarness.mode.nested") MUST be rejected during manifest validation.
//   - Direct projection and ancestor diff traversal MUST enforce scalar shape
//     even if internal helpers are invoked directly with nested paths/refs
//     beneath a scalar field.
//   - Valid exact credential substitution on a declared scalar path itself
//     (e.g. CredentialReferences["teamHarness.url"] = "cred-url") MUST remain
//     permitted.
func TestMixedConfigRejectsNestedPathsUnderDeclaredScalars(t *testing.T) {
	t.Run("validation_rejects_credential_ref_nested_under_scalar", func(t *testing.T) {
		rev := BundleRevision{
			ID: "rev-nested-ref", Revision: 1,
			Artifacts: []Artifact{{
				ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
				Files:                []ArtifactFile{{Path: "settings.json", Content: []byte(`{"teamHarness":{"timeout":{"secret":"s"}}}`)}},
				MixedConfig:          true,
				ManagedKeys:          []string{"teamHarness"},
				CredentialReferences: map[string]string{"teamHarness.timeout.secret": "cred-1"},
			}},
		}
		if err := SealBundle(&rev); !errors.Is(err, ErrShapeConflict) {
			t.Fatalf("SealBundle(ref nested under scalar) error = %v, want ErrShapeConflict", err)
		}
	})

	t.Run("validation_rejects_managed_key_nested_under_scalar", func(t *testing.T) {
		rev := BundleRevision{
			ID: "rev-nested-key", Revision: 1,
			Artifacts: []Artifact{{
				ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
				Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{"teamHarness":{"mode":{"nested":"auto"}}}`)}},
				MixedConfig: true,
				ManagedKeys: []string{"teamHarness.mode.nested"},
			}},
		}
		if err := SealBundle(&rev); !errors.Is(err, ErrShapeConflict) {
			t.Fatalf("SealBundle(managed key nested under scalar) error = %v, want ErrShapeConflict", err)
		}
	})

	t.Run("projection_and_ancestor_diff_enforce_scalar_shape_directly", func(t *testing.T) {
		doc := map[string]any{
			"teamHarness": map[string]any{
				"timeout": map[string]any{
					"secret": "raw-val",
					"nested": "auto",
				},
				"mode": map[string]any{
					"nested": "strict",
				},
			},
		}
		refs := parseRefPaths(map[string]string{
			"teamHarness.timeout.secret": "cred-nested",
		})
		// Direct projectTypedValue on teamHarness with a nested ref under
		// scalar teamHarness.timeout must NOT emit an object for timeout.
		safeOut := projectSafeValue(doc["teamHarness"], []string{"teamHarness"}, refs, nil, true)
		safeJSON, _ := json.Marshal(safeOut)
		if bytes.Contains(safeJSON, []byte("cred-nested")) || bytes.Contains(safeJSON, []byte("raw-val")) || bytes.Contains(safeJSON, []byte("strict")) {
			t.Fatalf("projectSafeValue allowed object recursion under scalar field: %s", safeJSON)
		}
		if !bytes.Contains(safeJSON, []byte(`"timeout":"[REDACTED]"`)) {
			t.Fatalf("expected scalar-shaped redaction for teamHarness.timeout, got %s", safeJSON)
		}
		durableOut, _ := projectDurableValue(doc["teamHarness"], []string{"teamHarness"}, refs, nil)
		durableJSON, _ := json.Marshal(durableOut)
		if bytes.Contains(durableJSON, []byte("cred-nested")) || bytes.Contains(durableJSON, []byte("timeout")) {
			t.Fatalf("projectDurableValue admitted wrong-shaped object under scalar field: %s", durableJSON)
		}

		// Direct ancestor diff traversal via projectManagedDocument with a
		// nested managed path under scalar teamHarness.mode must NOT descend
		// into the wrong-shaped object.
		managedPaths := parsePathSegments([]string{"teamHarness.mode.nested"})
		projectedDoc := projectManagedDocument(doc, nil, managedPaths, nil)
		projJSON, _ := json.Marshal(projectedDoc)
		if strings.Contains(string(projJSON), "strict") || strings.Contains(string(projJSON), "nested") {
			t.Fatalf("projectManagedDocument descended through scalar ancestor teamHarness.mode: %s", projJSON)
		}
		if !strings.Contains(string(projJSON), `"mode":"[REDACTED]"`) {
			t.Fatalf("expected redacted scalar for teamHarness.mode in ancestor diff, got %s", projJSON)
		}
	})

	t.Run("exact_credential_ref_on_scalar_field_remains_valid", func(t *testing.T) {
		engine, _ := testEngine(t)
		if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		desired := []byte(`{"teamHarness":{"url":"https://secret-tenant.internal/token","enabled":true}}`)
		rev := sealRevision(t, BundleRevision{
			ID: "rev-exact-ref", Revision: 1,
			Artifacts: []Artifact{{
				ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
				Files:                []ArtifactFile{{Path: "settings.json", Content: desired}},
				MixedConfig:          true,
				ManagedKeys:          []string{"teamHarness"},
				CredentialReferences: map[string]string{"teamHarness.url": "cred-tenant-url"},
			}},
		})
		plan, err := engine.Plan(rev, NewManagedState())
		if err != nil {
			t.Fatalf("Plan(exact scalar cred ref) error = %v", err)
		}
		action := findAction(t, plan, "settings")
		if action.Merge == nil {
			t.Fatalf("expected merge proposal, got %+v", action)
		}
		if action.Merge.CredentialReferences["teamHarness.url"] != "cred-tenant-url" {
			t.Fatalf("CredentialReferences = %+v, want teamHarness.url=cred-tenant-url", action.Merge.CredentialReferences)
		}
		if !bytes.Contains(action.Merge.ManagedPatch, []byte(`"team_credential_id": "cred-tenant-url"`)) {
			t.Fatalf("ManagedPatch missing typed credential substitution: %s", action.Merge.ManagedPatch)
		}
		if bytes.Contains(action.Merge.ManagedPatch, []byte("secret-tenant.internal")) {
			t.Fatalf("ManagedPatch leaked raw secret URL: %s", action.Merge.ManagedPatch)
		}
	})
}
