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
// and transaction ID; all backup/staged paths are derived internally from
// (Target, TxnID) and never read from arbitrary receipt-supplied paths.
type directorySwapReceipt struct {
	Target     string `json:"target"`
	ArtifactID string `json:"artifact_id"`
	TxnID      string `json:"txn_id"`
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
	if reparse, err := isPlatformReparsePoint(root, txnNamespaceDir); err != nil {
		return nil, false, err
	} else if reparse {
		return nil, false, fmt.Errorf("%w: reserved transaction dir %s is a reparse point", ErrUnsafePath, txnNamespaceDir)
	}
	txnRoot, err := root.OpenRoot(txnNamespaceDir)
	if err != nil {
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
// .symmetry-txn namespace. It proves backup ownership via its provenance
// receipt before restoring or deleting anything, and preserves the swap
// receipt if any cleanup step fails.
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
	backupRel := path.Join(txnNamespaceDir, backupName)
	stagedRel := path.Join(txnNamespaceDir, stagedName)

	if err := ensureNoSymlinkParent(root, target); err != nil {
		return err
	}
	_, targetErr := root.Lstat(target)
	targetExists := targetErr == nil
	if targetErr != nil && !errors.Is(targetErr, fs.ErrNotExist) {
		return targetErr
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
		prov, provOK, provErr := readProvenanceReceipt(txnRoot, backupName)
		if provErr != nil {
			return provErr
		}
		if !provOK || prov.ArtifactID != receipt.ArtifactID || prov.TargetPath != target {
			return fmt.Errorf("%w: swap backup %s ownership mismatch", ErrBundleIntegrity, backupRel)
		}
	}
	if !targetExists && backupExists {
		if err := root.Rename(backupRel, target); err != nil {
			return fmt.Errorf("harnesssync: restore interrupted directory swap %s: %w", target, err)
		}
		backupExists = false
	}
	if backupExists {
		if err := txnRoot.RemoveAll(backupName); err != nil {
			return fmt.Errorf("harnesssync: cleanup swap backup %s: %w", backupRel, err)
		}
	}
	if stagedInfo, sErr := txnRoot.Lstat(stagedName); sErr == nil {
		if stagedInfo.Mode()&fs.ModeSymlink != 0 || !stagedInfo.IsDir() {
			return fmt.Errorf("%w: swap staging %s is not a real directory", ErrUnsafePath, stagedRel)
		}
		if err := txnRoot.RemoveAll(stagedName); err != nil {
			return fmt.Errorf("harnesssync: cleanup swap staging %s: %w", stagedRel, err)
		}
	} else if !errors.Is(sErr, fs.ErrNotExist) {
		return sErr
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
// daemon-derived paths in .symmetry-txn and atomic receipt publication.
func publishDirectoryUpdate(root, txnRoot, parentRoot *os.Root, target, baseName, artifactID, txnID string, crashAt func(stage string) error) error {
	backupName := txnBackupName(target, txnID)
	stagedName := txnStagedName(target, txnID)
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
	if info, err := parentRoot.Lstat(baseName); err != nil {
		return err
	} else if !info.IsDir() {
		return ErrUnmanagedCollision
	}
	if reparse, err := isPlatformReparsePoint(parentRoot, baseName); err == nil && reparse {
		return fmt.Errorf("%w: target %s became a reparse point", ErrUnsafePath, target)
	}
	if err := ensureNoSymlinkParent(root, target); err != nil {
		return err
	}
	receipt := directorySwapReceipt{
		Target:     target,
		ArtifactID: artifactID,
		TxnID:      txnID,
	}
	if err := publishSwapReceiptAtomically(txnRoot, target, receipt, crashAt); err != nil {
		return err
	}
	if crashAt != nil {
		if err := crashAt("before_first_rename"); err != nil {
			return err
		}
	}
	if err := root.Rename(target, backupRel); err != nil {
		_ = txnRoot.Remove(receiptName)
		return err
	}
	if crashAt != nil {
		if err := crashAt("after_first_rename"); err != nil {
			return err
		}
	}
	if err := root.Rename(stagedRel, target); err != nil {
		if restoreErr := root.Rename(backupRel, target); restoreErr != nil {
			return fmt.Errorf("harnesssync: publish %s failed (%v) and restore failed (%w)", target, err, restoreErr)
		}
		_ = txnRoot.Remove(receiptName)
		return err
	}
	if err := txnRoot.RemoveAll(backupName); err != nil {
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
	txnRoot, err := openSubRoot(root, txnNamespaceDir, 0o700)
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
	if _, statErr := root.Lstat(temporary); statErr != nil {
		return statErr
	}
	if err := root.Rename(temporary, path.Join(txnNamespaceDir, stagedName)); err != nil {
		return err
	}
	return publishDirectoryUpdate(root, txnRoot, parentRoot, target, baseName, artifactID, txnID, nil)
}
