//go:build linux && amd64

package workspace

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

const maxLinuxCloneDirectoryEntries = 250_000

type linuxCloneContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader linuxCloneContextReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.reader.Read(buffer)
}

type linuxCloneTarget struct {
	parentFD int
	fd       int
	name     string
	identity unix.Stat_t
	root     string
	intent   authority.LinuxCloneIntent
	receipt  authority.LinuxCloneCheckoutReceipt
}

type linuxCloneCleanupTarget struct {
	rootFD    int
	targetFD  int
	rootPath  string
	target    string
	rootInfo  unix.Stat_t
	ancestors []linuxCloneNamedDirectory
	missingAt int
}

func (target *linuxCloneCleanupTarget) close() error {
	if target == nil {
		return nil
	}
	err := target.closeTarget()
	if target.rootFD >= 0 {
		if closeErr := unix.Close(target.rootFD); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		target.rootFD = -1
	}
	return err
}

func (target *linuxCloneCleanupTarget) closeTarget() error {
	if target == nil || target.targetFD < 0 {
		return nil
	}
	err := unix.Close(target.targetFD)
	target.targetFD = -1
	return err
}

func (target *linuxCloneTarget) close() error {
	if target == nil {
		return nil
	}
	var err error
	if target.fd >= 0 {
		if closeErr := unix.Close(target.fd); closeErr != nil {
			err = closeErr
		}
		target.fd = -1
	}
	if target.parentFD >= 0 {
		if closeErr := unix.Close(target.parentFD); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		target.parentFD = -1
	}
	return err
}

func openLinuxCloneDirPath(path string) (int, unix.Stat_t, error) {
	return openLinuxCloneTrustedPathDir(path, unix.O_RDONLY)
}

func openLinuxCloneOPathDirPath(path string) (int, unix.Stat_t, error) {
	return openLinuxCloneTrustedPathDir(path, unix.O_PATH)
}

const (
	// The walk origin (not a named component), so no O_NOFOLLOW; O_DIRECTORY|O_CLOEXEC
	// keeps the descriptor out of child processes.
	linuxCloneConfiguredPathRootFlags = unix.O_DIRECTORY | unix.O_CLOEXEC
	// A named component adds O_NOFOLLOW so it cannot be swapped for a symlink between
	// the walker's name check and its open.
	linuxCloneConfiguredPathComponentFlags = linuxCloneConfiguredPathRootFlags | unix.O_NOFOLLOW
)

func openLinuxClonePinnedChild(parentFD int, component string, accessFlags int) (int, error) {
	next, err := unix.Openat(parentFD, component, accessFlags|linuxCloneConfiguredPathComponentFlags, 0)
	_ = unix.Close(parentFD)
	return next, err
}

func readLinuxClonePinnedDirectory(fd int) (unix.Stat_t, error) {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		_ = unix.Close(fd)
		return unix.Stat_t{}, err
	}
	return info, nil
}

