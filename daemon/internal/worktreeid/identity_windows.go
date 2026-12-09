//go:build windows

package worktreeid

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// filesystemIdentity opens the path without FILE_FLAG_OPEN_REPARSE_POINT so a
// junction or symlink resolves to its target, then reads the volume serial and
// 64-bit file index with GetFileInformationByHandle.
func filesystemIdentity(path string) (string, error) {
	pointer, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(
		pointer,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	var information windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &information); err != nil {
		return "", err
	}
	if information.VolumeSerialNumber == 0 &&
		information.FileIndexHigh == 0 &&
		information.FileIndexLow == 0 {
		return "", fmt.Errorf("zeroed volume serial and file index for %s", path)
	}
	return fmt.Sprintf(
		"win:%08x:%08x:%08x",
		information.VolumeSerialNumber,
		information.FileIndexHigh,
		information.FileIndexLow,
	), nil
}
