package agentswitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	TransferID        string               `json:"transfer_id"`
	DestDir           string               `json:"dest_dir"`
	LocalWorktreeID   string               `json:"local_worktree_id,omitempty"`
	ControlWorktreeID string               `json:"control_worktree_id,omitempty"`
	BackupDir         string               `json:"backup_dir"`
	CandidateOID      string               `json:"candidate_oid"`
	ManifestSHA256    string               `json:"manifest_sha256"`
	RollbackCompleted bool                 `json:"rollback_completed,omitempty"`
	Entries           []RelayRecoveryEntry `json:"entries"`
	CreatedDirs       []string             `json:"created_dirs,omitempty"`
}

// RelayRecoveryJournalStore is the durable owner of relay import recovery state. The daemon
// passes its single-writer SQLite store; recovery state MUST NOT live in a temp-file JSON
// journal or a rename-based marker (daemon/AGENTS.md).
type RelayRecoveryJournalStore interface {
	SaveRelayRecoveryJournal(ctx context.Context, transferID string, payload []byte) error
	RelayRecoveryJournal(ctx context.Context, transferID string) ([]byte, bool, error)
	DeleteRelayRecoveryJournal(ctx context.Context, transferID string) error
}

var saveRelayRecoveryJournalHook func(transferID string, journal RelayRecoveryJournal) error

// SetSaveRelayRecoveryJournalHookForTest installs an optional hook around journal writes for unit tests.
func SetSaveRelayRecoveryJournalHookForTest(fn func(transferID string, journal RelayRecoveryJournal) error) func() {
	prev := saveRelayRecoveryJournalHook
	saveRelayRecoveryJournalHook = fn
	return func() { saveRelayRecoveryJournalHook = prev }
}

// SaveRelayRecoveryJournal durably records the pre-mutation state of one destination import
// BEFORE any file is touched. A nil store disables journaling for the non-recoverable import.
func SaveRelayRecoveryJournal(ctx context.Context, store RelayRecoveryJournalStore, journal RelayRecoveryJournal) error {
	if store == nil || journal.TransferID == "" {
		return nil
	}
	if saveRelayRecoveryJournalHook != nil {
		if err := saveRelayRecoveryJournalHook(journal.TransferID, journal); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	return store.SaveRelayRecoveryJournal(ctx, journal.TransferID, raw)
}

// MarkRelayRecoveryRollbackCompleted durably records that destination files were already
// cleanly restored so recovery retries NEVER reapply an already-consumed/removed backup
// while still finishing Control abort confirmation and local fence release (R3 New P1).
func MarkRelayRecoveryRollbackCompleted(ctx context.Context, store RelayRecoveryJournalStore, journal *RelayRecoveryJournal) error {
	if journal == nil {
		return nil
	}
	updated := *journal
	updated.RollbackCompleted = true
	return SaveRelayRecoveryJournal(ctx, store, updated)
}

// LoadRelayRecoveryJournal loads a pending durable relay recovery journal if one is present.
func LoadRelayRecoveryJournal(ctx context.Context, store RelayRecoveryJournalStore, transferID string) (*RelayRecoveryJournal, error) {
	if store == nil || transferID == "" {
		return nil, nil
	}
	raw, found, err := store.RelayRecoveryJournal(ctx, transferID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	var j RelayRecoveryJournal
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, fmt.Errorf("parse relay recovery journal %q: %w", transferID, err)
	}
	return &j, nil
}

// DeleteRelayRecoveryJournal clears the durable record once Control and the local fence are
// both settled, so a later import of the same transfer starts clean.
func DeleteRelayRecoveryJournal(ctx context.Context, store RelayRecoveryJournalStore, transferID string) error {
	if store == nil || transferID == "" {
		return nil
	}
	return store.DeleteRelayRecoveryJournal(ctx, transferID)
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
			_ = parentRoot.Close()
			continue
		}
		if err := copyStagedIntoRootAtomic(destRoot, rec.RelPath, rec.BackupPath, rec.Perm); err != nil {
			rbErrs = append(rbErrs, fmt.Errorf("rollback restore %q: %w", rec.RelPath, err))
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

func readAllFromFile(f *os.File) ([]byte, error) {
	return io.ReadAll(f)
}
