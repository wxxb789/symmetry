//go:build linux && amd64

package workspace

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"golang.org/x/sys/unix"
)

func verifyLinuxCloneSource(ctx context.Context, repository string) error {
	fd, info, err := openLinuxCloneOwnedDirPath(repository)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if uint32(info.Uid) != uint32(os.Geteuid()) || info.Mode&0o022 != 0 {
		return errors.New("configured Git source must be A-owned and not group/world writable")
	}
	common, err := linuxCloneCommonDirectory(ctx, repository)
	if err != nil {
		return err
	}
	gitFD, gitInfo, err := openLinuxCloneOwnedDirPath(common)
	if err != nil {
		return fmt.Errorf("open A-owned Git common directory: %w", err)
	}
	defer unix.Close(gitFD)
	if uint32(gitInfo.Uid) != uint32(os.Geteuid()) || gitInfo.Mode&0o022 != 0 {
		return errors.New("Git common directory must be A-owned and not group/world writable")
	}
	if err := verifyLinuxCloneOwnedGitEntry(gitFD, "config", unix.S_IFREG); err != nil {
		return fmt.Errorf("validate A-owned Git config: %w", err)
	}
	if err := verifyLinuxCloneOwnedGitEntry(gitFD, "HEAD", unix.S_IFREG); err != nil {
		return fmt.Errorf("validate A-owned Git HEAD: %w", err)
	}
	if err := verifyLinuxCloneOptionalOwnedGitEntry(gitFD, "hooks", unix.S_IFDIR); err != nil {
		return fmt.Errorf("validate A-owned Git hooks: %w", err)
	}
	if err := verifyLinuxCloneOptionalOwnedGitEntry(gitFD, "packed-refs", unix.S_IFREG); err != nil {
		return fmt.Errorf("validate A-owned packed refs: %w", err)
	}
	if err := rejectLinuxCloneEntry(gitFD, "shallow"); err != nil {
		return fmt.Errorf("A-owned Git source must contain complete history: %w", err)
	}
	objectsFD, err := openLinuxCloneDirAtFlags(gitFD, "objects", unix.O_RDONLY)
	if err != nil {
		return fmt.Errorf("open A-owned Git object directory: %w", err)
	}
	defer unix.Close(objectsFD)
	var objectsInfo unix.Stat_t
	if err := unix.Fstat(objectsFD, &objectsInfo); err != nil {
		return err
	}
	if uint32(objectsInfo.Uid) != uint32(os.Geteuid()) || objectsInfo.Mode&0o022 != 0 {
		return errors.New("Git object directory must be A-owned and not group/world writable")
	}
	if infoFD, err := openLinuxCloneDirAtFlags(objectsFD, "info", unix.O_RDONLY); err == nil {
		defer unix.Close(infoFD)
		if err := rejectLinuxCloneEntry(infoFD, "alternates"); err != nil {
			return fmt.Errorf("A-owned Git source cannot use object alternates: %w", err)
		}
		if err := rejectLinuxCloneEntry(infoFD, "http-alternates"); err != nil {
			return fmt.Errorf("A-owned Git source cannot use HTTP object alternates: %w", err)
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("inspect A-owned Git object info directory: %w", err)
	}
	return nil
}

func linuxCloneCommonDirectory(ctx context.Context, repository string) (string, error) {
	commonOutput, err := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git directory output exceeds limit"), "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve A-owned Git common directory: %w", err)
	}
	common := strings.TrimSpace(string(commonOutput))
	if common == "" || strings.ContainsAny(common, "\r\n\x00") {
		return "", errors.New("Git returned an invalid common directory")
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repository, common)
	}
	return filepath.Clean(common), nil
}

