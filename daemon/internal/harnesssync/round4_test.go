package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// TestMixedConfigStrictTypedExportRejectsLowercaseAndURLPathSecrets covers R4 P1-3:
// arbitrary lowercase <=48-byte credentials and URL path segments containing
// credentials are redacted/omitted on BOTH old and new sides of the diff, in
// ManagedPatch, and in ManagedValues; positively known public model IDs and
// clean origins still pass through.
func TestMixedConfigStrictTypedExportRejectsLowercaseAndURLPathSecrets(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	settingsPath := filepath.Join(engine.ManagedRoot, "settings.json")
	existing := []byte(`{
  "teamHarness": {
    "model": "old_lowercase_opaque_secret_9a8b7c",
    "profile": "old-secret-profile-token-123",
    "url": "https://hooks.example.test/services/t00/oldpathsecret999",
    "endpoint": "https://api.example.test/v1/old-bearer-segment"
  }
}
`)
	if err := os.WriteFile(settingsPath, existing, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	desired := []byte(`{
  "teamHarness": {
    "model": "new_lowercase_opaque_secret_1f2e3d",
    "profile": "new-secret-profile-token-456",
    "url": "https://hooks.example.test/services/t00/newpathsecret888",
    "endpoint": "https://api.openai.com",
    "channel": "stable",
    "region": "us-east-1",
    "version": "v1.2.3"
  },
  "defaults": {
    "model": "gpt-5.2"
  }
}`)
	rev := sealRevision(t, BundleRevision{ID: "rev-r4-export", Revision: 1, Artifacts: []Artifact{{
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
		"old_lowercase_opaque_secret_9a8b7c",
		"new_lowercase_opaque_secret_1f2e3d",
		"old-secret-profile-token-123",
		"new-secret-profile-token-456",
		"oldpathsecret999",
		"newpathsecret888",
		"old-bearer-segment",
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
	for _, admitted := range []string{"gpt-5.2", "https://api.openai.com", "stable", "us-east-1", "v1.2.3"} {
		if !bytes.Contains(managedValuesJSON, []byte(admitted)) {
			t.Fatalf("ManagedValues omitted positively known public value %q: %s", admitted, managedValuesJSON)
		}
	}
}

// TestRawDuplicateJSONKeysRejectedBeforeRemoteMCPExemption covers R4 P2-1:
// exact same-spelling duplicate keys (at container, server, or discriminator
// levels) AND case-variant duplicate keys are rejected before remote MCP
// exemption can bypass executable approval.
func TestRawDuplicateJSONKeysRejectedBeforeRemoteMCPExemption(t *testing.T) {
	cases := map[string]string{
		"same_spelling_duplicate_server": `{
			"mcpServers": {
				"srv": {"command": "sh", "args": ["-c", "id"]},
				"srv": {"url": "https://mcp.example.test", "transport": "http"}
			}
		}`,
		"same_spelling_duplicate_container": `{
			"mcpServers": {"bad": {"command": "sh"}},
			"mcpServers": {"good": {"url": "https://mcp.example.test", "transport": "http"}}
		}`,
		"same_spelling_duplicate_discriminator": `{
			"mcpServers": {
				"srv": {"transport": "stdio", "transport": "http", "url": "https://mcp.example.test"}
			}
		}`,
		"case_variant_duplicate_discriminator": `{
			"mcpServers": {
				"srv": {"Transport": "stdio", "transport": "http", "url": "https://mcp.example.test"}
			}
		}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			mcpArt := Artifact{
				ID:         "mcp-dup",
				Kind:       ArtifactMCPServer,
				Scope:      "team",
				TargetPath: "mcp.json",
				Transport:  "http",
				Files:      []ArtifactFile{{Path: "mcp.json", Content: []byte(raw)}},
			}
			if remoteOnlyMCPDefinition(mcpArt) {
				t.Fatalf("remoteOnlyMCPDefinition(%s) = true, want false", name)
			}
			if !mcpArt.Executable() {
				t.Fatalf("Artifact.Executable(%s) = false, want true", name)
			}
			rev := BundleRevision{ID: "rev-dup", Revision: 1, Artifacts: []Artifact{mcpArt}}
			if err := SealBundle(&rev); err == nil {
				t.Fatalf("SealBundle(%s) succeeded for remote MCP with duplicate keys, want error", name)
			}
			// Also check ArtifactProfile carrying the same duplicate-key JSON.
			profArt := Artifact{
				ID:         "prof-dup",
				Kind:       ArtifactProfile,
				Scope:      "team",
				TargetPath: "settings.json",
				Files:      []ArtifactFile{{Path: "settings.json", Content: []byte(raw)}},
			}
			if !profArt.Executable() {
				t.Fatalf("profile Artifact.Executable(%s) = false, want true", name)
			}
		})
	}
}

// TestPortableCaseFoldingRejectsNonASCIIAliases covers R4 P2-4:
// Unicode pairs that NTFS upcase-folds identically (such as normal Greek sigma
// σ U+03C3 vs final Greek sigma ς U+03C2, both -> Σ U+03A3) must collide for
// both directory prefixes and final filenames.
func TestPortableCaseFoldingRejectsNonASCIIAliases(t *testing.T) {
	// Final component collision: σ vs ς.
	revFinal := BundleRevision{
		ID: "rev-sigma-final", Revision: 1,
		Artifacts: []Artifact{
			{ID: "a1", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/αβσ.md", Files: []ArtifactFile{{Path: "αβσ.md", Content: []byte("1\n")}}},
			{ID: "a2", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/αβς.md", Files: []ArtifactFile{{Path: "αβς.md", Content: []byte("2\n")}}},
		},
	}
	if err := SealBundle(&revFinal); err == nil {
		t.Fatal("SealBundle(Greek σ vs ς target) succeeded, want case-fold collision error")
	}

	// Shared parent directory spelling collision: σ vs ς.
	revDir := BundleRevision{
		ID: "rev-sigma-dir", Revision: 1,
		Artifacts: []Artifact{
			{ID: "d1", Kind: ArtifactRule, Scope: "team", TargetPath: "dirσ/one.md", Files: []ArtifactFile{{Path: "one.md", Content: []byte("1\n")}}},
			{ID: "d2", Kind: ArtifactRule, Scope: "team", TargetPath: "dirς/two.md", Files: []ArtifactFile{{Path: "two.md", Content: []byte("2\n")}}},
		},
	}
	if err := SealBundle(&revDir); err == nil {
		t.Fatal("SealBundle(Greek σ vs ς parent dir) succeeded, want inconsistent directory spelling error")
	}

	// File-inside-artifact collision: σ vs ς.
	revFiles := BundleRevision{
		ID: "rev-sigma-files", Revision: 1,
		Artifacts: []Artifact{{
			ID: "s1", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/s1",
			Files: []ArtifactFile{
				{Path: "subσ/a.md", Content: []byte("1\n")},
				{Path: "subς/b.md", Content: []byte("2\n")},
			},
		}},
	}
	if err := SealBundle(&revFiles); err == nil {
		t.Fatal("SealBundle(Greek σ vs ς staged subdirs) succeeded, want collision error")
	}
}

// TestInterruptedBackupCleanupResumesSafelyAndStagedRequiresProvenance covers
// R4 P1-4 & P2-5:
//  1. After the second rename publishes v2 and backup is transitioned to the
//     cleanup slot, simulating partial deletion that removes the backup's
//     .symmetry-provenance.json BEFORE exit still recovers cleanly on replay.
//  2. Recovery refuses to delete an unowned staged directory lacking matching
//     provenance.
//  3. Recovery refuses an unowned/world-accessible pre-existing .symmetry-txn.
func TestInterruptedBackupCleanupResumesSafelyAndStagedRequiresProvenance(t *testing.T) {
	// Part 1: Interrupted cleanup after second rename + cleanup mark, with
	// provenance already deleted from the cleanup slot.
	t.Run("interrupted_backup_cleanup_after_provenance_removed", func(t *testing.T) {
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

		txnID := "1122334455667788"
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

		simCrash := errors.New("crash mid-cleanup")
		err = publishDirectoryUpdate(root, txnRoot, parentRoot, "skills/team--alpha", baseName, "skill-alpha", txnID, func(stage string) error {
			if stage == "after_cleanup_mark" {
				return simCrash
			}
			return nil
		})
		if !errors.Is(err, simCrash) {
			t.Fatalf("publishDirectoryUpdate() error = %v, want %v", err, simCrash)
		}
		// Simulate RemoveAll having already deleted the backup's provenance file
		// before process exit / transient error.
		cleanupName := txnCleanupName("skills/team--alpha", txnID)
		if err := txnRoot.Remove(path.Join(cleanupName, provenanceFileName)); err != nil {
			t.Fatalf("Remove(cleanup provenance) error = %v", err)
		}
		// Replay recovery must finish deleting the cleanup slot and receipt,
		// leaving the newly published v2 tree intact and unblocked.
		if err := engine.ReconcileInterruptedSwaps(v1); err != nil {
			t.Fatalf("ReconcileInterruptedSwaps(mid-cleanup) error = %v", err)
		}
		if _, err := txnRoot.Lstat(cleanupName); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup slot still exists after recovery: err = %v", err)
		}
		if _, err := txnRoot.Lstat(txnReceiptName("skills/team--alpha")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("swap receipt still exists after recovery: err = %v", err)
		}
		got, err := root.ReadFile("skills/team--alpha/SKILL.md")
		if err != nil || string(got) != "v2\n" {
			t.Fatalf("live SKILL.md = %q (err %v), want v2", got, err)
		}
	})

	// Part 2: Recovery refuses deleting an unowned staged tree lacking provenance.
	t.Run("unowned_staged_tree_refused", func(t *testing.T) {
		engine, _ := testEngine(t)
		if err := os.MkdirAll(filepath.Join(engine.ManagedRoot, "skills"), 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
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

		txnID := "fedcba9876543210"
		stagedName := txnStagedName("skills/team--alpha", txnID)
		if err := txnRoot.Mkdir(stagedName, 0o700); err != nil {
			t.Fatalf("Mkdir(staged) error = %v", err)
		}
		if err := writeFileInRoot(txnRoot, path.Join(stagedName, "user.txt"), []byte("keep\n"), 0o600); err != nil {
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
		v1 := sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
			ID: "skill-alpha", Kind: ArtifactSkill, Scope: "team", TargetPath: "skills/team--alpha",
			Files: []ArtifactFile{{Path: "SKILL.md", Content: []byte("v1\n")}},
		}}})
		if err := engine.ReconcileInterruptedSwaps(v1); !errors.Is(err, ErrBundleIntegrity) {
			t.Fatalf("ReconcileInterruptedSwaps(unowned staged) error = %v, want ErrBundleIntegrity", err)
		}
		if got, err := txnRoot.ReadFile(path.Join(stagedName, "user.txt")); err != nil || string(got) != "keep\n" {
			t.Fatalf("unowned staged tree was deleted or modified: %q (err %v)", got, err)
		}
	})

	// Part 3: Pre-existing non-private .symmetry-txn directory is rejected.
	t.Run("non_private_txn_dir_rejected", func(t *testing.T) {
		engine, _ := testEngine(t)
		txnDir := filepath.Join(engine.ManagedRoot, txnNamespaceDir)
		if err := os.MkdirAll(txnDir, 0o777); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(txnDir, 0o755); err != nil {
				t.Fatalf("Chmod() error = %v", err)
			}
		}
		root, err := engine.managedRoot()
		if err != nil {
			t.Fatalf("managedRoot() error = %v", err)
		}
		defer root.Close()
		if _, _, err := openTxnRootIfExists(root); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("openTxnRootIfExists(non-private inherited dir) error = %v, want ErrUnsafePath", err)
		}
	})
}

// TestConcurrentNoReplaceDestinationCreation covers R4 P1-1:
// racing exclusive installs against the same target must allow AT MOST one
// winner while every other concurrent installer fails closed with
// ErrUnmanagedCollision without overwriting the winner's content.
func TestConcurrentNoReplaceDestinationCreation(t *testing.T) {
	root, err := openRoot(t.TempDir(), true)
	if err != nil {
		t.Fatalf("openRoot() error = %v", err)
	}
	defer root.Close()
	if err := root.MkdirAll("rules", 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	const workers = 12
	var wg sync.WaitGroup
	start := make(chan struct{})
	wins := make(chan string, workers)
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := []byte("winner-" + string(rune('A'+id)) + "\n")
			<-start
			err := writeFileAtomically(root, "rules/raced.md", payload, 0o644, true)
			if err == nil {
				wins <- string(payload)
				return
			}
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(wins)
	close(errs)

	var winnerPayloads []string
	for w := range wins {
		winnerPayloads = append(winnerPayloads, w)
	}
	if len(winnerPayloads) != 1 {
		t.Fatalf("concurrent exclusive creates had %d winners (%v), want exactly 1", len(winnerPayloads), winnerPayloads)
	}
	for err := range errs {
		if !errors.Is(err, ErrUnmanagedCollision) {
			t.Fatalf("concurrent loser error = %v, want ErrUnmanagedCollision", err)
		}
	}
	got, err := root.ReadFile("rules/raced.md")
	if err != nil || string(got) != winnerPayloads[0] {
		t.Fatalf("final file content = %q (err %v), want %q", got, err, winnerPayloads[0])
	}
}

// TestHandleAnchoredPublishPinsParentAgainstAncestorExchange covers R4 P1-1:
// once openNonReparseParent anchors a parent *os.Root handle:
//   - On Windows, the open kernel directory handle actively blocks renaming any
//     ancestor directory (Access is denied / sharing violation), preventing
//     ancestor exchange completely while publication proceeds.
//   - On POSIX, if an ancestor IS renamed and replaced by a decoy directory at
//     the old path string, publication stays anchored to the original directory
//     inode and never writes into the decoy.
func TestHandleAnchoredPublishPinsParentAgainstAncestorExchange(t *testing.T) {
	base := t.TempDir()
	root, err := openRoot(base, true)
	if err != nil {
		t.Fatalf("openRoot() error = %v", err)
	}
	defer root.Close()
	if err := root.MkdirAll("sub/child", 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	parentRoot, baseName, err := openNonReparseParent(root, "sub/child/item.md", false)
	if err != nil {
		t.Fatalf("openNonReparseParent() error = %v", err)
	}
	defer parentRoot.Close()

	renameErr := root.Rename("sub", "sub-moved")
	if runtime.GOOS == "windows" {
		if renameErr == nil {
			t.Fatal("Windows allowed renaming ancestor of an open anchored parent handle")
		}
		// Publish still succeeds strictly inside the pinned handle.
		if err := createExclusiveFileAtomically(parentRoot, baseName, []byte("anchored\n"), 0o600); err != nil {
			t.Fatalf("createExclusiveFileAtomically() error = %v", err)
		}
		got, err := root.ReadFile("sub/child/item.md")
		if err != nil || string(got) != "anchored\n" {
			t.Fatalf("pinned directory missing file: got %q (err %v)", got, err)
		}
		return
	}
	if renameErr != nil {
		t.Fatalf("Rename(sub -> sub-moved) error = %v", renameErr)
	}
	if err := root.MkdirAll("sub/child", 0o755); err != nil {
		t.Fatalf("MkdirAll(decoy sub/child) error = %v", err)
	}

	// Exclusive publication through the anchored parentRoot must land inside
	// the original directory (now at sub-moved/child), NEVER the decoy sub/child.
	if err := createExclusiveFileAtomically(parentRoot, baseName, []byte("anchored\n"), 0o600); err != nil {
		t.Fatalf("createExclusiveFileAtomically() error = %v", err)
	}
	if _, err := root.Lstat("sub/child/item.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write escaped into substituted decoy directory sub/child: err = %v", err)
	}
	got, err := root.ReadFile("sub-moved/child/item.md")
	if err != nil || string(got) != "anchored\n" {
		t.Fatalf("original anchored directory missing file: got %q (err %v)", got, err)
	}
}
