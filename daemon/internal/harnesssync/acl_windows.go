//go:build windows

package harnesssync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// writeMixedConfigAtomically writes a mixed config file while preserving the
// existing file's Windows DACL on replacement, or applying an explicit
// owner-only private DACL when creating a new file.
func writeMixedConfigAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, existing bool) error {
	parent := path.Dir(relative)
	if parent != "." {
		if err := ensureNoSymlinkParent(root, parent); err != nil {
			return err
		}
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	targetFull := filepath.Join(root.Name(), filepath.FromSlash(relative))
	var targetSD *windows.SECURITY_DESCRIPTOR
	if existing {
		sd, err := windows.GetNamedSecurityInfo(
			targetFull,
			windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION,
		)
		if err != nil {
			return fmt.Errorf("harnesssync: read existing Windows DACL for %s: %w", relative, err)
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

	temporary := path.Join(parent, ".symmetry-"+randomSuffix()+".tmp")
	tempFull := filepath.Join(root.Name(), filepath.FromSlash(temporary))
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
		windows.GENERIC_WRITE|windows.WRITE_DAC,
		0,
		sa,
		windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return fmt.Errorf("harnesssync: create private temp file for %s: %w", relative, err)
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
		_ = root.Remove(temporary)
		return fmt.Errorf("harnesssync: apply Windows DACL for %s: %w", relative, err)
	}
	// Write via the exact handle created with the target DACL; do not fall back
	// to reopening by path before rename.
	file := os.NewFile(uintptr(handle), tempFull)
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		_ = root.Remove(temporary)
		return err
	}
	if err := file.Close(); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	if err := root.Chmod(temporary, mode); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	// Re-verify no symlink/junction appeared at target before rename.
	if err := ensureNoSymlinkParent(root, relative); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	if err := root.Rename(temporary, relative); err != nil {
		_ = root.Remove(temporary)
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