// openLinuxCloneTrustedPathDir walks the configured absolute path without
// following links or crossing symlinks. Mount crossings are allowed only while
// resolving trusted ancestors/root; all subsequent traversal starts from the
// pinned root FD and rejects mount crossings.
func openLinuxCloneTrustedPathDir(path string, accessFlags int) (int, unix.Stat_t, error) {
	if !canonicalLinuxClonePath(path) {
		return -1, unix.Stat_t{}, errors.New("directory path must be canonical and absolute")
	}
	if path == "/" {
		return -1, unix.Stat_t{}, errors.New("filesystem root cannot be configured as a B clone root")
	}
	fd, err := unix.Open("/", accessFlags|linuxCloneConfiguredPathRootFlags, 0)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	components := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for index, component := range components {
		if component == "" {
			continue
		}
		if component == "." || component == ".." {
			_ = unix.Close(fd)
			return -1, unix.Stat_t{}, errors.New("configured directory path contains an invalid component")
		}
		var named unix.Stat_t
		if err := unix.Fstatat(fd, component, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			_ = unix.Close(fd)
			return -1, unix.Stat_t{}, fmt.Errorf("inspect configured directory component %q: %w", component, err)
		}
		if named.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(fd)
			return -1, unix.Stat_t{}, fmt.Errorf("configured directory component %q is not a real directory", component)
		}
		last := index == len(components)-1
		if last {
			if named.Mode&0o022 != 0 {
				_ = unix.Close(fd)
				return -1, unix.Stat_t{}, errors.New("configured B root has group/world mode-bit write access")
			}
		} else if err := verifyLinuxCloneTrustedRootAncestor(&named); err != nil {
			_ = unix.Close(fd)
			return -1, unix.Stat_t{}, fmt.Errorf("configured root ancestor %q is not trusted: %w", component, err)
		}
		next, err := openLinuxClonePinnedChild(fd, component, accessFlags)
		if err != nil {
			return -1, unix.Stat_t{}, fmt.Errorf("pin configured root component %q: %w", component, err)
		}
		opened, err := readLinuxClonePinnedDirectory(next)
		if err != nil {
			return -1, unix.Stat_t{}, fmt.Errorf("read pinned configured root component %q: %w", component, err)
		}
		if !sameLinuxCloneDirectoryIdentity(&named, &opened) || named.Uid != opened.Uid || named.Gid != opened.Gid || named.Mode&0o7777 != opened.Mode&0o7777 {
			_ = unix.Close(next)
			return -1, unix.Stat_t{}, errors.New("configured root component changed while pinning")
		}
		if last && opened.Mode&0o022 != 0 {
			_ = unix.Close(next)
			return -1, unix.Stat_t{}, errors.New("configured B root gained group/world mode-bit write access")
		}
		if !last {
			if err := verifyLinuxCloneTrustedRootAncestor(&opened); err != nil {
				_ = unix.Close(next)
				return -1, unix.Stat_t{}, fmt.Errorf("pinned configured root ancestor %q is not trusted: %w", component, err)
			}
		}
		fd = next
	}
	info, err := readLinuxClonePinnedDirectory(fd)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFDIR {
		_ = unix.Close(fd)
		return -1, unix.Stat_t{}, errors.New("path is not a directory")
	}
	return fd, info, nil
}

func verifyLinuxCloneTrustedRootAncestor(info *unix.Stat_t) error {
	if info == nil || info.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("ancestor is not a real directory")
	}
	uid, gid := uint32(info.Uid), uint32(info.Gid)
	if uid != 0 && uid != uint32(os.Geteuid()) {
		return errors.New("ancestor is neither root-owned nor A-owned")
	}
	// Root-owned sticky ancestors protect a private descendant name from other
	// UIDs; deployed clone admission additionally enforces its ACL policy.
	stickyRoot := uid == 0 && info.Mode&unix.S_ISVTX != 0
	if info.Mode&0o002 != 0 && !stickyRoot {
		return errors.New("ancestor is world-writable outside a root-owned sticky directory")
	}
	if info.Mode&0o020 != 0 && gid != uint32(os.Getegid()) && !stickyRoot {
		return errors.New("ancestor is writable by a group other than A's primary group")
	}
	return nil
}

func linuxCloneDirOpenHow(accessFlags int) *unix.OpenHow {
	return &unix.OpenHow{
		Flags:   uint64(accessFlags | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW),
		Resolve: uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV),
	}
}

