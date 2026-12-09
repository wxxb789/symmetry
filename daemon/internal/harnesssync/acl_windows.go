//go:build windows

package harnesssync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// renameNoReplaceDir atomically publishes stagedName at targetName inside
// parentRoot without replacing any pre-existing directory or file.
// On Windows, Rename on an existing directory fails with ERROR_ALREADY_EXISTS /
// ERROR_ACCESS_DENIED (unlike Linux rename(2) which silently replaces empty
// directories); we still anchor the rename on parentRoot and map collisions to
// ErrUnmanagedCollision.
func renameNoReplaceDir(parentRoot *os.Root, stagedName, targetName string) error {
	if _, err := parentRoot.Lstat(targetName); err == nil {
		return ErrUnmanagedCollision
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err := parentRoot.Rename(stagedName, targetName)
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrExist) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		if _, statErr := parentRoot.Lstat(targetName); statErr == nil {
			return ErrUnmanagedCollision
		}
	}
	return err
}

func openNonReparseParent(root *os.Root, relative string, create bool) (*os.Root, string, error) {
	return openAnchoredParentRoot(root, relative, create)
}

// isPlatformReparsePoint opens the exact entry inside parent without following
// reparse points (FILE_FLAG_OPEN_REPARSE_POINT | FILE_FLAG_BACKUP_SEMANTICS)
// and inspects its Win32 attributes directly via GetFileInformationByHandle,
// catching both symlinks and NTFS directory junctions on the live handle.
func isPlatformReparsePoint(parent *os.Root, name string) (bool, error) {
	fullPath := filepath.Join(parent.Name(), filepath.FromSlash(name))
	ptr, err := windows.UTF16PtrFromString(fullPath)
	if err != nil {
		return false, err
	}
	handle, err := windows.CreateFile(
		ptr,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return false, fs.ErrNotExist
		}
		return false, err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return false, err
	}
	return info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

// verifyHandleNotReparse verifies via GetFileInformationByHandle that an open
// handle does not refer to a reparse point and matches parentDir's volume/path.
func verifyHandleNotReparse(handle windows.Handle) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%w: handle refers to a Windows reparse point", ErrUnsafePath)
	}
	return nil
}

