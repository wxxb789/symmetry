//go:build linux

package platform

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

type linuxCgroupV2Mount struct {
	id         uint64
	root       string
	mountPoint string
}

type linuxCgroupV2Stat struct {
	device uint64
	inode  uint64
	mount  uint64
	mode   uint32
	uid    uint32
}

func openLinuxCgroupPath(dirfd int, name string, beneath bool) (int, error) {
	resolve := uint64(unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS)
	if beneath {
		resolve |= unix.RESOLVE_BENEATH | unix.RESOLVE_NO_XDEV
	}
	openName := name
	if openName == "" {
		openName = "."
	}
	how := &unix.OpenHow{Flags: uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC), Resolve: resolve}
	return unix.Openat2(dirfd, openName, how)
}

func openLinuxCgroupControlAt(dirfd int, name string, flags int) (int, error) {
	openFlags := flags | unix.O_CLOEXEC | unix.O_NOFOLLOW
	if flags&unix.O_PATH == 0 {
		openFlags |= unix.O_NONBLOCK
	}
	how := &unix.OpenHow{
		Flags:   uint64(openFlags),
		Resolve: uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV),
	}
	return unix.Openat2(dirfd, name, how)
}

func requireLinuxCgroup2FD(fd int) error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return fmt.Errorf("stat cgroup filesystem: %w", err)
	}
	if uint64(fs.Type) != uint64(unix.CGROUP2_SUPER_MAGIC) {
		return fmt.Errorf("%w: filesystem magic %#x", ErrLinuxCgroupV2NotCgroup2, uint64(fs.Type))
	}
	return nil
}

func statLinuxCgroupFD(fd int) (linuxCgroupV2Stat, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return linuxCgroupV2Stat{}, err
	}
	var sx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &sx); err != nil {
		return linuxCgroupV2Stat{}, err
	}
	if sx.Mask&unix.STATX_MNT_ID == 0 {
		return linuxCgroupV2Stat{}, errors.New("kernel did not return a stable mount ID")
	}
	return linuxCgroupV2Stat{device: uint64(st.Dev), inode: st.Ino, mount: sx.Mnt_id, mode: st.Mode, uid: st.Uid}, nil
}

