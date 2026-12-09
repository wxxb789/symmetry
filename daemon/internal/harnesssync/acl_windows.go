//go:build windows

package harnesssync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// winDirHandle opens the directory referred to by an already-anchored *os.Root
// directly via root.Open(".") without re-resolving root.Name() by string path.
// Because os.Root holds an open kernel directory handle, root.Open(".") opens
// relative to that kernel handle (immune to ancestor renames/swaps).
func winDirHandle(root *os.Root) (*os.File, windows.Handle, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, 0, err
	}
	return f, windows.Handle(f.Fd()), nil
}

// ntOpenRelative opens or creates a single child name strictly relative to
// parentHandle using NtCreateFile with OBJECT_ATTRIBUTES.RootDirectory set to
// parentHandle and FILE_OPEN_REPARSE_POINT so symlinks and NTFS junctions are
// never followed and ancestor string paths are never re-parsed.
func ntOpenRelative(
	parentHandle windows.Handle,
	name string,
	access uint32,
	fileAttrs uint32,
	share uint32,
	disposition uint32,
	options uint32,
	sd *windows.SECURITY_DESCRIPTOR,
) (windows.Handle, error) {
	relName := filepath.FromSlash(name)
	uName, err := windows.NewNTUnicodeString(relName)
	if err != nil {
		return 0, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{
		Length:             uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory:      parentHandle,
		ObjectName:         uName,
		Attributes:         windows.OBJ_CASE_INSENSITIVE,
		SecurityDescriptor: sd,
	}
	var handle windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	status := windows.NtCreateFile(
		&handle,
		access,
		oa,
		&iosb,
		nil,
		fileAttrs,
		share,
		disposition,
		options|windows.FILE_OPEN_REPARSE_POINT,
		0,
		0,
	)
	if status != nil {
		return 0, mapNTStatusError(status)
	}
	return handle, nil
}

func mapNTStatusError(err error) error {
	var st windows.NTStatus
	if errors.As(err, &st) {
		switch st {
		case windows.STATUS_OBJECT_NAME_NOT_FOUND, windows.STATUS_OBJECT_PATH_NOT_FOUND:
			return fs.ErrNotExist
		case windows.STATUS_OBJECT_NAME_COLLISION:
			return fs.ErrExist
		}
		return st.Errno()
	}
	return err
}

// winFileIdentity compares two open Windows handles via
// GetFileInformationByHandle (VolumeSerialNumber + FileIndexHigh/Low).
func winFileIdentity(h windows.Handle) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return info, err
	}
	return info, nil
}

func sameWinFileIdentity(a, b windows.ByHandleFileInformation) bool {
	return a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh &&
		a.FileIndexLow == b.FileIndexLow
}