func openLinuxCloneDirAtFlags(parentFD int, name string, accessFlags int) (int, error) {
	fd, err := unix.Openat2(parentFD, name, linuxCloneDirOpenHow(accessFlags))
	if err != nil {
		return -1, err
	}
	info, err := readLinuxClonePinnedDirectory(fd)
	if err != nil {
		return -1, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFDIR {
		_ = unix.Close(fd)
		return -1, errors.New("entry is not a real directory")
	}
	return fd, nil
}

func openLinuxCloneCleanupTarget(ctx context.Context, root, target string, checkout authority.LinuxCloneCheckoutReceipt) (*linuxCloneCleanupTarget, error) {
	if ctx == nil || checkout.Validate() != nil || !canonicalLinuxClonePath(root) || !canonicalLinuxClonePath(target) || !within(root, target) || root == target {
		return nil, errors.New("Linux clone cleanup target identity is incomplete")
	}
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == "." || filepath.IsAbs(relative) {
		return nil, errors.New("Linux clone cleanup target is not beneath its configured root")
	}
	components := strings.Split(relative, string(filepath.Separator))
	for _, component := range components {
		if component == "" || component == "." || component == ".." {
			return nil, errors.New("Linux clone cleanup target contains an invalid path component")
		}
	}
	rootFD, rootInfo, err := openLinuxCloneOPathDirPath(root)
	if err != nil {
		return nil, fmt.Errorf("pin configured B clone root with O_PATH: %w", err)
	}
	targetInfo := &linuxCloneCleanupTarget{
		rootFD: rootFD, targetFD: -1, rootPath: root, target: target,
		rootInfo: rootInfo, missingAt: len(components) - 1,
		ancestors: make([]linuxCloneNamedDirectory, 0, len(components)-1),
	}
	currentFD := rootFD
	for index, component := range components {
		if err := ctx.Err(); err != nil {
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			_ = targetInfo.close()
			return nil, err
		}
		var named unix.Stat_t
		if err := unix.Fstatat(currentFD, component, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				if currentFD != rootFD {
					_ = unix.Close(currentFD)
				}
				_ = targetInfo.close()
				return nil, fmt.Errorf("inspect exact B cleanup path component %q: %w", component, err)
			}
			var readback unix.Stat_t
			if readbackErr := unix.Fstatat(currentFD, component, &readback, unix.AT_SYMLINK_NOFOLLOW); errors.Is(readbackErr, unix.ENOENT) {
				if currentFD != rootFD {
					_ = unix.Close(currentFD)
				}
				targetInfo.missingAt = index
				if err := targetInfo.verifyAbsent(ctx); err != nil {
					_ = targetInfo.close()
					return nil, err
				}
				return targetInfo, nil
			} else if readbackErr != nil {
				if currentFD != rootFD {
					_ = unix.Close(currentFD)
				}
				_ = targetInfo.close()
				return nil, fmt.Errorf("recheck exact B cleanup path component %q: %w", component, readbackErr)
			}
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			_ = targetInfo.close()
			return nil, fmt.Errorf("B cleanup path component %q appeared during absence readback", component)
		}
		if named.Mode&unix.S_IFMT != unix.S_IFDIR {
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			_ = targetInfo.close()
			return nil, fmt.Errorf("B cleanup path component %q is not a real directory", component)
		}
		if index == len(components)-1 && (uint64(named.Dev) != checkout.TargetDevice || uint64(named.Ino) != checkout.TargetInode) {
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			_ = targetInfo.close()
			return nil, errors.New("B cleanup target inode differs from its checkout receipt")
		}
		nextFD, err := openLinuxCloneDirAtFlags(currentFD, component, unix.O_PATH)
		if err != nil {
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			_ = targetInfo.close()
			return nil, fmt.Errorf("open exact B cleanup path component %q: %w", component, err)
		}
		var opened unix.Stat_t
		if err := unix.Fstat(nextFD, &opened); err != nil {
			_ = unix.Close(nextFD)
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			_ = targetInfo.close()
			return nil, fmt.Errorf("read pinned B cleanup path component %q: %w", component, err)
		}
		if !sameLinuxCloneDirectoryIdentity(&named, &opened) {
			_ = unix.Close(nextFD)
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			_ = targetInfo.close()
			return nil, fmt.Errorf("B cleanup path component %q changed while pinning", component)
		}
		if index == len(components)-1 {
			targetInfo.targetFD = nextFD
			if currentFD != rootFD {
				_ = unix.Close(currentFD)
			}
			if uint64(opened.Dev) != checkout.TargetDevice || uint64(opened.Ino) != checkout.TargetInode {
				_ = targetInfo.close()
				return nil, errors.New("pinned B cleanup target inode differs from its checkout receipt")
			}
			return targetInfo, nil
		}
		targetInfo.ancestors = append(targetInfo.ancestors, linuxCloneNamedDirectory{name: component, identity: opened})
		if currentFD != rootFD {
			_ = unix.Close(currentFD)
		}
		currentFD = nextFD
	}
	if currentFD != rootFD {
		_ = unix.Close(currentFD)
	}
	_ = targetInfo.close()
	return nil, errors.New("Linux clone cleanup target traversal did not reach the target")
}

