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

// TestMixedConfigCreationRefusesConcurrentlyCreatedDestination covers R5 P1-1:
// when a reviewed mixed-config destination was absent at readback (existing=false),
// publishing it via writeMixedConfigAtomically MUST use exclusive no-replace
// creation so a concurrently created unmanaged file is never overwritten.
func TestMixedConfigCreationRefusesConcurrentlyCreatedDestination(t *testing.T) {
	root, err := openRoot(t.TempDir(), true)
	if err != nil {
		t.Fatalf("openRoot() error = %v", err)
	}
	defer root.Close()
	if err := root.MkdirAll("nested", 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	// Simulate an editor creating the previously absent mixed-config target
	// between readback (exists=false) and publication.
	userContent := []byte("{\"userEdited\":true}\n")
	if err := writeFileInRoot(root, "nested/settings.json", userContent, 0o600); err != nil {
		t.Fatalf("writeFileInRoot(user) error = %v", err)
	}

	err = writeMixedConfigAtomically(root, "nested/settings.json", []byte("{\"teamHarness\":{\"enabled\":true}}\n"), 0o600, false)
	if !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("writeMixedConfigAtomically(existing=false on appeared file) error = %v, want ErrUnmanagedCollision", err)
	}
	got, err := root.ReadFile("nested/settings.json")
	if err != nil || !bytes.Equal(got, userContent) {
		t.Fatalf("concurrently created unmanaged mixed config was overwritten: got %q (err %v)", got, err)
	}

	// Also verify end-to-end ApplyMerge catches a file appearing after Plan.
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	rev := sealRevision(t, BundleRevision{ID: "rev-r5-p1-1", Revision: 1, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "settings.json",
		Files:       []ArtifactFile{{Path: "settings.json", Content: []byte(`{"teamHarness":{"enabled":true}}`)}},
		MixedConfig: true, ManagedKeys: []string{"teamHarness"},
	}}})
	plan, err := engine.Plan(rev, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	action := findAction(t, plan, "settings")
	if action.Merge == nil {
		t.Fatalf("expected merge proposal for absent mixed config")
	}
	// An unmanaged file appears before ApplyMerge executes.
	targetPath := filepath.Join(engine.ManagedRoot, "settings.json")
	if err := os.WriteFile(targetPath, userContent, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := engine.ApplyMerge(rev, *action.Merge, NewManagedState()); err == nil {
		t.Fatal("ApplyMerge() succeeded after absent file appeared concurrently, want error")
	}
	if got := readManaged(t, targetPath); !bytes.Equal(got, userContent) {
		t.Fatalf("appeared unmanaged file changed: got %q, want %q", got, userContent)
	}
}

// TestMixedConfigStrictPublicOriginsAndBoundedScalarTypes covers R5 P1-3:
//   - Unrecognized hostname labels (e.g. opaque tenant/bearer subdomains in
//     otherwise clean https:// origins) are masked/omitted on BOTH old and new
//     sides of UnifiedDiff, ManagedPatch, and ManagedValues.
//   - Arbitrary JSON numbers in unsupported paths, out-of-range numbers, or
//     wrong-typed scalars (e.g. numeric model/endpoint or boolean model) are
//     masked/omitted on BOTH old and new sides.
//   - Positively enumerated public origins and bounded integer/boolean fields
//     at explicit schema paths pass through.
func TestMixedConfigStrictPublicOriginsAndBoundedScalarTypes(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	settingsPath := filepath.Join(engine.ManagedRoot, "settings.json")
	existing := []byte(`{
  "teamHarness": {
    "url": "https://old-tenant-bearer-9911.internal.example.test",
    "endpoint": 9876543210987,
    "model": 112233445566,
    "timeout": 999999999,
    "retries": 42,
    "profile": 555666777
  },
  "defaults": {
    "url": "https://old-opaque-host-canary.corp.local",
    "enabled": 777888999
  }
}
`)
	if err := os.WriteFile(settingsPath, existing, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	desired := []byte(`{
  "teamHarness": {
    "url": "https://new-tenant-bearer-8822.internal.example.test",
    "endpoint": "https://api.anthropic.com",
    "model": 445566778899,
    "timeout": 30000,
    "retries": 3,
    "enabled": true,
    "profile": 888999000
  },
  "defaults": {
    "url": "https://api.openai.com",
    "model": "gpt-5.2",
    "timeout": 9999999999,
    "retries": 99
  }
}`)
	rev := sealRevision(t, BundleRevision{ID: "rev-r5-p1-3", Revision: 1, Artifacts: []Artifact{{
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
		"old-tenant-bearer-9911",
		"new-tenant-bearer-8822",
		"old-opaque-host-canary",
		"9876543210987",
		"112233445566",
		"445566778899",
		"999999999",
		"9999999999",
		"555666777",
		"777888999",
		"888999000",
		"42",
		"99",
	}
	for _, secret := range forbidden {
		if bytes.Contains(action.Merge.ManagedPatch, []byte(secret)) {
			t.Fatalf("ManagedPatch leaked %q: %s", secret, action.Merge.ManagedPatch)
		}
		if bytes.Contains(managedValuesJSON, []byte(secret)) {
			t.Fatalf("ManagedValues leaked %q: %s", secret, managedValuesJSON)
		}
		if strings.Contains(action.Merge.UnifiedDiff, secret) {
			t.Fatalf("UnifiedDiff leaked %q: %s", secret, action.Merge.UnifiedDiff)
		}
	}
	for _, admitted := range []string{"https://api.anthropic.com", "https://api.openai.com", "gpt-5.2", "30000", `"retries":3`, `"enabled":true`} {
		if !bytes.Contains(managedValuesJSON, []byte(admitted)) {
			t.Fatalf("ManagedValues omitted approved typed value %q: %s", admitted, managedValuesJSON)
		}
	}
}

// TestInterruptedSwapPreservesBackupOnUnrelatedLiveTarget covers R5 P2-1:
// if an unrelated unmanaged file/directory appears at the live target after
// the first rename (blocking both publish and restore), replay recovery must
// NOT treat mere target existence as a committed swap or delete the verified
// backup — it must preserve the backup and return ErrUnmanagedCollision.
func TestInterruptedSwapPreservesBackupOnUnrelatedLiveTarget(t *testing.T) {
	engine, _ := testEngine(t)
	v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}}})
	plan1, err := engine.Plan(v1, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(v1) error = %v", err)
	}
	if _, err := engine.Apply(v1, plan1, NewManagedState()); err != nil {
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

	txnID := "aabbccddeeff0011"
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
		t.Fatalf("writeFileInRoot(staged prov) error = %v", err)
	}

	// Simulate an unmanaged directory appearing at the live target immediately
	// after the first rename, so both the second rename (publish) and the
	// rollback rename (restore) fail no-replace.
	err = publishDirectoryUpdate(root, txnRoot, parentRoot, "skills/team--alpha", baseName, "skill-alpha", txnID, func(stage string) error {
		if stage == "after_first_rename" {
			if mkErr := parentRoot.Mkdir(baseName, 0o755); mkErr != nil {
				return mkErr
			}
			return writeFileInRoot(parentRoot, path.Join(baseName, "unmanaged.txt"), []byte("user-owned\n"), 0o644)
		}
		return nil
	})
	if err == nil {
		t.Fatal("publishDirectoryUpdate() succeeded despite concurrently created live target, want collision error")
	}

	// Replay recovery must detect that the live target does NOT prove the
	// expected new projection identity, preserve the verified backup, and
	// return ErrUnmanagedCollision.
	if err := engine.ReconcileInterruptedSwaps(v1); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("ReconcileInterruptedSwaps(unrelated live target) error = %v, want ErrUnmanagedCollision", err)
	}
	backupName := txnBackupName("skills/team--alpha", txnID)
	gotBackup, err := txnRoot.ReadFile(path.Join(backupName, "SKILL.md"))
	if err != nil || string(gotBackup) != "v1\n" {
		t.Fatalf("verified backup was lost during collision recovery: got %q (err %v)", gotBackup, err)
	}
	gotUnmanaged, err := root.ReadFile("skills/team--alpha/unmanaged.txt")
	if err != nil || string(gotUnmanaged) != "user-owned\n" {
		t.Fatalf("unmanaged live target was modified: got %q (err %v)", gotUnmanaged, err)
	}
	if _, err := txnRoot.Lstat(txnReceiptName("skills/team--alpha")); err != nil {
		t.Fatalf("swap receipt should remain preserved while collision is unresolved: err = %v", err)
	}
}

