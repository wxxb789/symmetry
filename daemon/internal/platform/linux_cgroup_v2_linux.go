//go:build linux

package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

var (
	// ErrLinuxCgroupV2Unresolved means the pinned cgroup identity or an operation
	// on it can no longer be established. Callers must retain the journal marker.
	ErrLinuxCgroupV2Unresolved = errors.New("Linux cgroup v2 ownership is unresolved")
	// ErrLinuxCgroupV2NotDelegated means the current effective UID cannot manage
	// the exact cgroup v2 parent using the required kernel control files.
	ErrLinuxCgroupV2NotDelegated = errors.New("Linux cgroup v2 parent is not delegated to this process")
	// ErrLinuxCgroupV2NotCgroup2 means the selected path is not on a verified
	// unified cgroup v2 mount with the required control files.
	ErrLinuxCgroupV2NotCgroup2          = errors.New("path is not on the verified cgroup v2 mount")
	errLinuxCgroupKillWriteNotAttempted = errors.New("Linux cgroup.kill write was not attempted")
)

const linuxCgroupV2EventsMax = 4096

// LinuxCgroupV2Parent is a live pin on one operator-delegated cgroup v2
// directory. Its identity is descriptive: after all live pins are lost it
// cannot be reopened safely from its saved path or inode alone.
type LinuxCgroupV2Parent struct {
	mu       sync.RWMutex
	fd       int
	identity authority.LinuxCgroupParentIdentity
	ownerUID uint32
}

// LinuxCgroupV2Leaf holds independent pins on a reserved run leaf and its
// delegated parent. Close permanently retires this instance; matching a later
// path or inode never restores its authority.
type LinuxCgroupV2Leaf struct {
	mu       sync.RWMutex
	parentFD int
	leafFD   int
	identity authority.LinuxCgroupIdentity
	ownerUID uint32
}

// OpenLinuxCgroupV2Parent opens an exact visible cgroup2 mount and a delegated
// directory beneath it. delegatedPath is a canonical relative path from that
// mount's root (for example "user.slice/symmetry.slice"); it is not a host
// filesystem path. Symlinks, magic links, and nested mount traversal are
// rejected. The directory must be owned and writable by the current non-root
// effective UID, with writable cgroup.procs/cgroup.subtree_control, present
// cgroup.kill, and readable cgroup.events/cgroup.controllers controls. The
// manager cgroup.kill file may remain root-owned; each run leaf must expose an
// A-owned writable kill control before it can be bound or used. No cgroup is
// created by this call.
func OpenLinuxCgroupV2Parent(mountPoint, delegatedPath string) (*LinuxCgroupV2Parent, error) {
	if !canonicalAbsoluteLinuxPath(mountPoint) || !canonicalDelegatedCgroupPath(delegatedPath) {
		return nil, errors.New("Linux cgroup v2 mount point or delegated path is not canonical")
	}
	effectiveUID := uint32(os.Geteuid())
	if effectiveUID == 0 {
		return nil, fmt.Errorf("%w: cgroup v2 delegation must be opened by the unprivileged owner", ErrLinuxCgroupV2NotDelegated)
	}

	mountFD, err := openLinuxCgroupPath(unix.AT_FDCWD, mountPoint, false)
	if err != nil {
		return nil, fmt.Errorf("open cgroup v2 mount point: %w", err)
	}
	defer unix.Close(mountFD)
	if err := requireLinuxCgroup2FD(mountFD); err != nil {
		return nil, err
	}
	mountStat, err := statLinuxCgroupFD(mountFD)
	if err != nil {
		return nil, fmt.Errorf("stat cgroup v2 mount point: %w", err)
	}
	mounts, err := readLinuxCgroupV2MountInfo()
	if err != nil {
		return nil, fmt.Errorf("read cgroup v2 mount table: %w", err)
	}
	var mount *linuxCgroupV2Mount
	for i := range mounts {
		if mounts[i].id == mountStat.mount && mounts[i].mountPoint == mountPoint {
			if mount != nil {
				return nil, errors.New("cgroup v2 mount identity is ambiguous")
			}
			mount = &mounts[i]
		}
	}
	if mount == nil {
		return nil, fmt.Errorf("%w: visible mount ID %d is not a cgroup2 entry at %q", ErrLinuxCgroupV2NotCgroup2, mountStat.mount, mountPoint)
	}

	parentFD, err := openLinuxCgroupPath(mountFD, delegatedPath, true)
	if err != nil {
		return nil, fmt.Errorf("open delegated cgroup v2 parent: %w", err)
	}
	closeParent := true
	defer func() {
		if closeParent {
			_ = unix.Close(parentFD)
		}
	}()
	if err := requireLinuxCgroup2FD(parentFD); err != nil {
		return nil, err
	}
	parentStat, err := statLinuxCgroupFD(parentFD)
	if err != nil {
		return nil, fmt.Errorf("stat delegated cgroup v2 parent: %w", err)
	}
	if parentStat.mount != mount.id || parentStat.device == 0 || parentStat.inode == 0 {
		return nil, fmt.Errorf("%w: delegated parent crossed or changed mount", ErrLinuxCgroupV2Unresolved)
	}
	fullPath := mount.root
	if delegatedPath != "" {
		fullPath = path.Join(fullPath, delegatedPath)
	}
	identity := authority.LinuxCgroupParentIdentity{
		BootID: readLinuxCgroupBootID(), MountID: mount.id,
		Device: parentStat.device, Inode: parentStat.inode, Path: fullPath,
	}
	if identity.BootID == "" || identity.Validate() != nil {
		return nil, errors.New("cgroup v2 parent identity is invalid")
	}
	if parentStat.uid != effectiveUID || parentStat.mode&0300 != 0300 {
		return nil, fmt.Errorf("%w: delegated parent must be owned and writable/searchable by effective UID %d", ErrLinuxCgroupV2NotDelegated, effectiveUID)
	}
	if err := verifyLinuxCgroupV2Controls(parentFD, effectiveUID); err != nil {
		return nil, err
	}
	closeParent = false
	return &LinuxCgroupV2Parent{fd: parentFD, identity: identity, ownerUID: effectiveUID}, nil
}

