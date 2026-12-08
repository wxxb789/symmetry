//go:build linux && amd64

package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

func createLinuxCloneQuarantine(ctx context.Context, target *linuxCloneTarget, quarantineRoot string, intent authority.LinuxCloneIntent, objectIDLength int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if target == nil || target.fd < 0 || intent.Validate() != nil || filepath.Dir(intent.SeedPath) != quarantineRoot ||
		!canonicalLinuxClonePath(quarantineRoot) || (objectIDLength != 40 && objectIDLength != 64) {
		return "", errors.New("Linux clone quarantine identity is incomplete")
	}
	rootFD, rootInfo, err := openLinuxCloneOwnedDirPath(quarantineRoot)
	if err != nil {
		return "", fmt.Errorf("open A-owned clone quarantine parent: %w", err)
	}
	defer unix.Close(rootFD)
	if !isAOwnedNotGroupWorldWritable(&rootInfo) {
		return "", errors.New("clone quarantine parent must be A-owned and not group/world writable")
	}
	_, quarantineName, templateName, err := linuxCloneScratchNames(intent.Nonce)
	if err != nil {
		return "", err
	}
	scratch, err := inspectLinuxCloneScratchEntries(ctx, rootFD, intent)
	if err != nil {
		return "", err
	}
	if scratch.seedTemp || scratch.quarantine || scratch.template {
		return "", fmt.Errorf("%w: A clone scratch for this intent already exists", ErrLinuxCloneProcessUnresolved)
	}
	gitFD, err := openLinuxCloneDirAtFlags(target.fd, ".git", unix.O_RDONLY)
	if err != nil {
		return "", fmt.Errorf("standalone clone .git must be a real directory: %w", err)
	}
	defer unix.Close(gitFD)
	var gitInfo unix.Stat_t
	if err := unix.Fstat(gitFD, &gitInfo); err != nil {
		return "", err
	}
	if err := rejectLinuxCloneEntry(gitFD, "shallow"); err != nil {
		return "", fmt.Errorf("reject shallow B clone: %w", err)
	}
	objectsFD, err := openLinuxCloneDirAtFlags(gitFD, "objects", unix.O_RDONLY)
	if err != nil {
		return "", fmt.Errorf("open B clone object directory: %w", err)
	}
	defer unix.Close(objectsFD)
	var objectsInfo unix.Stat_t
	if err := unix.Fstat(objectsFD, &objectsInfo); err != nil {
		return "", err
	}
	if err := rejectLinuxCloneObjectAlternates(ctx, objectsFD); err != nil {
		return "", err
	}
	quarantinePath := filepath.Join(quarantineRoot, quarantineName)
	templatePath := filepath.Join(quarantineRoot, templateName)
	quarantineCreated := false
	templateCreated := false
	cleanupCreated := func(cause error) (string, error) {
		if errors.Is(cause, ErrLinuxCloneProcessUnresolved) {
			return "", cause
		}
		cleanupCtx := context.WithoutCancel(ctx)
		var cleanupErr error
		if templateCreated {
			cleanupErr = errors.Join(cleanupErr, removeLinuxCloneScratchDirectory(cleanupCtx, rootFD, templateName))
		}
		if quarantineCreated {
			cleanupErr = errors.Join(cleanupErr, removeLinuxCloneScratchDirectory(cleanupCtx, rootFD, quarantineName))
		}
		return "", errors.Join(cause, cleanupErr)
	}
	if err := unix.Mkdirat(rootFD, quarantineName, 0o700); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return "", fmt.Errorf("%w: deterministic A clone quarantine already exists", ErrLinuxCloneProcessUnresolved)
		}
		return "", fmt.Errorf("create deterministic A clone quarantine: %w", err)
	}
	quarantineCreated = true
	if err := unix.Fsync(rootFD); err != nil {
		return cleanupCreated(fmt.Errorf("sync deterministic A clone quarantine creation: %w", err))
	}
	if err := unix.Mkdirat(rootFD, templateName, 0o700); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return cleanupCreated(fmt.Errorf("%w: deterministic A clone template already exists", ErrLinuxCloneProcessUnresolved))
		}
		return cleanupCreated(fmt.Errorf("create deterministic A clone template: %w", err))
	}
	templateCreated = true
	if err := unix.Fsync(rootFD); err != nil {
		return cleanupCreated(fmt.Errorf("sync deterministic A clone template creation: %w", err))
	}
	if err := verifyLinuxClonePrivateOwnedDir(quarantinePath, "A-only clone quarantine directory is not private"); err != nil {
		return cleanupCreated(err)
	}
	if err := verifyLinuxClonePrivateOwnedDir(templatePath, "A-only clone template directory is not private"); err != nil {
		return cleanupCreated(err)
	}
	objectFormat := "sha1"
	if objectIDLength == 64 {
		objectFormat = "sha256"
	}
	_, initErr := linuxCloneGitOutput(ctx, quarantinePath, 64<<10, errors.New("Git init output exceeds limit"), "init", "--bare", "--object-format="+objectFormat, "--template="+templatePath)
	if initErr != nil {
		return cleanupCreated(fmt.Errorf("initialize A-only clone quarantine: %w", initErr))
	}
	if err := removeLinuxCloneScratchDirectory(context.WithoutCancel(ctx), rootFD, templateName); err != nil {
		return cleanupCreated(fmt.Errorf("remove exact empty Git template directory: %w", err))
	}
	templateCreated = false
	quarantineFD, _, err := openLinuxCloneOwnedDirPath(quarantinePath)
	if err != nil {
		return cleanupCreated(err)
	}
	defer unix.Close(quarantineFD)
	destinationObjectsFD, err := openLinuxCloneDirAtFlags(quarantineFD, "objects", unix.O_RDONLY)
	if err != nil {
		return cleanupCreated(err)
	}
	defer unix.Close(destinationObjectsFD)
	if err := unix.Fchmod(destinationObjectsFD, 0o700); err != nil {
		return cleanupCreated(err)
	}
	if err := copyLinuxCloneObjectStore(ctx, objectsFD, destinationObjectsFD, objectIDLength); err != nil {
		return cleanupCreated(err)
	}
	if err := verifyLinuxCloneDirectoryStillBound(gitFD, target.fd, ".git", &gitInfo); err != nil {
		return cleanupCreated(err)
	}
	if err := verifyLinuxCloneDirectoryStillBound(objectsFD, gitFD, "objects", &objectsInfo); err != nil {
		return cleanupCreated(err)
	}
	if err := verifyLinuxCloneTargetStillBound(target); err != nil {
		return cleanupCreated(err)
	}
	return quarantinePath, nil
}