func (target *linuxCloneCleanupTarget) verifyAbsent(ctx context.Context) error {
	if target == nil || target.rootFD < 0 || ctx == nil {
		return errors.New("Linux clone cleanup absence handle is invalid")
	}
	for range 2 {
		if err := target.verifyRootPinned(ctx); err != nil {
			return err
		}
		if err := verifyLinuxCloneCleanupTargetAbsentAtRoot(ctx, target); err != nil {
			return err
		}
	}
	return nil
}

func (target *linuxCloneCleanupTarget) verifyRootPinned(ctx context.Context) error {
	if target == nil || target.rootFD < 0 || ctx == nil {
		return errors.New("Linux clone cleanup root handle is invalid")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var pinnedRoot unix.Stat_t
	if err := unix.Fstat(target.rootFD, &pinnedRoot); err != nil {
		return fmt.Errorf("stat pinned B root: %w", err)
	}
	if !sameLinuxCloneDirectoryIdentity(&target.rootInfo, &pinnedRoot) {
		return errors.New("pinned B root changed during cleanup")
	}
	pathRootFD, pathRootInfo, err := openLinuxCloneOPathDirPath(target.rootPath)
	if err != nil {
		return fmt.Errorf("reopen configured B root for cleanup: %w", err)
	}
	if closeErr := unix.Close(pathRootFD); closeErr != nil {
		return fmt.Errorf("close configured B root readback descriptor: %w", closeErr)
	}
	if !sameLinuxCloneDirectoryIdentity(&target.rootInfo, &pathRootInfo) {
		return errors.New("configured B root changed during cleanup")
	}
	return nil
}

func verifyLinuxCloneCleanupTargetAbsentAtRoot(ctx context.Context, target *linuxCloneCleanupTarget) error {
	relative, err := filepath.Rel(target.rootPath, target.target)
	if err != nil || relative == "." || filepath.IsAbs(relative) {
		return errors.New("Linux clone cleanup absence path is invalid")
	}
	components := strings.Split(relative, string(filepath.Separator))
	currentFD := target.rootFD
	for index, component := range components {
		if err := ctx.Err(); err != nil {
			if currentFD != target.rootFD {
				_ = unix.Close(currentFD)
			}
			return err
		}
		var named unix.Stat_t
		if err := unix.Fstatat(currentFD, component, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				if currentFD != target.rootFD {
					_ = unix.Close(currentFD)
				}
				return fmt.Errorf("recheck B cleanup path component %q: %w", component, err)
			}
			var readback unix.Stat_t
			if readbackErr := unix.Fstatat(currentFD, component, &readback, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(readbackErr, unix.ENOENT) {
				if currentFD != target.rootFD {
					_ = unix.Close(currentFD)
				}
				if readbackErr != nil {
					return readbackErr
				}
				return errors.New("B cleanup path component reappeared during absence readback")
			}
			if index != target.missingAt {
				if currentFD != target.rootFD {
					_ = unix.Close(currentFD)
				}
				return errors.New("B cleanup path absence moved to a different component")
			}
			if currentFD != target.rootFD {
				_ = unix.Close(currentFD)
			}
			return nil
		}
		if index == target.missingAt || index == len(components)-1 {
			if currentFD != target.rootFD {
				_ = unix.Close(currentFD)
			}
			return errors.New("B cleanup target or missing ancestor reappeared")
		}
		if named.Mode&unix.S_IFMT != unix.S_IFDIR || index >= len(target.ancestors) ||
			!sameLinuxCloneDirectoryIdentity(&target.ancestors[index].identity, &named) {
			if currentFD != target.rootFD {
				_ = unix.Close(currentFD)
			}
			return fmt.Errorf("B cleanup parent %q changed during absence readback", component)
		}
		nextFD, err := openLinuxCloneDirAtFlags(currentFD, component, unix.O_PATH)
		if err != nil {
			if currentFD != target.rootFD {
				_ = unix.Close(currentFD)
			}
			return fmt.Errorf("reopen B cleanup parent %q: %w", component, err)
		}
		var opened unix.Stat_t
		if err := unix.Fstat(nextFD, &opened); err != nil {
			_ = unix.Close(nextFD)
			if currentFD != target.rootFD {
				_ = unix.Close(currentFD)
			}
			return fmt.Errorf("read reopened B cleanup parent %q: %w", component, err)
		}
		if !sameLinuxCloneDirectoryIdentity(&target.ancestors[index].identity, &opened) {
			_ = unix.Close(nextFD)
			if currentFD != target.rootFD {
				_ = unix.Close(currentFD)
			}
			return fmt.Errorf("B cleanup parent %q changed while reopening", component)
		}
		if currentFD != target.rootFD {
			_ = unix.Close(currentFD)
		}
		currentFD = nextFD
	}
	if currentFD != target.rootFD {
		_ = unix.Close(currentFD)
	}
	return errors.New("B cleanup target absence was not observed")
}

func openLinuxCloneOwnedDirPath(path string) (int, unix.Stat_t, error) {
	if !canonicalLinuxClonePath(path) {
		return -1, unix.Stat_t{}, errors.New("A-owned directory path must be canonical and absolute")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|linuxCloneConfiguredPathRootFlags, 0)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	components := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for index, component := range components {
		if component == "" {
			continue
		}
		next, openErr := openLinuxClonePinnedChild(fd, component, unix.O_RDONLY)
		if openErr != nil {
			return -1, unix.Stat_t{}, openErr
		}
		fd = next
		info, err := readLinuxClonePinnedDirectory(fd)
		if err != nil {
			return -1, unix.Stat_t{}, err
		}
		if info.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(fd)
			return -1, unix.Stat_t{}, errors.New("A-owned path contains a non-directory component")
		}
		last := index == len(components)-1
		uid := uint32(info.Uid)
		if last {
			if uid != uint32(os.Geteuid()) || info.Mode&0o022 != 0 {
				_ = unix.Close(fd)
				return -1, unix.Stat_t{}, errors.New("final directory must be A-owned and not group/world writable")
			}
		} else if (uid != 0 && uid != uint32(os.Geteuid())) || (info.Mode&0o022 != 0 && (uid != 0 || info.Mode&0o1000 == 0)) {
			_ = unix.Close(fd)
			return -1, unix.Stat_t{}, errors.New("A-owned path has an unsafe ancestor")
		}
	}
	info, err := readLinuxClonePinnedDirectory(fd)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	return fd, info, nil
}

