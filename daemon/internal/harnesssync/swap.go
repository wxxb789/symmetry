package harnesssync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
)

// directorySwapReceipt lives strictly inside the reserved daemon-owned
// .symmetry-txn namespace. It carries ONLY the target path, owning artifact ID,
// transaction ID, and expected new projection identity; all backup/staged/
// cleanup paths are derived internally from (Target, TxnID) and never read from
// arbitrary receipt-supplied paths.
type directorySwapReceipt struct {
	Target                 string `json:"target"`
	ArtifactID             string `json:"artifact_id"`
	TxnID                  string `json:"txn_id"`
	ExpectedBundleRevID    string `json:"expected_bundle_revision_id,omitempty"`
	ExpectedBundleRevision int64  `json:"expected_bundle_revision,omitempty"`
	ExpectedManifestSHA256 string `json:"expected_manifest_sha256,omitempty"`
	ExpectedContentSHA256  string `json:"expected_content_sha256,omitempty"`
}

func targetTxnKey(target string) string {
	return sha256Hex([]byte(target))[:24]
}

func txnReceiptName(target string) string {
	return "swap-" + targetTxnKey(target) + ".json"
}

func txnBackupName(target, txnID string) string {
	return "backup-" + targetTxnKey(target) + "-" + txnID
}

func txnStagedName(target, txnID string) string {
	return "stage-" + targetTxnKey(target) + "-" + txnID
}

// txnCleanupName is the private, independently recognizable cleanup slot that
// a provenance-verified backup is durably moved into before recursive deletion.
// Because the backup was already verified BEFORE moving into cleanup-, replay
// after a crash mid-RemoveAll (even after .symmetry-provenance.json was deleted)
// can safely resume and finish deleting cleanup- without getting blocked.
func txnCleanupName(target, txnID string) string {
	return "cleanup-" + targetTxnKey(target) + "-" + txnID
}

// txnStagedCleanupName is the private cleanup slot that a provenance-verified
// staged directory is durably moved into before recursive deletion, sharing
// the exact same replay-safe verify -> move-to-cleanup-slot -> RemoveAll
// contract as backup cleanup.
func txnStagedCleanupName(target, txnID string) string {
	return "cleanup-stage-" + targetTxnKey(target) + "-" + txnID
}

// expectedProjectionMatches reports whether liveProv proves that the second
// rename committed the exact new projection named by receipt.
func expectedProjectionMatches(receipt directorySwapReceipt, liveProv ProvenanceEntry) bool {
	if liveProv.ArtifactID != receipt.ArtifactID || liveProv.TargetPath != receipt.Target {
		return false
	}
	if receipt.ExpectedContentSHA256 == "" {
		return false
	}
	return liveProv.BundleRevisionID == receipt.ExpectedBundleRevID &&
		liveProv.BundleRevision == receipt.ExpectedBundleRevision &&
		liveProv.ManifestSHA256 == receipt.ExpectedManifestSHA256 &&
		liveProv.ContentSHA256 == receipt.ExpectedContentSHA256
}

// verifyAndMoveToCleanupSlot verifies that srcName inside txnRoot is a real
// non-reparse directory carrying provenance matching (receipt.ArtifactID,
// receipt.Target), then atomically moves it into cleanupSlot inside txnRoot.
func verifyAndMoveToCleanupSlot(txnRoot *os.Root, srcName, cleanupSlot, label string, receipt directorySwapReceipt) error {
	info, err := txnRoot.Lstat(srcName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	rel := path.Join(txnNamespaceDir, srcName)
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %s %s is not a real directory", ErrUnsafePath, label, rel)
	}
	if reparse, rErr := isPlatformReparsePoint(txnRoot, srcName); rErr == nil && reparse {
		return fmt.Errorf("%w: %s %s is a reparse point", ErrUnsafePath, label, rel)
	}
	prov, provOK, provErr := readProvenanceReceipt(txnRoot, srcName)
	if provErr != nil {
		return provErr
	}
	if !provOK || prov.ArtifactID != receipt.ArtifactID || prov.TargetPath != receipt.Target {
		return fmt.Errorf("%w: %s %s ownership mismatch", ErrBundleIntegrity, label, rel)
	}
	if err := renameNoReplaceDir(txnRoot, srcName, cleanupSlot); err != nil {
		return fmt.Errorf("harnesssync: mark %s %s for cleanup: %w", label, rel, err)
	}
	return nil
}

