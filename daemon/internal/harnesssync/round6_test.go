package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// TestMixedConfigRejectsArraysAndObjectsAtScalarPaths covers R6 P1-2:
// both projections share one unified shape/admission policy that rejects
// arrays and objects at declared scalar schema paths BEFORE recursing,
// preventing numeric/string arrays at teamHarness.timeout / retries / model /
// url / enabled from leaking through UnifiedDiff, ManagedPatch, or ManagedValues
// on either the old (existing) or new (desired) side.
func TestMixedConfigRejectsArraysAndObjectsAtScalarPaths(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	settingsPath := filepath.Join(engine.ManagedRoot, "settings.json")
	existing := []byte(`{
  "teamHarness": {
    "timeout": [1111, 2222, 3333],
    "retries": [7, 13, 19],
    "model": ["gpt-4o", "o3-mini"],
    "url": ["https://api.openai.com"],
    "enabled": [true, false],
    "mode": {"nested": "auto"}
  },
  "defaults": {
    "timeout": [4444, 5555],
    "retries": [5, 9]
  }
}
`)
	if err := os.WriteFile(settingsPath, existing, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	desired := []byte(`{
  "teamHarness": {
    "timeout": [6666, 7777, 8888],
    "retries": [14, 17, 18],
    "model": ["gpt-5.2", "claude-sonnet-4"],
    "url": ["https://api.anthropic.com"],
    "enabled": [true],
    "mode": {"nested": "strict"},
    "format": "json"
  },
  "defaults": {
    "timeout": 12000,
    "retries": 4
  }
}`)
	rev := sealRevision(t, BundleRevision{ID: "rev-r6-p1-2", Revision: 1, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: desired}},
		MixedConfig: true,
		ManagedKeys: []string{"teamHarness", "defaults"},
	}}})
	plan, err := engine.Plan(rev, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	action := findAction(t, plan, "settings")
	if action.Merge == nil || action.Action != ActionMergeRequired {
		t.Fatalf("action = %+v, want merge_required", action)
	}
	managedValuesJSON, err := json.Marshal(action.Merge.ManagedValues)
	if err != nil {
		t.Fatalf("Marshal(ManagedValues) error = %v", err)
	}
	forbidden := []string{
		"1111", "2222", "3333",
		"4444", "5555",
		"6666", "7777", "8888",
		"13", "19", "14", "17", "18",
		"gpt-4o", "o3-mini", "gpt-5.2", "claude-sonnet-4",
		"https://api.openai.com", "https://api.anthropic.com",
		"strict", "auto",
	}
	for _, leaked := range forbidden {
		if bytes.Contains(action.Merge.ManagedPatch, []byte(leaked)) {
			t.Fatalf("ManagedPatch leaked wrong-shape scalar array/object element %q: %s", leaked, action.Merge.ManagedPatch)
		}
		if bytes.Contains(managedValuesJSON, []byte(leaked)) {
			t.Fatalf("ManagedValues leaked wrong-shape scalar array/object element %q: %s", leaked, managedValuesJSON)
		}
		if strings.Contains(action.Merge.UnifiedDiff, leaked) {
			t.Fatalf("UnifiedDiff leaked wrong-shape scalar array/object element %q: %s", leaked, action.Merge.UnifiedDiff)
		}
	}
	// Valid direct scalar values at explicit schema paths must still pass through.
	for _, admitted := range []string{`"format":"json"`, `"timeout":12000`, `"retries":4`} {
		if !bytes.Contains(managedValuesJSON, []byte(admitted)) {
			t.Fatalf("ManagedValues omitted valid scalar %q: %s", admitted, managedValuesJSON)
		}
	}
}