// TestInterruptedStagedCleanupResumesAfterProvenanceRemoved covers R5 P2-2:
// verified staged directories transition into a distinct cleanup slot before
// recursive deletion so a crash after removing .symmetry-provenance.json from
// that staged cleanup slot still recovers cleanly on replay.
func TestInterruptedStagedCleanupResumesAfterProvenanceRemoved(t *testing.T) {
	engine, _ := testEngine(t)
	v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
		Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
	}}})
	plan1, err := engine.Plan(v1, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(v1) error = %v", err)
	}
	if _, err := engine.Apply(v1, plan1, NewManagedState()); err != nil {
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

	txnID := "2233445566778899"
	stagedName := txnStagedName("skills/team--alpha", txnID)
	stagedCleanupName := txnStagedCleanupName("skills/team--alpha", txnID)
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
		t.Fatalf("writeFileInRoot(staged prov) error = %v", err)
	}
	receipt := directorySwapReceipt{
		Target:                 "skills/team--alpha",
		ArtifactID:             "skill-alpha",
		TxnID:                  txnID,
		ExpectedBundleRevID:    "rev-2",
		ExpectedBundleRevision: 2,
		ExpectedManifestSHA256: "manifest-v2",
		ExpectedContentSHA256:  "content-v2",
	}
	if err := publishSwapReceiptAtomically(txnRoot, "skills/team--alpha", receipt, nil); err != nil {
		t.Fatalf("publishSwapReceiptAtomically() error = %v", err)
	}

	// Simulate verify -> move-to-staged-cleanup-slot followed by partial
	// RemoveAll that deletes the provenance file before crashing.
	if err := verifyAndMoveToCleanupSlot(txnRoot, stagedName, stagedCleanupName, "swap staging", receipt); err != nil {
		t.Fatalf("verifyAndMoveToCleanupSlot() error = %v", err)
	}
	if err := txnRoot.Remove(path.Join(stagedCleanupName, provenanceFileName)); err != nil {
		t.Fatalf("Remove(staged cleanup provenance) error = %v", err)
	}

	// Replay recovery must finish removing the staged cleanup slot and receipt
	// without stranding Apply.
	if err := engine.ReconcileInterruptedSwaps(v1); err != nil {
		t.Fatalf("ReconcileInterruptedSwaps(interrupted staged cleanup) error = %v", err)
	}
	if _, err := txnRoot.Lstat(stagedCleanupName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged cleanup slot still exists after recovery: err = %v", err)
	}
	if _, err := txnRoot.Lstat(txnReceiptName("skills/team--alpha")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("swap receipt still exists after recovery: err = %v", err)
	}
	got, err := root.ReadFile("skills/team--alpha/SKILL.md")
	if err != nil || string(got) != "v1\n" {
		t.Fatalf("live SKILL.md = %q (err %v), want v1", got, err)
	}
}
