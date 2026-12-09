package harnesssync

import (
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// TestDirectorySwapCrashRecoveryAtAllBoundaries covers R3 P1-5 & P2-2:
// daemon exit before atomic receipt publication, before first rename, or after
// first rename is deterministically recoverable via the reserved .symmetry-txn
// namespace and serialized recovery (never mutating disk during Plan).
func TestDirectorySwapCrashRecoveryAtAllBoundaries(t *testing.T) {
	for _, stage := range []string{"before_receipt_publish", "before_first_rename", "after_first_rename"} {
		t.Run(stage, func(t *testing.T) {
			engine, _ := testEngine(t)
			v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
				ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
				Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
			}}})
			plan, err := engine.Plan(v1, NewManagedState())
			if err != nil {
				t.Fatalf("Plan(v1) error = %v", err)
			}
			res, err := engine.Apply(v1, plan, NewManagedState())
			if err != nil {
				t.Fatalf("Apply(v1) error = %v", err)
			}

			root, err := engine.managedRoot()
			if err != nil {
				t.Fatalf("managedRoot() error = %v", err)
			}
			defer root.Close()
			txnRoot, err := openPrivateTxnRoot(root)
			if err != nil {
				t.Fatalf("openPrivateTxnRoot() error = %v", err)
			}
			defer txnRoot.Close()
			parentRoot, baseName, err := openNonReparseParent(root, "skills/team--alpha", false)
			if err != nil {
				t.Fatalf("openNonReparseParent() error = %v", err)
			}
			defer parentRoot.Close()

			txnID := "0123456789abcdef"
			stagedName := txnStagedName("skills/team--alpha", txnID)
			if err := writeArtifactFiles(txnRoot, stagedName, []ArtifactFile{{Path: "SKILL.md", Mode: 0o644, Content: []byte("v2\n")}}); err != nil {
				t.Fatalf("writeArtifactFiles() error = %v", err)
			}
			stagedProv, _ := json.Marshal(ProvenanceEntry{
				ArtifactID:       "skill-alpha",
				TargetPath:       "skills/team--alpha",
				BundleRevisionID: "rev-2",
				BundleRevision:   2,
				ManifestSHA256:   "manifest-v2",
				ContentSHA256:    "content-v2",
			})
			if err := writeFileInRoot(txnRoot, path.Join(stagedName, provenanceFileName), stagedProv, 0o644); err != nil {
				t.Fatalf("writeFileInRoot(staged provenance) error = %v", err)
			}
			simCrash := errors.New("simulated daemon exit at " + stage)
			err = publishDirectoryUpdate(root, txnRoot, parentRoot, "skills/team--alpha", baseName, "skill-alpha", txnID, func(s string) error {
				if s == stage {
					return simCrash
				}
				return nil
			})
			if !errors.Is(err, simCrash) {
				t.Fatalf("publishDirectoryUpdate() error = %v, want %v", err, simCrash)
			}
			if stage == "after_first_rename" {
				if _, err := root.Lstat("skills/team--alpha"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected live target absent immediately after first rename, err = %v", err)
				}
				// Plan must remain read-only (must not restore on disk during preview).
				preview, err := engine.Plan(v1, res.State)
				if err != nil {
					t.Fatalf("Plan(after crash) error = %v", err)
				}
				if action := findAction(t, preview, "skill-alpha"); action.Action != ActionUpdate {
					t.Fatalf("preview Plan action = %q, want update (not install)", action.Action)
				}
				if _, err := root.Lstat("skills/team--alpha"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("read-only Plan mutated live target on disk: err = %v", err)
				}
			}
			// Serialized recovery reconciles the interrupted swap back to v1.
			if err := engine.ReconcileInterruptedSwaps(v1); err != nil {
				t.Fatalf("ReconcileInterruptedSwaps() error = %v", err)
			}
			replan, err := engine.Plan(v1, res.State)
			if err != nil {
				t.Fatalf("Plan(after recovery) error = %v", err)
			}
			if action := findAction(t, replan, "skill-alpha"); action.Action != ActionNoop {
				t.Fatalf("after-recovery Plan action = %q, want noop (recovered v1)", action.Action)
			}
			got, err := root.ReadFile("skills/team--alpha/SKILL.md")
			if err != nil || string(got) != "v1\n" {
				t.Fatalf("recovered SKILL.md = %q (err %v), want v1", got, err)
			}
		})
	}
}

