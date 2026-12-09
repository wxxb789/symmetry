//go:build !windows && !linux

package harnesssync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func renameNoReplaceBetweenRoots(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string) error {
	return fmt.Errorf("harnesssync: atomic no-replace cross-directory rename unsupported on this platform for %s", dstName)
}

func renameNoReplaceDir(parentRoot *os.Root, stagedName, targetName string) error {
	if _, err := parentRoot.Lstat(targetName); err == nil {
		return ErrUnmanagedCollision
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fmt.Errorf("harnesssync: atomic no-replace directory rename unsupported on this platform for %s", targetName)
}

func openNonReparseParent(root *os.Root, relative string, create bool) (*os.Root, string, error) {
	return openAnchoredParentRoot(root, relative, create)
}

func openVerifiedChildDirRoot(parent *os.Root, segment string, perm fs.FileMode, create bool) (*os.Root, error) {
	info, err := parent.Lstat(segment)
	if errors.Is(err, fs.ErrNotExist) && create {
		if mkErr := parent.Mkdir(segment, perm); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return nil, mkErr
		}
		info, err = parent.Lstat(segment)
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a real directory", ErrUnsafePath, segment)
	}
	child, err := parent.OpenRoot(segment)
	if err != nil {
		return nil, err
	}
	childInfo, err := child.Stat(".")
	if err != nil || !os.SameFile(info, childInfo) {
		_ = child.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: child directory %s changed while opening", ErrUnsafePath, segment)
	}
	return child, nil
}

func verifyPrivateOwnedDir(dirRoot *os.Root) error {
	info, err := dirRoot.Stat(".")
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: transaction directory is not a directory", ErrUnsafePath)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("%w: transaction directory owner uid %d does not match daemon uid %d", ErrUnsafePath, st.Uid, os.Geteuid())
		}
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: transaction directory permissions %04o are not private (0700)", ErrUnsafePath, info.Mode().Perm())
	}
	return nil
}

func createPrivateDir(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	child, err := openVerifiedChildDirRoot(parent, name, 0o700, false)
	if err != nil {
		return nil, err
	}
	if err := verifyPrivateOwnedDir(child); err != nil {
		_ = child.Close()
		return nil, err
	}
	return child, nil
}

func writeMixedConfigAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, existing bool) error {
	return writeFileAtomically(root, relative, content, mode, !existing)
}

func isPlatformReparsePoint(parent *os.Root, name string) (bool, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return false, err
	}
	return info.Mode()&fs.ModeSymlink != 0, nil
}

func verifiedDirFSIdentity(parent *os.Root, name string) (string, error) {
	targetRoot := parent
	if name != "." {
		child, err := openVerifiedChildDirRoot(parent, name, 0o700, false)
		if err != nil {
			return "", err
		}
		defer child.Close()
		targetRoot = child
	}
	info, err := targetRoot.Stat(".")
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("%w: %s lacks a stable POSIX filesystem identity", ErrUnsafePath, name)
	}
	dev := uint64(st.Dev)
	ino := uint64(st.Ino)
	if dev == 0 || ino == 0 {
		return "", fmt.Errorf("%w: %s lacks a stable POSIX filesystem identity", ErrUnsafePath, name)
	}
	return fmt.Sprintf("posix:%x:%x", dev, ino), nil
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