func verifyLinuxClonePrivateOwnedDir(path, modeMessage string) error {
	fd, info, err := openLinuxCloneOwnedDirPath(path)
	if err != nil {
		return err
	}
	_ = unix.Close(fd)
	if uint32(info.Uid) != uint32(os.Geteuid()) || info.Mode&0o077 != 0 {
		return errors.New(modeMessage)
	}
	return nil
}

func openLinuxCloneFileAt(parentFD int, name string, flags int) (int, error) {
	how := &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW),
		Resolve: uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV),
	}
	return unix.Openat2(parentFD, name, how)
}

func rejectLinuxCloneEntry(directoryFD int, name string) error {
	var info unix.Stat_t
	err := unix.Fstatat(directoryFD, name, &info, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("unsupported B Git metadata entry %q is present", name)
}

func rejectLinuxCloneObjectAlternates(ctx context.Context, objectsFD int) error {
	infoFD, err := openLinuxCloneDirAtFlags(objectsFD, "info", unix.O_RDONLY)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("B Git object info directory is unsupported: %w", err)
	}
	defer unix.Close(infoFD)
	names, err := readLinuxCloneDirNames(ctx, infoFD)
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return errors.New("B Git object info files, including alternates, are unsupported")
	}
	return nil
}

func copyLinuxCloneObjectStore(ctx context.Context, sourceFD, destinationFD int, objectIDLength int) error {
	names, err := readLinuxCloneDirNames(ctx, sourceFD)
	if err != nil {
		return err
	}
	var totalBytes int64
	var copiedFiles int
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch name {
		case "info":
			infoFD, err := openLinuxCloneDirAtFlags(sourceFD, name, unix.O_RDONLY)
			if err != nil {
				return fmt.Errorf("open B Git object info directory: %w", err)
			}
			var infoStat unix.Stat_t
			if err := unix.Fstat(infoFD, &infoStat); err != nil {
				_ = unix.Close(infoFD)
				return err
			}
			infoNames, readErr := readLinuxCloneDirNames(ctx, infoFD)
			identityErr := verifyLinuxCloneDirectoryStillBound(infoFD, sourceFD, name, &infoStat)
			_ = unix.Close(infoFD)
			if readErr != nil {
				return readErr
			}
			if identityErr != nil {
				return identityErr
			}
			if len(infoNames) != 0 {
				return errors.New("B Git object info contains unsupported metadata or alternates")
			}
		case "pack":
			packFD, err := openLinuxCloneDirAtFlags(sourceFD, name, unix.O_RDONLY)
			if err != nil {
				return fmt.Errorf("open B Git pack directory: %w", err)
			}
			var packInfo unix.Stat_t
			if err := unix.Fstat(packFD, &packInfo); err != nil {
				_ = unix.Close(packFD)
				return err
			}
			destinationPackFD, openErr := openLinuxCloneDirAtFlags(destinationFD, name, unix.O_RDONLY)
			if openErr != nil {
				_ = unix.Close(packFD)
				return openErr
			}
			packFiles, copyErr := copyLinuxClonePackDirectory(ctx, packFD, destinationPackFD, objectIDLength, &totalBytes, &copiedFiles)
			identityErr := verifyLinuxCloneDirectoryStillBound(packFD, sourceFD, name, &packInfo)
			_ = unix.Close(destinationPackFD)
			_ = unix.Close(packFD)
			if copyErr != nil {
				return copyErr
			}
			if identityErr != nil {
				return identityErr
			}
			if err := verifyLinuxClonePackPairs(packFiles); err != nil {
				return err
			}
			if err := unix.Fsync(destinationFD); err != nil {
				return err
			}
		default:
			if len(name) != 2 || !lowerHex(name) {
				return fmt.Errorf("%w: unexpected B object-store entry %q", errLinuxCloneUnsupportedObjects, name)
			}
			fanoutFD, err := openLinuxCloneDirAtFlags(sourceFD, name, unix.O_RDONLY)
			if err != nil {
				return fmt.Errorf("%w: open loose-object fanout %q: %v", errLinuxCloneUnsupportedObjects, name, err)
			}
			var fanoutInfo unix.Stat_t
			if err := unix.Fstat(fanoutFD, &fanoutInfo); err != nil {
				_ = unix.Close(fanoutFD)
				return err
			}
			if err := unix.Mkdirat(destinationFD, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
				_ = unix.Close(fanoutFD)
				return err
			}
			destinationFanoutFD, openErr := openLinuxCloneDirAtFlags(destinationFD, name, unix.O_RDONLY)
			if openErr != nil {
				_ = unix.Close(fanoutFD)
				return openErr
			}
			if err := copyLinuxCloneLooseDirectory(ctx, fanoutFD, destinationFanoutFD, name, objectIDLength, &totalBytes, &copiedFiles); err != nil {
				_ = unix.Close(destinationFanoutFD)
				_ = unix.Close(fanoutFD)
				return err
			}
			identityErr := verifyLinuxCloneDirectoryStillBound(fanoutFD, sourceFD, name, &fanoutInfo)
			_ = unix.Close(destinationFanoutFD)
			_ = unix.Close(fanoutFD)
			if identityErr != nil {
				return identityErr
			}
		}
	}
	if copiedFiles == 0 {
		return errors.New("B Git object store is empty")
	}
	return unix.Fsync(destinationFD)
}