// TestReservedTxnNamespaceAndForgedReceiptGuards covers R3 P1-5:
//   - Manifest targets inside .symmetry-txn are rejected by SealBundle.
//   - A receipt cannot name arbitrary paths outside .symmetry-txn or delete
//     unrelated managed entries (paths are derived internally, backup ownership
//     is verified, and Plan never executes destructive receipt cleanup).
func TestReservedTxnNamespaceAndForgedReceiptGuards(t *testing.T) {
	// 1. Manifest target in reserved .symmetry-txn namespace is rejected.
	if _, err := sealBundleWithTarget(txnNamespaceDir + "/swap-evil.json"); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("reserved txn namespace target error = %v, want ErrUnsafePath", err)
	}
	if _, err := sealBundleWithTarget(strings.ToUpper(txnNamespaceDir) + "/foo"); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("case-variant reserved txn namespace target error = %v, want ErrUnsafePath", err)
	}

	// 2. Forged sibling receipt or tampered receipt with extra Backup/Staged fields
	// cannot delete an unrelated file inside ManagedRoot.
	engine, _ := testEngine(t)
	if err := os.MkdirAll(filepath.Join(engine.ManagedRoot, "skills"), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	victim := filepath.Join(engine.ManagedRoot, "victim.txt")
	if err := os.WriteFile(victim, []byte("precious\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(victim) error = %v", err)
	}
	// Place a forged legacy sibling receipt and a forged txn receipt referencing unrelated fields.
	forgedSibling := filepath.Join(engine.ManagedRoot, "skills", ".symmetry-swap-team--alpha.json")
	if err := os.WriteFile(forgedSibling, []byte(`{"target":"skills/team--alpha","backup":"victim.txt","staged":"victim.txt"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(forgedSibling) error = %v", err)
	}
	v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}}})
	if _, err := engine.Plan(v1, NewManagedState()); err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if got := string(readManaged(t, victim)); got != "precious\n" {
		t.Fatalf("forged sibling receipt touched victim: %q", got)
	}

	// 3. A backup directory inside .symmetry-txn without matching provenance is rejected.
	root, err := engine.managedRoot()
	if err != nil {
		t.Fatalf("managedRoot() error = %v", err)
	}
	defer root.Close()
	txnRoot, err := openPrivateTxnRoot(root)
	if err != nil {
		t.Fatalf("openPrivateTxnRoot() error = %v", err)
	}
	defer txnRoot.Close()
	txnID := "abcdef0123456789"
	backupName := txnBackupName("skills/team--alpha", txnID)
	if err := txnRoot.Mkdir(backupName, 0o700); err != nil {
		t.Fatalf("Mkdir(backup) error = %v", err)
	}
	if err := writeFileInRoot(txnRoot, path.Join(backupName, "unowned.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("writeFileInRoot() error = %v", err)
	}
	receiptBytes, _ := json.Marshal(directorySwapReceipt{
		Target:     "skills/team--alpha",
		ArtifactID: "skill-alpha",
		TxnID:      txnID,
	})
	if err := writeFileInRoot(txnRoot, txnReceiptName("skills/team--alpha"), receiptBytes, 0o600); err != nil {
		t.Fatalf("writeFileInRoot(receipt) error = %v", err)
	}
	if err := engine.ReconcileInterruptedSwaps(v1); !errors.Is(err, ErrBundleIntegrity) {
		t.Fatalf("ReconcileInterruptedSwaps(unowned backup) error = %v, want ErrBundleIntegrity", err)
	}
	// Victim and unowned backup remain untouched.
	if got := string(readManaged(t, victim)); got != "precious\n" {
		t.Fatalf("victim changed: %q", got)
	}
}

// TestDirectoryInstallRefusesUnmanagedEmptyDirectory covers R3 P1-2:
// installing a directory artifact must refuse replacing an unmanaged empty
// directory created before/after Lstat.
func TestDirectoryInstallRefusesUnmanagedEmptyDirectory(t *testing.T) {
	root, err := openRoot(t.TempDir(), true)
	if err != nil {
		t.Fatalf("openRoot() error = %v", err)
	}
	defer root.Close()
	if err := root.MkdirAll("skills/existing-empty", 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	parentRoot, baseName, err := openNonReparseParent(root, "skills/existing-empty", false)
	if err != nil {
		t.Fatalf("openNonReparseParent() error = %v", err)
	}
	defer parentRoot.Close()
	staged, err := newTempDir(parentRoot, ".", ".symmetry-stage-")
	if err != nil {
		t.Fatalf("newTempDir() error = %v", err)
	}
	if err := writeFileInRoot(parentRoot, path.Join(staged, "SKILL.md"), []byte("new\n"), 0o644); err != nil {
		t.Fatalf("writeFileInRoot() error = %v", err)
	}
	if err := renameNoReplaceDir(parentRoot, staged, baseName); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("renameNoReplaceDir(unmanaged empty dir) error = %v, want ErrUnmanagedCollision", err)
	}
	// Empty directory must not have been overwritten with SKILL.md.
	if _, err := root.Lstat("skills/existing-empty/SKILL.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unmanaged empty directory was overwritten: err = %v", err)
	}
}

// TestInRootSymlinkAndCreateExclusiveInstallGuards covers P1-2.
func TestInRootSymlinkAndCreateExclusiveInstallGuards(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(filepath.Join(engine.ManagedRoot, "real"), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	// In-root symlink/junction pointing to a sibling directory inside ManagedRoot must be rejected.
	aliasDir := filepath.Join(engine.ManagedRoot, "alias")
	if err := createLink(t, filepath.Join(engine.ManagedRoot, "real"), aliasDir); err == nil {
		rev := sealRevision(t, BundleRevision{ID: "rev-alias", Revision: 1, Artifacts: []Artifact{
			{ID: "a1", Kind: ArtifactRule, Scope: "team", TargetPath: "real/item.md", Files: []ArtifactFile{{Path: "item.md", Content: []byte("one\n")}}},
			{ID: "a2", Kind: ArtifactRule, Scope: "team", TargetPath: "alias/item.md", Files: []ArtifactFile{{Path: "item.md", Content: []byte("two\n")}}},
		}})
		if _, err := engine.Plan(rev, NewManagedState()); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("in-root alias Plan() error = %v, want ErrUnsafePath", err)
		}
	}

	// In-root symlink for bundle cache "bundles" directory must be rejected.
	if err := os.MkdirAll(filepath.Join(engine.BundleRoot, "sibling"), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	bundlesAlias := filepath.Join(engine.BundleRoot, bundleManifestsDir)
	if err := createLink(t, filepath.Join(engine.BundleRoot, "sibling"), bundlesAlias); err == nil {
		rev := sealRevision(t, BundleRevision{ID: "rev-stage", Revision: 1, Artifacts: []Artifact{
			{ID: "r1", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/r1.md", Files: []ArtifactFile{{Path: "r1.md", Content: []byte("x\n")}}},
		}})
		if _, err := engine.Stage(rev); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("Stage(symlinked bundles) error = %v, want ErrUnsafePath", err)
		}
	}

	// Install must use create-exclusive semantics and refuse overwriting an independently created file.
	root, err := openRoot(t.TempDir(), true)
	if err != nil {
		t.Fatalf("openRoot() error = %v", err)
	}
	defer root.Close()
	if err := writeFileAtomically(root, "rules/user.md", []byte("user\n"), 0o644, true); err != nil {
		t.Fatalf("first exclusive create error = %v", err)
	}
	if err := writeFileAtomically(root, "rules/user.md", []byte("overwrite\n"), 0o644, true); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("second exclusive create error = %v, want ErrUnmanagedCollision", err)
	}
	if got, err := root.ReadFile("rules/user.md"); err != nil || string(got) != "user\n" {
		t.Fatalf("user file was overwritten: %q (err %v)", got, err)
	}
}

// TestRevisionBindingAcrossApplyAndDrift covers P2-4.
func TestRevisionBindingAcrossApplyAndDrift(t *testing.T) {
	engine, _ := testEngine(t)
	skill := Artifact{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("same\n")}},
	}
	revA := sealRevision(t, BundleRevision{ID: "rev-A", Revision: 1, Artifacts: []Artifact{skill}})
	revB := sealRevision(t, BundleRevision{ID: "rev-B", Revision: 2, Artifacts: []Artifact{skill}})
	if revA.ManifestSHA256 != revB.ManifestSHA256 {
		t.Fatalf("expected identical content digests")
	}
	planA, err := engine.Plan(revA, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(revA) error = %v", err)
	}
	// Applying revB with revA's plan must fail even when ManifestSHA256 matches.
	if _, err := engine.Apply(revB, planA, NewManagedState()); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("Apply(revB with planA) error = %v, want ErrStalePlan", err)
	}
	appliedA, err := engine.Apply(revA, planA, NewManagedState())
	if err != nil {
		t.Fatalf("Apply(revA) error = %v", err)
	}
	// Drift against revB must report modified because revA's receipt/state does not match revB.
	driftB, err := engine.Drift(revB, appliedA.State)
	if err != nil {
		t.Fatalf("Drift(revB) error = %v", err)
	}
	if driftB.Clean() || len(driftB.Modified) != 1 || driftB.Modified[0] != "skill-alpha" {
		t.Fatalf("Drift(revB) = %+v, want skill-alpha modified due to revision mismatch", driftB)
	}
	// Deleting directory provenance receipt must also be caught by Drift.
	if err := os.Remove(filepath.Join(engine.ManagedRoot, "skills", "team--alpha", provenanceFileName)); err != nil {
		t.Fatalf("Remove(receipt) error = %v", err)
	}
	driftNoReceipt, err := engine.Drift(revA, appliedA.State)
	if err != nil {
		t.Fatalf("Drift(missing receipt) error = %v", err)
	}
	if driftNoReceipt.Clean() || len(driftNoReceipt.Modified) != 1 {
		t.Fatalf("Drift(missing receipt) = %+v, want modified", driftNoReceipt)
	}
}
