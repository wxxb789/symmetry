package agentswitch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// RelayRecoveryEntry records the pre-mutation state of one destination path so a
// crash or rejected Control completion can deterministically restore the checkout (R3 New P1).
type RelayRecoveryEntry struct {
	RelPath    string      `json:"rel_path"`
	Existed    bool        `json:"existed"`
	BackupPath string      `json:"backup_path,omitempty"`
	Perm       os.FileMode `json:"perm,omitempty"`
}

// RelayRecoveryJournal is persisted atomically BEFORE touching any destination file (R3 New P1).
type RelayRecoveryJournal struct {
	TransferID     string               `json:"transfer_id"`
	DestDir        string               `json:"dest_dir"`
	BackupDir      string               `json:"backup_dir"`
	CandidateOID   string               `json:"candidate_oid"`
	ManifestSHA256 string               `json:"manifest_sha256"`
	Entries        []RelayRecoveryEntry `json:"entries"`
	CreatedDirs    []string             `json:"created_dirs,omitempty"`
}

func writeRelayRecoveryJournal(journalPath string, journal RelayRecoveryJournal) error {
	if journalPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(journalPath), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return err
	}
	tmp := journalPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, journalPath)
}

// LoadRelayRecoveryJournal loads a pending durable relay recovery journal from disk if present.
func LoadRelayRecoveryJournal(journalPath string) (*RelayRecoveryJournal, error) {
	raw, err := os.ReadFile(journalPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var j RelayRecoveryJournal
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, fmt.Errorf("parse relay recovery journal %q: %w", journalPath, err)
	}
	return &j, nil
}

// RollbackFromRecoveryJournal restores the destination checkout strictly using the
// persisted journal and anchored no-follow component opens (R3 New P1).
func RollbackFromRecoveryJournal(journal *RelayRecoveryJournal) error {
	if journal == nil {
		return nil
	}
	destRoot, err := os.OpenRoot(journal.DestDir)
	if err != nil {
		return fmt.Errorf("open destination root %q for recovery rollback: %w", journal.DestDir, err)
	}
	defer destRoot.Close()
	return rollbackWithEntries(destRoot, journal.Entries, journal.CreatedDirs)
}

func rollbackWithEntries(destRoot *os.Root, entries []RelayRecoveryEntry, createdDirs []string) error {
	var rbErrs []error
	for i := len(entries) - 1; i >= 0; i-- {
		rec := entries[i]
		if !rec.Existed {
			parentRoot, leaf, err := openAnchoredParentNoFollow(destRoot, rec.RelPath, false)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					rbErrs = append(rbErrs, fmt.Errorf("rollback %q parent open: %w", rec.RelPath, err))
				}
				continue
			}
			if info, stErr := parentRoot.Lstat(leaf); stErr == nil && info.Mode()&os.ModeSymlink != 0 {
				_ = parentRoot.Close()
				rbErrs = append(rbErrs, fmt.Errorf("rollback %q refused symlink", rec.RelPath))
				continue
			}
			if err := parentRoot.Remove(leaf); err != nil && !errors.Is(err, os.ErrNotExist) {
				rbErrs = append(rbErrs, fmt.Errorf("rollback remove %q: %w", rec.RelPath, err))
			}
			// Clean up any leftover temp files for this leaf from a mid-promotion crash.
			removeLeftoverTempFiles(parentRoot, leaf)
			_ = parentRoot.Close()
			continue
		}
		if err := copyStagedIntoRootAtomic(destRoot, rec.RelPath, rec.BackupPath, rec.Perm); err != nil {
			rbErrs = append(rbErrs, fmt.Errorf("rollback restore %q: %w", rec.RelPath, err))
		}
		if parentRoot, leaf, pErr := openAnchoredParentNoFollow(destRoot, rec.RelPath, false); pErr == nil {
			removeLeftoverTempFiles(parentRoot, leaf)
			_ = parentRoot.Close()
		}
	}
	// Remove newly created empty directories deepest-first.
	for i := len(createdDirs) - 1; i >= 0; i-- {
		if parentRoot, leaf, err := openAnchoredParentNoFollow(destRoot, createdDirs[i], false); err == nil {
			_ = parentRoot.Remove(leaf)
			_ = parentRoot.Close()
		}
	}
	return errors.Join(rbErrs...)
}

func removeLeftoverTempFiles(parentRoot *os.Root, leaf string) {
	dir, err := parentRoot.Open(".")
	if err != nil {
		return
	}
	names, _ := dir.Readdirnames(-1)
	_ = dir.Close()
	prefix := leaf + ".symmetry-tmp-"
	for _, name := range names {
		if len(name) > len(prefix) && name[:len(prefix)] == prefix {
			if info, stErr := parentRoot.Lstat(name); stErr == nil && info.Mode().IsRegular() {
				_ = parentRoot.Remove(name)
			}
		}
	}
}

func readAllFromFile(f *os.File) ([]byte, error) {
	return io.ReadAll(f)
}