// removeCleanupSlot safely removes a previously verified cleanup slot inside
// txnRoot without requiring .symmetry-provenance.json to survive partial
// deletion across crashes/replays.
func removeCleanupSlot(txnRoot *os.Root, cleanupSlot, label string) error {
	info, err := txnRoot.Lstat(cleanupSlot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	rel := path.Join(txnNamespaceDir, cleanupSlot)
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %s cleanup %s is not a real directory", ErrUnsafePath, label, rel)
	}
	if reparse, rErr := isPlatformReparsePoint(txnRoot, cleanupSlot); rErr == nil && reparse {
		return fmt.Errorf("%w: %s cleanup %s is a reparse point", ErrUnsafePath, label, rel)
	}
	if err := txnRoot.RemoveAll(cleanupSlot); err != nil {
		return fmt.Errorf("harnesssync: cleanup %s %s: %w", label, rel, err)
	}
	return nil
}
func validTxnID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for _, r := range id {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// openPrivateTxnRoot creates (if absent) or opens the private daemon-owned
// .symmetry-txn directory, verifying non-reparse identity and private
// owner-only permissions/ACL before trusting it.
func openPrivateTxnRoot(root *os.Root) (*os.Root, error) {
	return createPrivateDir(root, txnNamespaceDir)
}

func openTxnRootIfExists(root *os.Root) (*os.Root, bool, error) {
	info, err := root.Lstat(txnNamespaceDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, false, fmt.Errorf("%w: reserved transaction dir %s is not a real directory", ErrUnsafePath, txnNamespaceDir)
	}
	txnRoot, err := openVerifiedChildDirRoot(root, txnNamespaceDir, 0o700, false)
	if err != nil {
		return nil, false, err
	}
	if err := verifyPrivateOwnedDir(txnRoot); err != nil {
		_ = txnRoot.Close()
		return nil, false, err
	}
	return txnRoot, true, nil
}

func hasPendingOwnedDirectorySwap(root *os.Root, target, artifactID string) (bool, error) {
	txnRoot, exists, err := openTxnRootIfExists(root)
	if err != nil || !exists {
		return false, err
	}
	defer txnRoot.Close()
	receipt, ok, err := readSwapReceipt(txnRoot, target)
	if err != nil || !ok {
		return false, err
	}
	if receipt.ArtifactID != artifactID {
		return false, nil
	}
	backupName := txnBackupName(target, receipt.TxnID)
	if _, err := txnRoot.Lstat(backupName); err == nil {
		return true, nil
	}
	return false, nil
}

func readSwapReceipt(txnRoot *os.Root, target string) (directorySwapReceipt, bool, error) {
	receiptName := txnReceiptName(target)
	info, err := txnRoot.Lstat(receiptName)
	if errors.Is(err, fs.ErrNotExist) {
		return directorySwapReceipt{}, false, nil
	}
	if err != nil {
		return directorySwapReceipt{}, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return directorySwapReceipt{}, false, fmt.Errorf("%w: swap receipt %s is not a regular file", ErrUnsafePath, receiptName)
	}
	raw, err := txnRoot.ReadFile(receiptName)
	if err != nil {
		return directorySwapReceipt{}, false, err
	}
	var receipt directorySwapReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return directorySwapReceipt{}, false, fmt.Errorf("%w: corrupt swap receipt %s: %v", ErrBundleIntegrity, receiptName, err)
	}
	if receipt.Target != target || receipt.ArtifactID == "" || !validTxnID(receipt.TxnID) {
		return directorySwapReceipt{}, false, fmt.Errorf("%w: invalid swap receipt %s", ErrBundleIntegrity, receiptName)
	}
	return receipt, true, nil
}