func verifyLinuxCgroupControlFileOnMount(fd int, mountID, device uint64) error {
	if err := requireLinuxCgroup2FD(fd); err != nil {
		return fmt.Errorf("%w: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	stat, err := statLinuxCgroupFD(fd)
	if err != nil || stat.mount != mountID || stat.device != device || stat.mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%w: cgroup control file identity or type is invalid", ErrLinuxCgroupV2Unresolved)
	}
	return nil
}

func verifyLinuxCgroupControlFile(fd int, mountID, device uint64, ownerUID uint32) error {
	if err := verifyLinuxCgroupControlFileOnMount(fd, mountID, device); err != nil {
		return err
	}
	stat, err := statLinuxCgroupFD(fd)
	if err != nil || stat.uid != ownerUID {
		return fmt.Errorf("%w: cgroup control file is not owned by effective UID %d", ErrLinuxCgroupV2Unresolved, ownerUID)
	}
	return nil
}

func verifyLinuxCgroupKillControl(fd int, mountID, device uint64, ownerUID uint32) error {
	if err := verifyLinuxCgroupControlFile(fd, mountID, device, ownerUID); err != nil {
		return err
	}
	stat, err := statLinuxCgroupFD(fd)
	if err != nil {
		return fmt.Errorf("%w: stat leaf cgroup.kill: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	permissions := stat.mode & 07777
	if permissions != 0200 && permissions != 0600 {
		return fmt.Errorf("%w: leaf cgroup.kill must be owner-writable and not group/world-writable (mode 0200 or 0600)", ErrLinuxCgroupV2NotDelegated)
	}
	return nil
}

func readLinuxCgroupEventsFD(fd int) (string, error) {
	var buffer [linuxCgroupV2EventsMax]byte
	read := 0
	for read < len(buffer) {
		n, err := unix.Read(fd, buffer[read:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return "", err
		}
		if n == 0 {
			return string(buffer[:read]), nil
		}
		read += n
	}
	return "", errors.New("cgroup.events exceeds its bounded read")
}

func readLinuxCgroupPopulatedAt(directoryFD int, mountID, device uint64, labelPrefix string) (bool, error) {
	fd, err := openLinuxCgroupControlAt(directoryFD, "cgroup.events", unix.O_RDONLY)
	if err != nil {
		return false, fmt.Errorf("%w: open %scgroup.events: %v", ErrLinuxCgroupV2Unresolved, labelPrefix, err)
	}
	defer unix.Close(fd)
	if err := verifyLinuxCgroupControlFileOnMount(fd, mountID, device); err != nil {
		return false, err
	}
	contents, err := readLinuxCgroupEventsFD(fd)
	if err != nil {
		return false, fmt.Errorf("%w: read %scgroup.events: %v", ErrLinuxCgroupV2Unresolved, labelPrefix, err)
	}
	populated, err := parseLinuxCgroupPopulated(contents)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	return populated, nil
}

func waitLinuxCgroupPopulatedZero(ctx context.Context, readPopulated func() (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		populated, err := readPopulated()
		if err != nil {
			return err
		}
		if populated {
			if err := waitLinuxCgroupV2Interval(ctx); err != nil {
				return err
			}
			continue
		}
		if err := waitLinuxCgroupV2Interval(ctx); err != nil {
			return err
		}
		stillPopulated, err := readPopulated()
		if err != nil {
			return err
		}
		if !stillPopulated {
			return nil
		}
	}
}

func requireLinuxCgroupNameAt(parentFD int, name string, expected linuxCgroupV2Stat) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("%w: reserved cgroup path readback: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	var sx unix.Statx_t
	if err := unix.Statx(parentFD, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &sx); err != nil {
		return fmt.Errorf("%w: reserved cgroup mount readback: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	if uint64(st.Dev) != expected.device || st.Ino != expected.inode || sx.Mnt_id != expected.mount || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%w: reserved cgroup name now identifies another object", ErrLinuxCgroupV2Unresolved)
	}
	return nil
}

func linuxCgroupV2StatForIdentity(identity authority.LinuxCgroupIdentity, mountID uint64) linuxCgroupV2Stat {
	return linuxCgroupV2Stat{device: identity.LeafDevice, inode: identity.LeafInode, mount: mountID, mode: unix.S_IFDIR}
}

func verifyLinuxCgroupV2Controls(parentFD int, euid uint32) error {
	parentStat, err := statLinuxCgroupFD(parentFD)
	if err != nil {
		return fmt.Errorf("stat delegated parent controls: %w", err)
	}
	for _, control := range []struct {
		name         string
		flags        int
		requireOwner bool
		requireWrite bool
	}{
		{name: "cgroup.procs", flags: unix.O_WRONLY, requireOwner: true, requireWrite: true},
		{name: "cgroup.subtree_control", flags: unix.O_WRONLY, requireOwner: true, requireWrite: true},
		{name: "cgroup.kill", flags: unix.O_PATH},
		{name: "cgroup.events", flags: unix.O_RDONLY},
		{name: "cgroup.controllers", flags: unix.O_RDONLY},
	} {
		fd, err := openLinuxCgroupControlAt(parentFD, control.name, control.flags)
		if err != nil {
			if control.requireOwner {
				return fmt.Errorf("%w: open %s: %v", ErrLinuxCgroupV2NotDelegated, control.name, err)
			}
			return fmt.Errorf("%w: required control %s is unavailable: %v", ErrLinuxCgroupV2NotCgroup2, control.name, err)
		}
		stat, statErr := statLinuxCgroupFD(fd)
		closeErr := unix.Close(fd)
		if statErr != nil || closeErr != nil || stat.mount != parentStat.mount || stat.device != parentStat.device || stat.mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("%w: control %s is not a regular file on the pinned cgroup2 mount", ErrLinuxCgroupV2Unresolved, control.name)
		}
		if control.requireOwner && stat.uid != euid || control.requireWrite && stat.mode&0200 == 0 {
			return fmt.Errorf("%w: control %s is not owned/writable by effective UID %d", ErrLinuxCgroupV2NotDelegated, control.name, euid)
		}
	}
	return nil
}

func readLinuxCgroupV2MountInfo() ([]linuxCgroupV2Mount, error) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return parseLinuxCgroupV2MountInfo(file)
}

func parseLinuxCgroupV2MountInfo(reader io.Reader) ([]linuxCgroupV2Mount, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var mounts []linuxCgroupV2Mount
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		separator := -1
		for i, field := range fields {
			if field == "-" {
				separator = i
				break
			}
		}
		if separator < 6 || separator+3 >= len(fields) {
			return nil, errors.New("malformed /proc/self/mountinfo entry")
		}
		if fields[separator+1] != "cgroup2" {
			continue
		}
		id, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || id == 0 {
			return nil, errors.New("malformed cgroup2 mount ID")
		}
		root, err := unescapeLinuxMountInfoPath(fields[3])
		if err != nil || !canonicalCgroupHierarchyPath(root) {
			return nil, errors.New("malformed cgroup2 mount root")
		}
		mountPoint, err := unescapeLinuxMountInfoPath(fields[4])
		if err != nil || !canonicalAbsoluteLinuxPath(mountPoint) {
			return nil, errors.New("malformed cgroup2 mount point")
		}
		mounts = append(mounts, linuxCgroupV2Mount{id: id, root: root, mountPoint: mountPoint})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return mounts, nil
}

func unescapeLinuxMountInfoPath(value string) (string, error) {
	var result strings.Builder
	result.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' {
			result.WriteByte(value[i])
			continue
		}
		if i+3 >= len(value) {
			return "", errors.New("short mountinfo escape")
		}
		switch value[i+1 : i+4] {
		case "040":
			result.WriteByte(' ')
		case "011":
			result.WriteByte('\t')
		case "012":
			result.WriteByte('\n')
		case "134":
			result.WriteByte('\\')
		default:
			return "", errors.New("unknown mountinfo escape")
		}
		i += 3
	}
	return result.String(), nil
}