func copyLinuxCloneLooseDirectory(ctx context.Context, sourceFD, destinationFD int, fanout string, objectIDLength int, totalBytes *int64, copiedFiles *int) error {
	names, err := readLinuxCloneDirNames(ctx, sourceFD)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(name) != objectIDLength-2 || !lowerHex(name) || len(fanout+name) != objectIDLength || !lowerHex(fanout+name) {
			return fmt.Errorf("%w: invalid loose-object name %q", errLinuxCloneUnsupportedObjects, name)
		}
		if err := copyLinuxCloneObjectFile(ctx, sourceFD, destinationFD, name, totalBytes, copiedFiles); err != nil {
			return err
		}
	}
	return unix.Fsync(destinationFD)
}

func copyLinuxClonePackDirectory(ctx context.Context, sourceFD, destinationFD int, objectIDLength int, totalBytes *int64, copiedFiles *int) (map[string]uint8, error) {
	names, err := readLinuxCloneDirNames(ctx, sourceFD)
	if err != nil {
		return nil, err
	}
	pairs := make(map[string]uint8, len(names)/2)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		extension := ""
		var bit uint8
		switch {
		case strings.HasPrefix(name, "pack-") && strings.HasSuffix(name, ".pack"):
			extension, bit = ".pack", 1
		case strings.HasPrefix(name, "pack-") && strings.HasSuffix(name, ".idx"):
			extension, bit = ".idx", 2
		case strings.HasPrefix(name, "pack-") && strings.HasSuffix(name, ".rev"):
			// Git 2.43+ may emit an optional reverse index. Copy the exact
			// bounded bytes; quarantine Git validates/uses it with its pack.
			extension, bit = ".rev", 4
		default:
			return nil, fmt.Errorf("%w: unsupported pack entry %q", errLinuxCloneUnsupportedObjects, name)
		}
		stem := strings.TrimSuffix(name, extension)
		hash := strings.TrimPrefix(stem, "pack-")
		if len(hash) != objectIDLength || !lowerHex(hash) {
			return nil, fmt.Errorf("%w: invalid pack name %q", errLinuxCloneUnsupportedObjects, name)
		}
		if pairs[stem]&bit != 0 {
			return nil, fmt.Errorf("%w: duplicate pack entry %q", errLinuxCloneUnsupportedObjects, name)
		}
		pairs[stem] |= bit
		if err := copyLinuxCloneObjectFile(ctx, sourceFD, destinationFD, name, totalBytes, copiedFiles); err != nil {
			return nil, err
		}
	}
	if err := unix.Fsync(destinationFD); err != nil {
		return nil, err
	}
	return pairs, nil
}