// TestNormalSwapVerifiesCapturedBackupAndPreservesUnmanagedReplacement covers R6 P1-3:
// if an unmanaged directory replaces the live target between preflight and the
// first rename, publishDirectoryUpdateOwned MUST verify the captured backup
// inside the private slot before publishing the staged tree or deleting the
// backup; on mismatch it restores the unmanaged directory back to the live
// target and aborts with ErrUnmanagedCollision.
func TestNormalSwapVerifiesCapturedBackupAndPreservesUnmanagedReplacement(t *testing.T) {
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
	unmanagedMarker := filepath.Join(targetDir, "USER_IMPORTANT.txt")
	// Simulate an editor/sync tool replacing the managed target with an
	// unmanaged directory immediately before the first rename executes.
	engine.swapHook = func(stage string) error {
		if stage == "before_first_rename" {
			if err := os.RemoveAll(targetDir); err != nil {
				return err
			}
			if err := os.MkdirAll(targetDir, 0o755); err != nil {
				return err
			}
			return os.WriteFile(unmanagedMarker, []byte("precious-user-data\n"), 0o600)
		}
		return nil
	}
	defer func() { engine.swapHook = nil }()

	if _, err := engine.Apply(v2, plan2, res1.State); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("Apply(v2 with pre-rename unmanaged replacement) error = %v, want ErrUnmanagedCollision", err)
	}
	got, err := os.ReadFile(unmanagedMarker)
	if err != nil || string(got) != "precious-user-data\n" {
		t.Fatalf("unmanaged replacement did not survive aborted swap: got %q (err %v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged SKILL.md was unexpectedly published over unmanaged replacement: err = %v", err)
	}
}