// AdoptLinuxCgroupV2Parent duplicates an authenticated transferred live parent
// FD and verifies its exact boot/mount/device/inode identity and delegation.
// The caller must prove the FD came from a continuously retained parent pin;
// this function does not reopen expected.Path and matching path/stat alone is
// not transfer provenance.
func AdoptLinuxCgroupV2Parent(pinnedFD int, expected authority.LinuxCgroupParentIdentity) (*LinuxCgroupV2Parent, error) {
	effectiveUID := uint32(os.Geteuid())
	if pinnedFD < 0 {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	if effectiveUID == 0 || expected.Validate() != nil || expected.BootID != readLinuxCgroupBootID() {
		return nil, errors.New("Linux cgroup v2 parent adoption requires a live transferred FD and current exact identity")
	}
	fd, err := unix.FcntlInt(uintptr(pinnedFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate transferred cgroup v2 parent FD: %w", err)
	}
	closeFD := true
	defer func() {
		if closeFD {
			_ = unix.Close(fd)
		}
	}()
	if err := requireLinuxCgroup2FD(fd); err != nil {
		return nil, err
	}
	stat, err := statLinuxCgroupFD(fd)
	if err != nil || stat.mount != expected.MountID || stat.device != expected.Device || stat.inode != expected.Inode ||
		stat.mode&unix.S_IFMT != unix.S_IFDIR || stat.uid != effectiveUID || stat.mode&0300 != 0300 {
		return nil, fmt.Errorf("%w: transferred parent FD differs from the durable identity or UID", ErrLinuxCgroupV2Unresolved)
	}
	mounts, err := readLinuxCgroupV2MountInfo()
	if err != nil {
		return nil, fmt.Errorf("read cgroup v2 mount table for transferred parent: %w", err)
	}
	foundMount := false
	for _, mount := range mounts {
		if mount.id == expected.MountID && (mount.root == "/" || expected.Path == mount.root || strings.HasPrefix(expected.Path, mount.root+"/")) {
			foundMount = true
			break
		}
	}
	if !foundMount {
		return nil, fmt.Errorf("%w: transferred parent mount ID is no longer a visible cgroup2 mount", ErrLinuxCgroupV2Unresolved)
	}
	if err := verifyLinuxCgroupV2Controls(fd, effectiveUID); err != nil {
		return nil, err
	}
	closeFD = false
	return &LinuxCgroupV2Parent{fd: fd, identity: expected, ownerUID: effectiveUID}, nil
}

// Identity returns the immutable measured parent identity.
func (parent *LinuxCgroupV2Parent) Identity() authority.LinuxCgroupParentIdentity {
	if parent == nil {
		return authority.LinuxCgroupParentIdentity{}
	}
	return parent.identity
}

// OwnerUID returns the effective UID that successfully opened and verified the
// delegated parent. It is the trusted A identity, not the native B UID.
func (parent *LinuxCgroupV2Parent) OwnerUID() uint32 {
	if parent == nil {
		return 0
	}
	return parent.ownerUID
}

// DuplicateFD returns a close-on-exec duplicate for authenticated transfer to
// another trusted A owner. The receiver should use AdoptLinuxCgroupV2Parent;
// it must never substitute a path reopen if this FD is lost.
func (parent *LinuxCgroupV2Parent) DuplicateFD() (*os.File, error) {
	if parent == nil {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	parent.mu.RLock()
	defer parent.mu.RUnlock()
	if err := parent.verifyPinnedParent(); err != nil {
		return nil, err
	}
	fd, err := unix.FcntlInt(uintptr(parent.fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate pinned cgroup v2 parent: %w", err)
	}
	return os.NewFile(uintptr(fd), "symmetry-cgroup-v2-parent"), nil
}

// Close releases the live delegated-parent pin. Existing leaves keep their
// separately duplicated parent FD, but this object cannot create more leaves.
func (parent *LinuxCgroupV2Parent) Close() error {
	if parent == nil {
		return nil
	}
	parent.mu.Lock()
	defer parent.mu.Unlock()
	if parent.fd < 0 {
		return nil
	}
	err := unix.Close(parent.fd)
	parent.fd = -1
	return err
}

// CreateLeaf reserves only the caller's immutable random leaf name beneath the
// pinned parent. On any ambiguous mkdir/open result the path is left untouched
// for journal-led recovery; this method never guesses whether creation failed.
func (parent *LinuxCgroupV2Parent) CreateLeaf(name string) (*LinuxCgroupV2Leaf, error) {
	if !validLinuxCgroupLeafName(name) {
		return nil, errors.New("Linux cgroup v2 leaf name must be 16 random bytes encoded as lowercase hex")
	}
	if parent == nil {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	parent.mu.RLock()
	defer parent.mu.RUnlock()
	if parent.fd < 0 {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	if err := parent.verifyPinnedParent(); err != nil {
		return nil, err
	}
	if err := unix.Mkdirat(parent.fd, name, 0755); err != nil {
		return nil, fmt.Errorf("%w: create reserved cgroup v2 leaf: %w", ErrLinuxCgroupV2Unresolved, err)
	}
	leafFD, err := openLinuxCgroupPath(parent.fd, name, true)
	if err != nil {
		return nil, fmt.Errorf("%w: open newly created cgroup v2 leaf: %w", ErrLinuxCgroupV2Unresolved, err)
	}
	leaf, err := parent.bindOpenedLeaf(name, leafFD, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: bind newly created cgroup v2 leaf: %w", ErrLinuxCgroupV2Unresolved, err)
	}
	return leaf, nil
}

// AdoptLeaf binds a caller-supplied live directory FD to the reserved path.
// The FD must have been retained or transferred through an authenticated
// ownership channel; this method never reopens a path to recreate provenance.
// Matching a saved identity after all prior pins were lost is insufficient.
func (parent *LinuxCgroupV2Parent) AdoptLeaf(name string, pinnedFD int, expected authority.LinuxCgroupIdentity) (*LinuxCgroupV2Leaf, error) {
	if pinnedFD < 0 {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	if !validLinuxCgroupLeafName(name) || expected.Validate() != nil || expected.LeafName != name {
		return nil, errors.New("Linux cgroup v2 adoption requires a live FD and exact reserved identity")
	}
	if parent == nil {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	parent.mu.RLock()
	defer parent.mu.RUnlock()
	if parent.fd < 0 || !expected.Parent.Equal(parent.identity) {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	if err := parent.verifyPinnedParent(); err != nil {
		return nil, err
	}
	leafFD, err := unix.FcntlInt(uintptr(pinnedFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate transferred cgroup v2 leaf FD: %w", err)
	}
	return parent.bindOpenedLeaf(name, leafFD, &expected)
}

func (parent *LinuxCgroupV2Parent) bindOpenedLeaf(name string, leafFD int, expected *authority.LinuxCgroupIdentity) (*LinuxCgroupV2Leaf, error) {
	closeLeaf := true
	defer func() {
		if closeLeaf {
			_ = unix.Close(leafFD)
		}
	}()
	if err := requireLinuxCgroup2FD(leafFD); err != nil {
		return nil, err
	}
	leafStat, err := statLinuxCgroupFD(leafFD)
	if err != nil {
		return nil, err
	}
	parentStat, err := statLinuxCgroupFD(parent.fd)
	if err != nil {
		return nil, err
	}
	if leafStat.mount != parent.identity.MountID || leafStat.device != parent.identity.Device || leafStat.uid != parent.ownerUID ||
		parentStat.mount != parent.identity.MountID || parentStat.uid != parent.ownerUID || parentStat.mode&0300 != 0300 ||
		leafStat.device == 0 || leafStat.inode == 0 || leafStat.mode&unix.S_IFMT != unix.S_IFDIR || leafStat.mode&0300 != 0300 {
		return nil, fmt.Errorf("%w: cgroup v2 leaf crossed the pinned delegated mount", ErrLinuxCgroupV2Unresolved)
	}
	if err := requireLinuxCgroupNameAt(parent.fd, name, leafStat); err != nil {
		return nil, err
	}
	identity := authority.LinuxCgroupIdentity{
		Version: authority.LinuxCgroupIdentityVersion, Parent: parent.identity,
		LeafName: name, LeafDevice: leafStat.device, LeafInode: leafStat.inode,
	}
	if identity.Validate() != nil || expected != nil && !identity.Equal(*expected) {
		return nil, fmt.Errorf("%w: opened cgroup v2 leaf differs from its immutable identity", ErrLinuxCgroupV2Unresolved)
	}
	killFD, err := openLinuxCgroupControlAt(leafFD, "cgroup.kill", unix.O_WRONLY)
	if err != nil {
		return nil, fmt.Errorf("%w: A cannot open exact leaf cgroup.kill: %v", ErrLinuxCgroupV2NotDelegated, err)
	}
	killErr := verifyLinuxCgroupKillControl(killFD, parent.identity.MountID, parent.identity.Device, parent.ownerUID)
	closeKillErr := unix.Close(killFD)
	if killErr != nil || closeKillErr != nil {
		return nil, errors.Join(killErr, closeKillErr)
	}
	parentFD, err := unix.FcntlInt(uintptr(parent.fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate cgroup v2 parent pin: %w", err)
	}
	closeLeaf = false
	return &LinuxCgroupV2Leaf{parentFD: parentFD, leafFD: leafFD, identity: identity, ownerUID: parent.ownerUID}, nil
}

// Identity returns the immutable parent/name/device/inode identity.
func (leaf *LinuxCgroupV2Leaf) Identity() authority.LinuxCgroupIdentity {
	if leaf == nil {
		return authority.LinuxCgroupIdentity{}
	}
	return leaf.identity
}

// OwnerUID returns the effective UID that opened the delegated parent and
// created or authenticated the transferred leaf pin.
func (leaf *LinuxCgroupV2Leaf) OwnerUID() uint32 {
	if leaf == nil {
		return 0
	}
	return leaf.ownerUID
}

// DuplicateFD returns a close-on-exec duplicate suitable for authenticated
// transfer to another owner. Transfer authentication and continuous pin
// provenance remain the caller's responsibility.
func (leaf *LinuxCgroupV2Leaf) DuplicateFD() (*os.File, error) {
	if leaf == nil {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	leaf.mu.RLock()
	defer leaf.mu.RUnlock()
	if err := leaf.verifyLive(); err != nil {
		return nil, err
	}
	fd, err := unix.FcntlInt(uintptr(leaf.leafFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate pinned cgroup v2 leaf: %w", err)
	}
	return os.NewFile(uintptr(fd), "symmetry-cgroup-v2-leaf"), nil
}

// BirthFD returns a close-on-exec read-only directory FD for clone3
// CLONE_INTO_CGROUP. It is opened relative to the pinned leaf and rechecked
// against the same parent/name/device/inode identity before return. The caller
// must retain it only through the trusted birth operation and must not pass it
// to native UID B.
func (leaf *LinuxCgroupV2Leaf) BirthFD() (*os.File, error) {
	if leaf == nil {
		return nil, ErrLinuxCgroupV2Unresolved
	}
	leaf.mu.RLock()
	defer leaf.mu.RUnlock()
	if err := leaf.verifyLive(); err != nil {
		return nil, err
	}
	how := &unix.OpenHow{
		Flags:   uint64(unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV),
	}
	fd, err := unix.Openat2(leaf.leafFD, ".", how)
	if err != nil {
		return nil, fmt.Errorf("%w: open clone3 cgroup birth FD: %w", ErrLinuxCgroupV2Unresolved, err)
	}
	stat, err := statLinuxCgroupFD(fd)
	if err != nil || stat.mount != leaf.identity.Parent.MountID || stat.device != leaf.identity.LeafDevice ||
		stat.inode != leaf.identity.LeafInode || stat.uid != leaf.ownerUID || stat.mode&unix.S_IFMT != unix.S_IFDIR {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%w: clone3 cgroup birth FD differs from reserved leaf", ErrLinuxCgroupV2Unresolved)
	}
	if err := leaf.verifyLive(); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "symmetry-cgroup-v2-birth"), nil
}

// Close retires both live pins. A closed leaf cannot be reopened from Identity.
func (leaf *LinuxCgroupV2Leaf) Close() error {
	if leaf == nil {
		return nil
	}
	leaf.mu.Lock()
	defer leaf.mu.Unlock()
	var result error
	if leaf.leafFD >= 0 {
		result = unix.Close(leaf.leafFD)
		leaf.leafFD = -1
	}
	if leaf.parentFD >= 0 {
		if err := unix.Close(leaf.parentFD); result == nil {
			result = err
		}
		leaf.parentFD = -1
	}
	return result
}

// VerifyKillControl confirms that the kernel-created leaf cgroup.kill is
// A-owned, owner-writable and not group/world-writable. Mode 0200 is the
// normal delegated leaf mode; owner-read mode 0600 is also accepted. The
// literal control is opened through the retained leaf FD and closed without
// writing.
func (leaf *LinuxCgroupV2Leaf) VerifyKillControl() error {
	if leaf == nil {
		return ErrLinuxCgroupV2Unresolved
	}
	leaf.mu.RLock()
	defer leaf.mu.RUnlock()
	if err := leaf.verifyLive(); err != nil {
		return err
	}
	fd, err := openLinuxCgroupControlAt(leaf.leafFD, "cgroup.kill", unix.O_WRONLY)
	if err != nil {
		return fmt.Errorf("%w: open leaf cgroup.kill as A: %v", ErrLinuxCgroupV2NotDelegated, err)
	}
	defer unix.Close(fd)
	if err := verifyLinuxCgroupKillControl(fd, leaf.identity.Parent.MountID, leaf.identity.Parent.Device, leaf.ownerUID); err != nil {
		return err
	}
	return leaf.verifyLive()
}

// Kill writes cgroup.kill through the exact pinned leaf FD. Errors returned
// before the write syscall carry errLinuxCgroupKillWriteNotAttempted; any
// attempted write with an error remains an unknown result, never stop proof.
func (leaf *LinuxCgroupV2Leaf) Kill(ctx context.Context) error {
	if ctx == nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, errors.New("Linux cgroup v2 kill requires a context"))
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, err)
	}
	if leaf == nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, ErrLinuxCgroupV2Unresolved)
	}
	leaf.mu.RLock()
	defer leaf.mu.RUnlock()
	if err := leaf.verifyLive(); err != nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, err)
	}
	fd, err := openLinuxCgroupControlAt(leaf.leafFD, "cgroup.kill", unix.O_WRONLY)
	if err != nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, fmt.Errorf("%w: open cgroup.kill: %w", ErrLinuxCgroupV2Unresolved, err))
	}
	defer unix.Close(fd)
	if err := verifyLinuxCgroupKillControl(fd, leaf.identity.Parent.MountID, leaf.identity.Parent.Device, leaf.ownerUID); err != nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(errLinuxCgroupKillWriteNotAttempted, err)
	}
	if err := writeLinuxCgroupKill(fd); err != nil {
		return err
	}
	if err := leaf.verifyLive(); err != nil {
		return err
	}
	return nil
}

// writeLinuxCgroupKill returns an unclassified unresolved error once the
// syscall was attempted. Even EBADF/EINTR/short-write is not replayable as a
// no-write result because the kernel may have consumed part or all of it.
func writeLinuxCgroupKill(fd int) error {
	written, err := unix.Write(fd, []byte("1\n"))
	if err != nil {
		return fmt.Errorf("%w: cgroup.kill write result %d: %w", ErrLinuxCgroupV2Unresolved, written, err)
	}
	if written != 2 {
		return fmt.Errorf("%w: cgroup.kill write result %d: %w", ErrLinuxCgroupV2Unresolved, written, io.ErrShortWrite)
	}
	return nil
}

// WaitEmpty requires two separated recursive cgroup.events observations of
// populated=0 while the same leaf remains pinned at its reserved parent. This
// proves only an empty observation; it does not prove physical stop, producer
// fencing, identity-bound waits/reaps, or authorize journal receipt creation.
func (leaf *LinuxCgroupV2Leaf) WaitEmpty(ctx context.Context) error {
	if ctx == nil {
		return errors.New("Linux cgroup v2 empty check requires a context")
	}
	if leaf == nil {
		return ErrLinuxCgroupV2Unresolved
	}
	leaf.mu.RLock()
	defer leaf.mu.RUnlock()
	return leaf.waitEmptyLocked(ctx)
}

func (leaf *LinuxCgroupV2Leaf) waitEmptyLocked(ctx context.Context) error {
	return waitLinuxCgroupPopulatedZero(ctx, leaf.readPopulated)
}

func (leaf *LinuxCgroupV2Leaf) readPopulated() (bool, error) {
	if err := leaf.verifyLive(); err != nil {
		return false, err
	}
	populated, err := readLinuxCgroupPopulatedAt(leaf.leafFD, leaf.identity.Parent.MountID, leaf.identity.Parent.Device, "")
	if err != nil {
		return false, err
	}
	if err := leaf.verifyLive(); err != nil {
		return false, err
	}
	return populated, nil
}

func (leaf *LinuxCgroupV2Leaf) verifyLive() error {
	if leaf.leafFD < 0 || leaf.parentFD < 0 || leaf.identity.Validate() != nil || leaf.ownerUID == 0 || uint32(os.Geteuid()) != leaf.ownerUID {
		return ErrLinuxCgroupV2Unresolved
	}
	if err := requireLinuxCgroup2FD(leaf.parentFD); err != nil {
		return fmt.Errorf("%w: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	if err := requireLinuxCgroup2FD(leaf.leafFD); err != nil {
		return fmt.Errorf("%w: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	parentStat, err := statLinuxCgroupFD(leaf.parentFD)
	if err != nil {
		return fmt.Errorf("%w: stat pinned parent: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	leafStat, err := statLinuxCgroupFD(leaf.leafFD)
	if err != nil {
		return fmt.Errorf("%w: stat pinned leaf: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	if parentStat.mount != leaf.identity.Parent.MountID || parentStat.device != leaf.identity.Parent.Device ||
		parentStat.inode != leaf.identity.Parent.Inode || leafStat.mount != leaf.identity.Parent.MountID ||
		leafStat.device != leaf.identity.LeafDevice || leafStat.inode != leaf.identity.LeafInode {
		return fmt.Errorf("%w: live cgroup v2 FD identity changed", ErrLinuxCgroupV2Unresolved)
	}
	return requireLinuxCgroupNameAt(leaf.parentFD, leaf.identity.LeafName, leafStat)
}

func (parent *LinuxCgroupV2Parent) verifyPinnedParent() error {
	if parent.fd < 0 || parent.identity.Validate() != nil || parent.ownerUID == 0 || uint32(os.Geteuid()) != parent.ownerUID {
		return ErrLinuxCgroupV2Unresolved
	}
	if err := requireLinuxCgroup2FD(parent.fd); err != nil {
		return fmt.Errorf("%w: %v", ErrLinuxCgroupV2Unresolved, err)
	}
	stat, err := statLinuxCgroupFD(parent.fd)
	if err != nil || stat.mount != parent.identity.MountID || stat.device != parent.identity.Device || stat.inode != parent.identity.Inode {
		return fmt.Errorf("%w: pinned delegated parent changed", ErrLinuxCgroupV2Unresolved)
	}
	return nil
}
