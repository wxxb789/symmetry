//go:build linux

package collector

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// directoryBirthToken appends the filesystem birth time to a directory identity
// so a directory recreated at the same pathname cannot inherit the captured
// identity when the allocator reuses the freed inode. Filesystems that do not
// expose STATX_BTIME contribute nothing and keep the device:inode identity.
func directoryBirthToken(path string) string {
	var statx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BTIME, &statx); err != nil {
		return ""
	}
	if statx.Mask&unix.STATX_BTIME == 0 {
		return ""
	}
	return fmt.Sprintf(":b%d.%d", statx.Btime.Sec, statx.Btime.Nsec)
}
