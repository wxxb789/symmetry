//go:build linux && amd64

package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

func openLinuxCloneSeedParent(seedRoot, seedPath string, create bool) (int, string, error) {
	rootFD, rootInfo, err := openLinuxCloneOwnedDirPath(seedRoot)
	if err != nil {
		return -1, "", err
	}
	if !isAOwnedNotGroupWorldWritable(&rootInfo) {
		_ = unix.Close(rootFD)
		return -1, "", errors.New("seed root must be A-owned and not group/world writable")
	}
	relativeParent, err := filepath.Rel(seedRoot, filepath.Dir(seedPath))
	if err != nil || relativeParent == ".." || strings.HasPrefix(relativeParent, ".."+string(filepath.Separator)) || filepath.IsAbs(relativeParent) {
		_ = unix.Close(rootFD)
		return -1, "", errors.New("seed parent escapes the A-owned seed root")
	}
	parentFD := rootFD
	if relativeParent != "." {
		for _, component := range strings.Split(relativeParent, string(filepath.Separator)) {
			if component == "" || component == "." || component == ".." {
				_ = unix.Close(parentFD)
				return -1, "", errors.New("seed parent contains an invalid path component")
			}
			if create {
				if err := unix.Mkdirat(parentFD, component, 0o750); err == nil {
					if err := unix.Fsync(parentFD); err != nil {
						_ = unix.Close(parentFD)
						return -1, "", err
					}
				} else if !errors.Is(err, unix.EEXIST) {
					_ = unix.Close(parentFD)
					return -1, "", err
				}
			}
			next, openErr := openLinuxCloneDirAtFlags(parentFD, component, unix.O_RDONLY)
			_ = unix.Close(parentFD)
			if openErr != nil {
				return -1, "", openErr
			}
			parentFD = next
			var info unix.Stat_t
			if err := unix.Fstat(parentFD, &info); err != nil {
				_ = unix.Close(parentFD)
				return -1, "", err
			}
			if !isAOwnedNotGroupWorldWritable(&info) {
				_ = unix.Close(parentFD)
				return -1, "", errors.New("seed parent must be A-owned and not group/world writable")
			}
		}
	}
	name := filepath.Base(seedPath)
	if name == "." || name == ".." || name == string(filepath.Separator) || strings.ContainsAny(name, "/\x00\r\n") {
		_ = unix.Close(parentFD)
		return -1, "", errors.New("seed file name is invalid")
	}
	return parentFD, name, nil
}

func isAOwnedNotGroupWorldWritable(info *unix.Stat_t) bool {
	return info != nil && uint32(info.Uid) == uint32(os.Geteuid()) && info.Mode&0o022 == 0
}

func linuxCloneSeedTempName(nonce string) (string, error) {
	if len(nonce) != authority.LinuxCloneNonceBytes*2 || !lowerHex(nonce) {
		return "", errors.New("Linux clone seed temp nonce is invalid")
	}
	return ".clone-seed-" + nonce[:24], nil
}

func isValidLinuxCloneSeedTempName(name string) bool {
	return strings.HasPrefix(name, ".clone-seed-") &&
		len(name) == len(".clone-seed-")+24 &&
		lowerHex(strings.TrimPrefix(name, ".clone-seed-"))
}

type linuxCloneScratchEntries struct {
	seedTemp   bool
	quarantine bool
	template   bool
}

func linuxCloneScratchNames(nonce string) (seedTemp, quarantine, template string, err error) {
	seedTemp, err = linuxCloneSeedTempName(nonce)
	if err != nil {
		return "", "", "", err
	}
	suffix := strings.TrimPrefix(seedTemp, ".clone-seed-")
	return seedTemp, ".symmetry-clone-quarantine-" + suffix, ".symmetry-clone-template-" + suffix, nil
}

func inspectLinuxCloneScratchEntries(ctx context.Context, parentFD int, intent authority.LinuxCloneIntent) (linuxCloneScratchEntries, error) {
	seedTemp, quarantine, template, err := linuxCloneScratchNames(intent.Nonce)
	if err != nil {
		return linuxCloneScratchEntries{}, err
	}
	names, err := readLinuxCloneDirNames(ctx, parentFD)
	if err != nil {
		return linuxCloneScratchEntries{}, err
	}
	var entries linuxCloneScratchEntries
	for _, name := range names {
		switch {
		case strings.HasPrefix(name, ".clone-seed-"):
			if name != seedTemp {
				return linuxCloneScratchEntries{}, fmt.Errorf("%w: unrecognized A seed temp %q", ErrLinuxCloneProcessUnresolved, name)
			}
			entries.seedTemp = true
		case strings.HasPrefix(name, ".symmetry-clone-quarantine-"):
			if name != quarantine {
				return linuxCloneScratchEntries{}, fmt.Errorf("%w: unrecognized A clone quarantine %q", ErrLinuxCloneProcessUnresolved, name)
			}
			entries.quarantine = true
		case strings.HasPrefix(name, ".symmetry-clone-template-"):
			if name != template {
				return linuxCloneScratchEntries{}, fmt.Errorf("%w: unrecognized A clone template %q", ErrLinuxCloneProcessUnresolved, name)
			}
			entries.template = true
		case strings.HasPrefix(name, ".symmetry-clone-"):
			return linuxCloneScratchEntries{}, fmt.Errorf("%w: unrecognized A clone scratch %q", ErrLinuxCloneProcessUnresolved, name)
		}
	}
	return entries, nil
}