func openLinuxCloneTargetParent(root, target string) (int, string, error) {
	if !canonicalLinuxClonePath(root) || !canonicalLinuxClonePath(target) || !within(root, target) || root == target {
		return -1, "", errors.New("Linux clone target must be a canonical path beneath its B root")
	}
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == "." || filepath.IsAbs(relative) {
		return -1, "", errors.New("Linux clone target parent is invalid")
	}
	components := strings.Split(relative, string(filepath.Separator))
	name := components[len(components)-1]
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00\r\n") {
		return -1, "", errors.New("Linux clone target name is invalid")
	}
	parentFD, _, err := openLinuxCloneDirPath(root)
	if err != nil {
		return -1, "", err
	}
	for _, component := range components[:len(components)-1] {
		if component == "" || component == "." || component == ".." {
			_ = unix.Close(parentFD)
			return -1, "", errors.New("Linux clone target parent contains an invalid path component")
		}
		next, openErr := openLinuxCloneDirAtFlags(parentFD, component, unix.O_RDONLY)
		_ = unix.Close(parentFD)
		if openErr != nil {
			return -1, "", openErr
		}
		parentFD = next
	}
	return parentFD, name, nil
}

func openLinuxCloneTarget(intent authority.LinuxCloneIntent, receipt authority.LinuxCloneCheckoutReceipt, root string) (*linuxCloneTarget, error) {
	parentFD, name, err := openLinuxCloneTargetParent(root, intent.Target)
	if err != nil {
		return nil, err
	}
	var named unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		_ = unix.Close(parentFD)
		return nil, err
	}
	if named.Mode&unix.S_IFMT != unix.S_IFDIR || uint64(named.Dev) != receipt.TargetDevice || uint64(named.Ino) != receipt.TargetInode {
		_ = unix.Close(parentFD)
		return nil, errors.New("Linux clone target inode differs from the checkout receipt")
	}
	fd, err := openLinuxCloneDirAtFlags(parentFD, name, unix.O_RDONLY)
	if err != nil {
		_ = unix.Close(parentFD)
		return nil, err
	}
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		_ = unix.Close(fd)
		_ = unix.Close(parentFD)
		return nil, err
	}
	if !sameLinuxCloneDirectoryIdentity(&named, &opened) || opened.Mode&unix.S_IFMT != unix.S_IFDIR ||
		uint64(opened.Dev) != receipt.TargetDevice || uint64(opened.Ino) != receipt.TargetInode {
		_ = unix.Close(fd)
		_ = unix.Close(parentFD)
		return nil, errors.New("Linux clone target changed while opening the checkout receipt inode")
	}
	return &linuxCloneTarget{
		parentFD: parentFD, fd: fd, name: name, identity: opened,
		root: root, intent: intent.Clone(), receipt: receipt.Clone(),
	}, nil
}

