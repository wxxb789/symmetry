//go:build !windows

package worktreeid

import (
	"fmt"
	"syscall"
)

// filesystemIdentity follows symlinks and bind mounts to their target inode.
// A zero device or inode is rejected: synthetic or network filesystems that
// report unstable identities must not produce a lock key.
func filesystemIdentity(path string) (string, error) {
	var information syscall.Stat_t
	if err := syscall.Stat(path, &information); err != nil {
		return "", err
	}
	device := uint64(information.Dev)
	inode := uint64(information.Ino)
	if device == 0 || inode == 0 {
		return "", fmt.Errorf("zero device or inode for %s", path)
	}
	return fmt.Sprintf("posix:%x:%x", device, inode), nil
}