// reconcileDirectorySwap completes or rolls back a previously interrupted
// directory swap using ONLY daemon-derived paths inside the reserved
// private daemon-owned .symmetry-txn namespace. It anchors both target parent
// and txnRoot on verified handles, proves provenance of both backup and staged
// trees before restoring or deleting, transitions verified backups into a
// cleanup-marked slot before RemoveAll so interrupted deletion is replay-safe,
// and preserves the swap receipt if any cleanup step fails.
func reconcileDirectorySwap(root *os.Root, target, artifactID string) error {
	txnRoot, exists, err := openTxnRootIfExists(root)
	if err != nil || !exists {
		return err
	}
	defer txnRoot.Close()
	receipt, ok, err := readSwapReceipt(txnRoot, target)
	if err != nil || !ok {
		return err
	}
	if artifactID != "" && receipt.ArtifactID != artifactID {
		return fmt.Errorf("%w: swap receipt owner %q does not match artifact %q", ErrBundleIntegrity, receipt.ArtifactID, artifactID)
	}
	backupName := txnBackupName(target, receipt.TxnID)
	stagedName := txnStagedName(target, receipt.TxnID)
	cleanupName := txnCleanupName(target, receipt.TxnID)
	stagedCleanupName := txnStagedCleanupName(target, receipt.TxnID)
	backupRel := path.Join(txnNamespaceDir, backupName)

	parentRoot, baseName, err := openNonReparseParent(root, target, false)
	if err != nil {
		return err
	}
	defer parentRoot.Close()

	targetInfo, targetErr := parentRoot.Lstat(baseName)
	targetExists := targetErr == nil
	if targetErr != nil && !errors.Is(targetErr, fs.ErrNotExist) {
		return targetErr
	}
	if targetExists {
		if reparse, rErr := isPlatformReparsePoint(parentRoot, baseName); rErr == nil && reparse {
			return fmt.Errorf("%w: target %s is a reparse point", ErrUnsafePath, target)
		}
	}
	backupInfo, backupErr := txnRoot.Lstat(backupName)
	backupExists := backupErr == nil
	if backupErr != nil && !errors.Is(backupErr, fs.ErrNotExist) {
		return backupErr
	}
	if backupExists {
		if backupInfo.Mode()&fs.ModeSymlink != 0 || !backupInfo.IsDir() {
			return fmt.Errorf("%w: swap backup %s is not a real directory", ErrUnsafePath, backupRel)
		}
		if reparse, rErr := isPlatformReparsePoint(txnRoot, backupName); rErr == nil && reparse {
			return fmt.Errorf("%w: swap backup %s is a reparse point", ErrUnsafePath, backupRel)
		}
		prov, provOK, provErr := readProvenanceReceipt(txnRoot, backupName)
		if provErr != nil {
			return provErr
		}
		if !provOK || prov.ArtifactID != receipt.ArtifactID || prov.TargetPath != target {
			return fmt.Errorf("%w: swap backup %s ownership mismatch", ErrBundleIntegrity, backupRel)
		}
	}
	stagedExists := false
	if _, sErr := txnRoot.Lstat(stagedName); sErr == nil {
		stagedExists = true
	} else if !errors.Is(sErr, fs.ErrNotExist) {
		return sErr
	}
	if !targetExists && backupExists {
		// Restore atomically without replacing any concurrently created target.
		if err := renameNoReplaceBetweenRoots(txnRoot, backupName, parentRoot, baseName); err != nil {
			return fmt.Errorf("harnesssync: restore interrupted directory swap %s: %w", target, err)
		}
		backupExists = false
	}
	if targetExists && backupExists {
		// Backup is still present alongside an existing live target. Only treat
		// the swap as committed (and discard the backup) when the staged slot
		// is gone AND the live target proves the expected new projection
		// identity. Otherwise an unmanaged entry appeared after the first
		// rename and blocked both publish and restore: preserve the backup and
		// fail with ErrUnmanagedCollision.
		committed := false
		if !stagedExists && targetInfo.IsDir() {
			liveProv, liveOK, liveErr := readProvenanceReceipt(parentRoot, baseName)
			if liveErr != nil {
				return liveErr
			}
			if liveOK && expectedProjectionMatches(receipt, liveProv) {
				committed = true
			}
		}
		if !committed {
			return fmt.Errorf("%w: interrupted swap for %s found unrelated live target; backup preserved", ErrUnmanagedCollision, target)
		}
	}
	if backupExists {
		// Durably transition the provenance-verified backup into the cleanup-
		// marked slot before recursive deletion so a crash after deleting its
		// provenance file can safely resume cleanup on the next replay.
		if err := renameNoReplaceDir(txnRoot, backupName, cleanupName); err != nil {
			return fmt.Errorf("harnesssync: mark swap backup %s for cleanup: %w", backupRel, err)
		}
	}
	if err := removeCleanupSlot(txnRoot, cleanupName, "swap backup"); err != nil {
		return err
	}
	// Share the exact same verify -> move-to-cleanup-slot -> RemoveAll sequence
	// for verified staged directories so a crash mid-staged-cleanup is also
	// replay-safe after its provenance receipt is removed.
	if err := verifyAndMoveToCleanupSlot(txnRoot, stagedName, stagedCleanupName, "swap staging", receipt); err != nil {
		return err
	}
	if err := removeCleanupSlot(txnRoot, stagedCleanupName, "swap staging"); err != nil {
		return err
	}
	return txnRoot.Remove(txnReceiptName(target))
}

