package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestDirectorySwapCrashRecoveryAtBothRenameBoundaries covers P2-5:
// daemon exit before or after the first rename leaves a deterministic swap
// receipt that Plan/reconcileDirectorySwap recovers cleanly.
func TestDirectorySwapCrashRecoveryAtBothRenameBoundaries(t *testing.T) {
	for _, stage := range []string{"before_first_rename", "after_first_rename"} {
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
			staged := "skills/.symmetry-stage-sim"
			if err := writeArtifactFiles(root, staged, []ArtifactFile{{Path: "SKILL.md", Content: []byte("v2\n")}}); err != nil {
				t.Fatalf("writeArtifactFiles() error = %v", err)
			}
			simCrash := errors.New("simulated daemon exit at " + stage)
			err = publishDirectoryWithHook(root, "skills/team--alpha", staged, func(s string) error {
				if s == stage {
					return simCrash
				}
				return nil
			})
			if !errors.Is(err, simCrash) {
				t.Fatalf("publishDirectoryWithHook() error = %v, want %v", err, simCrash)
			}
			if stage == "after_first_rename" {
				if _, err := root.Lstat("skills/team--alpha"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected live target absent immediately after first rename, err = %v", err)
				}
			}
			// Next Plan must reconcile the interrupted swap back to v1 and report Noop (not Install!).
			replan, err := engine.Plan(v1, res.State)
			if err != nil {
				t.Fatalf("Plan(after crash) error = %v", err)
			}
			if action := findAction(t, replan, "skill-alpha"); action.Action != ActionNoop {
				t.Fatalf("after-crash Plan action = %q, want noop (recovered v1)", action.Action)
			}
			got, err := root.ReadFile("skills/team--alpha/SKILL.md")
			if err != nil || string(got) != "v1\n" {
				t.Fatalf("recovered SKILL.md = %q (err %v), want v1", got, err)
			}
		})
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