func verifyLinuxCloneTargetStillBound(target *linuxCloneTarget) error {
	if target == nil || target.fd < 0 || target.parentFD < 0 {
		return errors.New("Linux clone target descriptor is unavailable")
	}
	var opened, named unix.Stat_t
	if err := unix.Fstat(target.fd, &opened); err != nil {
		return err
	}
	if err := unix.Fstatat(target.parentFD, target.name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !sameLinuxCloneDirectoryIdentity(&target.identity, &opened) || !sameLinuxCloneDirectoryIdentity(&target.identity, &named) ||
		opened.Mode&unix.S_IFMT != unix.S_IFDIR || named.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("Linux clone target name or inode changed during object extraction")
	}
	currentPath, err := openLinuxCloneTarget(target.intent, target.receipt, target.root)
	if err != nil {
		return fmt.Errorf("Linux clone target path no longer names the checkout receipt inode: %w", err)
	}
	if err := currentPath.close(); err != nil {
		return err
	}
	return nil
}

func verifyLinuxCloneTargetAbsentUnderRoot(ctx context.Context, root, target string) error {
	return verifyLinuxCloneTargetAbsentUnderRootWithReadback(ctx, root, target, nil)
}

func verifyLinuxCloneTargetAbsentUnderRootWithReadback(ctx context.Context, root, target string, afterAbsent func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !canonicalLinuxClonePath(root) || !canonicalLinuxClonePath(target) || !within(root, target) || root == target {
		return errors.New("Linux clone no-target check escapes the configured B root")
	}
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == "." || filepath.IsAbs(relative) {
		return errors.New("Linux clone no-target path is invalid")
	}
	components := strings.Split(relative, string(filepath.Separator))
	parentFD, rootIdentity, err := openLinuxCloneDirPath(root)
	if err != nil {
		return fmt.Errorf("open configured B clone root: %w", err)
	}
	defer func() { _ = unix.Close(parentFD) }()
	ancestors := make([]linuxCloneNamedDirectory, 0, len(components))
	for index, component := range components {
		if component == "" || component == "." || component == ".." {
			return errors.New("Linux clone target contains an invalid path component")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var named unix.Stat_t
		if err := unix.Fstatat(parentFD, component, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				return err
			}
			var readback unix.Stat_t
			if readbackErr := unix.Fstatat(parentFD, component, &readback, unix.AT_SYMLINK_NOFOLLOW); errors.Is(readbackErr, unix.ENOENT) {
				if afterAbsent != nil {
					afterAbsent()
				}
				return verifyLinuxCloneTargetAbsentAfterRewalk(ctx, root, rootIdentity, ancestors, component)
			} else if readbackErr != nil {
				return readbackErr
			}
			return errors.New("Linux clone target parent appeared during no-target readback")
		}
		if index == len(components)-1 {
			return errors.New("Linux clone target already exists without a checkout receipt")
		}
		if named.Mode&unix.S_IFMT != unix.S_IFDIR {
			return errors.New("Linux clone target parent is not a real directory")
		}
		childFD, err := openLinuxCloneDirAtFlags(parentFD, component, unix.O_RDONLY)
		if err != nil {
			return err
		}
		var opened unix.Stat_t
		if err := unix.Fstat(childFD, &opened); err != nil || !sameLinuxCloneDirectoryIdentity(&named, &opened) {
			_ = unix.Close(childFD)
			return errors.New("Linux clone target parent changed during no-target readback")
		}
		ancestors = append(ancestors, linuxCloneNamedDirectory{name: component, identity: opened})
		_ = unix.Close(parentFD)
		parentFD = childFD
	}
	return errors.New("Linux clone target absence was not observed")
}