func removeLinuxClonePromotionScratch(ctx context.Context, parentFD int, intent authority.LinuxCloneIntent) error {
	return removeLinuxCloneScratch(ctx, parentFD, intent, false)
}

// removeLinuxCloneCleanupScratch requires the caller's A-writer fence plus
// the immutable State cleanup Begin. It retires only nonce-bound entries and
// never sweeps a scratch-name prefix.
func removeLinuxCloneCleanupScratch(ctx context.Context, parentFD int, intent authority.LinuxCloneIntent) error {
	return removeLinuxCloneScratch(ctx, parentFD, intent, true)
}

func removeLinuxCloneScratch(ctx context.Context, parentFD int, intent authority.LinuxCloneIntent, allowSeedTemp bool) error {
	seedTemp, quarantine, template, err := linuxCloneScratchNames(intent.Nonce)
	if err != nil {
		return err
	}
	entries, err := inspectLinuxCloneScratchEntries(ctx, parentFD, intent)
	if err != nil {
		return err
	}
	if entries.seedTemp {
		if !allowSeedTemp {
			return fmt.Errorf("%w: exact seed temp remains during A promotion cleanup", ErrLinuxCloneProcessUnresolved)
		}
		if err := removeLinuxCloneSeedTempChecked(parentFD, seedTemp, nil); err != nil {
			return fmt.Errorf("remove exact A-owned Linux clone seed temp: %w", err)
		}
	}
	if entries.template {
		if err := removeLinuxCloneScratchDirectory(ctx, parentFD, template); err != nil {
			return err
		}
	}
	if entries.quarantine {
		if err := removeLinuxCloneScratchDirectory(ctx, parentFD, quarantine); err != nil {
			return err
		}
	}
	remaining, err := inspectLinuxCloneScratchEntries(ctx, parentFD, intent)
	if err != nil {
		return err
	}
	if remaining.seedTemp || remaining.quarantine || remaining.template {
		if allowSeedTemp {
			return errors.New("exact A-owned Linux clone scratch remains after cleanup")
		}
		return errors.New("A-owned Linux clone promotion scratch remains after cleanup")
	}
	return nil
}

func removeLinuxCloneScratchDirectory(ctx context.Context, parentFD int, name string) error {
	if !strings.HasPrefix(name, ".symmetry-clone-quarantine-") && !strings.HasPrefix(name, ".symmetry-clone-template-") {
		return errors.New("Linux clone scratch name is invalid")
	}
	suffix := name[strings.LastIndexByte(name, '-')+1:]
	if len(suffix) != 24 || !lowerHex(suffix) {
		return errors.New("Linux clone scratch name is invalid")
	}
	var named unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return verifyLinuxCloneEntryAbsent(parentFD, name)
		}
		return err
	}
	if named.Mode&unix.S_IFMT != unix.S_IFDIR || uint32(named.Uid) != uint32(os.Geteuid()) || named.Mode&0o077 != 0 {
		return errors.New("exact A clone scratch is not a private A-owned directory")
	}
	directoryFD, err := openLinuxCloneDirAtFlags(parentFD, name, unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer unix.Close(directoryFD)
	var opened unix.Stat_t
	if err := unix.Fstat(directoryFD, &opened); err != nil || !sameLinuxCloneDirectoryIdentity(&named, &opened) {
		return errors.New("exact A clone scratch changed while opening")
	}
	entryCount := 0
	if err := removeLinuxCloneOwnedScratchContents(ctx, directoryFD, named.Dev, &entryCount, 0); err != nil {
		return fmt.Errorf("remove exact A clone scratch contents: %w", err)
	}
	var current unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameLinuxCloneDirectoryIdentity(&named, &current) {
		return errors.New("exact A clone scratch name changed during removal")
	}
	if err := unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR); err != nil {
		return fmt.Errorf("remove exact A clone scratch directory: %w", err)
	}
	if err := unix.Fsync(parentFD); err != nil {
		return fmt.Errorf("sync exact A clone scratch removal: %w", err)
	}
	return verifyLinuxCloneEntryAbsent(parentFD, name)
}