// TestProductionWriterSameRevisionCollisionPreservesBackupAndStageReceipt covers R6 P2-1 & P2-2:
//   - In a same-revision drift repair, old and staged trees share identical
//     revision/manifest/content metadata. When a separate tree carrying a copy
//     of the old provenance receipt appears at the live target after the first
//     rename (blocking both publish and restore):
//     1. Production Apply MUST NOT run direct deferred RemoveAll(stage) once
//     the swap receipt is published (single cleanup owner = replay).
//     2. Replay recovery MUST NOT confuse the copied old provenance with the
//     new staged directory (because SwapToken differs), MUST preserve the
//     verified backup, and MUST return ErrUnmanagedCollision.
//     3. Once the live collision is cleared, replay recovery MUST restore the
//     verified backup and cleanly remove the receipted staged directory via
//     the replay cleanup slot (even if partial cleanup interrupts it).
func TestProductionWriterSameRevisionCollisionPreservesBackupAndStageReceipt(t *testing.T) {
	engine, _ := testEngine(t)
	v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1-canonical\n")}},
	}}})
	plan1, err := engine.Plan(v1, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(v1) error = %v", err)
	}
	res1, err := engine.Apply(v1, plan1, NewManagedState())
	if err != nil {
		t.Fatalf("Apply(v1) error = %v", err)
	}

	targetDir := filepath.Join(engine.ManagedRoot, "skills", "team--alpha")
	oldProvBytes, err := os.ReadFile(filepath.Join(targetDir, provenanceFileName))
	if err != nil {
		t.Fatalf("ReadFile(old provenance) error = %v", err)
	}
	// Introduce local drift so Plan(v1) schedules a same-revision drift repair
	// update where old and staged revisions/digests are identical.
	if err := os.WriteFile(filepath.Join(targetDir, "SKILL.md"), []byte("v1-locally-drifted\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(drifted SKILL.md) error = %v", err)
	}
	repairPlan, err := engine.Plan(v1, res1.State)
	if err != nil {
		t.Fatalf("Plan(same-revision repair) error = %v", err)
	}
	if action := findAction(t, repairPlan, "skill-alpha"); action.Action != ActionUpdate {
		t.Fatalf("repair Plan action = %q, want update", action.Action)
	}

	// Immediately after the first rename moves the drifted tree into backup,
	// drop a rogue copy carrying the OLD provenance receipt (identical revision
	// & digest metadata, different bytes, old SwapToken) at targetDir so both
	// publish and rollback fail no-replace.
	engine.swapHook = func(stage string) error {
		if stage == "after_first_rename" {
			if err := os.MkdirAll(targetDir, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(targetDir, "SKILL.md"), []byte("ROGUE-COPIED-TREE\n"), 0o600); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(targetDir, provenanceFileName), oldProvBytes, 0o644)
		}
		return nil
	}
	defer func() { engine.swapHook = nil }()

	if _, err := engine.Apply(v1, repairPlan, res1.State); err == nil {
		t.Fatal("Apply(same-revision repair with rogue live copy) succeeded, want error")
	}
	engine.swapHook = nil

	// Inspect .symmetry-txn: receipt, backup, AND receipted stage MUST all
	// still exist (production defer did NOT directly RemoveAll the stage).
	root, err := engine.managedRoot()
	if err != nil {
		t.Fatalf("managedRoot() error = %v", err)
	}
	defer root.Close()
	txnRoot, exists, err := openTxnRootIfExists(root)
	if err != nil || !exists {
		t.Fatalf("openTxnRootIfExists() = (%v, %v), want existing txnRoot", exists, err)
	}
	defer txnRoot.Close()
	receipt, ok, err := readSwapReceipt(txnRoot, "skills/team--alpha")
	if err != nil || !ok {
		t.Fatalf("readSwapReceipt() = (%v, %v), want live receipt", ok, err)
	}
	if receipt.ExpectedSwapToken == "" {
		t.Fatal("swap receipt missing ExpectedSwapToken")
	}
	stagedName := txnStagedName("skills/team--alpha", receipt.TxnID)
	backupName := txnBackupName("skills/team--alpha", receipt.TxnID)
	if _, err := txnRoot.Lstat(stagedName); err != nil {
		t.Fatalf("production writer deleted receipted stage directly instead of leaving ownership to replay: err = %v", err)
	}
	if _, err := txnRoot.Lstat(backupName); err != nil {
		t.Fatalf("backup missing before replay: err = %v", err)
	}

	// Replay recovery MUST fail with ErrUnmanagedCollision and preserve backup,
	// even though the rogue live target carries identical revision/digest fields.
	if err := engine.ReconcileInterruptedSwaps(v1); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("ReconcileInterruptedSwaps(rogue same-rev copy) error = %v, want ErrUnmanagedCollision", err)
	}
	gotBackup, err := txnRoot.ReadFile(path.Join(backupName, "SKILL.md"))
	if err != nil || string(gotBackup) != "v1-locally-drifted\n" {
		t.Fatalf("verified backup was corrupted or deleted: got %q (err %v)", gotBackup, err)
	}

	// Even if the staged directory were absent (e.g. removed externally), the
	// SwapToken mismatch ALONE must still prevent the rogue copied tree from
	// masquerading as a committed swap and deleting the backup.
	stagedCleanupName := txnStagedCleanupName("skills/team--alpha", receipt.TxnID)
	if err := verifyAndMoveToCleanupSlot(txnRoot, stagedName, stagedCleanupName, "swap staging", receipt); err != nil {
		t.Fatalf("verifyAndMoveToCleanupSlot(stage) error = %v", err)
	}
	// Simulate partial staged cleanup removing staged provenance before crash.
	if err := txnRoot.Remove(path.Join(stagedCleanupName, provenanceFileName)); err != nil {
		t.Fatalf("Remove(staged cleanup provenance) error = %v", err)
	}
	if err := engine.ReconcileInterruptedSwaps(v1); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("ReconcileInterruptedSwaps(rogue same-rev copy without stage) error = %v, want ErrUnmanagedCollision", err)
	}
	if _, err := txnRoot.Lstat(backupName); err != nil {
		t.Fatalf("backup deleted when rogue copied tree had old SwapToken: err = %v", err)
	}

	// Once the operator removes the rogue collision at targetDir, replay MUST
	// restore the verified backup, finish deleting the partial staged cleanup
	// slot, and remove the swap receipt cleanly.
	if err := os.RemoveAll(targetDir); err != nil {
		t.Fatalf("RemoveAll(rogue target) error = %v", err)
	}
	if err := engine.ReconcileInterruptedSwaps(v1); err != nil {
		t.Fatalf("ReconcileInterruptedSwaps(after clearing collision) error = %v", err)
	}
	gotRestored, err := os.ReadFile(filepath.Join(targetDir, "SKILL.md"))
	if err != nil || string(gotRestored) != "v1-locally-drifted\n" {
		t.Fatalf("restored live SKILL.md = %q (err %v), want v1-locally-drifted", gotRestored, err)
	}
	if _, err := txnRoot.Lstat(stagedCleanupName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial staged cleanup slot not removed by replay: err = %v", err)
	}
	if _, err := txnRoot.Lstat(txnReceiptName("skills/team--alpha")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("swap receipt not removed after clean replay: err = %v", err)
	}
}