// verifiedDirFSIdentity opens name relative to parent's kernel handle with
// FILE_OPEN_REPARSE_POINT, verifies it is a real non-reparse directory, and
// returns its stable host filesystem identity ("win:<vol>:<hi>:<lo>").
// Passing "." inspects parent's own anchored directory handle directly.
func verifiedDirFSIdentity(parent *os.Root, name string) (string, error) {
	parentFile, parentHandle, err := winDirHandle(parent)
	if err != nil {
		return "", err
	}
	defer parentFile.Close()
	var handle windows.Handle
	if name == "." {
		handle = parentHandle
	} else {
		handle, err = ntOpenRelative(
			parentHandle,
			name,
			windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
			windows.FILE_ATTRIBUTE_DIRECTORY,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			windows.FILE_OPEN,
			windows.FILE_SYNCHRONOUS_IO_NONALERT,
			nil,
		)
		if err != nil {
			return "", err
		}
		defer windows.CloseHandle(handle)
	}
	info, err := winFileIdentity(handle)
	if err != nil {
		return "", err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", fmt.Errorf("%w: %s is a Windows reparse point", ErrUnsafePath, name)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return "", fmt.Errorf("%w: %s is not a real directory", ErrUnsafePath, name)
	}
	if info.VolumeSerialNumber == 0 || (info.FileIndexHigh == 0 && info.FileIndexLow == 0) {
		return "", fmt.Errorf("%w: %s lacks a stable Windows file identity", ErrUnsafePath, name)
	}
	return fmt.Sprintf("win:%08x:%08x:%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}

// renameNoReplaceBetweenRoots atomically moves srcName inside srcRoot to
// dstName inside dstRoot via NtSetInformationFile(FileRenameInformation) with
// ReplaceIfExists=0, anchored directly on the open kernel directory handles of
// srcRoot and dstRoot. Never replaces an existing file or directory and never
// resolves string paths across ancestors.
func renameNoReplaceBetweenRoots(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string) error {
	srcDirFile, srcDirHandle, err := winDirHandle(srcRoot)
	if err != nil {
		return err
	}
	defer srcDirFile.Close()
	dstDirFile, dstDirHandle, err := winDirHandle(dstRoot)
	if err != nil {
		return err
	}
	defer dstDirFile.Close()

	srcHandle, err := ntOpenRelative(
		srcDirHandle,
		srcName,
		windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN,
		windows.FILE_SYNCHRONOUS_IO_NONALERT,
		nil,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(srcHandle)

	dstUTF16, err := windows.UTF16FromString(filepath.FromSlash(dstName))
	if err != nil {
		return err
	}
	// Strip trailing NUL: FILE_RENAME_INFORMATION.FileNameLength is bytes without NUL.
	nameUTF16 := dstUTF16[:len(dstUTF16)-1]
	nameBytes := len(nameUTF16) * 2

	// Native FILE_RENAME_INFORMATION layout (64-bit & 32-bit safe):
	// struct {
	//   BOOLEAN ReplaceIfExists (padded to uintptr alignment)
	//   HANDLE  RootDirectory
	//   ULONG   FileNameLength
	//   WCHAR   FileName[1]
	// }
	type fileRenameHeader struct {
		replaceIfExists uintptr
		rootDirectory   windows.Handle
		fileNameLength  uint32
	}
	// Note: unsafe.Sizeof(fileRenameHeader{}) on 64-bit is 24 (padded for 8-byte
	// struct alignment), whereas C's offsetof(FILE_RENAME_INFORMATION, FileName)
	// is offset(fileNameLength) + sizeof(uint32) = 20! Using Sizeof leaves 4
	// zero bytes before FileName, causing STATUS_OBJECT_NAME_INVALID!
	headerSize := int(unsafe.Offsetof(fileRenameHeader{}.fileNameLength)) + 4
	bufLen := headerSize + nameBytes
	if minSize := int(unsafe.Sizeof(fileRenameHeader{})); bufLen < minSize {
		bufLen = minSize
	}
	buf := make([]byte, bufLen)
	hdr := (*fileRenameHeader)(unsafe.Pointer(&buf[0]))
	hdr.rootDirectory = dstDirHandle
	hdr.fileNameLength = uint32(nameBytes)
	if nameBytes > 0 {
		dstSlice := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[headerSize])), len(nameUTF16))
		copy(dstSlice, nameUTF16)
	}

	var iosb windows.IO_STATUS_BLOCK
	status := windows.NtSetInformationFile(
		srcHandle,
		&iosb,
		&buf[0],
		uint32(len(buf)),
		windows.FileRenameInformation,
	)
	if status == nil {
		return nil
	}
	mapped := mapNTStatusError(status)
	if errors.Is(mapped, fs.ErrExist) || errors.Is(mapped, windows.ERROR_ALREADY_EXISTS) || errors.Is(mapped, windows.ERROR_ACCESS_DENIED) {
		if _, statErr := dstRoot.Lstat(dstName); statErr == nil {
			return ErrUnmanagedCollision
		}
	}
	return mapped
}

// renameNoReplaceDir atomically publishes stagedName at targetName inside
// parentRoot without replacing any pre-existing directory or file.
func renameNoReplaceDir(parentRoot *os.Root, stagedName, targetName string) error {
	return renameNoReplaceBetweenRoots(parentRoot, stagedName, parentRoot, targetName)
}

func openNonReparseParent(root *os.Root, relative string, create bool) (*os.Root, string, error) {
	return openAnchoredParentRoot(root, relative, create)
}

