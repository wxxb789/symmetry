// Package worktreeid resolves a Git worktree to its host filesystem identity
// so symlink, subdirectory, junction, and bind-mount aliases collapse to one
// stable WorktreeID while distinct linked worktrees stay distinct.
package worktreeid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var (
	// ErrNotRepository reports that the path is not inside a usable Git worktree.
	ErrNotRepository = errors.New("worktreeid: path is not inside a git worktree")
	// ErrFilesystemIdentityUnavailable reports that a stable host filesystem
	// identity could not be established. Callers must reject attachment.
	ErrFilesystemIdentityUnavailable = errors.New("worktreeid: host filesystem identity unavailable")
	// ErrInvalidArgument reports a missing context or directory.
	ErrInvalidArgument = errors.New("worktreeid: invalid argument")
)

// Identity is a physically resolved worktree.
type Identity struct {
	Toplevel     string
	GitDir       string
	ToplevelFSID string
	GitDirFSID   string
	WorktreeID   string
}

// DeriveWorktreeID hashes the exact filesystem identity pair.
func DeriveWorktreeID(gitDirFSID, toplevelFSID string) string {
	sum := sha256.Sum256([]byte(gitDirFSID + "\x00" + toplevelFSID))
	return hex.EncodeToString(sum[:])
}

// Resolve runs read-only Git discovery and resolves the host filesystem
// identity of both the absolute git dir and the worktree top level. It never
// falls back to hashing path strings: an unstatable or synthetic filesystem
// fails closed.
func Resolve(ctx context.Context, dir string) (Identity, error) {
	if ctx == nil {
		return Identity{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if strings.TrimSpace(dir) == "" {
		return Identity{}, fmt.Errorf("%w: empty directory", ErrInvalidArgument)
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %v", ErrNotRepository, err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %v", ErrNotRepository, err)
	}
	if !info.IsDir() {
		return Identity{}, fmt.Errorf("%w: %s is not a directory", ErrNotRepository, absolute)
	}
	gitDirRaw, err := revParse(ctx, absolute, "--absolute-git-dir")
	if err != nil {
		return Identity{}, err
	}
	toplevelRaw, err := revParse(ctx, absolute, "--show-toplevel")
	if err != nil {
		return Identity{}, err
	}
	gitDir, err := filepath.EvalSymlinks(gitDirRaw)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: resolve git dir %s: %v", ErrNotRepository, gitDirRaw, err)
	}
	toplevel, err := filepath.EvalSymlinks(toplevelRaw)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: resolve top level %s: %v", ErrNotRepository, toplevelRaw, err)
	}
	gitDirFSID, err := filesystemIdentity(gitDir)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: git dir %s: %v", ErrFilesystemIdentityUnavailable, gitDir, err)
	}
	toplevelFSID, err := filesystemIdentity(toplevel)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: top level %s: %v", ErrFilesystemIdentityUnavailable, toplevel, err)
	}
	return Identity{
		Toplevel:     toplevel,
		GitDir:       gitDir,
		ToplevelFSID: toplevelFSID,
		GitDirFSID:   gitDirFSID,
		WorktreeID:   DeriveWorktreeID(gitDirFSID, toplevelFSID),
	}, nil
}

// ReadOnlyGitStatus returns porcelain status with GIT_OPTIONAL_LOCKS=0 so
// metadata inspection never contends for the index lock.
func ReadOnlyGitStatus(ctx context.Context, dir string) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	command := newGitCommand(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("worktreeid: git status: %w", err)
	}
	return output, nil
}

// ReadOnlyGitDiff returns the unstaged diff with GIT_OPTIONAL_LOCKS=0.
func ReadOnlyGitDiff(ctx context.Context, dir string) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	command := newGitCommand(ctx, dir, "diff", "--no-ext-diff", "--no-color")
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("worktreeid: git diff: %w", err)
	}
	return output, nil
}

func revParse(ctx context.Context, dir, flag string) (string, error) {
	command := newGitCommand(ctx, dir, "rev-parse", flag)
	output, err := command.Output()
	if err != nil {
		detail := err.Error()
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			detail = strings.TrimSpace(string(exit.Stderr))
		}
		return "", fmt.Errorf("%w: %s: %s", ErrNotRepository, flag, detail)
	}
	value := strings.TrimRight(string(output), "\r\n")
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("%w: %s returned an unusable path", ErrNotRepository, flag)
	}
	return value, nil
}

func newGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = dir
	command.Env = readOnlyGitEnv(os.Environ())
	return command
}

// readOnlyGitEnv strips every inherited GIT_OPTIONAL_LOCKS entry and appends
// exactly one zero value. os/exec keeps the last duplicate, but filtering
// avoids depending on that behavior across platforms.
func readOnlyGitEnv(base []string) []string {
	environment := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if strings.EqualFold(environmentKey(entry), "GIT_OPTIONAL_LOCKS") {
			continue
		}
		environment = append(environment, entry)
	}
	return append(environment, "GIT_OPTIONAL_LOCKS=0")
}

func environmentKey(entry string) string {
	if index := strings.IndexByte(entry, '='); index >= 0 {
		return entry[:index]
	}
	return entry
}