type linuxCloneNamedDirectory struct {
	name     string
	identity unix.Stat_t
}

func verifyLinuxCloneTargetAbsentAfterRewalk(ctx context.Context, root string, rootIdentity unix.Stat_t, ancestors []linuxCloneNamedDirectory, missingName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parentFD, currentRoot, err := openLinuxCloneDirPath(root)
	if err != nil {
		return fmt.Errorf("reopen configured B clone root: %w", err)
	}
	defer func() { _ = unix.Close(parentFD) }()
	if !sameLinuxCloneDirectoryIdentity(&rootIdentity, &currentRoot) {
		return errors.New("configured B clone root changed during no-target observation")
	}
	for _, ancestor := range ancestors {
		if err := ctx.Err(); err != nil {
			return err
		}
		var named unix.Stat_t
		if err := unix.Fstatat(parentFD, ancestor.name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("recheck B clone parent %q: %w", ancestor.name, err)
		}
		if !sameLinuxCloneDirectoryIdentity(&ancestor.identity, &named) {
			return fmt.Errorf("B clone parent %q changed during no-target observation", ancestor.name)
		}
		childFD, err := openLinuxCloneDirAtFlags(parentFD, ancestor.name, unix.O_RDONLY)
		if err != nil {
			return fmt.Errorf("reopen B clone parent %q: %w", ancestor.name, err)
		}
		var opened unix.Stat_t
		if err := unix.Fstat(childFD, &opened); err != nil || !sameLinuxCloneDirectoryIdentity(&ancestor.identity, &opened) {
			_ = unix.Close(childFD)
			return fmt.Errorf("B clone parent %q changed during no-target rewalk", ancestor.name)
		}
		_ = unix.Close(parentFD)
		parentFD = childFD
	}
	var absent unix.Stat_t
	if err := unix.Fstatat(parentFD, missingName, &absent, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		var readback unix.Stat_t
		if readbackErr := unix.Fstatat(parentFD, missingName, &readback, unix.AT_SYMLINK_NOFOLLOW); errors.Is(readbackErr, unix.ENOENT) {
			return nil
		} else if readbackErr != nil {
			return readbackErr
		}
		return errors.New("Linux clone target reappeared during final path readback")
	} else if err != nil {
		return err
	}
	return errors.New("Linux clone target exists on the current B root path")
}

func sameLinuxCloneDirectoryIdentity(left, right *unix.Stat_t) bool {
	return left != nil && right != nil && left.Dev == right.Dev && left.Ino == right.Ino &&
		left.Mode&unix.S_IFMT == unix.S_IFDIR && right.Mode&unix.S_IFMT == unix.S_IFDIR
}

func readLinuxCloneDirNames(ctx context.Context, directoryFD int) ([]string, error) {
	fd, err := unix.Openat(directoryFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	directory := os.NewFile(uintptr(fd), "Linux clone directory")
	defer directory.Close()
	names := make([]string, 0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, readErr := directory.ReadDir(128)
		for _, entry := range entries {
			name := entry.Name()
			if name == "" || strings.ContainsAny(name, "/\x00\r\n") {
				return nil, errors.New("directory returned an invalid entry name")
			}
			if len(names) >= maxLinuxCloneDirectoryEntries {
				return nil, errLinuxCloneObjectsTooLarge
			}
			names = append(names, name)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return names, nil
}

func lowerHex(value string) bool {
	if value == "" || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func verifyLinuxCloneDirectoryStillBound(openedFD, parentFD int, name string, expected *unix.Stat_t) error {
	if expected == nil || openedFD < 0 || parentFD < 0 {
		return nil
	}
	var opened, named unix.Stat_t
	if err := unix.Fstat(openedFD, &opened); err != nil {
		return err
	}
	if err := unix.Fstatat(parentFD, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !sameLinuxCloneDirectoryIdentity(expected, &opened) || !sameLinuxCloneDirectoryIdentity(expected, &named) {
		return errors.New("B Git object directory changed during copy")
	}
	return nil
}
