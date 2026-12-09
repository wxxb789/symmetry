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
	// ErrNotRepository reports that the path is not inside a usable Git
	// worktree or that its worktree mapping is not stable.
	ErrNotRepository = errors.New("worktreeid: path is not inside a git worktree")
	// ErrFilesystemIdentityUnavailable reports that a stable host filesystem
	// identity could not be established. Callers must reject attachment.
	ErrFilesystemIdentityUnavailable = errors.New("worktreeid: host filesystem identity unavailable")
	// ErrInvalidArgument reports a missing context or directory.
	ErrInvalidArgument = errors.New("worktreeid: invalid argument")
	// ErrUnsafeGitConfig reports that the repository configures executable
	// conversion filters that cannot be safely invoked on a read-only surface.
	ErrUnsafeGitConfig = errors.New("worktreeid: repository configures executable git filters")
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

// trustedGitConfig pins metadata reads to configuration that cannot spawn a
// helper process, external diff, textconv, submodule recursion, or conversion
// filter. Passing core.attributesFile=os.DevNull and diff.algorithm=myers is
// not enough by itself because .gitattributes lives in the worktree, so we also
// explicitly disable clean/smudge/process filters via -c overrides when any
// filter driver is configured or in-repo, and disable submodule dirty scanning
// directly on status/diff commands (eliminating child submodule execution and
// preflight TOCTOU).
var trustedGitConfig = []string{
	"-c", "core.fsmonitor=false",
	"-c", "diff.textconv=false",
	"-c", "diff.external=",
	"-c", "core.autocrlf=false",
	"-c", "core.safecrlf=false",
	"-c", "core.hooksPath=",
	"-c", "core.attributesFile=" + os.DevNull,
	"-c", "status.submoduleSummary=false",
	"-c", "diff.ignoreSubmodules=all",
	"-c", "submodule.recurse=false",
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

// ReadOnlyGitStatus returns porcelain status with GIT_OPTIONAL_LOCKS=0,
// non-recursive submodule handling (--ignore-submodules=all), and conversion
// filters disabled directly on the git command invocation.
func ReadOnlyGitStatus(ctx context.Context, dir string) ([]byte, error) {
	if err := rejectExecutableGitFilters(ctx, dir); err != nil {
		return nil, err
	}
	return runReadOnlyGitNoFilters(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=all")
}

// ReadOnlyGitDiff returns the unstaged diff with external diff, textconv,
// submodule dirty inspection (--ignore-submodules=all), and worktree
// clean/smudge/process filters refused and disabled directly on the command.
func ReadOnlyGitDiff(ctx context.Context, dir string) ([]byte, error) {
	if err := rejectExecutableGitFilters(ctx, dir); err != nil {
		return nil, err
	}
	return runReadOnlyGitNoFilters(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=all")
}

// emptyTreeOID returns the well-known empty tree OID for the repository's
// object format so --attr-source=<emptyTree> prevents git from reading any
// worktree .gitattributes file during status/diff.
func emptyTreeOID(ctx context.Context, dir string) string {
	out, err := newGitCommand(ctx, dir, "rev-parse", "--show-object-format").Output()
	if err == nil && strings.TrimSpace(string(out)) == "sha256" {
		return "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321"
	}
	return "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
}

// runReadOnlyGitNoFilters runs a read-only git subcommand with:
// - --attr-source=<empty-tree> so no worktree .gitattributes file is consulted,
// - explicit -c filter.<driver>.{clean,smudge,process}= overrides for every
//   filter driver referenced in <common-dir>/info/attributes or .gitattributes,
// - --ignore-submodules=all + submodule.recurse=false so child submodules are
//   never inspected or allowed to invoke their own local filters.
func runReadOnlyGitNoFilters(ctx context.Context, dir, subcommand string, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: empty directory", ErrInvalidArgument)
	}
	extraConfig := filterDisableConfigArgs(ctx, dir)
	argv := make([]string, 0, 2+len(trustedGitConfig)+len(extraConfig)+1+len(args))
	argv = append(argv, "--no-optional-locks", "--attr-source="+emptyTreeOID(ctx, dir))
	argv = append(argv, trustedGitConfig...)
	argv = append(argv, extraConfig...)
	argv = append(argv, subcommand)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Dir = dir
	cmd.Env = readOnlyGitEnv(os.Environ())
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("worktreeid: git %s: %w", subcommand, err)
	}
	return output, nil
}

// filterDisableConfigArgs scans the repository's info/attributes (using the
// discovered common dir so linked worktrees are covered) and .gitattributes
// for any filter=<name> attributes and returns -c overrides setting
// filter.<name>.clean=, filter.<name>.smudge=, filter.<name>.process=, and
// filter.<name>.required=false directly on the git command invocation so even
// a concurrent local .git/config edit after preflight cannot execute them.
func filterDisableConfigArgs(ctx context.Context, dir string) []string {
	drivers := map[string]struct{}{}
	scanAttrFile := func(attrPath string) {
		data, err := os.ReadFile(attrPath)
		if err != nil {
			return
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			for _, token := range strings.Fields(line)[1:] {
				if name, ok := strings.CutPrefix(token, "filter="); ok && name != "" {
					drivers[name] = struct{}{}
				}
			}
		}
	}
	if discovered, err := discover(ctx, dir); err == nil {
		scanAttrFile(filepath.Join(discovered[0], ".gitattributes"))
		scanAttrFile(filepath.Join(discovered[2], "info", "attributes"))
	} else {
		scanAttrFile(filepath.Join(dir, ".gitattributes"))
		scanAttrFile(filepath.Join(dir, ".git", "info", "attributes"))
	}
	if len(drivers) == 0 {
		return nil
	}
	args := make([]string, 0, len(drivers)*8)
	for name := range drivers {
		args = append(args,
			"-c", "filter."+name+".clean=",
			"-c", "filter."+name+".smudge=",
			"-c", "filter."+name+".process=",
			"-c", "filter."+name+".required=false",
		)
	}
	return args
}

func rejectExecutableGitFilters(ctx context.Context, dir string) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("%w: empty directory", ErrInvalidArgument)
	}
	cmd := newGitCommand(ctx, dir, "config", "--get-regexp", `^filter\..*\.(clean|smudge|process)$`)
	output, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		// git config --get-regexp exits 1 when no keys match.
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil
		}
		return fmt.Errorf("worktreeid: inspect git filter config: %w", err)
	}
	if len(strings.TrimSpace(string(output))) > 0 {
		return ErrUnsafeGitConfig
	}
	return nil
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

// readOnlyGitEnv strips every inherited GIT_* variable (including
// GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE, GIT_COMMON_DIR, GIT_CONFIG_COUNT,
// GIT_CONFIG_KEY_*, GIT_CONFIG_VALUE_*, GIT_CONFIG_PARAMETERS,
// GIT_CONFIG_GLOBAL, GIT_CONFIG_SYSTEM, GIT_EXTERNAL_DIFF, etc.) and pins
// GIT_OPTIONAL_LOCKS=0, GIT_CONFIG_NOSYSTEM=1, and GIT_CONFIG_GLOBAL=devnull
// so metadata reads cannot be redirected or injected via environment config.
func readOnlyGitEnv(base []string) []string {
	environment := make([]string, 0, len(base)+4)
	for _, entry := range base {
		key := strings.ToUpper(environmentKey(entry))
		if strings.HasPrefix(key, "GIT_") || key == "GIT_CONFIG" {
			continue
		}
		environment = append(environment, entry)
	}
	return append(environment,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
}

func environmentKey(entry string) string {
	if index := strings.IndexByte(entry, '='); index >= 0 {
		return entry[:index]
	}
	return entry
}
