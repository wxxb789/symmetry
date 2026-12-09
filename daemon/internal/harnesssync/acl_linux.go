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

// renameNoReplaceBetweenRoots atomically moves srcName inside srcRoot to
// dstName inside dstRoot without replacing any pre-existing entry (directory
// or file). On Linux, renameat2(..., RENAME_NOREPLACE) enforces this atomically
// in the kernel anchored on both open directory file descriptors. If the
// filesystem does not support RENAME_NOREPLACE, this fails closed rather than
// falling back to replace-capable rename.
func renameNoReplaceBetweenRoots(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string) error {
	srcDir, err := srcRoot.Open(".")
	if err != nil {
		return err
	}
	defer srcDir.Close()
	dstDir, err := dstRoot.Open(".")
	if err != nil {
		return err
	}
	defer dstDir.Close()
	err = unix.Renameat2(int(srcDir.Fd()), srcName, int(dstDir.Fd()), dstName, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTEMPTY) {
		return ErrUnmanagedCollision
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) {
		return fmt.Errorf("harnesssync: atomic no-replace directory rename unsupported on filesystem for %s: %w", dstName, err)
	}
	return fmt.Errorf("harnesssync: publish %s: %w", dstName, err)
}

// renameNoReplaceDir atomically publishes stagedDir at targetName inside
// parentRoot without replacing any pre-existing directory (even an unmanaged
// empty directory created concurrently after Lstat).
// Fails closed if RENAME_NOREPLACE is unsupported.
func renameNoReplaceDir(parentRoot *os.Root, stagedName, targetName string) error {
	return renameNoReplaceBetweenRoots(parentRoot, stagedName, parentRoot, targetName)
}

// openNonReparseParent walks relative's parent segments one by one using
// openSubRoot (each segment opened relative to the previous open *os.Root
// handle) so a concurrent parent replacement cannot redirect subsequent writes
// or renames. Returns the anchored parent *os.Root and the base filename.
func openNonReparseParent(root *os.Root, relative string, create bool) (*os.Root, string, error) {
	return openAnchoredParentRoot(root, relative, create)
}

// openVerifiedChildDirRoot opens a direct child directory segment of parent
// with O_NOFOLLOW|O_DIRECTORY, verifies the opened *os.Root handle has the
// exact same (dev, ino) as the O_NOFOLLOW fd, and rejects symlinks/swaps.
func openVerifiedChildDirRoot(parent *os.Root, segment string, perm fs.FileMode, create bool) (*os.Root, error) {
	parentDir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer parentDir.Close()
	parentFD := int(parentDir.Fd())
	fd, err := unix.Openat(parentFD, segment, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) && create {
		if mkErr := parent.Mkdir(segment, perm); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return nil, mkErr
		}
		fd, err = unix.Openat(parentFD, segment, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return nil, fmt.Errorf("%w: %s is not a real directory", ErrUnsafePath, segment)
		}
		if errors.Is(err, syscall.ENOENT) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	defer unix.Close(fd)
	var expectedStat unix.Stat_t
	if err := unix.Fstat(fd, &expectedStat); err != nil {
		return nil, err
	}
	child, err := parent.OpenRoot(segment)
	if err != nil {
		return nil, err
	}
	childDir, err := child.Open(".")
	if err != nil {
		_ = child.Close()
		return nil, err
	}
	var actualStat unix.Stat_t
	statErr := unix.Fstat(int(childDir.Fd()), &actualStat)
	_ = childDir.Close()
	if statErr != nil {
		_ = child.Close()
		return nil, statErr
	}
	if actualStat.Dev != expectedStat.Dev || actualStat.Ino != expectedStat.Ino {
		_ = child.Close()
		return nil, fmt.Errorf("%w: child directory %s changed while opening", ErrUnsafePath, segment)
	}
	return child, nil
}

// verifyPrivateOwnedDir checks via fstat on the open directory handle that
// dirRoot is a real directory owned by the current effective UID with private
// owner-only permissions (no group/other bits set).
func verifyPrivateOwnedDir(dirRoot *os.Root) error {
	dir, err := dirRoot.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%w: transaction directory is not a directory", ErrUnsafePath)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%w: transaction directory owner uid %d does not match daemon uid %d", ErrUnsafePath, st.Uid, os.Geteuid())
	}
	if st.Mode&0o077 != 0 {
		return fmt.Errorf("%w: transaction directory permissions %04o are not private (0700)", ErrUnsafePath, st.Mode&0o777)
	}
	return nil
}

// createPrivateDir creates a private 0700 directory inside parent and opens
// its verified handle.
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

// writeMixedConfigAtomically writes a mixed config file anchored on an open
// non-reparse parent *os.Root handle so parent replacement cannot redirect it.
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

// verifiedDirFSIdentity opens name relative to parent's directory fd with
// O_NOFOLLOW|O_DIRECTORY (or fstats parent's own fd when name == "."), and
// returns its stable host filesystem identity ("posix:<dev>:<ino>").
func verifiedDirFSIdentity(parent *os.Root, name string) (string, error) {
	parentDir, err := parent.Open(".")
	if err != nil {
		return "", err
	}
	defer parentDir.Close()
	var fd int
	if name == "." {
		fd = int(parentDir.Fd())
	} else {
		fd, err = unix.Openat(int(parentDir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return "", fmt.Errorf("%w: %s is not a real directory", ErrUnsafePath, name)
			}
			if errors.Is(err, syscall.ENOENT) {
				return "", fs.ErrNotExist
			}
			return "", err
		}
		defer unix.Close(fd)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return "", fmt.Errorf("%w: %s is not a real directory", ErrUnsafePath, name)
	}
	dev := uint64(st.Dev)
	ino := uint64(st.Ino)
	if dev == 0 || ino == 0 {
		return "", fmt.Errorf("%w: %s lacks a stable POSIX filesystem identity", ErrUnsafePath, name)
	}
	return fmt.Sprintf("posix:%x:%x", dev, ino), nil
}

// createExclusiveFileAtomically writes content and sets mode on a hidden
// temp file inside parentRoot, then publishes it at baseName via Linux
// renameat2(..., RENAME_NOREPLACE) or linkat+unlinkat fallback (atomic
// no-replace on filesystems lacking RENAME_NOREPLACE) so the file stays hidden
// until final contents and permissions are ready and can never replace an
// existing entry.
func createExclusiveFileAtomically(parentRoot *os.Root, baseName string, content []byte, mode fs.FileMode) error {
	tempName := ".symmetry-" + randomSuffix() + ".tmp"
	if err := writeFileInRoot(parentRoot, tempName, content, mode); err != nil {
		return err
	}
	dir, err := parentRoot.Open(".")
	if err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	defer dir.Close()
	dirFD := int(dir.Fd())
	err = unix.Renameat2(dirFD, tempName, dirFD, baseName, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EEXIST) {
		_ = parentRoot.Remove(tempName)
		return ErrUnmanagedCollision
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) {
		// Atomic no-replace file publication via linkat(2) + unlinkat(2).
		if linkErr := unix.Linkat(dirFD, tempName, dirFD, baseName, 0); linkErr != nil {
			_ = parentRoot.Remove(tempName)
			if errors.Is(linkErr, syscall.EEXIST) {
				return ErrUnmanagedCollision
			}
			return fmt.Errorf("harnesssync: exclusive link %s: %w", baseName, linkErr)
		}
		_ = parentRoot.Remove(tempName)
		return nil
	}
	_ = parentRoot.Remove(tempName)
	return fmt.Errorf("harnesssync: exclusive publish %s: %w", baseName, err)
}
