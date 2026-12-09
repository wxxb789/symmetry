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
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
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
	return rollbackWithEntries(destRoot, journal.Entries)
}

func rollbackWithEntries(destRoot *os.Root, entries []RelayRecoveryEntry) error {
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
			_ = parentRoot.Close()
			continue
		}
		if err := copyStagedIntoRootAtomic(destRoot, rec.RelPath, rec.BackupPath, rec.Perm); err != nil {
			rbErrs = append(rbErrs, fmt.Errorf("rollback restore %q: %w", rec.RelPath, err))
		}
	}
	return errors.Join(rbErrs...)
}

func readAllFromFile(f *os.File) ([]byte, error) {
	return io.ReadAll(f)
}