func requireLinuxCloneRefLockAbsent(ctx context.Context, repository, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	common, err := linuxCloneCommonDirectory(ctx, repository)
	if err != nil {
		return err
	}
	commonFD, _, err := openLinuxCloneOwnedDirPath(common)
	if err != nil {
		return err
	}
	defer unix.Close(commonFD)
	var reftable unix.Stat_t
	if err := unix.Fstatat(commonFD, "reftable", &reftable, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return errors.New("Linux clone A source uses unsupported reftable ref storage")
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	if err := linuxCloneLockEntryAbsent(commonFD, "packed-refs.lock"); err != nil {
		return err
	}
	if !strings.HasPrefix(ref, "refs/") {
		return errors.New("Linux clone ref is not a full refs/ name")
	}
	components := strings.Split(strings.TrimPrefix(ref, "refs/"), "/")
	if len(components) < 2 {
		return errors.New("Linux clone ref path is incomplete")
	}
	opened := []int{commonFD}
	defer func() {
		for _, fd := range opened[1:] {
			_ = unix.Close(fd)
		}
	}()
	parentFD := commonFD
	for _, component := range components[:len(components)-1] {
		if component == "" || component == "." || component == ".." {
			return errors.New("Linux clone ref path contains an invalid component")
		}
		next, openErr := openLinuxCloneDirAtFlags(parentFD, component, unix.O_RDONLY)
		if errors.Is(openErr, unix.ENOENT) {
			return nil
		}
		if openErr != nil {
			return fmt.Errorf("open A-owned Git ref directory: %w", openErr)
		}
		var info unix.Stat_t
		if err := unix.Fstat(next, &info); err != nil {
			_ = unix.Close(next)
			return err
		}
		if uint32(info.Uid) != uint32(os.Geteuid()) || info.Mode&0o022 != 0 {
			_ = unix.Close(next)
			return errors.New("Git ref directory must be A-owned and not group/world writable")
		}
		opened = append(opened, next)
		parentFD = next
	}
	return linuxCloneLockEntryAbsent(parentFD, components[len(components)-1]+".lock")
}

func linuxCloneLockEntryAbsent(directoryFD int, name string) error {
	var info unix.Stat_t
	err := unix.Fstatat(directoryFD, name, &info, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("Git lock entry %q remains unresolved", name)
}

func verifyLinuxCloneOwnedGitEntry(directoryFD int, name string, kind uint32) error {
	var info unix.Stat_t
	if err := unix.Fstatat(directoryFD, name, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if info.Mode&unix.S_IFMT != kind || uint32(info.Uid) != uint32(os.Geteuid()) || info.Mode&0o022 != 0 {
		return errors.New("Git metadata entry is not an A-owned supported file or directory")
	}
	return nil
}

func verifyLinuxCloneOptionalOwnedGitEntry(directoryFD int, name string, kind uint32) error {
	var info unix.Stat_t
	if err := unix.Fstatat(directoryFD, name, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if info.Mode&unix.S_IFMT != kind || uint32(info.Uid) != uint32(os.Geteuid()) || info.Mode&0o022 != 0 {
		return errors.New("Git metadata entry is not an A-owned supported directory")
	}
	return nil
}

func verifyLinuxCloneBase(ctx context.Context, repository string, intent authority.LinuxCloneIntent) error {
	if err := verifyLinuxCloneObjectFormat(ctx, repository, len(intent.BaseCommit)); err != nil {
		return err
	}
	resolved, err := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git object ID output exceeds limit"), "rev-parse", "--verify", intent.BaseCommit+"^{commit}")
	if err != nil {
		return fmt.Errorf("verify admitted Linux clone base commit: %w", err)
	}
	if strings.TrimSpace(string(resolved)) != intent.BaseCommit {
		return errors.New("A-owned source resolved the admitted base commit to a different object")
	}
	digest, err := linuxCloneTreeDigest(ctx, repository, intent.BaseCommit)
	if err != nil {
		return fmt.Errorf("digest admitted Linux clone base tree: %w", err)
	}
	if digest != intent.BaseTreeDigest {
		return fmt.Errorf("admitted base tree digest mismatch: expected %s, got %s", intent.BaseTreeDigest, digest)
	}
	return nil
}

func verifyLinuxCloneObjectFormat(ctx context.Context, repository string, objectIDLength int) error {
	output, err := linuxCloneGitOutput(ctx, repository, 128, errors.New("Git object format output exceeds limit"), "rev-parse", "--show-object-format")
	if err != nil {
		return fmt.Errorf("read A-owned Git object format: %w", err)
	}
	want := "sha1"
	if objectIDLength == 64 {
		want = "sha256"
	}
	if strings.TrimSpace(string(output)) != want {
		return fmt.Errorf("A-owned Git object format does not match %s commit IDs", want)
	}
	return nil
}

func ensureLinuxCloneBaseRef(ctx context.Context, repository, ref, commit string) error {
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, ref); err != nil {
		return err
	}
	if err := verifyLinuxCloneRef(ctx, repository, ref, commit); err == nil {
		return nil
	} else if !errors.Is(err, errLinuxCloneRefMissing) {
		return err
	}
	zero := strings.Repeat("0", len(commit))
	_, updateErr := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git ref output exceeds limit"), "update-ref", "--no-deref", ref, commit, zero)
	if updateErr == nil {
		if err := requireLinuxCloneRefLockAbsent(ctx, repository, ref); err != nil {
			return err
		}
		return verifyLinuxCloneRef(ctx, repository, ref, commit)
	}
	if errors.Is(updateErr, ErrLinuxCloneProcessUnresolved) {
		return updateErr
	}
	// A lost update-ref response is resolved only by an exact direct-ref readback.
	if err := verifyLinuxCloneRef(ctx, repository, ref, commit); err == nil {
		return requireLinuxCloneRefLockAbsent(ctx, repository, ref)
	}
	return fmt.Errorf("compare-create A-owned base ref: %w", updateErr)
}

func requireLinuxCloneRefAbsent(ctx context.Context, repository, ref string) error {
	_, err := linuxCloneRefValue(ctx, repository, ref)
	if errors.Is(err, errLinuxCloneRefMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("Linux clone ref is still present")
}

func removeLinuxCloneBaseRefExact(ctx context.Context, repository, ref, commit string) error {
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, ref); err != nil {
		return err
	}
	value, err := linuxCloneRefValue(ctx, repository, ref)
	if errors.Is(err, errLinuxCloneRefMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if value != commit {
		return errors.New("refuse to delete a base ref with a different object ID")
	}
	if err := verifyLinuxCloneRef(ctx, repository, ref, commit); err != nil {
		return err
	}
	_, deleteErr := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git ref deletion output exceeds limit"), "update-ref", "--no-deref", "-d", ref, commit)
	if errors.Is(deleteErr, ErrLinuxCloneProcessUnresolved) {
		return deleteErr
	}
	if err := requireLinuxCloneRefAbsent(ctx, repository, ref); err == nil {
		return requireLinuxCloneRefLockAbsent(ctx, repository, ref)
	} else if deleteErr != nil {
		return fmt.Errorf("delete exact A-owned base ref: %w; readback: %v", deleteErr, err)
	}
	return fmt.Errorf("A-owned base ref remains after delete readback: %w", err)
}

func linuxCloneRefValue(ctx context.Context, repository, ref string) (string, error) {
	if _, err := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git symbolic-ref output exceeds limit"), "symbolic-ref", "--quiet", ref); err == nil {
		return "", errors.New("Linux clone ref must be a direct ref, not a symbolic ref")
	} else if exitCode, ok := linuxCloneExitCode(err); !ok || exitCode != 1 {
		return "", fmt.Errorf("inspect Linux clone ref type: %w", err)
	}
	output, err := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git ref output exceeds limit"), "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		if exitCode, ok := linuxCloneExitCode(err); ok && exitCode == 1 {
			return "", errLinuxCloneRefMissing
		}
		return "", err
	}
	value := strings.TrimSpace(string(output))
	if !validLinuxCloneObjectID(value) {
		return "", errors.New("Linux clone ref returned an invalid object ID")
	}
	return value, nil
}

func verifyLinuxCloneRef(ctx context.Context, repository, ref, commit string) error {
	value, err := linuxCloneRefValue(ctx, repository, ref)
	if err != nil {
		return err
	}
	if value != commit {
		return errors.New("Linux clone ref does not point to its exact expected commit")
	}
	typeOutput, err := linuxCloneGitOutput(ctx, repository, 128, errors.New("Git object type output exceeds limit"), "cat-file", "-t", commit)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(typeOutput)) != "commit" {
		return errors.New("Linux clone ref target is not a commit object")
	}
	return nil
}

func verifyLinuxCloneBundle(ctx context.Context, repository, bundlePath string, intent authority.LinuxCloneIntent, ref string) error {
	file, err := openLinuxCloneBundle(bundlePath)
	if err != nil {
		return err
	}
	if err := verifyLinuxCloneBundleHeader(file, intent.BaseCommit, ref); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if _, err := linuxCloneGitOutput(ctx, repository, 64<<10, errors.New("Git bundle verification output exceeds limit"), "bundle", "verify", bundlePath); err != nil {
		return fmt.Errorf("git bundle verify: %w", err)
	}
	listed, err := linuxCloneGitOutput(ctx, repository, 4096, errors.New("Git bundle ref output exceeds limit"), "bundle", "list-heads", bundlePath)
	if err != nil {
		return fmt.Errorf("git bundle list-heads: %w", err)
	}
	if strings.TrimSpace(string(listed)) != intent.BaseCommit+" "+ref {
		return errors.New("Linux clone bundle does not advertise exactly the admitted named ref and OID")
	}
	return nil
}

func verifyLinuxCloneBundleHeader(file *os.File, commit, ref string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReader(io.LimitReader(file, maxLinuxCloneBundleHeaderSize))
	magic, err := reader.ReadString('\n')
	if err != nil || (magic != "# v2 git bundle\n" && magic != "# v3 git bundle\n") {
		return errors.New("Linux clone bundle has an unsupported header")
	}
	var found bool
	var objectFormatSeen bool
	for consumed := len(magic); consumed < maxLinuxCloneBundleHeaderSize; {
		line, err := reader.ReadString('\n')
		consumed += len(line)
		if err != nil {
			return errors.New("Linux clone bundle header is truncated")
		}
		if line == "\n" {
			if !found {
				return errors.New("Linux clone bundle has no named ref")
			}
			if len(commit) == 64 && !objectFormatSeen {
				return errors.New("SHA-256 Linux clone bundle is missing its object-format header")
			}
			return nil
		}
		if strings.HasPrefix(line, "-") {
			return errors.New("Linux clone bundle must contain complete history without prerequisites")
		}
		if strings.HasPrefix(line, "@") {
			if objectFormatSeen {
				return errors.New("Linux clone bundle has duplicate object-format headers")
			}
			want := "@object-format=sha1\n"
			if len(commit) == 64 {
				want = "@object-format=sha256\n"
			}
			if line != want {
				return errors.New("Linux clone bundle object format does not match the admitted commit")
			}
			objectFormatSeen = true
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != commit || fields[1] != ref || found {
			return errors.New("Linux clone bundle must contain exactly the admitted named ref and OID")
		}
		found = true
	}
	return errors.New("Linux clone bundle header exceeds size limit")
}

func validLinuxCloneObjectID(value string) bool {
	if (len(value) != 40 && len(value) != 64) || value != strings.ToLower(value) {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded)*2 == len(value)
}

func linuxCloneTreeDigest(ctx context.Context, repository, commit string) (string, error) {
	return gitTreeDigestWithReaders(ctx, repository, commit, linuxCloneGitOutput, linuxCloneOpenBatch)
}

// linuxCloneOpenBatch starts the single persistent object batch stream for the
// Linux clone quarantine path. The batch stream shares one command budget
// across all blobs; the digest's tree listing keeps its own budget, and the
// sort and manifest hashing after the stream are unbudgeted.
func linuxCloneOpenBatch(ctx context.Context, repository string) (*subjectGitBatchStream, error) {
	return startLinuxCloneBatchStream(ctx, linuxCloneGitCommandTimeout, func(budgetContext context.Context) *exec.Cmd {
		return linuxCloneGitCommand(budgetContext, repository, "cat-file", "--batch")
	})
}

// startLinuxCloneBatchStream builds the command against a per-batch budget
// context so a stalled child is stopped by the path's own budget rather than
// caller cancellation; timeout and newCommand are parameters for test injection.
func startLinuxCloneBatchStream(ctx context.Context, timeout time.Duration, newCommand func(context.Context) *exec.Cmd) (*subjectGitBatchStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	budgetContext, budget := context.WithTimeout(ctx, timeout)
	command := newCommand(budgetContext)
	if err := configureLinuxCloneGitChild(command); err != nil {
		budget()
		return nil, err
	}
	return startSubjectGitBatch(budgetContext, command, budget, ErrLinuxCloneProcessUnresolved)
}

func linuxCloneGitOutput(ctx context.Context, repository string, maxBytes int, limitErr error, arguments ...string) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errors.New("Linux clone Git output limit must be positive")
	}
	commandContext, cancel := context.WithTimeout(ctx, linuxCloneGitCommandTimeout)
	defer cancel()
	command := linuxCloneGitCommand(commandContext, repository, arguments...)
	var output bytes.Buffer
	if _, err := runLinuxCloneGitStdout(commandContext, command, int64(maxBytes), limitErr, &output); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func linuxCloneGitCommand(ctx context.Context, repository string, arguments ...string) *exec.Cmd {
	commandArguments := []string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null", "-c", "core.fsync=all", "-C", repository}
	commandArguments = append(commandArguments, arguments...)
	command := exec.CommandContext(ctx, "/usr/bin/git", commandArguments...)
	command.WaitDelay = linuxCloneGitKillTimeout
	var cancelOnce sync.Once
	var cancelErr error
	command.Cancel = func() error {
		cancelOnce.Do(func() {
			if command.Process == nil {
				cancelErr = os.ErrProcessDone
				return
			}
			identity, err := platform.ProcessIdentity(command.Process.Pid)
			if err != nil {
				cancelErr = fmt.Errorf("%w: capture Git process identity: %v", ErrLinuxCloneProcessUnresolved, err)
				return
			}
			stopContext, stopCancel := context.WithTimeout(context.Background(), linuxCloneGitKillTimeout)
			defer stopCancel()
			if err := platform.TerminateProcessGroup(stopContext, command.Process, identity); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, unix.ESRCH) {
				cancelErr = fmt.Errorf("%w: %v", ErrLinuxCloneProcessUnresolved, err)
			}
		})
		return cancelErr
	}
	command.Env = []string{
		"HOME=/nonexistent",
		"PATH=/usr/bin:/bin",
		"LC_ALL=C",
		"LANG=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/dev/null",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_ATTR_NOSYSTEM=1",
	}
	return command
}