func readLinuxCgroupBootID() string {
	value, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	bootID := strings.TrimSpace(string(value))
	if !isCanonicalLinuxBootID(bootID) {
		return ""
	}
	return bootID
}

func canonicalAbsoluteLinuxPath(value string) bool {
	return value != "" && path.IsAbs(value) && path.Clean(value) == value && !strings.Contains(value, `\`) && !strings.ContainsRune(value, 0)
}

func canonicalDelegatedCgroupPath(value string) bool {
	return value == "" || !path.IsAbs(value) && path.Clean(value) == value && value != "." &&
		!strings.HasPrefix(value, "../") && value != ".." && !strings.Contains(value, `\`) && !strings.ContainsRune(value, 0)
}

func canonicalCgroupHierarchyPath(value string) bool {
	return value == "/" || path.IsAbs(value) && path.Clean(value) == value && !strings.Contains(value, `\`) && !strings.ContainsRune(value, 0)
}

func validLinuxCgroupLeafName(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := range value {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return true
}

func parseLinuxCgroupPopulated(contents string) (bool, error) {
	seen := false
	populated := false
	for _, line := range strings.Split(strings.TrimSuffix(contents, "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return false, errors.New("malformed cgroup.events line")
		}
		if fields[0] != "populated" {
			continue
		}
		if seen || fields[1] != "0" && fields[1] != "1" {
			return false, errors.New("malformed or duplicate cgroup.events populated value")
		}
		seen = true
		populated = fields[1] == "1"
	}
	if !seen {
		return false, errors.New("cgroup.events lacks populated value")
	}
	return populated, nil
}

func waitLinuxCgroupV2Interval(ctx context.Context) error {
	timer := time.NewTimer(10 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func removeLinuxCgroupChildren(ctx context.Context, directoryFD int, mountID, device uint64, ownerUID uint32) error {
	names, err := readLinuxCgroupDirectoryNames(directoryFD)
	if err != nil {
		return fmt.Errorf("%w: enumerate nested cgroups: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Fstatat(directoryFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("%w: stat nested cgroup %q: %v", ErrLinuxCgroupV2Unresolved, name, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		childFD, err := openLinuxCgroupPath(directoryFD, name, true)
		if err != nil {
			return fmt.Errorf("%w: open nested cgroup %q: %v", ErrLinuxCgroupV2Unresolved, name, err)
		}
		childStat, err := statLinuxCgroupFD(childFD)
		if err != nil || childStat.mount != mountID || childStat.device != device || childStat.uid != ownerUID ||
			childStat.mode&unix.S_IFMT != unix.S_IFDIR || childStat.mode&0300 != 0300 {
			_ = unix.Close(childFD)
			return fmt.Errorf("%w: nested directory %q is not on the pinned cgroup2 mount", ErrLinuxCgroupV2Unresolved, name)
		}
		if err := requireLinuxCgroupNameAt(directoryFD, name, childStat); err != nil {
			_ = unix.Close(childFD)
			return err
		}
		if err := waitLinuxCgroupDirectoryEmpty(ctx, childFD, mountID, device, ownerUID); err != nil {
			_ = unix.Close(childFD)
			return err
		}
		if err := removeLinuxCgroupChildren(ctx, childFD, mountID, device, ownerUID); err != nil {
			_ = unix.Close(childFD)
			return err
		}
		currentChild, err := statLinuxCgroupFD(childFD)
		if err != nil || currentChild.mount != childStat.mount || currentChild.device != childStat.device ||
			currentChild.inode != childStat.inode || currentChild.uid != ownerUID || currentChild.mode&unix.S_IFMT != unix.S_IFDIR ||
			currentChild.mode&0300 != 0300 {
			_ = unix.Close(childFD)
			return fmt.Errorf("%w: nested cgroup %q changed while pinned", ErrLinuxCgroupV2Unresolved, name)
		}
		if err := requireLinuxCgroupNameAt(directoryFD, name, childStat); err != nil {
			_ = unix.Close(childFD)
			return err
		}
		if err := ctx.Err(); err != nil {
			_ = unix.Close(childFD)
			return err
		}
		removeErr := unix.Unlinkat(directoryFD, name, unix.AT_REMOVEDIR)
		readbackErr := ensureLinuxCgroupNameAbsent(directoryFD, name, mountID, device)
		_ = unix.Close(childFD)
		if readbackErr != nil {
			return fmt.Errorf("%w: nested cgroup removal result=%v readback=%v", ErrLinuxCgroupV2Unresolved, removeErr, readbackErr)
		}
	}
	return nil
}

func waitLinuxCgroupDirectoryEmpty(ctx context.Context, fd int, mountID, device uint64, ownerUID uint32) error {
	return waitLinuxCgroupPopulatedZero(ctx, func() (bool, error) {
		return readLinuxCgroupDirectoryPopulated(fd, mountID, device, ownerUID)
	})
}

func readLinuxCgroupDirectoryPopulated(directoryFD int, mountID, device uint64, ownerUID uint32) (bool, error) {
	if err := requireLinuxCgroup2FD(directoryFD); err != nil {
		return false, fmt.Errorf("%w: nested cgroup filesystem changed: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	stat, err := statLinuxCgroupFD(directoryFD)
	if err != nil || stat.mount != mountID || stat.device != device || stat.uid != ownerUID ||
		stat.mode&unix.S_IFMT != unix.S_IFDIR || stat.mode&0300 != 0300 {
		return false, fmt.Errorf("%w: nested cgroup identity changed", ErrLinuxCgroupV2Unresolved)
	}
	return readLinuxCgroupPopulatedAt(directoryFD, mountID, device, "nested ")
}

func readLinuxCgroupDirectoryNames(directoryFD int) ([]string, error) {
	fd, err := unix.Openat(directoryFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	buffer := make([]byte, 8192)
	var names []string
	for {
		n, err := unix.ReadDirent(fd, buffer)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return names, nil
		}
		remaining := buffer[:n]
		for len(remaining) != 0 {
			consumed, _, parsed := unix.ParseDirent(remaining, -1, names)
			if consumed <= 0 {
				return nil, errors.New("invalid getdents result for cgroup directory")
			}
			names = parsed
			remaining = remaining[consumed:]
		}
	}
}

func linuxCgroupHasChildDirectories(directoryFD int) (bool, error) {
	names, err := readLinuxCgroupDirectoryNames(directoryFD)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		var stat unix.Stat_t
		if err := unix.Fstatat(directoryFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return false, err
		}
		if stat.Mode&unix.S_IFMT == unix.S_IFDIR {
			return true, nil
		}
	}
	return false, nil
}

func ensureLinuxCgroupNameAbsent(parentFD int, name string, mountID, device uint64) error {
	var st unix.Stat_t
	err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		parentStat, parentErr := statLinuxCgroupFD(parentFD)
		if parentErr != nil || parentStat.mount != mountID || parentStat.device != device {
			return fmt.Errorf("%w: parent identity changed during absence readback", ErrLinuxCgroupV2Unresolved)
		}
		var repeated unix.Stat_t
		if repeatedErr := unix.Fstatat(parentFD, name, &repeated, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(repeatedErr, unix.ENOENT) {
			return fmt.Errorf("%w: cgroup name %q reappeared during absence readback: %v", ErrLinuxCgroupV2Unresolved, name, repeatedErr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: cgroup absence readback failed: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	return fmt.Errorf("%w: cgroup name %q remains or was replaced after rmdir", ErrLinuxCgroupV2Unresolved, name)
}