// openVerifiedChildDirRoot opens a direct child directory segment of parent
// relative to parent's open directory handle with FILE_OPEN_REPARSE_POINT,
// verifies it is a real non-reparse directory, opens parent.OpenRoot(segment),
// and confirms via GetFileInformationByHandle that the opened *os.Root refers
// to the exact same volume+file-index directory object.
func openVerifiedChildDirRoot(parent *os.Root, segment string, perm fs.FileMode, create bool) (*os.Root, error) {
	parentFile, parentHandle, err := winDirHandle(parent)
	if err != nil {
		return nil, err
	}
	defer parentFile.Close()

	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	childHandle, err := ntOpenRelative(
		parentHandle,
		segment,
		windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_ATTRIBUTE_DIRECTORY,
		share,
		windows.FILE_OPEN,
		windows.FILE_SYNCHRONOUS_IO_NONALERT,
		nil,
	)
	if errors.Is(err, fs.ErrNotExist) && create {
		if mkErr := parent.Mkdir(segment, perm); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return nil, mkErr
		}
		childHandle, err = ntOpenRelative(
			parentHandle,
			segment,
			windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
			windows.FILE_ATTRIBUTE_DIRECTORY,
			share,
			windows.FILE_OPEN,
			windows.FILE_SYNCHRONOUS_IO_NONALERT,
			nil,
		)
	}
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(childHandle)

	expectedInfo, err := winFileIdentity(childHandle)
	if err != nil {
		return nil, err
	}
	if expectedInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, fmt.Errorf("%w: %s is a Windows reparse point", ErrUnsafePath, segment)
	}
	if expectedInfo.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return nil, fmt.Errorf("%w: %s is not a real directory", ErrUnsafePath, segment)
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
	actualInfo, idErr := winFileIdentity(openedHandle)
	_ = openedFile.Close()
	if idErr != nil {
		_ = childRoot.Close()
		return nil, idErr
	}
	if actualInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || !sameWinFileIdentity(expectedInfo, actualInfo) {
		_ = childRoot.Close()
		return nil, fmt.Errorf("%w: child directory %s changed while opening", ErrUnsafePath, segment)
	}
	return childRoot, nil
}

// isPlatformReparsePoint opens the exact entry relative to parent's open
// directory handle with FILE_OPEN_REPARSE_POINT and inspects its Win32
// attributes directly via GetFileInformationByHandle, catching both symlinks
// and NTFS directory junctions without re-resolving parent.Name().
func isPlatformReparsePoint(parent *os.Root, name string) (bool, error) {
	parentFile, parentHandle, err := winDirHandle(parent)
	if err != nil {
		return false, err
	}
	defer parentFile.Close()

	handle, err := ntOpenRelative(
		parentHandle,
		name,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN,
		0,
		nil,
	)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(handle)
	info, err := winFileIdentity(handle)
	if err != nil {
		return false, err
	}
	return info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

func verifyHandleNotReparse(handle windows.Handle) error {
	info, err := winFileIdentity(handle)
	if err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%w: handle refers to a Windows reparse point", ErrUnsafePath)
	}
	return nil
}

