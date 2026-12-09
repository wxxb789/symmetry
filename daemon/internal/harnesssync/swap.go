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
// transaction ID, expected new projection identity (including unique per-swap
// commit token), and approved old backup identity; all backup/staged/cleanup
// paths are derived internally from (Target, TxnID) and never read from
// arbitrary receipt-supplied paths.
type directorySwapReceipt struct {
	Target                 string `json:"target"`
	ArtifactID             string `json:"artifact_id"`
	TxnID                  string `json:"txn_id"`
	ExpectedBundleRevID    string `json:"expected_bundle_revision_id,omitempty"`
	ExpectedBundleRevision int64  `json:"expected_bundle_revision,omitempty"`
	ExpectedManifestSHA256 string `json:"expected_manifest_sha256,omitempty"`
	ExpectedContentSHA256  string `json:"expected_content_sha256,omitempty"`
	ExpectedSwapToken      string `json:"expected_swap_token,omitempty"`
	ExpectedOldBundleRevID string `json:"expected_old_bundle_revision_id,omitempty"`
	ExpectedOldContentSHA  string `json:"expected_old_content_sha256,omitempty"`
	ExpectedOldSwapToken   string `json:"expected_old_swap_token,omitempty"`
	ExpectedOldFSIdentity  string `json:"expected_old_fs_identity,omitempty"`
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
// rename committed the exact staged directory named by receipt, including its
// unique per-transaction SwapToken.
func expectedProjectionMatches(receipt directorySwapReceipt, liveProv ProvenanceEntry) bool {
	if liveProv.ArtifactID != receipt.ArtifactID || liveProv.TargetPath != receipt.Target {
		return false
	}
	if receipt.ExpectedContentSHA256 == "" || receipt.ExpectedSwapToken == "" {
		return false
	}
	return liveProv.BundleRevisionID == receipt.ExpectedBundleRevID &&
		liveProv.BundleRevision == receipt.ExpectedBundleRevision &&
		liveProv.ManifestSHA256 == receipt.ExpectedManifestSHA256 &&
		liveProv.ContentSHA256 == receipt.ExpectedContentSHA256 &&
		liveProv.SwapToken == receipt.ExpectedSwapToken
}

// expectedBackupMatches reports whether capturedProv inside the private backup
// slot matches the approved old managed directory that preflight inspected.
func expectedBackupMatches(receipt directorySwapReceipt, capturedProv ProvenanceEntry) bool {
	if capturedProv.ArtifactID != receipt.ArtifactID || capturedProv.TargetPath != receipt.Target {
		return false
	}
	if receipt.ExpectedOldBundleRevID != "" && capturedProv.BundleRevisionID != receipt.ExpectedOldBundleRevID {
		return false
	}
	if receipt.ExpectedOldContentSHA != "" && capturedProv.ContentSHA256 != receipt.ExpectedOldContentSHA {
		return false
	}
	if receipt.ExpectedOldSwapToken != "" && capturedProv.SwapToken != receipt.ExpectedOldSwapToken {
		return false
	}
	return true
}

// verifyCapturedBackup checks that backupName inside txnRoot is a real
// non-reparse directory matching BOTH the approved old directory's stable host
// filesystem identity AND its recorded provenance receipt. A distinct copied
// directory carrying copied provenance fails the filesystem-identity check and
// is rejected before commit or deletion.
func verifyCapturedBackup(txnRoot *os.Root, backupName string, receipt directorySwapReceipt) error {
	backupRel := path.Join(txnNamespaceDir, backupName)
	info, err := txnRoot.Lstat(backupName)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: captured backup %s is a symlink", ErrUnsafePath, backupRel)
	}
	if reparse, rErr := isPlatformReparsePoint(txnRoot, backupName); rErr == nil && reparse {
		return fmt.Errorf("%w: captured backup %s is a reparse point", ErrUnsafePath, backupRel)
	}
	if info.Mode().IsRegular() {
		return fmt.Errorf("%w: captured backup %s is a regular file", ErrUnmanagedCollision, backupRel)
	}
	backupRoot, err := openVerifiedChildDirRoot(txnRoot, backupName, 0o700, false)
	if err != nil {
		return err
	}
	defer backupRoot.Close()
	fsID, err := verifiedDirFSIdentity(backupRoot)
	if err != nil {
		return err
	}
	if receipt.ExpectedOldFSIdentity != "" && fsID != receipt.ExpectedOldFSIdentity {
		return fmt.Errorf("%w: captured backup %s filesystem identity %s does not match approved old directory %s", ErrUnmanagedCollision, backupRel, fsID, receipt.ExpectedOldFSIdentity)
	}
	prov, provOK, provErr := readProvenanceReceipt(backupRoot, ".")
	if provErr != nil {
		return provErr
	}
	if !provOK || !expectedBackupMatches(receipt, prov) {
		return fmt.Errorf("%w: captured backup %s does not match approved managed directory", ErrUnmanagedCollision, backupRel)
	}
	return nil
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
	backupInfo, backupErr := txnRoot.Lstat(backupName)
	backupExists := backupErr == nil
	if backupErr != nil && !errors.Is(backupErr, fs.ErrNotExist) {
		return backupErr
	}
	if targetExists && backupExists {
		if reparse, rErr := isPlatformReparsePoint(parentRoot, baseName); rErr == nil && reparse {
			return fmt.Errorf("%w: target %s is a reparse point", ErrUnsafePath, target)
		}
	}
	backupVerified := false
	var backupVerifyErr error
	if backupExists {
		isLink := backupInfo.Mode()&fs.ModeSymlink != 0
		if !isLink {
			if reparse, rErr := isPlatformReparsePoint(txnRoot, backupName); rErr == nil && reparse {
				isLink = true
			}
		}
		if isLink {
			// Never follow, open as a directory, or recursively delete a
			// captured symlink/reparse point; it is eligible ONLY for opaque
			// no-replace restoration when valid transaction evidence proves
			// the first rename captured it from the live target.
			backupVerifyErr = fmt.Errorf("%w: captured backup %s is a symlink/reparse point", ErrUnsafePath, backupRel)
		} else if backupInfo.IsDir() {
			if vErr := verifyCapturedBackup(txnRoot, backupName, receipt); vErr == nil {
				backupVerified = true
			} else if errors.Is(vErr, ErrUnsafePath) {
				return vErr
			} else {
				backupVerifyErr = vErr
			}
		} else if backupInfo.Mode().IsRegular() {
			backupVerifyErr = fmt.Errorf("%w: captured backup %s is a regular file", ErrUnmanagedCollision, backupRel)
		} else {
			return fmt.Errorf("%w: swap backup %s is neither a directory, regular file, nor symlink", ErrUnsafePath, backupRel)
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
		// Any demonstrably transaction-captured entry in the private
		// backup slot (a verified directory, an unverified replacement directory,
		// a regular file, or a symlink/reparse point that raced in at a
		// directory target before a crash)
		// is eligible for no-replace restoration whenever the live target is
		// absent, provided either it matches the approved old directory OR the
		// receipt + staged slot prove a real swap transaction captured it.
		if !backupVerified {
			if receipt.ExpectedSwapToken == "" || receipt.ExpectedOldFSIdentity == "" {
				return fmt.Errorf("%w: swap backup %s ownership mismatch", ErrBundleIntegrity, backupRel)
			}
			if stagedExists {
				stagedProv, stagedOK, stagedErr := readProvenanceReceipt(txnRoot, stagedName)
				if stagedErr != nil {
					return stagedErr
				}
				if !stagedOK || !expectedProjectionMatches(receipt, stagedProv) {
					return fmt.Errorf("%w: swap backup %s ownership mismatch", ErrBundleIntegrity, backupRel)
				}
			} else if _, cErr := txnRoot.Lstat(stagedCleanupName); cErr != nil {
				return fmt.Errorf("%w: swap backup %s ownership mismatch", ErrBundleIntegrity, backupRel)
			}
		}
		if err := renameNoReplaceBetweenRoots(txnRoot, backupName, parentRoot, baseName); err != nil {
			return fmt.Errorf("harnesssync: restore interrupted directory swap %s: %w", target, err)
		}
		backupExists = false
	}
	if targetExists && backupExists {
		if !backupVerified {
			if receipt.ExpectedSwapToken == "" || receipt.ExpectedOldFSIdentity == "" {
				return fmt.Errorf("%w: swap backup %s ownership mismatch", ErrBundleIntegrity, backupRel)
			}
			// Mismatch rollback could not restore while an unrelated live
			// target occupies target: NEVER delete the captured entry;
			// preserve it and report collision so replay restores once clear.
			return fmt.Errorf("%w: interrupted mismatch rollback for %s cannot restore while live target exists (%v); backup preserved", ErrUnmanagedCollision, target, backupVerifyErr)
		}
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
// atomic no-replace renames between parentRoot and txnRoot, post-capture backup
// provenance verification inside the private slot, and cleanup-slot transition
// before recursive backup deletion.
//
// Ownership of stagedName transfers to the swap receipt the instant
// publishSwapReceiptAtomically succeeds. The returned receiptPublished boolean
// tells callers whether replay now owns stagedName cleanup (true) or whether
// the caller still owns unreceipted staging (false).
func publishDirectoryUpdate(root, txnRoot, parentRoot *os.Root, target, baseName, artifactID, txnID string, crashAt func(stage string) error) error {
	_, err := publishDirectoryUpdateOwned(root, txnRoot, parentRoot, target, baseName, artifactID, txnID, nil, crashAt)
	return err
}

func publishDirectoryUpdateOwned(root, txnRoot, parentRoot *os.Root, target, baseName, artifactID, txnID string, approvedOld *approvedOldDirectory, crashAt func(stage string) error) (receiptPublished bool, err error) {
	_ = root
	backupName := txnBackupName(target, txnID)
	stagedName := txnStagedName(target, txnID)
	cleanupName := txnCleanupName(target, txnID)
	stagedCleanupName := txnStagedCleanupName(target, txnID)
	backupRel := path.Join(txnNamespaceDir, backupName)
	stagedRel := path.Join(txnNamespaceDir, stagedName)
	receiptName := txnReceiptName(target)

	if _, err := txnRoot.Lstat(backupName); err == nil {
		return false, fmt.Errorf("%w: backup slot %s already exists", ErrBundleIntegrity, backupRel)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if info, err := txnRoot.Lstat(stagedName); err != nil || !info.IsDir() {
		if err == nil {
			err = ErrBundleIntegrity
		}
		return false, fmt.Errorf("harnesssync: staged tree %s missing: %w", stagedRel, err)
	}
	stagedProv, stagedProvOK, stagedProvErr := readProvenanceReceipt(txnRoot, stagedName)
	if stagedProvErr != nil {
		return false, stagedProvErr
	}
	if !stagedProvOK || stagedProv.ArtifactID != artifactID || stagedProv.TargetPath != target {
		return false, fmt.Errorf("%w: staged tree %s missing matching provenance", ErrBundleIntegrity, stagedRel)
	}
	if stagedProv.ContentSHA256 == "" {
		return false, fmt.Errorf("%w: staged tree %s missing expected content digest", ErrBundleIntegrity, stagedRel)
	}
	// Ensure the staged tree carries a unique per-transaction SwapToken so
	// commit proof is bound to THIS exact staged directory, never to reusable
	// revision/digest metadata alone.
	if stagedProv.SwapToken == "" {
		stagedProv.SwapToken = txnID + "-" + randomSuffix()
		encoded, mErr := json.MarshalIndent(stagedProv, "", "  ")
		if mErr != nil {
			return false, mErr
		}
		if wErr := writeFileInRoot(txnRoot, path.Join(stagedName, provenanceFileName), append(encoded, '\n'), 0o644); wErr != nil {
			return false, wErr
		}
	}
	// Use the directory identity + provenance bound during Apply's plan
	// derivation when provided, keeping its handle open through the
	// post-capture comparison so the OS cannot recycle the directory's
	// inode/file-index during the swap. Direct callers without a pre-derived
	// approvedOld snapshot open and anchor the target directory handle here.
	var (
		oldFSID   string
		oldProv   ProvenanceEntry
		localHold *os.Root
	)
	if approvedOld != nil && approvedOld.fsID != "" {
		oldFSID = approvedOld.fsID
		oldProv = approvedOld.prov
		if oldProv.ArtifactID != artifactID || oldProv.TargetPath != target {
			return false, ErrUnmanagedCollision
		}
	} else {
		oldRoot, err := openVerifiedChildDirRoot(parentRoot, baseName, 0o700, false)
		if err != nil {
			if errors.Is(err, ErrUnsafePath) {
				if info, lErr := parentRoot.Lstat(baseName); lErr == nil && info.Mode()&fs.ModeSymlink == 0 && !info.IsDir() {
					if reparse, rErr := isPlatformReparsePoint(parentRoot, baseName); rErr == nil && !reparse {
						return false, ErrUnmanagedCollision
					}
				}
			}
			return false, err
		}
		localHold = oldRoot
		var idErr, oldProvErr error
		var oldProvOK bool
		oldFSID, idErr = verifiedDirFSIdentity(oldRoot)
		oldProv, oldProvOK, oldProvErr = readProvenanceReceipt(oldRoot, ".")
		if idErr != nil {
			_ = localHold.Close()
			return false, idErr
		}
		if oldProvErr != nil {
			_ = localHold.Close()
			return false, oldProvErr
		}
		if !oldProvOK || oldProv.ArtifactID != artifactID || oldProv.TargetPath != target {
			_ = localHold.Close()
			return false, ErrUnmanagedCollision
		}
	}
	releaseOldHold := func() {
		if localHold != nil {
			_ = localHold.Close()
			localHold = nil
		}
		if approvedOld != nil {
			approvedOld.close()
		}
	}
	defer releaseOldHold()
	receipt := directorySwapReceipt{
		Target:                 target,
		ArtifactID:             artifactID,
		TxnID:                  txnID,
		ExpectedBundleRevID:    stagedProv.BundleRevisionID,
		ExpectedBundleRevision: stagedProv.BundleRevision,
		ExpectedManifestSHA256: stagedProv.ManifestSHA256,
		ExpectedContentSHA256:  stagedProv.ContentSHA256,
		ExpectedSwapToken:      stagedProv.SwapToken,
		ExpectedOldBundleRevID: oldProv.BundleRevisionID,
		ExpectedOldContentSHA:  oldProv.ContentSHA256,
		ExpectedOldSwapToken:   oldProv.SwapToken,
		ExpectedOldFSIdentity:  oldFSID,
	}
	if err := publishSwapReceiptAtomically(txnRoot, target, receipt, crashAt); err != nil {
		return false, err
	}
	// From this point on, the swap receipt is live and owns stagedName cleanup.
	receiptPublished = true
	if crashAt != nil {
		if err := crashAt("before_first_rename"); err != nil {
			return true, err
		}
	}
	if err := renameNoReplaceBetweenRoots(parentRoot, baseName, txnRoot, backupName); err != nil {
		// First rename failed cleanly before moving live target: retire staged
		// tree via the single replay-safe cleanup-slot path, then drop receipt.
		if cErr := cleanupReceiptedStaging(txnRoot, stagedName, stagedCleanupName, receipt); cErr == nil {
			_ = txnRoot.Remove(receiptName)
		}
		return true, err
	}
	if crashAt != nil {
		if err := crashAt("after_first_rename"); err != nil {
			return true, err
		}
	}
	// Verify the captured backup inside the private slot BEFORE publishing the
	// staged tree or marking the backup for deletion. If an unmanaged directory
	// replaced the live target between preflight and the first rename, restore
	// it no-replace (or preserve it inside backupName on collision) and abort!
	if vErr := verifyCapturedBackup(txnRoot, backupName, receipt); vErr != nil {
		releaseOldHold()
		if restoreErr := renameNoReplaceBetweenRoots(txnRoot, backupName, parentRoot, baseName); restoreErr != nil {
			return true, fmt.Errorf("%w: captured backup failed verification (%v) and restore failed (%v)", ErrUnmanagedCollision, vErr, restoreErr)
		}
		if cErr := cleanupReceiptedStaging(txnRoot, stagedName, stagedCleanupName, receipt); cErr == nil {
			_ = txnRoot.Remove(receiptName)
		}
		return true, vErr
	}
	// The captured backup matched the approved old directory's identity while
	// the approved handle was still live, so ID recycling was impossible.
	// Release the handle now so Windows RemoveAll can delete the backup cleanly.
	releaseOldHold()
	if err := renameNoReplaceBetweenRoots(txnRoot, stagedName, parentRoot, baseName); err != nil {
		if restoreErr := renameNoReplaceBetweenRoots(txnRoot, backupName, parentRoot, baseName); restoreErr != nil {
			return true, fmt.Errorf("harnesssync: publish %s failed (%v) and restore failed (%w)", target, err, restoreErr)
		}
		if cErr := cleanupReceiptedStaging(txnRoot, stagedName, stagedCleanupName, receipt); cErr == nil {
			_ = txnRoot.Remove(receiptName)
		}
		return true, err
	}
	if crashAt != nil {
		if err := crashAt("after_second_rename"); err != nil {
			return true, err
		}
	}
	// Transition verified backup into the cleanup-marked slot before RemoveAll
	// so a crash or failure mid-deletion can safely resume without requiring
	// the backup's provenance file to survive partial deletion.
	if err := renameNoReplaceDir(txnRoot, backupName, cleanupName); err != nil {
		return true, fmt.Errorf("harnesssync: mark swap backup %s for cleanup: %w", backupRel, err)
	}
	if crashAt != nil {
		if err := crashAt("after_cleanup_mark"); err != nil {
			return true, err
		}
	}
	if err := txnRoot.RemoveAll(cleanupName); err != nil {
		return true, fmt.Errorf("harnesssync: cleanup swap backup %s: %w", backupRel, err)
	}
	if err := txnRoot.Remove(receiptName); err != nil {
		return true, fmt.Errorf("harnesssync: remove swap receipt %s: %w", receiptName, err)
	}
	return true, nil
}

// cleanupReceiptedStaging transitions a verified staged directory into its
// replay-safe cleanup slot before RemoveAll so interruption mid-removal never
// strands a receipt with an unprovable partial stage.
func cleanupReceiptedStaging(txnRoot *os.Root, stagedName, stagedCleanupName string, receipt directorySwapReceipt) error {
	if err := verifyAndMoveToCleanupSlot(txnRoot, stagedName, stagedCleanupName, "swap staging", receipt); err != nil {
		return err
	}
	return removeCleanupSlot(txnRoot, stagedCleanupName, "swap staging")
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
