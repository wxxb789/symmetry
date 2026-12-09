//go:build windows

package agentswitch

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func winDirHandle(root *os.Root) (*os.File, windows.Handle, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, 0, err
	}
	return f, windows.Handle(f.Fd()), nil
}

func ntOpenRelative(parentHandle windows.Handle, name string, access, fileAttrs, share, disposition, options uint32) (windows.Handle, error) {
	uName, err := windows.NewNTUnicodeString(filepath.FromSlash(name))
	if err != nil {
		return 0, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: parentHandle,
		ObjectName:    uName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	var handle windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	status := windows.NtCreateFile(
		&handle, access, oa, &iosb, nil, fileAttrs, share, disposition,
		options|windows.FILE_OPEN_REPARSE_POINT, 0, 0,
	)
	if status != nil {
		var st windows.NTStatus
		if errors.As(status, &st) {
			switch st {
			case windows.STATUS_OBJECT_NAME_NOT_FOUND, windows.STATUS_OBJECT_PATH_NOT_FOUND:
				return 0, fs.ErrNotExist
			case windows.STATUS_OBJECT_NAME_COLLISION:
				return 0, fs.ErrExist
			}
			return 0, st.Errno()
		}
		return 0, status
	}
	return handle, nil
}

func winFileID(h windows.Handle) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(h, &info)
	return info, err
}

// openAnchoredParentNoFollow walks every parent directory component of rel one segment
// at a time using NtCreateFile(FILE_OPEN_REPARSE_POINT) + GetFileInformationByHandle
// handle-identity verification, rejecting symlinks, NTFS junctions, and concurrent swaps (R3 New P1).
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
	parentFile, parentHandle, err := winDirHandle(parent)
	if err != nil {
		return nil, err
	}
	defer parentFile.Close()
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	childHandle, err := ntOpenRelative(parentHandle, segment, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_ATTRIBUTE_DIRECTORY, share, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if errors.Is(err, fs.ErrNotExist) && create {
		if mkErr := parent.Mkdir(segment, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return nil, mkErr
		}
		childHandle, err = ntOpenRelative(parentHandle, segment, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_ATTRIBUTE_DIRECTORY, share, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT)
	}
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(childHandle)
	expected, err := winFileID(childHandle)
	if err != nil {
		return nil, err
	}
	if expected.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, fmt.Errorf("refusing to follow Windows reparse point %q", segment)
	}
	if expected.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return nil, fmt.Errorf("destination component %q is not a directory", segment)
	}
	childRoot, err := parent.OpenRoot(segment)
	if err != nil {
		return nil, err
	}
	openedFile, openedHandle, err := winDirHandle(childRoot)
	if err != nil {
		_ = childRoot.Close()
		return nil, err
	}
	actual, idErr := winFileID(openedHandle)
	_ = openedFile.Close()
	if idErr != nil {
		_ = childRoot.Close()
		return nil, idErr
	}
	if actual.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		actual.VolumeSerialNumber != expected.VolumeSerialNumber ||
		actual.FileIndexHigh != expected.FileIndexHigh ||
		actual.FileIndexLow != expected.FileIndexLow {
		_ = childRoot.Close()
		return nil, fmt.Errorf("destination directory %q swapped concurrently while opening", segment)
	}
	return childRoot, nil
}

// readRegularFileNoFollow opens leaf directly relative to parentRoot's kernel directory
// handle with FILE_OPEN_REPARSE_POINT, rejecting reparse points/symlinks and directories.
func readRegularFileNoFollow(parentRoot *os.Root, leaf string) ([]byte, os.FileMode, bool, error) {
	parentFile, parentHandle, err := winDirHandle(parentRoot)
	if err != nil {
		return nil, 0, false, err
	}
	defer parentFile.Close()
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := ntOpenRelative(parentHandle, leaf, windows.FILE_GENERIC_READ|windows.SYNCHRONIZE, windows.FILE_ATTRIBUTE_NORMAL, share, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, false, err
	}
	id, idErr := winFileID(h)
	if idErr != nil {
		_ = windows.CloseHandle(h)
		return nil, 0, false, idErr
	}
	if id.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		return nil, 0, false, fmt.Errorf("refusing to follow symlink/reparse point %q", leaf)
	}
	if id.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		_ = windows.CloseHandle(h)
		return nil, 0, false, fmt.Errorf("refusing to touch directory %q as regular file", leaf)
	}
	f := os.NewFile(uintptr(h), leaf)
	defer f.Close()
	raw, rErr := readAllFromFile(f)
	if rErr != nil {
		return nil, 0, false, rErr
	}
	perm := os.FileMode(0o644)
	if id.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		perm = 0o444
	}
	return raw, perm, true, nil
}

// writeRegularFileNoFollow atomically replaces leaf inside parentRoot with a brand-new inode:
// creates an attempt-scoped unique temp file via NtCreateFile(FILE_CREATE | FILE_OPEN_REPARSE_POINT),
// writes + flushes it, verifies target leaf is not a symlink/reparse point/directory, and
// atomically renames it into place via parentRoot.Rename (so hard links outside the consented
// checkout can NEVER be mutated in-place, and ONLY this attempt's temp file is removed on error) (R3 New P1).
func writeRegularFileNoFollow(parentRoot *os.Root, leaf string, raw []byte, perm os.FileMode) error {
	parentFile, parentHandle, err := winDirHandle(parentRoot)
	if err != nil {
		return err
	}
	defer parentFile.Close()
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	checkLeaf := func() error {
		existing, openErr := ntOpenRelative(parentHandle, leaf, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_ATTRIBUTE_NORMAL, share, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT)
		if openErr != nil {
			if errors.Is(openErr, fs.ErrNotExist) {
				return nil
			}
			return openErr
		}
		id, idErr := winFileID(existing)
		_ = windows.CloseHandle(existing)
		if idErr != nil {
			return idErr
		}
		if id.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return fmt.Errorf("refusing to overwrite symlink/reparse point %q", leaf)
		}
		if id.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
			return fmt.Errorf("refusing to overwrite directory %q", leaf)
		}
		return nil
	}
	if err := checkLeaf(); err != nil {
		return err
	}

	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmpName := ".symmetry-relay-" + hex.EncodeToString(nonce[:]) + ".tmp"
	h, err := ntOpenRelative(
		parentHandle, tmpName,
		windows.FILE_GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES|windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_ATTRIBUTE_NORMAL,
		share,
		windows.FILE_CREATE,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT,
	)
	if err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = parentRoot.Remove(tmpName)
		}
	}()
	f := os.NewFile(uintptr(h), tmpName)
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	_ = f.Chmod(perm)
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := checkLeaf(); err != nil {
		return err
	}
	if err := parentRoot.Rename(tmpName, leaf); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}