// verifyPrivateOwnedDir checks via GetSecurityInfo on the open directory
// handle that dirRoot is a non-reparse directory owned by the current process
// user with a protected DACL containing ONLY explicit ACCESS_ALLOWED_ACE_TYPE
// entries for the current user (plus optional LocalSystem / Builtin
// Administrators). Any unexpected ACE type (such as conditional allow ACEs
// ACCESS_ALLOWED_CALLBACK_ACE_TYPE, object ACEs, or deny/other ACEs) is
// rejected fail-closed so pre-existing storage with unapproved grants is never
// trusted.
func verifyPrivateOwnedDir(dirRoot *os.Root) error {
	dirFile, dirHandle, err := winDirHandle(dirRoot)
	if err != nil {
		return err
	}
	defer dirFile.Close()
	if err := verifyHandleNotReparse(dirHandle); err != nil {
		return err
	}
	token := windows.GetCurrentProcessToken()
	tokenUser, err := token.GetTokenUser()
	if err != nil || tokenUser == nil || tokenUser.User.Sid == nil {
		return fmt.Errorf("%w: unable to identify current Windows user SID", ErrUnsafePath)
	}
	curSID := tokenUser.User.Sid
	systemSID, _ := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	adminsSID, _ := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)

	sd, err := windows.GetSecurityInfo(
		dirHandle,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return fmt.Errorf("%w: read Windows ACL for transaction directory: %v", ErrUnsafePath, err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return fmt.Errorf("%w: transaction directory has no readable owner SID", ErrUnsafePath)
	}
	if !owner.Equals(curSID) && (adminsSID == nil || !owner.Equals(adminsSID)) {
		return fmt.Errorf("%w: transaction directory owner SID does not match daemon user", ErrUnsafePath)
	}
	control, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("%w: read Windows SD control: %v", ErrUnsafePath, err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("%w: transaction directory DACL is not protected", ErrUnsafePath)
	}
	dacl, defaulted, err := sd.DACL()
	if err != nil || defaulted || dacl == nil {
		return fmt.Errorf("%w: transaction directory lacks an explicit private DACL", ErrUnsafePath)
	}
	if dacl.AceCount == 0 {
		return fmt.Errorf("%w: transaction directory DACL has no explicit allow entries", ErrUnsafePath)
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return fmt.Errorf("%w: inspect transaction directory ACE %d: %v", ErrUnsafePath, i, err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("%w: transaction directory DACL contains unsupported ACE type 0x%02x", ErrUnsafePath, ace.Header.AceType)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		allowed := sid.Equals(curSID) ||
			(systemSID != nil && sid.Equals(systemSID)) ||
			(adminsSID != nil && sid.Equals(adminsSID))
		if !allowed {
			return fmt.Errorf("%w: transaction directory grants access to non-owner principal %s", ErrUnsafePath, sid.String())
		}
	}
	return nil
}

// createPrivateDir creates a private owner-only directory inside parent using
// NtCreateFile relative to parent's open handle with a protected owner-only
// security descriptor at creation time (zero window with inherited ACLs), or
// verifies an existing directory's private ownership before opening it.
func createPrivateDir(parent *os.Root, name string) (*os.Root, error) {
	sd, err := ownerOnlySecurityDescriptorWithInheritance(windows.CONTAINER_INHERIT_ACE | windows.OBJECT_INHERIT_ACE)
	if err != nil {
		return nil, err
	}
	parentFile, parentHandle, err := winDirHandle(parent)
	if err != nil {
		return nil, err
	}
	defer parentFile.Close()

	handle, createErr := ntOpenRelative(
		parentHandle,
		name,
		windows.FILE_LIST_DIRECTORY|windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA|windows.READ_CONTROL|windows.WRITE_DAC|windows.SYNCHRONIZE,
		windows.FILE_ATTRIBUTE_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_CREATE,
		windows.FILE_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		sd,
	)
	if createErr == nil {
		dacl, _, dErr := sd.DACL()
		if dErr == nil {
			_ = windows.SetSecurityInfo(
				handle,
				windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
				nil,
				nil,
				dacl,
				nil,
			)
		}
		_ = windows.CloseHandle(handle)
	} else if !errors.Is(createErr, fs.ErrExist) {
		return nil, createErr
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

// writeMixedConfigAtomically writes a mixed config file strictly relative to
// an open non-reparse parent *os.Root handle (never re-resolving Root.Name()
// by string path):
//   - Existing target DACL is read via GetSecurityInfo on a handle opened via
//     NtCreateFile relative to parent's kernel handle with FILE_OPEN_REPARSE_POINT.
//   - Temp file is created via NtCreateFile relative to parent's kernel handle
//     with FILE_CREATE | FILE_OPEN_REPARSE_POINT + explicit SecurityDescriptor
//   - handle-based SetSecurityInfo BEFORE writing any bytes.
//   - Final publication renames temp -> base strictly relative to parent's open
//     kernel handle via NtSetInformationFile(FileRenameInformation).
func writeMixedConfigAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, existing bool) error {
	parentRoot, baseName, err := openNonReparseParent(root, relative, true)
	if err != nil {
		return err
	}
	defer parentRoot.Close()

	parentFile, parentHandle, err := winDirHandle(parentRoot)
	if err != nil {
		return fmt.Errorf("harnesssync: anchor parent handle for %s: %w", relative, err)
	}
	defer parentFile.Close()
	if err := verifyHandleNotReparse(parentHandle); err != nil {
		return err
	}

	var targetSD *windows.SECURITY_DESCRIPTOR
	if existing {
		targetHandle, err := ntOpenRelative(
			parentHandle,
			baseName,
			windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_ATTRIBUTE_NORMAL,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			windows.FILE_OPEN,
			windows.FILE_NON_DIRECTORY_FILE,
			nil,
		)
		if err != nil {
			return fmt.Errorf("harnesssync: open existing target handle for %s: %w", relative, err)
		}
		defer windows.CloseHandle(targetHandle)
		if err := verifyHandleNotReparse(targetHandle); err != nil {
			return err
		}
		sd, err := windows.GetSecurityInfo(
			targetHandle,
			windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION,
		)
		if err != nil {
			return fmt.Errorf("harnesssync: read existing Windows DACL handle for %s: %w", relative, err)
		}
		targetSD = sd
	} else {
		sd, err := ownerOnlySecurityDescriptor()
		if err != nil {
			return fmt.Errorf("harnesssync: build owner-only Windows DACL for %s: %w", relative, err)
		}
		targetSD = sd
	}
	dacl, _, err := targetSD.DACL()
	if err != nil {
		return fmt.Errorf("harnesssync: extract Windows DACL for %s: %w", relative, err)
	}
	control, _, err := targetSD.Control()
	if err != nil {
		return fmt.Errorf("harnesssync: extract Windows SD control for %s: %w", relative, err)
	}
	secInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if !existing || control&windows.SE_DACL_PROTECTED != 0 {
		secInfo |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	}

	tempName := ".symmetry-" + randomSuffix() + ".tmp"
	handle, err := ntOpenRelative(
		parentHandle,
		tempName,
		windows.GENERIC_WRITE|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES|windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
		windows.FILE_CREATE,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		targetSD,
	)
	if err != nil {
		return fmt.Errorf("harnesssync: create private temp file for %s: %w", relative, err)
	}
	if err := verifyHandleNotReparse(handle); err != nil {
		_ = windows.CloseHandle(handle)
		_ = parentRoot.Remove(tempName)
		return err
	}
	if err := windows.SetSecurityInfo(
		handle,
		windows.SE_FILE_OBJECT,
		secInfo,
		nil,
		nil,
		dacl,
		nil,
	); err != nil {
		_ = windows.CloseHandle(handle)
		_ = parentRoot.Remove(tempName)
		return fmt.Errorf("harnesssync: apply Windows DACL for %s: %w", relative, err)
	}
	file := os.NewFile(uintptr(handle), tempName)
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		_ = parentRoot.Remove(tempName)
		return err
	}
	if err := file.Close(); err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	if err := parentRoot.Chmod(tempName, mode); err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	if reparse, err := isPlatformReparsePoint(parentRoot, baseName); err == nil && reparse {
		_ = parentRoot.Remove(tempName)
		return fmt.Errorf("%w: target %s became a reparse point", ErrUnsafePath, relative)
	}
	// Publication uses parentRoot.Rename (anchored on parentRoot's open kernel
	// handle in Go's os.Root, never resolving string paths) when replacing an
	// existing mixed config, and no-replace handle-anchored rename for new files.
	var renameErr error
	if existing {
		renameErr = parentRoot.Rename(tempName, baseName)
	} else {
		renameErr = renameNoReplaceBetweenRoots(parentRoot, tempName, parentRoot, baseName)
	}
	if renameErr != nil {
		_ = parentRoot.Remove(tempName)
		return renameErr
	}
	return nil
}

// ownerOnlySecurityDescriptor builds a protected Windows security descriptor
// granting full access exclusively to the current process token user.
func ownerOnlySecurityDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	return ownerOnlySecurityDescriptorWithInheritance(windows.NO_INHERITANCE)
}