func removeLinuxCloneOwnedScratchContents(ctx context.Context, directoryFD int, device uint64, entryCount *int, depth int) error {
	if depth > 16 {
		return errors.New("A clone scratch directory depth exceeds its bound")
	}
	names, err := readLinuxCloneDirNames(ctx, directoryFD)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		*entryCount++
		if *entryCount > maxLinuxCloneDirectoryEntries {
			return errLinuxCloneObjectsTooLarge
		}
		var before unix.Stat_t
		if err := unix.Fstatat(directoryFD, name, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if uint64(before.Dev) != device || !isAOwnedNotGroupWorldWritable(&before) {
			return fmt.Errorf("A clone scratch entry %q is foreign, cross-device, or writable by another principal", name)
		}
		switch before.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			childFD, err := openLinuxCloneDirAtFlags(directoryFD, name, unix.O_RDONLY)
			if err != nil {
				return err
			}
			var opened unix.Stat_t
			if err := unix.Fstat(childFD, &opened); err != nil || !sameLinuxCloneDirectoryIdentity(&before, &opened) {
				_ = unix.Close(childFD)
				return fmt.Errorf("A clone scratch directory %q changed while opening", name)
			}
			if err := removeLinuxCloneOwnedScratchContents(ctx, childFD, device, entryCount, depth+1); err != nil {
				_ = unix.Close(childFD)
				return err
			}
			var current unix.Stat_t
			if err := unix.Fstatat(directoryFD, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameLinuxCloneDirectoryIdentity(&before, &current) {
				_ = unix.Close(childFD)
				return fmt.Errorf("A clone scratch directory %q changed during removal", name)
			}
			if err := unix.Unlinkat(directoryFD, name, unix.AT_REMOVEDIR); err != nil {
				_ = unix.Close(childFD)
				return err
			}
			_ = unix.Close(childFD)
			if err := verifyLinuxCloneEntryAbsent(directoryFD, name); err != nil {
				return err
			}
		case unix.S_IFREG:
			if before.Nlink != 1 {
				return fmt.Errorf("A clone scratch file %q has unexpected hard links", name)
			}
			if err := unix.Unlinkat(directoryFD, name, 0); err != nil {
				return err
			}
			if err := verifyLinuxCloneEntryAbsent(directoryFD, name); err != nil {
				return err
			}
		default:
			return fmt.Errorf("A clone scratch entry %q has an unsupported type", name)
		}
	}
	return unix.Fsync(directoryFD)
}

func verifyLinuxCloneEntryAbsent(directoryFD int, name string) error {
	var info unix.Stat_t
	if err := unix.Fstatat(directoryFD, name, &info, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		var readback unix.Stat_t
		if readbackErr := unix.Fstatat(directoryFD, name, &readback, unix.AT_SYMLINK_NOFOLLOW); errors.Is(readbackErr, unix.ENOENT) {
			return nil
		} else if readbackErr != nil {
			return readbackErr
		}
		return errors.New("A clone scratch entry reappeared during absence readback")
	} else if err != nil {
		return err
	}
	return errors.New("A clone scratch entry remains after removal")
}

func createLinuxCloneSeedTemp(parentFD int, name string) (*os.File, error) {
	if !isValidLinuxCloneSeedTempName(name) {
		return nil, errors.New("Linux clone seed temp name is invalid")
	}
	fd, err := unix.Openat(parentFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// removeLinuxCloneSeedTempChecked removes only the deterministic temp named by
// this intent after the caller's RunJournal fence/operation mutex proves no A
// writer can remain. It never scans or removes a temp-name prefix.
func removeLinuxCloneSeedTempChecked(parentFD int, name string, expected *authority.LinuxCloneSeedReceipt) error {
	if !isValidLinuxCloneSeedTempName(name) {
		return errors.New("Linux clone seed temp name is invalid")
	}
	var before unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || uint32(before.Uid) != uint32(os.Geteuid()) ||
		before.Nlink != 1 || before.Mode&0o077 != 0 || before.Size < 0 || before.Size > authority.LinuxCloneMaxSeedBytes {
		return errors.New("exact Linux clone seed temp is not a private A-owned regular file")
	}
	if expected != nil && (uint64(before.Dev) != expected.Device || uint64(before.Ino) != expected.Inode || before.Size != expected.Size) {
		return errors.New("exact Linux clone seed temp differs from the Store receipt")
	}
	if err := unix.Unlinkat(parentFD, name, 0); err != nil {
		if absentErr := verifyLinuxCloneSeedAbsent(parentFD, name); absentErr != nil {
			return fmt.Errorf("unlink exact Linux clone seed temp: %w; readback: %v", err, absentErr)
		}
	}
	if err := unix.Fsync(parentFD); err != nil {
		return fmt.Errorf("sync exact Linux clone seed temp removal: %w", err)
	}
	return verifyLinuxCloneSeedAbsent(parentFD, name)
}