// publishSwapReceiptAtomically writes the swap receipt to a temporary file
// inside txnRoot and renames it atomically to the deterministic receipt name
// before any live tree rename begins.
func publishSwapReceiptAtomically(txnRoot *os.Root, target string, receipt directorySwapReceipt, crashAt func(stage string) error) error {
	receiptBytes, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	receiptName := txnReceiptName(target)
	tempName := ".tmp-" + receiptName + "-" + randomSuffix()
	if err := writeFileInRoot(txnRoot, tempName, receiptBytes, 0o600); err != nil {
		return err
	}
	if crashAt != nil {
		if err := crashAt("before_receipt_publish"); err != nil {
			return err
		}
	}
	if err := txnRoot.Rename(tempName, receiptName); err != nil {
		_ = txnRoot.Remove(tempName)
		return err
	}
	return nil
}

// publishDirectoryUpdate executes the crash-recoverable directory swap using
// daemon-derived paths in the private .symmetry-txn handle, handle-anchored
// atomic no-replace renames between parentRoot and txnRoot, and cleanup-slot
// transition before recursive backup deletion.
func publishDirectoryUpdate(root, txnRoot, parentRoot *os.Root, target, baseName, artifactID, txnID string, crashAt func(stage string) error) error {
	_ = root
	backupName := txnBackupName(target, txnID)
	stagedName := txnStagedName(target, txnID)
	cleanupName := txnCleanupName(target, txnID)
	backupRel := path.Join(txnNamespaceDir, backupName)
	stagedRel := path.Join(txnNamespaceDir, stagedName)
	receiptName := txnReceiptName(target)

	if _, err := txnRoot.Lstat(backupName); err == nil {
		return fmt.Errorf("%w: backup slot %s already exists", ErrBundleIntegrity, backupRel)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if info, err := txnRoot.Lstat(stagedName); err != nil || !info.IsDir() {
		if err == nil {
			err = ErrBundleIntegrity
		}
		return fmt.Errorf("harnesssync: staged tree %s missing: %w", stagedRel, err)
	}
	stagedProv, stagedProvOK, stagedProvErr := readProvenanceReceipt(txnRoot, stagedName)
	if stagedProvErr != nil {
		return stagedProvErr
	}
	if !stagedProvOK || stagedProv.ArtifactID != artifactID || stagedProv.TargetPath != target {
		return fmt.Errorf("%w: staged tree %s missing matching provenance", ErrBundleIntegrity, stagedRel)
	}
	if stagedProv.ContentSHA256 == "" {
		return fmt.Errorf("%w: staged tree %s missing expected content digest", ErrBundleIntegrity, stagedRel)
	}
	if info, err := parentRoot.Lstat(baseName); err != nil {
		return err
	} else if !info.IsDir() {
		return ErrUnmanagedCollision
	}
	if reparse, err := isPlatformReparsePoint(parentRoot, baseName); err == nil && reparse {
		return fmt.Errorf("%w: target %s became a reparse point", ErrUnsafePath, target)
	}
	receipt := directorySwapReceipt{
		Target:                 target,
		ArtifactID:             artifactID,
		TxnID:                  txnID,
		ExpectedBundleRevID:    stagedProv.BundleRevisionID,
		ExpectedBundleRevision: stagedProv.BundleRevision,
		ExpectedManifestSHA256: stagedProv.ManifestSHA256,
		ExpectedContentSHA256:  stagedProv.ContentSHA256,
	}
	if err := publishSwapReceiptAtomically(txnRoot, target, receipt, crashAt); err != nil {
		return err
	}
	if crashAt != nil {
		if err := crashAt("before_first_rename"); err != nil {
			return err
		}
	}
	if err := renameNoReplaceBetweenRoots(parentRoot, baseName, txnRoot, backupName); err != nil {
		_ = txnRoot.Remove(receiptName)
		return err
	}
	if crashAt != nil {
		if err := crashAt("after_first_rename"); err != nil {
			return err
		}
	}
	if err := renameNoReplaceBetweenRoots(txnRoot, stagedName, parentRoot, baseName); err != nil {
		if restoreErr := renameNoReplaceBetweenRoots(txnRoot, backupName, parentRoot, baseName); restoreErr != nil {
			return fmt.Errorf("harnesssync: publish %s failed (%v) and restore failed (%w)", target, err, restoreErr)
		}
		_ = txnRoot.Remove(receiptName)
		return err
	}
	if crashAt != nil {
		if err := crashAt("after_second_rename"); err != nil {
			return err
		}
	}
	// Transition verified backup into the cleanup-marked slot before RemoveAll
	// so a crash or failure mid-deletion can safely resume without requiring
	// the backup's provenance file to survive partial deletion.
	if err := renameNoReplaceDir(txnRoot, backupName, cleanupName); err != nil {
		return fmt.Errorf("harnesssync: mark swap backup %s for cleanup: %w", backupRel, err)
	}
	if crashAt != nil {
		if err := crashAt("after_cleanup_mark"); err != nil {
			return err
		}
	}
	if err := txnRoot.RemoveAll(cleanupName); err != nil {
		return fmt.Errorf("harnesssync: cleanup swap backup %s: %w", backupRel, err)
	}
	if err := txnRoot.Remove(receiptName); err != nil {
		return fmt.Errorf("harnesssync: remove swap receipt %s: %w", receiptName, err)
	}
	return nil
}

func publishDirectory(root *os.Root, target, temporary string, install bool) error {
	parentRoot, baseName, err := openNonReparseParent(root, target, true)
	if err != nil {
		return err
	}
	defer parentRoot.Close()
	if install {
		return renameNoReplaceDir(parentRoot, path.Base(temporary), baseName)
	}
	txnRoot, err := openPrivateTxnRoot(root)
	if err != nil {
		return err
	}
	defer txnRoot.Close()
	prov, ok, err := readProvenanceReceipt(parentRoot, baseName)
	if err != nil {
		return err
	}
	artifactID := "direct"
	if ok && prov.ArtifactID != "" {
		artifactID = prov.ArtifactID
	}
	txnID := randomSuffix()
	stagedName := txnStagedName(target, txnID)
	if _, statErr := parentRoot.Lstat(path.Base(temporary)); statErr != nil {
		return statErr
	}
	if err := renameNoReplaceBetweenRoots(parentRoot, path.Base(temporary), txnRoot, stagedName); err != nil {
		return err
	}
	return publishDirectoryUpdate(root, txnRoot, parentRoot, target, baseName, artifactID, txnID, nil)
}