func configureLinuxCloneGitChild(command *exec.Cmd) error {
	command.Stderr = io.Discard
	if err := platform.ConfigureProcess(command); err != nil {
		return fmt.Errorf("configure exact Git process group: %w", err)
	}
	if err := platform.ConfigureHeadlessProcess(command); err != nil {
		return fmt.Errorf("configure headless Git process: %w", err)
	}
	return nil
}

func runLinuxCloneGitStdout(ctx context.Context, command *exec.Cmd, maxBytes int64, limitErr error, destination io.Writer) (int64, error) {
	if ctx == nil || command == nil || destination == nil || maxBytes <= 0 || limitErr == nil {
		return 0, errors.New("Linux clone Git output operation is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := configureLinuxCloneGitChild(command); err != nil {
		return 0, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := command.Start(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, err
	}
	type copyResult struct {
		size int64
		err  error
	}
	copied := make(chan copyResult, 1)
	go func() {
		size, copyErr := io.Copy(destination, io.LimitReader(stdout, maxBytes+1))
		copied <- copyResult{size: size, err: copyErr}
	}()
	var result copyResult
	select {
	case result = <-copied:
	case <-ctx.Done():
		terminateErr := command.Cancel()
		if terminateErr != nil && command.Process != nil {
			_ = command.Process.Kill()
		}
		_ = stdout.Close()
		result = <-copied
		waitErr := command.Wait()
		return result.size, errors.Join(ErrLinuxCloneProcessUnresolved, ctx.Err(), terminateErr, waitErr)
	}
	overLimit := result.size > maxBytes
	if overLimit || result.err != nil {
		terminateErr := command.Cancel()
		if terminateErr != nil && command.Process != nil {
			_ = command.Process.Kill()
			_ = stdout.Close()
		}
		waitErr := command.Wait()
		failure := result.err
		if overLimit {
			failure = fmt.Errorf("%w: output exceeded %d bytes", limitErr, maxBytes)
		}
		return result.size, errors.Join(ErrLinuxCloneProcessUnresolved, ctx.Err(), failure, terminateErr, waitErr)
	}
	waitErr := command.Wait()
	if ctxErr := ctx.Err(); ctxErr != nil {
		terminateErr := command.Cancel()
		return result.size, errors.Join(ErrLinuxCloneProcessUnresolved, ctxErr, terminateErr, waitErr)
	}
	if waitErr != nil {
		return result.size, waitErr
	}
	return result.size, nil
}

func writeLinuxCloneBundle(ctx context.Context, repository, ref string, destination *os.File) (string, int64, error) {
	if ctx == nil || destination == nil {
		return "", 0, errors.New("Linux clone bundle writer is incomplete")
	}
	commandContext, cancel := context.WithTimeout(ctx, linuxCloneGitCommandTimeout)
	defer cancel()
	command := linuxCloneGitCommand(commandContext, repository, "bundle", "create", "--version=3", "-", ref)
	hasher := sha256.New()
	size, err := runLinuxCloneGitStdout(commandContext, command, maxLinuxCloneBundleBytes, errLinuxCloneBundleTooLarge, io.MultiWriter(destination, hasher))
	if err != nil {
		return "", size, err
	}
	if size == 0 {
		return "", size, errors.New("git bundle create returned no data")
	}
	return "sha256:" + hex.EncodeToString(hasher.Sum(nil)), size, nil
}

func linuxCloneExitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0, false
	}
	return exitErr.ExitCode(), true
}

func linuxCloneErrorOr(actual, fallback error) error {
	if actual != nil {
		return actual
	}
	return fallback
}

func openLinuxCloneBundle(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}
