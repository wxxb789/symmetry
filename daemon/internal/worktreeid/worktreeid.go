// Package worktreeid resolves a Git worktree to its host filesystem identity
// so symlink, subdirectory, junction, and bind-mount aliases collapse to one
// stable WorktreeID while distinct linked worktrees stay distinct.
package worktreeid

import (
	"bytes"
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
	// CommonDirFSID is the physical identity of the shared Git common
	// directory, which every linked worktree of one repository shares.
	CommonDirFSID string
	WorktreeID    string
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
func Resolve(ctx context.Context, dir string) (_ Identity, err error) {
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
	defer reportDone(ctx, &err)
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
	commonDirFSID, err := filesystemIdentity(commonDir)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: common dir %s: %v", ErrFilesystemIdentityUnavailable, commonDir, err)
	}
	return Identity{
		Toplevel:      toplevel,
		GitDir:        gitDir,
		CommonDir:     commonDir,
		ToplevelFSID:  toplevelFSID,
		GitDirFSID:    gitDirFSID,
		CommonDirFSID: commonDirFSID,
		WorktreeID:    DeriveWorktreeID(gitDirFSID, toplevelFSID),
	}, nil
}

// reportDone keeps the context error visible when it killed a Git child: exec
// reports the child's exit status instead.
func reportDone(ctx context.Context, err *error) {
	if *err != nil && ctx != nil && ctx.Err() != nil && !errors.Is(*err, ctx.Err()) {
		*err = errors.Join(ctx.Err(), *err)
	}
}

