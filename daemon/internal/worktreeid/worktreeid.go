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
	"slices"
	"strings"
)

var (
	// ErrNotRepository reports that the path is not inside a usable Git
	// worktree or that its worktree mapping is not stable.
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
	CommonDir    string
	ToplevelFSID string
	GitDirFSID   string
	WorktreeID   string
}

// repositoryOverrides are the inherited Git variables that redirect discovery
// or index reads away from the requested checkout.
var repositoryOverrides = []string{
	"GIT_DIR",
	"GIT_WORK_TREE",
	"GIT_INDEX_FILE",
	"GIT_COMMON_DIR",
}

// trustedGitConfig pins metadata reads to configuration that cannot spawn a
// helper process or run a text-conversion filter.
var trustedGitConfig = []string{
	"-c", "core.fsmonitor=false",
	"-c", "diff.textconv=false",
}

// DeriveWorktreeID hashes the exact filesystem identity pair.
func DeriveWorktreeID(gitDirFSID, toplevelFSID string) string {
	sum := sha256.Sum256([]byte(gitDirFSID + "\x00" + toplevelFSID))
	return hex.EncodeToString(sum[:])
}

// Resolve runs one read-only, absolute Git discovery and resolves the host
// filesystem identity of both the worktree top level and its git dir. It never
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
	discovered, err := discover(ctx, absolute)
	if err != nil {
		return Identity{}, err
	}
	gitDir, err := filepath.EvalSymlinks(discovered[1])
	if err != nil {
		return Identity{}, fmt.Errorf("%w: resolve git dir %s: %v", ErrNotRepository, discovered[1], err)
	}
	commonDir, err := filepath.EvalSymlinks(discovered[2])
	if err != nil {
		return Identity{}, fmt.Errorf("%w: resolve common dir %s: %v", ErrNotRepository, discovered[2], err)
	}
	if !withinDir(commonDir, gitDir) {
		return Identity{}, fmt.Errorf("%w: git dir %s is outside common dir %s", ErrNotRepository, gitDir, commonDir)
	}
	toplevel, err := filepath.EvalSymlinks(discovered[0])
	if err != nil {
		return Identity{}, fmt.Errorf("%w: resolve top level %s: %v", ErrNotRepository, discovered[0], err)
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
		CommonDir:    commonDir,
		ToplevelFSID: toplevelFSID,
		GitDirFSID:   gitDirFSID,
		WorktreeID:   DeriveWorktreeID(gitDirFSID, toplevelFSID),
	}, nil
}

// ReadOnlyGitStatus returns porcelain status with GIT_OPTIONAL_LOCKS=0 so
// metadata inspection never contends for the index lock.
func ReadOnlyGitStatus(ctx context.Context, dir string) ([]byte, error) {
	return runReadOnlyGit(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
}

// ReadOnlyGitDiff returns the unstaged diff with text conversion disabled.
func ReadOnlyGitDiff(ctx context.Context, dir string) ([]byte, error) {
	return runReadOnlyGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color")
}

func runReadOnlyGit(ctx context.Context, dir, subcommand string, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: empty directory", ErrInvalidArgument)
	}
	output, err := newGitCommand(ctx, dir, append([]string{subcommand}, args...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("worktreeid: git %s: %w", subcommand, err)
	}
	return output, nil
}

// discover runs the single absolute discovery that supplies the top level, git
// dir, and common dir observed under one repository mapping.
func discover(ctx context.Context, dir string) ([3]string, error) {
	var discovered [3]string
	command := newGitCommand(ctx, dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	output, err := command.Output()
	if err != nil {
		detail := err.Error()
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			detail = strings.TrimSpace(string(exit.Stderr))
		}
		return discovered, fmt.Errorf("%w: %s", ErrNotRepository, detail)
	}
	lines := strings.Split(strings.TrimRight(string(output), "\r\n"), "\n")
	if len(lines) != len(discovered) {
		return discovered, fmt.Errorf("%w: discovery returned %d paths, want %d", ErrNotRepository, len(lines), len(discovered))
	}
	for index, line := range lines {
		value := strings.TrimRight(line, "\r")
		if value == "" || strings.ContainsAny(value, "\r\n") || !filepath.IsAbs(value) {
			return discovered, fmt.Errorf("%w: discovery path %q is not absolute", ErrNotRepository, value)
		}
		discovered[index] = value
	}
	return discovered, nil
}

func withinDir(root, target string) bool {
	relative, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(relative) {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func newGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	argv := append([]string{"--no-optional-locks"}, trustedGitConfig...)
	command := exec.CommandContext(ctx, "git", append(argv, args...)...)
	command.Dir = dir
	command.Env = readOnlyGitEnv(os.Environ())
	return command
}

// readOnlyGitEnv strips every inherited optional-lock and repository override
// so metadata reads cannot be redirected away from the requested checkout.
func readOnlyGitEnv(base []string) []string {
	environment := make([]string, 0, len(base)+1)
	for _, entry := range base {
		key := strings.ToUpper(environmentKey(entry))
		if key == "GIT_OPTIONAL_LOCKS" || slices.Contains(repositoryOverrides, key) {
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