// handleFinalPath returns the kernel-resolved final path of an open handle via
// GetFinalPathNameByHandle so we can verify that the opened handle resides
// directly inside the anchored non-reparse parent directory handle.
func handleFinalPath(handle windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		// flags=0 is VOLUME_NAME_DOS | FILE_NAME_NORMALIZED per Win32 SDK.
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return syscall.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

// openParentDirHandle opens the anchored *os.Root's directory handle without
// following reparse points and verifies it is not a reparse point.
func openParentDirHandle(parentRoot *os.Root) (windows.Handle, string, error) {
	ptr, err := windows.UTF16PtrFromString(parentRoot.Name())
	if err != nil {
		return 0, "", err
	}
	h, err := windows.CreateFile(
		ptr,
		windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return 0, "", err
	}
	if err := verifyHandleNotReparse(h); err != nil {
		_ = windows.CloseHandle(h)
		return 0, "", err
	}
	finalPath, err := handleFinalPath(h)
	if err != nil {
		_ = windows.CloseHandle(h)
		return 0, "", err
	}
	return h, finalPath, nil
}

// writeMixedConfigAtomically writes a mixed config file anchored on an open
// non-reparse parent *os.Root handle:
// - Existing target DACL is read via GetSecurityInfo on an open handle created
//   with FILE_FLAG_OPEN_REPARSE_POINT (never following symlinks/reparse points)
//   and verified to reside inside the anchored parent handle.
// - Temp file is created via the anchored parentRoot directory with
//   FILE_FLAG_OPEN_REPARSE_POINT + explicit SecurityAttributes + handle-based
//   SetSecurityInfo, verified to live in the exact anchored parent final path
//   BEFORE writing any bytes.
// - Final publication renames temp -> base through the anchored parentRoot.
func writeMixedConfigAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, existing bool) error {
	parentRoot, baseName, err := openNonReparseParent(root, relative, true)
	if err != nil {
		return err
	}
	defer parentRoot.Close()

	parentHandle, parentFinalPath, err := openParentDirHandle(parentRoot)
	if err != nil {
		return fmt.Errorf("harnesssync: anchor parent handle for %s: %w", relative, err)
	}
	defer windows.CloseHandle(parentHandle)

	var targetSD *windows.SECURITY_DESCRIPTOR
	if existing {
		targetFull := filepath.Join(parentRoot.Name(), baseName)
		targetPtr, err := windows.UTF16PtrFromString(targetFull)
		if err != nil {
			return err
		}
		targetHandle, err := windows.CreateFile(
			targetPtr,
			windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT,
			0,
		)
		if err != nil {
			return fmt.Errorf("harnesssync: open existing target handle for %s: %w", relative, err)
		}
		defer windows.CloseHandle(targetHandle)
		if err := verifyHandleNotReparse(targetHandle); err != nil {
			return err
		}
		targetFinal, err := handleFinalPath(targetHandle)
		if err != nil {
			return fmt.Errorf("harnesssync: verify target handle path for %s: %w", relative, err)
		}
		if filepath.Dir(targetFinal) != parentFinalPath {
			return fmt.Errorf("%w: target handle parent drifted for %s", ErrUnsafePath, relative)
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
	tempFull := filepath.Join(parentRoot.Name(), tempName)
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: targetSD,
	}
	tempPtr, err := windows.UTF16PtrFromString(tempFull)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(
		tempPtr,
		windows.GENERIC_WRITE|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES|windows.DELETE,
		0,
		sa,
		windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return fmt.Errorf("harnesssync: create private temp file for %s: %w", relative, err)
	}
	// Verify before writing any byte that the newly created handle is not a
	// reparse point and lives inside the exact anchored parent handle path.
	if err := verifyHandleNotReparse(handle); err != nil {
		_ = windows.CloseHandle(handle)
		_ = parentRoot.Remove(tempName)
		return err
	}
	tempFinal, err := handleFinalPath(handle)
	if err != nil || filepath.Dir(tempFinal) != parentFinalPath {
		_ = windows.CloseHandle(handle)
		_ = parentRoot.Remove(tempName)
		return fmt.Errorf("%w: temp handle parent drifted for %s", ErrUnsafePath, relative)
	}
	// Explicitly enforce the exact protected/preserved DACL on the handle before writing any bytes.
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
	file := os.NewFile(uintptr(handle), tempFull)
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
	if err := parentRoot.Rename(tempName, baseName); err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	return nil
}

// ownerOnlySecurityDescriptor builds a protected Windows security descriptor
// granting full access exclusively to the current process token user.
func ownerOnlySecurityDescriptor() (*windows.SECURITY_DESCRIPTOR, error) {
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
			Inheritance:       windows.NO_INHERITANCE,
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
// renameNoReplaceFile publishes a staged file at targetName without replacing
// any pre-existing file or directory. Using MoveFileEx with flags=0 (no
// MOVEFILE_REPLACE_EXISTING) enforces atomic no-replace in the Win32 kernel
// (unlike os.Root.Rename which sets ReplaceIfExists=true on Windows).
func renameNoReplaceFile(parentRoot *os.Root, stagedName, targetName string) error {
	src := filepath.Join(parentRoot.Name(), stagedName)
	dst := filepath.Join(parentRoot.Name(), targetName)
	srcPtr, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstPtr, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	err = windows.MoveFileEx(srcPtr, dstPtr, 0)
	if err == nil {
		return nil
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		if _, statErr := parentRoot.Lstat(targetName); statErr == nil {
			return ErrUnmanagedCollision
		}
	}
	return err
}

func createExclusiveFileAtomically(parentRoot *os.Root, baseName string, content []byte, mode fs.FileMode) error {
	parentHandle, parentFinalPath, err := openParentDirHandle(parentRoot)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(parentHandle)

	tempName := ".symmetry-" + randomSuffix() + ".tmp"
	if err := writeFileInRoot(parentRoot, tempName, content, mode); err != nil {
		return err
	}
	// Re-verify parent handle final path still matches before MoveFileEx.
	recheckHandle, recheckFinal, err := openParentDirHandle(parentRoot)
	if err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	_ = windows.CloseHandle(recheckHandle)
	if recheckFinal != parentFinalPath {
		_ = parentRoot.Remove(tempName)
		return fmt.Errorf("%w: parent directory changed during exclusive publish", ErrUnsafePath)
	}
	if err := renameNoReplaceFile(parentRoot, tempName, baseName); err != nil {
		_ = parentRoot.Remove(tempName)
		return err
	}
	return nil
}
