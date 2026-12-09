//go:build linux

package agentswitch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// openAnchoredParentNoFollow walks every parent directory component of rel one segment
// at a time relative to the previous open *os.Root handle using O_NOFOLLOW|O_DIRECTORY
// plus (dev, ino) handle-identity verification, rejecting any symlink or concurrent swap (R3 New P1).
func openAnchoredParentNoFollow(root *os.Root, rel string, create bool) (*os.Root, string, error) {
	parts := strings.Split(rel, "/")
	leaf := parts[len(parts)-1]
	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, "", err
	}
	for _, seg := range parts[:len(parts)-1] {
		next, err := openChildDirNoFollow(cur, seg, create)
		_ = cur.Close()
		if err != nil {
			return nil, "", err
		}
		cur = next
	}
	return cur, leaf, nil
}

func openChildDirNoFollow(parent *os.Root, segment string, create bool) (*os.Root, error) {
	parentDir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer parentDir.Close()
	parentFD := int(parentDir.Fd())
	fd, err := unix.Openat(parentFD, segment, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) && create {
		if mkErr := parent.Mkdir(segment, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return nil, mkErr
		}
		fd, err = unix.Openat(parentFD, segment, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			return nil, fmt.Errorf("refusing to follow symlink or non-directory %q", segment)
		}
		return nil, err
	}
	defer unix.Close(fd)
	var expected unix.Stat_t
	if err := unix.Fstat(fd, &expected); err != nil {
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
	var actual unix.Stat_t
	statErr := unix.Fstat(int(childDir.Fd()), &actual)
	_ = childDir.Close()
	if statErr != nil {
		_ = child.Close()
		return nil, statErr
	}
	if actual.Dev != expected.Dev || actual.Ino != expected.Ino {
		_ = child.Close()
		return nil, fmt.Errorf("destination directory %q swapped concurrently while opening", segment)
	}
	return child, nil
}

// readRegularFileNoFollow opens leaf strictly inside parentRoot with O_NOFOLLOW and
// verifies via fstat that it is a regular file before reading its bytes.
func readRegularFileNoFollow(parentRoot *os.Root, leaf string) ([]byte, os.FileMode, bool, error) {
	parentDir, err := parentRoot.Open(".")
	if err != nil {
		return nil, 0, false, err
	}
	defer parentDir.Close()
	fd, err := unix.Openat(int(parentDir.Fd()), leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, 0, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, 0, false, fmt.Errorf("refusing to follow symlink %q", leaf)
		}
		return nil, 0, false, err
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, false, fmt.Errorf("refusing to touch non-regular path %q", leaf)
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		// Fallback to reading directly from open *os.File handle.
		buf, rErr := readAllFromFile(f)
		if rErr != nil {
			return nil, 0, false, rErr
		}
		return buf, info.Mode().Perm(), true, nil
	}
	return raw, info.Mode().Perm(), true, nil
}

// writeRegularFileNoFollow writes raw bytes directly into leaf inside parentRoot with
// O_WRONLY|O_CREATE|O_TRUNC|O_NOFOLLOW (never creating any `.symmetry-tmp` file in user paths) (R3 New P1).
func writeRegularFileNoFollow(parentRoot *os.Root, leaf string, raw []byte, perm os.FileMode) error {
	parentDir, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer parentDir.Close()
	parentFD := int(parentDir.Fd())
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("refusing to overwrite symlink %q", leaf)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return fmt.Errorf("refusing to overwrite directory %q", leaf)
		}
		_ = unix.Fchmodat(parentFD, leaf, uint32(perm&0o777)|0o600, 0)
	}
	fd, err := unix.Openat(parentFD, leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(perm&0o777))
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("refusing to follow symlink %q", leaf)
		}
		return err
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()
	if _, err := f.Write(raw); err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	return f.Close()
}