// ReadOnlyGitStatus returns porcelain status with GIT_OPTIONAL_LOCKS=0,
// non-recursive submodule handling (--ignore-submodules=all), and conversion
// filters disabled directly on the git command invocation.
func ReadOnlyGitStatus(ctx context.Context, dir string) (_ []byte, err error) {
	defer reportDone(ctx, &err)
	if err := rejectExecutableGitFilters(ctx, dir); err != nil {
		return nil, err
	}
	return runReadOnlyGitNoFilters(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=all")
}

// ReadOnlyGitDiff returns the unstaged diff with external diff, textconv,
// submodule dirty inspection (--ignore-submodules=all), and worktree
// clean/smudge/process filters refused and disabled directly on the command.
func ReadOnlyGitDiff(ctx context.Context, dir string) (_ []byte, err error) {
	defer reportDone(ctx, &err)
	if err := rejectExecutableGitFilters(ctx, dir); err != nil {
		return nil, err
	}
	return runReadOnlyGitNoFilters(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=all")
}

// emptyTreeOID returns the well-known empty tree OID for the repository's
// object format so --attr-source=<emptyTree> prevents git from reading any
// worktree .gitattributes file during status/diff.
func emptyTreeOID(format string) string {
	if format == "sha256" {
		return "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321"
	}
	return "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
}

// runReadOnlyGitNoFilters runs a read-only git subcommand inside an ephemeral
// daemon-owned private GIT_DIR shadow so Git NEVER loads mutable repository
// config ($GIT_DIR/config) or mutable repository info attributes
// ($GIT_DIR/info/attributes) or system/global attributes:
//   - GIT_ATTR_NOSYSTEM=1 + -c core.attributesFile=os.DevNull disable system and
//     user attribute files,
//   - --attr-source=<empty-tree> disables worktree .gitattributes,
//   - the private shadow GIT_DIR contains a daemon-authored minimal safe config
//     (no filter/diff/textconv/fsmonitor/hooks entries) and an empty
//     info/attributes file, while pointing GIT_OBJECT_DIRECTORY to the real
//     common dir's objects and GIT_INDEX_FILE to the real git dir's index,
//   - --ignore-submodules=all + submodule.recurse=false disable child submodules.
//
// If shadow isolation cannot be constructed (e.g. non-repository or unknown
// format/extension), it fails closed.
// IsolatedShadow holds an ephemeral daemon-owned private GIT_DIR shadow
// configured identically to Goal 0012's read-only isolation (minimal safe
// config, empty info/attributes, --attr-source=<empty-tree>, real object dir).
type IsolatedShadow struct {
	GitDir       string
	WorkTree     string
	ObjectDir    string
	IndexFile    string
	Alternates   string
	ObjectFormat string
	EmptyTreeOID string
}

// NewIsolatedGitShadow exposes Goal 0012's private shadow-repo isolation for
// snapshot staging, export, and read-only git commands so `.git/config`,
// `info/attributes`, and working-tree `.gitattributes` are NEVER read (R2 Git snapshot P1).
func NewIsolatedGitShadow(ctx context.Context, dir string) (IsolatedShadow, func(), error) {
	if err := rejectExecutableGitFilters(ctx, dir); err != nil {
		return IsolatedShadow{}, nil, err
	}
	shadow, cleanup, err := createIsolatedGitShadow(ctx, dir)
	if err != nil {
		return IsolatedShadow{}, nil, err
	}
	return IsolatedShadow{
		GitDir:       shadow.gitDir,
		WorkTree:     shadow.workTree,
		ObjectDir:    shadow.objectDir,
		IndexFile:    shadow.indexFile,
		Alternates:   shadow.alternates,
		ObjectFormat: shadow.objectFormat,
		EmptyTreeOID: emptyTreeOID(shadow.objectFormat),
	}, cleanup, nil
}

// RunIsolatedShadowGit runs one git subcommand strictly inside an IsolatedShadow
// (private shadow GIT_DIR, --attr-source=<empty-tree>, trustedGitConfig, stripped GIT_* env).
func RunIsolatedShadowGit(ctx context.Context, shadow IsolatedShadow, indexFile string, extraEnv []string, subcommand string, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	argv := make([]string, 0, 2+len(trustedGitConfig)+1+len(args))
	argv = append(argv, "--no-optional-locks", "--attr-source="+shadow.EmptyTreeOID)
	argv = append(argv, trustedGitConfig...)
	argv = append(argv, subcommand)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Dir = shadow.WorkTree
	idx := indexFile
	if idx == "" {
		idx = shadow.IndexFile
	}
	env := append(readOnlyGitEnv(os.Environ()),
		"GIT_DIR="+shadow.GitDir,
		"GIT_WORK_TREE="+shadow.WorkTree,
		"GIT_OBJECT_DIRECTORY="+shadow.ObjectDir,
		"GIT_INDEX_FILE="+idx,
	)
	if shadow.Alternates != "" {
		env = append(env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+shadow.Alternates)
	}
	cmd.Env = append(env, extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("worktreeid: git %s: %s", subcommand, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("worktreeid: git %s: %w", subcommand, err)
	}
	return out, nil
}

func runReadOnlyGitNoFilters(ctx context.Context, dir, subcommand string, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: empty directory", ErrInvalidArgument)
	}
	shadow, cleanup, err := createIsolatedGitShadow(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	argv := make([]string, 0, 2+len(trustedGitConfig)+1+len(args))
	argv = append(argv, "--no-optional-locks", "--attr-source="+emptyTreeOID(shadow.objectFormat))
	argv = append(argv, trustedGitConfig...)
	argv = append(argv, subcommand)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Dir = dir
	cmd.Env = append(readOnlyGitEnv(os.Environ()),
		"GIT_DIR="+shadow.gitDir,
		"GIT_WORK_TREE="+shadow.workTree,
		"GIT_OBJECT_DIRECTORY="+shadow.objectDir,
		"GIT_INDEX_FILE="+shadow.indexFile,
	)
	if shadow.alternates != "" {
		cmd.Env = append(cmd.Env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+shadow.alternates)
	}
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("worktreeid: git %s: %w", subcommand, err)
	}
	return output, nil
}

type isolatedGitShadow struct {
	gitDir       string
	workTree     string
	objectDir    string
	indexFile    string
	alternates   string
	objectFormat string
}

// createIsolatedGitShadow builds an ephemeral, daemon-owned private GIT_DIR
// containing only a minimal safe config (repository format/objectFormat/case
// sensitivity, zero filters/hooks/textconv/ext-diff) and an empty
// info/attributes file. Because Git's bootstrap_attr_stack reads
// $GIT_DIR/info/attributes and $GIT_DIR/config independently of --attr-source,
// pinning GIT_DIR to this private shadow eliminates mutable local attribute
// and config inputs completely.
func createIsolatedGitShadow(ctx context.Context, dir string) (isolatedGitShadow, func(), error) {
	discovered, err := discover(ctx, dir)
	if err != nil {
		return isolatedGitShadow{}, nil, err
	}
	toplevel, err := filepath.EvalSymlinks(discovered[0])
	if err != nil {
		return isolatedGitShadow{}, nil, fmt.Errorf("%w: resolve top level %s: %v", ErrNotRepository, discovered[0], err)
	}
	gitDir, err := filepath.EvalSymlinks(discovered[1])
	if err != nil {
		return isolatedGitShadow{}, nil, fmt.Errorf("%w: resolve git dir %s: %v", ErrNotRepository, discovered[1], err)
	}
	commonDir, err := filepath.EvalSymlinks(discovered[2])
	if err != nil {
		return isolatedGitShadow{}, nil, fmt.Errorf("%w: resolve common dir %s: %v", ErrNotRepository, discovered[2], err)
	}
	if !withinDir(commonDir, gitDir) {
		return isolatedGitShadow{}, nil, fmt.Errorf("%w: git dir %s is outside common dir %s", ErrNotRepository, gitDir, commonDir)
	}

	formatOut, err := newGitCommand(ctx, dir, "rev-parse", "--show-object-format").Output()
	if err != nil {
		return isolatedGitShadow{}, nil, fmt.Errorf("worktreeid: inspect object format: %w", err)
	}
	objectFormat := strings.TrimSpace(string(formatOut))
	if objectFormat != "sha1" && objectFormat != "sha256" {
		return isolatedGitShadow{}, nil, fmt.Errorf("worktreeid: unsupported git object format %q", objectFormat)
	}

	headSpec, err := resolveShadowHead(ctx, dir)
	if err != nil {
		return isolatedGitShadow{}, nil, err
	}

	shadowDir, err := os.MkdirTemp("", "symmetry-gitshadow-*")
	if err != nil {
		return isolatedGitShadow{}, nil, fmt.Errorf("worktreeid: create isolated git dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(shadowDir) }

	if err := os.MkdirAll(filepath.Join(shadowDir, "info"), 0o700); err != nil {
		cleanup()
		return isolatedGitShadow{}, nil, err
	}
	if err := os.MkdirAll(filepath.Join(shadowDir, "refs"), 0o700); err != nil {
		cleanup()
		return isolatedGitShadow{}, nil, err
	}
	var cfg bytes.Buffer
	if objectFormat == "sha256" {
		cfg.WriteString("[core]\n\trepositoryformatversion = 1\n\tbare = false\n")
	} else {
		cfg.WriteString("[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	}
	if fileModeVal, ok, err := readGitBoolConfig(ctx, dir, "core.filemode"); err != nil {
		cleanup()
		return isolatedGitShadow{}, nil, err
	} else if ok {
		cfg.WriteString("\tfilemode = " + fileModeVal + "\n")
	}
	if ignoreCaseVal, ok, err := readGitBoolConfig(ctx, dir, "core.ignorecase"); err != nil {
		cleanup()
		return isolatedGitShadow{}, nil, err
	} else if ok {
		cfg.WriteString("\tignorecase = " + ignoreCaseVal + "\n")
	}
	if objectFormat == "sha256" {
		cfg.WriteString("[extensions]\n\tobjectformat = sha256\n")
	}
	if err := os.WriteFile(filepath.Join(shadowDir, "config"), cfg.Bytes(), 0o600); err != nil {
		cleanup()
		return isolatedGitShadow{}, nil, err
	}
	if err := os.WriteFile(filepath.Join(shadowDir, "info", "attributes"), nil, 0o600); err != nil {
		cleanup()
		return isolatedGitShadow{}, nil, err
	}
	if excludeBytes, err := os.ReadFile(filepath.Join(commonDir, "info", "exclude")); err == nil {
		if err := os.WriteFile(filepath.Join(shadowDir, "info", "exclude"), excludeBytes, 0o600); err != nil {
			cleanup()
			return isolatedGitShadow{}, nil, err
		}
	}
	if err := os.WriteFile(filepath.Join(shadowDir, "HEAD"), []byte(headSpec), 0o600); err != nil {
		cleanup()
		return isolatedGitShadow{}, nil, err
	}

	return isolatedGitShadow{
		gitDir:       shadowDir,
		workTree:     toplevel,
		objectDir:    filepath.Join(commonDir, "objects"),
		indexFile:    filepath.Join(gitDir, "index"),
		objectFormat: objectFormat,
	}, cleanup, nil
}

// resolveShadowHead resolves HEAD strictly from ref state without peeling
// objects (avoiding promisor lazy fetches against live remotes) and
// distinguishes a genuine unborn symbolic branch from repository/ref errors.
func resolveShadowHead(ctx context.Context, dir string) (string, error) {
	// 1. Try direct ref resolution without ^{commit} peeling.
	out, err := newGitCommand(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD").Output()
	if err == nil {
		oid := strings.TrimSpace(string(out))
		if oid != "" {
			return oid + "\n", nil
		}
	}
	// 2. If HEAD did not resolve to an OID, verify it is genuinely an unborn
	// symbolic ref rather than a corrupt/unreadable repository.
	symOut, symErr := newGitCommand(ctx, dir, "symbolic-ref", "--quiet", "HEAD").Output()
	if symErr != nil {
		return "", fmt.Errorf("worktreeid: resolve HEAD: %w", err)
	}
	symRef := strings.TrimSpace(string(symOut))
	if !strings.HasPrefix(symRef, "refs/heads/") || len(symRef) == len("refs/heads/") {
		return "", fmt.Errorf("worktreeid: invalid symbolic HEAD branch %q", symRef)
	}
	// Confirm the target branch genuinely does not exist yet using
	// `git show-ref --exists`:
	//   - exit 0: ref exists (yet rev-parse HEAD failed -> error)
	//   - exit 2: ref strictly does not exist (genuine unborn branch)
	//   - exit 1 (or any other error): ref lookup/backend error (e.g. ENOTDIR
	//     file/dir conflict or unreadable ref) -> reject!
	checkErr := newGitCommand(ctx, dir, "show-ref", "--exists", symRef).Run()
	if checkErr == nil {
		// Target ref exists yet rev-parse HEAD failed: treat as error.
		return "", fmt.Errorf("worktreeid: resolve HEAD (%s): %w", symRef, err)
	}
	var exit *exec.ExitError
	if errors.As(checkErr, &exit) && exit.ExitCode() == 2 {
		return "ref: " + symRef + "\n", nil
	}
	return "", fmt.Errorf("worktreeid: verify unborn HEAD %s: %w", symRef, checkErr)
}

// readGitBoolConfig reads a validated boolean Git config key (returning ok=false
// when unset so Git preserves its own platform default).
func readGitBoolConfig(ctx context.Context, dir, key string) (string, bool, error) {
	out, err := newGitCommand(ctx, dir, "config", "--bool", "--get", key).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("worktreeid: read git config %s: %w", key, err)
	}
	val := strings.TrimSpace(string(out))
	if val != "true" && val != "false" {
		return "", false, fmt.Errorf("worktreeid: invalid boolean value %q for %s", val, key)
	}
	return val, true, nil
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
// GIT_OPTIONAL_LOCKS=0, GIT_NO_LAZY_FETCH=1, GIT_CONFIG_NOSYSTEM=1,
// GIT_ATTR_NOSYSTEM=1, and GIT_CONFIG_GLOBAL=devnull so metadata reads cannot
// trigger promisor fetches or be redirected/injected via environment config or
// system attributes.
func readOnlyGitEnv(base []string) []string {
	environment := make([]string, 0, len(base)+6)
	for _, entry := range base {
		key := strings.ToUpper(environmentKey(entry))
		if strings.HasPrefix(key, "GIT_") || key == "GIT_CONFIG" {
			continue
		}
		environment = append(environment, entry)
	}
	return append(environment,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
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

// ReadOnlyGitHead reports the display commit OID and branch for an already
// resolved worktree without executing repository configuration: the OID comes
// from the isolated read-only shadow, and the branch is parsed from the real
// `<git-dir>/HEAD` ref file. A detached HEAD reports an empty branch and an
// unborn HEAD reports an empty OID.
func ReadOnlyGitHead(ctx context.Context, identity Identity) (string, string, error) {
	if strings.TrimSpace(identity.GitDir) == "" || strings.TrimSpace(identity.Toplevel) == "" {
		return "", "", fmt.Errorf("%w: unresolved worktree identity", ErrInvalidArgument)
	}

	head := ""
	if output, err := runReadOnlyGitNoFilters(ctx, identity.Toplevel, "rev-parse", "--verify", "HEAD"); err == nil {
		head = strings.TrimSpace(string(output))
	}

	raw, err := os.ReadFile(filepath.Join(identity.GitDir, "HEAD"))
	if err != nil {
		return "", "", fmt.Errorf("worktreeid: read HEAD: %w", ErrNotRepository)
	}
	branch, err := headBranch(strings.TrimSpace(string(raw)))
	if err != nil {
		return "", "", err
	}
	return head, branch, nil
}

func headBranch(headFile string) (string, error) {
	if strings.HasPrefix(headFile, "ref: ") {
		ref := strings.TrimPrefix(headFile, "ref: ")
		if !strings.HasPrefix(ref, "refs/heads/") || len(ref) == len("refs/heads/") {
			return "", nil
		}
		name := strings.TrimPrefix(ref, "refs/heads/")
		if strings.ContainsAny(name, "\x00\n\r") || strings.Contains(name, "..") || strings.HasPrefix(name, "-") {
			return "", fmt.Errorf("%w: unsafe HEAD branch %q", ErrNotRepository, name)
		}
		return name, nil
	}
	if len(headFile) == 40 || len(headFile) == 64 {
		if _, err := hex.DecodeString(headFile); err == nil {
			return "", nil
		}
	}
	return "", fmt.Errorf("%w: unrecognized HEAD content", ErrNotRepository)
}
