//go:build !windows && !linux

package harnesssync

import (
	"errors"
	"io/fs"
	"os"
)

func renameNoReplaceDir(parentRoot *os.Root, stagedName, targetName string) error {
	if _, err := parentRoot.Lstat(targetName); err == nil {
		return ErrUnmanagedCollision
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return parentRoot.Rename(stagedName, targetName)
}

func openNonReparseParent(root *os.Root, relative string, create bool) (*os.Root, string, error) {
	return openAnchoredParentRoot(root, relative, create)
}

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
func createExclusiveFileAtomically(parentRoot *os.Root, baseName string, content []byte, mode fs.FileMode) error {
	file, err := parentRoot.OpenFile(baseName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return ErrUnmanagedCollision
		}
		return err
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		_ = parentRoot.Remove(baseName)
		return err
	}
	if err := file.Close(); err != nil {
		_ = parentRoot.Remove(baseName)
		return err
	}
	return parentRoot.Chmod(baseName, mode)
}
