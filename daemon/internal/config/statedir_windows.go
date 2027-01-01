//go:build windows

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// writeAccess is every right that lets a principal change a directory, its
// entries, or who may change them.
const writeAccess = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA |
	windows.FILE_WRITE_ATTRIBUTES | fileDeleteChild | windows.DELETE | windows.WRITE_DAC |
	windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL

const (
	fileDeleteChild          = 0x40
	accessAllowedCallbackACE = 0x09
	accessDeniedObjectACE    = 0x06
	accessDeniedCallbackACE  = 0x0a
	accessDeniedCallbackObj  = 0x0c
)

// privateDir checks only dir, never its ancestors. Windows profile parents
// carry inherited and widely varied DACLs, so walking them would refuse healthy
// installations; dir's own DACL is what guards the files inside it.
func privateDir(dir string, create bool) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("identify current Windows user: %w", err)
	}
	if create {
		if err := mkdirPrivate(dir, user.User.Sid); err != nil {
			return err
		}
	}
	return checkStateDir(dir, user.User.Sid)
}

// checkStateEntries refuses a planted entry among those the daemon opens beside
// the database. Another user who could once write the directory can have left a
// reparse point, an entry they own, or a hard link to one of this user's files
// there, and repairing the directory's DACL keeps all of them. Each entry's own
// DACL must not grant anyone else write access either: it is not always
// inherited from the directory. Other names are ignored: the directory may hold
// the user's own files.
func checkStateEntries(statePath string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("identify current Windows user: %w", err)
	}
	dir, database := filepath.Split(statePath)
	for _, name := range stateEntries(database) {
		path := filepath.Join(dir, name)
		if err := checkStateEntry(path, databaseFile(database, name), user.User.Sid); err != nil {
			return err
		}
	}
	return nil
}

// checkStateEntry inspects one entry through a handle that does not follow
// reparse points. A missing entry is fine.
func checkStateEntry(path string, database bool, user *windows.SID) error {
	handle, err := openNoFollow(path)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect state directory entry %s: %w", path, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return fmt.Errorf("inspect state directory entry %s: %w", path, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("state directory entry %s is a reparse point (symlink or junction); remove it %s", path, privateStateHint)
	}
	if database && info.NumberOfLinks > 1 {
		return fmt.Errorf("state directory entry %s has %d hard links, so it may be another file of yours; remove it %s",
			path, info.NumberOfLinks, privateStateHint)
	}
	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read security of state directory entry %s: %w", path, err)
	}
	return checkSecurity(path, true, descriptor, user)
}

// openNoFollow opens path for inspection without following a reparse point.
func openNoFollow(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(extendedPath(path))
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name,
		windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// mkdirPrivate creates dir and its missing parents, each with a protected DACL
// granting only owner, so no directory exists with inherited grants even
// briefly. harnesssync builds the same descriptor for handle-relative creation;
// the SDDL form here is too small to be worth a shared package.
func mkdirPrivate(dir string, owner *windows.SID) error {
	_, err := os.Lstat(dir)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(dir) == dir {
		return fmt.Errorf("inspect state directory: %w", err)
	}
	if err := mkdirPrivate(filepath.Dir(dir), owner); err != nil {
		return err
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + owner.String() + ")")
	if err != nil {
		return fmt.Errorf("build state directory DACL: %w", err)
	}
	name, err := windows.UTF16PtrFromString(extendedPath(dir))
	if err != nil {
		return fmt.Errorf("create state directory %s: %w", dir, err)
	}
	err = windows.CreateDirectory(name, &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	})
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return fmt.Errorf("create state directory %s: %w", dir, err)
	}
	return nil
}

// extendedPath lifts the MAX_PATH limit, as the os package does for its calls.
func extendedPath(path string) string {
	switch {
	case len(path) < 248 || strings.HasPrefix(path, `\\?\`):
		return path
	case strings.HasPrefix(path, `\\`):
		return `\\?\UNC` + path[1:]
	default:
		return `\\?\` + path
	}
}

// checkStateDir inspects the directory through one handle that does not follow
// reparse points.
func checkStateDir(dir string, user *windows.SID) error {
	handle, err := openNoFollow(dir)
	if err != nil {
		return fmt.Errorf("inspect state directory %s: %w", dir, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return fmt.Errorf("inspect state directory %s: %w", dir, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("state directory %s is a reparse point (symlink or junction); point SYMMETRY_STATE_DB at the real directory", dir)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return fmt.Errorf("state directory %s is not a directory", dir)
	}

	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read security of state directory %s: %w", dir, err)
	}
	return checkSecurity(dir, false, descriptor, user)
}

// checkSecurity judges the owner and DACL of the state directory, or of one of
// its entries when entry is set. A bad directory can be repaired in place; a bad
// entry is removed, because whoever could write it may have changed its content.
func checkSecurity(path string, entry bool, descriptor *windows.SECURITY_DESCRIPTOR, user *windows.SID) error {
	what, fix := "state directory", "take ownership of it"
	if entry {
		what, fix = "state directory entry", "remove it"
	}
	owner, _, err := descriptor.Owner()
	if err != nil || owner == nil {
		return fmt.Errorf("%s %s has no readable owner; %s %s", what, path, fix, privateStateHint)
	}
	// Administrators is the default owner of what an elevated process creates.
	if !owner.Equals(user) && !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return fmt.Errorf("%s %s is owned by SID %s, not the current user %s; %s %s",
			what, path, owner, user, fix, privateStateHint)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil || dacl == nil {
		return fmt.Errorf("%s %s has no DACL, so everyone can write it; %s %s", what, path, fix, privateStateHint)
	}
	sid, mask, err := foreignWriter(dacl, user)
	if err != nil {
		return fmt.Errorf("%s %s: %w; %s %s", what, path, err, fix, privateStateHint)
	}
	if sid == nil {
		return nil
	}
	if entry {
		return fmt.Errorf("%s %s grants write access (mask 0x%x) to SID %s; remove it %s", what, path, mask, sid, privateStateHint)
	}
	return fmt.Errorf(`%s %s grants write access (mask 0x%x) to SID %s; run icacls "%s" /inheritance:r /grant:r "*%s:(OI)(CI)F" and icacls "%s" /remove:g "*%s", %s`,
		what, path, mask, sid, path, user, path, sid, privateStateHint)
}

// foreignWriter returns the first principal other than the user, SYSTEM and
// Administrators that dacl grants write access, or nil. Read access is allowed:
// this guards integrity, not secrecy. Inherit-only entries count, because they
// apply to the files created inside.
func foreignWriter(dacl *windows.ACL, user *windows.SID) (*windows.SID, windows.ACCESS_MASK, error) {
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return nil, 0, fmt.Errorf("read DACL entry %d: %w", i, err)
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE, accessDeniedObjectACE, accessDeniedCallbackACE, accessDeniedCallbackObj:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE, accessAllowedCallbackACE:
		default:
			return nil, 0, fmt.Errorf("unsupported DACL entry type 0x%02x", ace.Header.AceType)
		}
		if ace.Mask&writeAccess == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		// CREATOR OWNER and OWNER RIGHTS resolve to an owner, which is trusted:
		// only principals refused here could make someone else one.
		if sid.Equals(user) ||
			sid.IsWellKnown(windows.WinLocalSystemSid) ||
			sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
			sid.IsWellKnown(windows.WinCreatorOwnerSid) ||
			sid.IsWellKnown(windows.WinCreatorOwnerRightsSid) {
			continue
		}
		return sid, ace.Mask, nil
	}
	return nil, 0, nil
}
