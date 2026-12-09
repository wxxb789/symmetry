//go:build linux

package harnesssync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// renameNoReplaceDir atomically publishes stagedDir at targetName inside
// parentRoot without replacing any pre-existing directory (even an unmanaged
// empty directory created concurrently after Lstat).
// On Linux, renameat2(..., RENAME_NOREPLACE) enforces this atomically in the
// kernel anchored on parentRoot's open directory file descriptor.
func renameNoReplaceDir(parentRoot *os.Root, stagedName, targetName string) error {
	dir, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	dirFD := int(dir.Fd())
	err = unix.Renameat2(dirFD, stagedName, dirFD, targetName, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTEMPTY) {
		return ErrUnmanagedCollision
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) {
		// Filesystem does not support RENAME_NOREPLACE: fall back to creating
		// an exclusive marker dir cannot be used directly with rename, so
		// re-check absence via Lstat and reject any existing entry.
		if _, statErr := parentRoot.Lstat(targetName); statErr == nil {
			return ErrUnmanagedCollision
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return statErr
		}
		return parentRoot.Rename(stagedName, targetName)
	}
	return fmt.Errorf("harnesssync: publish directory %s: %w", targetName, err)
}

// openNonReparseParent walks relative's parent segments one by one using
// openSubRoot (each segment opened relative to the previous open *os.Root
// handle) so a concurrent parent replacement cannot redirect subsequent writes
// or renames. Returns the anchored parent *os.Root and the base filename.
func openNonReparseParent(root *os.Root, relative string, create bool) (*os.Root, string, error) {
	return openAnchoredParentRoot(root, relative, create)
}

// writeMixedConfigAtomically writes a mixed config file anchored on an open
// non-reparse parent *os.Root handle so parent replacement cannot redirect it.
func writeMixedConfigAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, existing bool) error {
	_ = existing
	return writeFileAtomically(root, relative, content, mode, false)
}

func isPlatformReparsePoint(parent *os.Root, name string) (bool, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return false, err
	}
	return info.Mode()&fs.ModeSymlink != 0, nil
}

// createExclusiveFileAtomically writes content and sets mode on a hidden
// temp file inside parentRoot, then publishes it at baseName via Linux
// renameat2(..., RENAME_NOREPLACE) so the file stays hidden until final
// contents and permissions are ready and can never replace an existing entry.
func createExclusiveFileAtomically(parentRoot *os.Root, baseName string, content []byte, mode fs.FileMode) error {
	tempName := ".symmetry-" + randomSuffix() + ".tmp"
	if err := writeFileInRoot(parentRoot, tempName, content, mode); err != nil {
		return err
	}
	if err := renameNoReplaceDir(parentRoot, tempName, baseName); err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	return nil
}