func ownerOnlySecurityDescriptorWithInheritance(inheritance uint32) (*windows.SECURITY_DESCRIPTOR, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	if user == nil || user.User.Sid == nil {
		return nil, errors.New("current token has no user SID")
	}
	entries := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
			},
		},
	}
	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return nil, err
	}
	sd, err := windows.NewSecurityDescriptor()
	if err != nil {
		return nil, err
	}
	if err := sd.SetDACL(dacl, true, false); err != nil {
		return nil, err
	}
	if err := sd.SetControl(windows.SE_DACL_PROTECTED, windows.SE_DACL_PROTECTED); err != nil {
		return nil, err
	}
	return sd, nil
}

// createExclusiveFileAtomically writes content and sets mode on a hidden
// temp file inside parentRoot, then publishes it at baseName strictly relative
// to parentRoot's open directory handle with ReplaceIfExists=0 so the file
// stays hidden until ready and can never replace an existing entry.
func createExclusiveFileAtomically(parentRoot *os.Root, baseName string, content []byte, mode fs.FileMode) error {
	tempName := ".symmetry-" + randomSuffix() + ".tmp"
	if err := writeFileInRoot(parentRoot, tempName, content, mode); err != nil {
		return err
	}
	if err := renameNoReplaceBetweenRoots(parentRoot, tempName, parentRoot, baseName); err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	return nil
}
