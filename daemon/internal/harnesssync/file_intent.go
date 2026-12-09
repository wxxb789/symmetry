package harnesssync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

const fileIntentPrefix = "file-intent-"

// fileWriteIntent is the private durable handoff for one single-file
// projection. A directory projection carries .symmetry-provenance.json inside
// the installed tree, so Plan recognises its own output without SQLite; a
// single user-facing file cannot, so this receipt supplies the missing
// ownership proof when the daemon dies between publishing the file and
// persisting ManagedState.
type fileWriteIntent struct {
	ProvenanceEntry
	// FileSHA256 digests the exact published bytes. ProvenanceEntry.ContentSHA256
	// is the whole-artifact digest, which also binds id/kind/target/mode, so it
	// can never be compared against the live file bytes directly.
	FileSHA256 string      `json:"file_sha256"`
	Mode       fs.FileMode `json:"mode"`
}

func txnFileIntentName(target string) string {
	return fileIntentPrefix + targetTxnKey(target) + ".json"
}

// recordFileWriteIntent durably announces the exact target, revision, content
// digest, and mode a single-file projection is about to publish inside the
// private daemon-owned txn namespace.
func recordFileWriteIntent(txnRoot *os.Root, entry ProvenanceEntry, file ArtifactFile) error {
	encoded, err := json.Marshal(fileWriteIntent{
		ProvenanceEntry: entry,
		FileSHA256:      sha256Hex(file.Content),
		Mode:            file.Mode.Perm(),
	})
	if err != nil {
		return err
	}
	if err := writeFileInRoot(txnRoot, txnFileIntentName(entry.TargetPath), append(encoded, '\n'), 0o600); err != nil {
		return fmt.Errorf("harnesssync: record file intent for %s: %w", entry.TargetPath, err)
	}
	return nil
}

// ReconcileInterruptedFileInstalls adopts single-file projections whose Apply
// published bytes but never persisted the matching ManagedState entry.
// Adoption requires the private intent receipt AND an exact live
// content-and-mode match, so an unrelated user file holding coincidentally
// identical bytes is never claimed. The intent is removed only once managed
// state already records the same projection, which keeps adoption replayable
// across a crash before that state is saved.
func (engine *Engine) ReconcileInterruptedFileInstalls(managed ManagedState) (ManagedState, error) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	root, err := engine.managedRoot()
	if err != nil {
		return managed, err
	}
	defer root.Close()
	return engine.reconcileInterruptedFileInstallsLocked(root, managed)
}

func (engine *Engine) reconcileInterruptedFileInstallsLocked(root *os.Root, managed ManagedState) (ManagedState, error) {
	txnRoot, exists, err := openTxnRootIfExists(root)
	if err != nil || !exists {
		return managed, err
	}
	defer txnRoot.Close()
	names, err := listFileWriteIntents(txnRoot)
	if err != nil {
		return managed, err
	}
	if len(names) == 0 {
		return managed, nil
	}
	reconciled := managed.Clone()
	for _, name := range names {
		intent, err := readFileWriteIntent(txnRoot, name)
		if err != nil {
			return managed, err
		}
		matches, err := liveFileMatchesIntent(root, intent)
		if err != nil {
			return managed, err
		}
		if !matches {
			// Nothing this intent authorized survived on disk; it must never
			// claim an unrelated later file.
			if err := txnRoot.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return managed, err
			}
			continue
		}
		if existing, ok := reconciled.Entries[intent.TargetPath]; ok && receiptMatches(existing, intent.ProvenanceEntry) {
			// Managed state already names this exact projection.
			if err := txnRoot.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return managed, err
			}
			continue
		}
		reconciled.setEntry(intent.ProvenanceEntry)
	}
	return reconciled, nil
}

func listFileWriteIntents(txnRoot *os.Root) ([]string, error) {
	dir, err := txnRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, fileIntentPrefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

func readFileWriteIntent(txnRoot *os.Root, name string) (fileWriteIntent, error) {
	info, err := txnRoot.Lstat(name)
	if err != nil {
		return fileWriteIntent{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fileWriteIntent{}, fmt.Errorf("%w: file intent %s is not a regular file", ErrUnsafePath, name)
	}
	raw, err := txnRoot.ReadFile(name)
	if err != nil {
		return fileWriteIntent{}, err
	}
	var intent fileWriteIntent
	if err := json.Unmarshal(raw, &intent); err != nil {
		return fileWriteIntent{}, fmt.Errorf("%w: corrupt file intent %s: %v", ErrBundleIntegrity, name, err)
	}
	normalized, err := validateRelativePath(intent.TargetPath)
	if err != nil || normalized != intent.TargetPath {
		return fileWriteIntent{}, fmt.Errorf("%w: file intent %s names invalid target %q", ErrBundleIntegrity, name, intent.TargetPath)
	}
	if txnFileIntentName(intent.TargetPath) != name ||
		intent.ArtifactID == "" || intent.ContentSHA256 == "" ||
		intent.BundleRevisionID == "" || intent.ManifestSHA256 == "" ||
		intent.FileSHA256 == "" {
		return fileWriteIntent{}, fmt.Errorf("%w: file intent %s is incomplete", ErrBundleIntegrity, name)
	}
	return intent, nil
}

func liveFileMatchesIntent(root *os.Root, intent fileWriteIntent) (bool, error) {
	info, err := root.Lstat(intent.TargetPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, nil
	}
	if !modeEquivalent(intent.Mode.Perm(), info.Mode()) {
		return false, nil
	}
	content, err := root.ReadFile(intent.TargetPath)
	if err != nil {
		return false, err
	}
	return sha256Hex(content) == intent.FileSHA256, nil
}