func verifyLinuxClonePackPairs(pairs map[string]uint8) error {
	for stem, bits := range pairs {
		if bits&3 != 3 || bits&^uint8(7) != 0 {
			return fmt.Errorf("%w: pack %q lacks a matching .pack/.idx pair", errLinuxCloneUnsupportedObjects, stem)
		}
	}
	return nil
}

func copyLinuxCloneObjectFile(ctx context.Context, sourceParentFD, destinationParentFD int, name string, totalBytes *int64, copiedFiles *int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var namedBefore unix.Stat_t
	if err := unix.Fstatat(sourceParentFD, name, &namedBefore, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if namedBefore.Mode&unix.S_IFMT != unix.S_IFREG || namedBefore.Size <= 0 {
		return fmt.Errorf("%w: object entry %q is not a non-empty regular file", errLinuxCloneUnsupportedObjects, name)
	}
	if *copiedFiles >= maxLinuxCloneObjectFiles || namedBefore.Size > maxLinuxCloneObjectBytes-*totalBytes {
		return errLinuxCloneObjectsTooLarge
	}
	sourceFD, err := openLinuxCloneFileAt(sourceParentFD, name, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return fmt.Errorf("open B Git object %q: %w", name, err)
	}
	source := os.NewFile(uintptr(sourceFD), name)
	defer source.Close()
	var openedBefore unix.Stat_t
	if err := unix.Fstat(sourceFD, &openedBefore); err != nil || !sameLinuxCloneFileIdentity(&namedBefore, &openedBefore) {
		return fmt.Errorf("B Git object %q changed while opening", name)
	}
	destinationFD, err := unix.Openat(destinationParentFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create A-only quarantine object %q: %w", name, err)
	}
	destination := os.NewFile(uintptr(destinationFD), name)
	destinationOpen := true
	defer func() {
		if destinationOpen {
			_ = destination.Close()
		}
	}()
	hasher := sha256.New()
	written, err := io.CopyN(io.MultiWriter(destination, hasher), linuxCloneContextReader{ctx: ctx, reader: source}, openedBefore.Size)
	if err != nil || written != openedBefore.Size {
		return fmt.Errorf("copy B Git object %q: %w", name, linuxCloneErrorOr(err, io.ErrUnexpectedEOF))
	}
	var extra [1]byte
	contextSource := linuxCloneContextReader{ctx: ctx, reader: source}
	if count, readErr := contextSource.Read(extra[:]); readErr != nil && !errors.Is(readErr, io.EOF) {
		return readErr
	} else if count != 0 || !errors.Is(readErr, io.EOF) {
		return fmt.Errorf("B Git object %q grew during copy", name)
	}
	if err := destination.Sync(); err != nil {
		return fmt.Errorf("sync A-only quarantine object %q: %w", name, err)
	}
	if err := destination.Close(); err != nil {
		return fmt.Errorf("close A-only quarantine object %q: %w", name, err)
	}
	destinationOpen = false
	var sourceAfter unix.Stat_t
	if err := unix.Fstat(sourceFD, &sourceAfter); err != nil || !sameLinuxCloneFileIdentity(&openedBefore, &sourceAfter) {
		return fmt.Errorf("B Git object %q changed during copy", name)
	}
	var sourceNamedAfter unix.Stat_t
	if err := unix.Fstatat(sourceParentFD, name, &sourceNamedAfter, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameLinuxCloneFileIdentity(&openedBefore, &sourceNamedAfter) {
		return fmt.Errorf("B Git object name %q changed during copy", name)
	}
	digest := hasher.Sum(nil)
	if err := verifyLinuxCloneFileReadback(ctx, destinationParentFD, name, nil, openedBefore.Size, digest, "quarantine object"); err != nil {
		return fmt.Errorf("verify A-only quarantine object %q: %w", name, err)
	}
	if err := verifyLinuxCloneFileReadback(ctx, sourceParentFD, name, &openedBefore, openedBefore.Size, digest, "B Git object"); err != nil {
		return fmt.Errorf("verify B Git object readback %q: %w", name, err)
	}
	*totalBytes += openedBefore.Size
	(*copiedFiles)++
	return nil
}

func verifyLinuxCloneFileReadback(
	ctx context.Context,
	parentFD int,
	name string,
	original *unix.Stat_t,
	expectedSize int64,
	expectedDigest []byte,
	label string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var (
		fd  int
		err error
	)
	if original != nil {
		expectedSize = original.Size
		fd, err = openLinuxCloneFileAt(parentFD, name, unix.O_RDONLY|unix.O_NONBLOCK)
	} else {
		fd, err = unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	}
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		if original != nil {
			return errors.New(label + " inode changed before readback")
		}
		return err
	}
	if original != nil {
		if !sameLinuxCloneFileIdentity(original, &before) {
			return errors.New(label + " inode changed before readback")
		}
	} else if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Size != expectedSize {
		return errors.New(label + " type or size differs")
	}
	hasher := sha256.New()
	size, err := io.Copy(hasher, io.LimitReader(linuxCloneContextReader{ctx: ctx, reader: file}, expectedSize+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New(label + " byte readback differs")
	}
	if size != expectedSize || !bytes.Equal(hasher.Sum(nil), expectedDigest) {
		return errors.New(label + " byte readback differs")
	}
	var after, named unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameLinuxCloneFileIdentity(&before, &after) {
		return errors.New(label + " changed during readback")
	}
	expectedNamed := &before
	if original != nil {
		expectedNamed = original
	}
	if err := unix.Fstatat(parentFD, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameLinuxCloneFileIdentity(expectedNamed, &named) {
		return errors.New(label + " name changed during readback")
	}
	return nil
}
