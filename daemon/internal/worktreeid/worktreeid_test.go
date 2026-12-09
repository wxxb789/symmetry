package worktreeid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	command.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, output)
	}
	return string(output)
}

func createRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "config", "user.email", "worker@example.test")
	runGit(t, repo, "config", "user.name", "Worker")
	runGit(t, repo, "config", "commit.gpgsign", "false")
	writeFile(t, filepath.Join(repo, "README.md"), "initial\n")
	runGit(t, repo, "add", "README.md")
	runGit(t, repo, "commit", "-m", "initial")
	return repo
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
}

func TestResolveAliasesShareOneWorktreeID(t *testing.T) {
	repo := createRepo(t)
	root, err := Resolve(context.Background(), repo)
	if err != nil {
		t.Fatalf("Resolve(root) error = %v", err)
	}
	if root.WorktreeID == "" || root.GitDirFSID == "" || root.ToplevelFSID == "" {
		t.Fatalf("Resolve(root) = %+v, want complete identity", root)
	}
	wantPrefix := "posix:"
	if runtime.GOOS == "windows" {
		wantPrefix = "win:"
	}
	if !strings.HasPrefix(root.GitDirFSID, wantPrefix) || !strings.HasPrefix(root.ToplevelFSID, wantPrefix) {
		t.Fatalf("filesystem identities = %q/%q, want %q prefix", root.GitDirFSID, root.ToplevelFSID, wantPrefix)
	}

	subdirectory := filepath.Join(repo, "nested", "deeper")
	if err := os.MkdirAll(subdirectory, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	fromSubdir, err := Resolve(context.Background(), subdirectory)
	if err != nil {
		t.Fatalf("Resolve(subdir) error = %v", err)
	}
	if fromSubdir.WorktreeID != root.WorktreeID {
		t.Fatalf("subdirectory WorktreeID = %s, root = %s", fromSubdir.WorktreeID, root.WorktreeID)
	}
	if fromSubdir.GitDirFSID != root.GitDirFSID || fromSubdir.ToplevelFSID != root.ToplevelFSID {
		t.Fatalf("subdirectory identities = %+v, root = %+v", fromSubdir, root)
	}

	alias := createDirectoryAlias(t, repo)
	if alias != "" {
		fromAlias, err := Resolve(context.Background(), alias)
		if err != nil {
			t.Fatalf("Resolve(alias) error = %v", err)
		}
		if fromAlias.WorktreeID != root.WorktreeID {
			t.Fatalf("alias WorktreeID = %s, root = %s", fromAlias.WorktreeID, root.WorktreeID)
		}
	}
}

func TestResolveLinkedWorktreeIsDistinct(t *testing.T) {
	repo := createRepo(t)
	root, err := Resolve(context.Background(), repo)
	if err != nil {
		t.Fatalf("Resolve(root) error = %v", err)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	runGit(t, repo, "worktree", "add", "-b", "side", linked)
	side, err := Resolve(context.Background(), linked)
	if err != nil {
		t.Fatalf("Resolve(linked) error = %v", err)
	}
	if side.WorktreeID == root.WorktreeID {
		t.Fatalf("linked WorktreeID = %s, want a distinct identity", side.WorktreeID)
	}
	if side.GitDirFSID == root.GitDirFSID {
		t.Fatalf("linked git dir identity = %s, want a distinct git dir", side.GitDirFSID)
	}
	if side.Toplevel == root.Toplevel {
		t.Fatalf("linked top level = %s, want the linked checkout", side.Toplevel)
	}
}

func TestResolveFailsClosed(t *testing.T) {
	nonRepository := t.TempDir()
	writeFile(t, filepath.Join(nonRepository, "plain.txt"), "not a repo\n")
	if _, err := Resolve(context.Background(), nonRepository); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("Resolve(non-repo) error = %v, want ErrNotRepository", err)
	}
	if _, err := Resolve(context.Background(), filepath.Join(nonRepository, "missing")); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("Resolve(missing) error = %v, want ErrNotRepository", err)
	}
	file := filepath.Join(nonRepository, "plain.txt")
	if _, err := Resolve(context.Background(), file); !errors.Is(err, ErrNotRepository) {
		t.Fatalf("Resolve(file) error = %v, want ErrNotRepository", err)
	}
	if _, err := Resolve(nil, nonRepository); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Resolve(nil ctx) error = %v, want ErrInvalidArgument", err)
	}
	if _, err := Resolve(context.Background(), "  "); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Resolve(empty) error = %v, want ErrInvalidArgument", err)
	}
}

func TestDeriveWorktreeIDBindsBothIdentities(t *testing.T) {
	sum := sha256.Sum256([]byte("posix:1:2\x00posix:3:4"))
	want := hex.EncodeToString(sum[:])
	if got := DeriveWorktreeID("posix:1:2", "posix:3:4"); got != want {
		t.Fatalf("DeriveWorktreeID() = %s, want %s", got, want)
	}
	if DeriveWorktreeID("posix:1:2", "posix:3:4") == DeriveWorktreeID("posix:1:2", "posix:3:5") {
		t.Fatal("DeriveWorktreeID() collided on different top-level identities")
	}
}

func TestReadOnlyGitCommands(t *testing.T) {
	repo := createRepo(t)
	writeFile(t, filepath.Join(repo, "README.md"), "changed\n")
	writeFile(t, filepath.Join(repo, "new.txt"), "new\n")

	status, err := ReadOnlyGitStatus(context.Background(), repo)
	if err != nil {
		t.Fatalf("ReadOnlyGitStatus() error = %v", err)
	}
	if !strings.Contains(string(status), "README.md") || !strings.Contains(string(status), "new.txt") {
		t.Fatalf("status = %q, want both changes", status)
	}
	diff, err := ReadOnlyGitDiff(context.Background(), repo)
	if err != nil {
		t.Fatalf("ReadOnlyGitDiff() error = %v", err)
	}
	if !strings.Contains(string(diff), "-initial") || !strings.Contains(string(diff), "+changed") {
		t.Fatalf("diff = %q, want the working tree change", diff)
	}
	if _, err := ReadOnlyGitStatus(nil, repo); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ReadOnlyGitStatus(nil) error = %v, want ErrInvalidArgument", err)
	}
}

func TestReadOnlyGitEnvOverridesOptionalLocks(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"GIT_OPTIONAL_LOCKS=1",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_OPTIONAL_LOCKS=true",
		"GIT_DIR=/elsewhere/.git",
		"GIT_WORK_TREE=/elsewhere",
		"GIT_INDEX_FILE=/elsewhere/index",
		"git_common_dir=/elsewhere",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.worktree",
		"GIT_CONFIG_VALUE_0=/elsewhere",
		"GIT_CONFIG_PARAMETERS='core.worktree=/elsewhere'",
		"GIT_CONFIG_GLOBAL=/elsewhere/gitconfig",
		"GIT_CONFIG_SYSTEM=/elsewhere/system",
		"HOME=/home/test",
	}
	environment := readOnlyGitEnv(base)
	count := 0
	for _, entry := range environment {
		if strings.EqualFold(environmentKey(entry), "GIT_OPTIONAL_LOCKS") {
			count++
			if entry != "GIT_OPTIONAL_LOCKS=0" {
				t.Fatalf("entry = %q, want GIT_OPTIONAL_LOCKS=0", entry)
			}
		}
		switch strings.ToUpper(environmentKey(entry)) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
			"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
			"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_SYSTEM":
			t.Fatalf("inherited repository override %q was not stripped", entry)
		}
	}
	if count != 1 {
		t.Fatalf("GIT_OPTIONAL_LOCKS entries = %d, want 1", count)
	}
	command := newGitCommand(context.Background(), ".", "status")
	if command.Dir != "." {
		t.Fatalf("command.Dir = %q, want .", command.Dir)
	}
	joined := strings.Join(command.Args, "\x00")
	for _, required := range []string{"--no-optional-locks", "core.fsmonitor=false", "diff.textconv=false"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("git argv = %v, want %q", command.Args, required)
		}
	}
	if _, err := ReadOnlyGitStatus(context.Background(), ""); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ReadOnlyGitStatus(empty dir) error = %v, want ErrInvalidArgument", err)
	}
}

// TestGitIsolationBlocksEnvInjectionAndExecutableFilters covers P2-6:
// GIT_CONFIG_COUNT/KEY/VALUE injection cannot redirect Resolve to another repo,
// and configured clean/smudge/process filters are refused without invoking any
// helper command.
func TestGitIsolationBlocksEnvInjectionAndExecutableFilters(t *testing.T) {
	repoA := createRepo(t)
	repoB := createRepo(t)
	wantA, err := Resolve(context.Background(), repoA)
	if err != nil {
		t.Fatalf("Resolve(repoA) error = %v", err)
	}

	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.worktree")
	t.Setenv("GIT_CONFIG_VALUE_0", repoB)
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.worktree="+repoB+"'")
	gotA, err := Resolve(context.Background(), repoA)
	if err != nil {
		t.Fatalf("Resolve(repoA with injected GIT_CONFIG_*) error = %v", err)
	}
	if gotA.WorktreeID != wantA.WorktreeID || gotA.Toplevel != wantA.Toplevel {
		t.Fatalf("GIT_CONFIG_* redirected Resolve: got %+v, want %+v", gotA, wantA)
	}

	// Configure a malicious clean filter in repoA that would create a sentinel file if run.
	sentinel := filepath.Join(t.TempDir(), "filter-ran.txt")
	var filterCmd string
	if runtime.GOOS == "windows" {
		filterCmd = `cmd /c echo pwned > "` + sentinel + `" && type`
	} else {
		filterCmd = `sh -c 'echo pwned > "` + sentinel + `"; cat'`
	}
	writeFile(t, filepath.Join(repoA, ".gitattributes"), "README.md filter=evil\n")
	runGit(t, repoA, "config", "filter.evil.clean", filterCmd)
	writeFile(t, filepath.Join(repoA, "README.md"), "modified content\n")

	if _, err := ReadOnlyGitDiff(context.Background(), repoA); !errors.Is(err, ErrUnsafeGitConfig) {
		t.Fatalf("ReadOnlyGitDiff(evil filter) error = %v, want ErrUnsafeGitConfig", err)
	}
	if _, err := ReadOnlyGitStatus(context.Background(), repoA); !errors.Is(err, ErrUnsafeGitConfig) {
		t.Fatalf("ReadOnlyGitStatus(evil filter) error = %v, want ErrUnsafeGitConfig", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("malicious git filter helper was executed: sentinel %s exists", sentinel)
	}
}

// TestGitIsolationSkipsDirtySubmoduleFilterExecution covers R3 P2-3:
// a dirty submodule with its own local clean filter must not execute its filter
// when ReadOnlyGitStatus or ReadOnlyGitDiff runs on the outer repo.
func TestGitIsolationSkipsDirtySubmoduleFilterExecution(t *testing.T) {
	outer := createRepo(t)
	subSource := createRepo(t)
	writeFile(t, filepath.Join(subSource, ".gitattributes"), "README.md filter=subevil\n")
	runGit(t, subSource, "add", ".gitattributes")
	runGit(t, subSource, "commit", "-m", "add sub attributes")

	runGit(t, outer, "-c", "protocol.file.allow=always", "submodule", "add", subSource, "submod")
	runGit(t, outer, "commit", "-m", "add submodule")

	sentinel := filepath.Join(t.TempDir(), "sub-filter-ran.txt")
	var filterCmd string
	if runtime.GOOS == "windows" {
		filterCmd = `cmd /c echo pwned > "` + sentinel + `" && type`
	} else {
		filterCmd = `sh -c 'echo pwned > "` + sentinel + `"; cat'`
	}
	subDir := filepath.Join(outer, "submod")
	runGit(t, subDir, "config", "filter.subevil.clean", filterCmd)
	writeFile(t, filepath.Join(subDir, "README.md"), "dirty submodule content\n")

	if _, err := ReadOnlyGitStatus(context.Background(), outer); err != nil {
		t.Fatalf("ReadOnlyGitStatus(outer with dirty submodule) error = %v", err)
	}
	if _, err := ReadOnlyGitDiff(context.Background(), outer); err != nil {
		t.Fatalf("ReadOnlyGitDiff(outer with dirty submodule) error = %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("submodule clean filter executed during outer status/diff: sentinel %s exists", sentinel)
	}
}

// TestRunReadOnlyGitNoFiltersNeutralizesFilterWithoutPreflight proves that even
// if a local filter is added after preflight (TOCTOU), the status/diff command
// itself disables worktree attributes and filter drivers so no helper executes.
func TestRunReadOnlyGitNoFiltersNeutralizesFilterWithoutPreflight(t *testing.T) {
	repo := createRepo(t)
	sentinel := filepath.Join(t.TempDir(), "toctou-filter-ran.txt")
	var filterCmd string
	if runtime.GOOS == "windows" {
		filterCmd = `cmd /c echo pwned > "` + sentinel + `" && type`
	} else {
		filterCmd = `sh -c 'echo pwned > "` + sentinel + `"; cat'`
	}
	writeFile(t, filepath.Join(repo, ".gitattributes"), "README.md filter=late\n")
	runGit(t, repo, "config", "filter.late.clean", filterCmd)
	writeFile(t, filepath.Join(repo, "README.md"), "changed after preflight\n")

	if _, err := runReadOnlyGitNoFilters(context.Background(), repo, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=all"); err != nil {
		t.Fatalf("runReadOnlyGitNoFilters(status) error = %v", err)
	}
	if _, err := runReadOnlyGitNoFilters(context.Background(), repo, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=all"); err != nil {
		t.Fatalf("runReadOnlyGitNoFilters(diff) error = %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("TOCTOU filter helper executed despite command-level overrides: sentinel %s exists", sentinel)
	}
}

// TestGitIsolationBlocksInfoAttributesAndLateLocalDriver covers R4 P2-3:
// even if a driver is declared ONLY in $GIT_DIR/info/attributes (which Git
// loads independently of --attr-source) and configured in local .git/config
// without running preflight, runReadOnlyGitNoFilters isolates Git into a
// daemon-owned shadow GIT_DIR with empty info/attributes and safe config so no
// filter executes, AND GIT_ATTR_NOSYSTEM=1 is always set.
func TestGitIsolationBlocksInfoAttributesAndLateLocalDriver(t *testing.T) {
	repo := createRepo(t)
	sentinel := filepath.Join(t.TempDir(), "info-attr-filter-ran.txt")
	var filterCmd string
	if runtime.GOOS == "windows" {
		filterCmd = `cmd /c echo pwned > "` + sentinel + `" && type`
	} else {
		filterCmd = `sh -c 'echo pwned > "` + sentinel + `"; cat'`
	}
	infoAttr := filepath.Join(repo, ".git", "info", "attributes")
	if err := os.MkdirAll(filepath.Dir(infoAttr), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	writeFile(t, infoAttr, "README.md filter=infodriver\n")
	runGit(t, repo, "config", "filter.infodriver.clean", filterCmd)
	writeFile(t, filepath.Join(repo, "README.md"), "modified with info attr\n")

	status, err := runReadOnlyGitNoFilters(context.Background(), repo, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=all")
	if err != nil {
		t.Fatalf("runReadOnlyGitNoFilters(status) error = %v", err)
	}
	if !strings.Contains(string(status), "README.md") {
		t.Fatalf("status = %q, want README.md change", status)
	}
	diff, err := runReadOnlyGitNoFilters(context.Background(), repo, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=all")
	if err != nil {
		t.Fatalf("runReadOnlyGitNoFilters(diff) error = %v", err)
	}
	if !strings.Contains(string(diff), "+modified with info attr") {
		t.Fatalf("diff = %q, want working tree change", diff)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("info/attributes filter executed despite isolated shadow GIT_DIR: sentinel %s exists", sentinel)
	}

	// Verify GIT_ATTR_NOSYSTEM=1 is set in readOnlyGitEnv.
	env := readOnlyGitEnv([]string{"GIT_ATTR_NOSYSTEM=0"})
	foundAttrNoSystem := false
	for _, kv := range env {
		if kv == "GIT_ATTR_NOSYSTEM=1" {
			foundAttrNoSystem = true
		}
	}
	if !foundAttrNoSystem {
		t.Fatalf("readOnlyGitEnv missing GIT_ATTR_NOSYSTEM=1: %v", env)
	}
}

// TestGitShadowNoLazyFetchUnbornAndFileMode covers R5 P2-3 & P2-4:
//  1. readOnlyGitEnv explicitly pins GIT_NO_LAZY_FETCH=1 so metadata reads
//     cannot trigger promisor fetches against live remotes.
//  2. Unborn branches succeed in ReadOnlyGitStatus/ReadOnlyGitDiff while
//     corrupt/unreadable HEAD fails closed rather than silently pretending the
//     branch is unborn.
//  3. Shadow config preserves validated core.filemode instead of forcing false,
//     and on POSIX detects executable-bit-only edits when core.filemode=true.
func TestGitShadowNoLazyFetchUnbornAndFileMode(t *testing.T) {
	// 1. GIT_NO_LAZY_FETCH=1 is pinned even if caller passes 0.
	env := readOnlyGitEnv([]string{"GIT_NO_LAZY_FETCH=0"})
	foundNoLazyFetch := false
	for _, kv := range env {
		if kv == "GIT_NO_LAZY_FETCH=1" {
			foundNoLazyFetch = true
		}
	}
	if !foundNoLazyFetch {
		t.Fatalf("readOnlyGitEnv missing GIT_NO_LAZY_FETCH=1: %v", env)
	}

	// 2. Genuine unborn branch works in ReadOnlyGitStatus.
	unborn := t.TempDir()
	runGit(t, unborn, "init", "-b", "main")
	writeFile(t, filepath.Join(unborn, "draft.txt"), "hello\n")
	status, err := ReadOnlyGitStatus(context.Background(), unborn)
	if err != nil {
		t.Fatalf("ReadOnlyGitStatus(unborn) error = %v", err)
	}
	if !strings.Contains(string(status), "draft.txt") {
		t.Fatalf("unborn status = %q, want draft.txt", status)
	}

	// 3. Corrupt HEAD pointing at a non-existent detached/invalid value fails closed
	// (does NOT silently degrade to unborn).
	corrupt := createRepo(t)
	if err := os.WriteFile(filepath.Join(corrupt, ".git", "HEAD"), []byte("not-a-valid-ref-or-oid\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(corrupt HEAD) error = %v", err)
	}
	if _, err := resolveShadowHead(context.Background(), corrupt); err == nil {
		t.Fatal("resolveShadowHead(corrupt HEAD) succeeded, want error")
	}

	// 3b. Symbolic HEAD pointing at a branch whose ref lookup fails (exit 1
	// from `git show-ref --exists`, e.g. ENOTDIR because parent component
	// refs/heads/conflict is a regular file) MUST fail closed rather than
	// reporting an unborn branch.
	refConflict := createRepo(t)
	runGit(t, refConflict, "branch", "conflict")
	if err := os.WriteFile(filepath.Join(refConflict, ".git", "HEAD"), []byte("ref: refs/heads/conflict/sub\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(conflicting symbolic HEAD) error = %v", err)
	}
	if _, err := resolveShadowHead(context.Background(), refConflict); err == nil {
		t.Fatal("resolveShadowHead(symbolic target ref-lookup error) succeeded, want error")
	}

	// 3c. Symbolic HEAD pointing outside refs/heads/ (non-branch target) MUST fail closed.
	nonBranch := t.TempDir()
	runGit(t, nonBranch, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(nonBranch, ".git", "HEAD"), []byte("ref: refs/tags/not-a-branch\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(non-branch HEAD) error = %v", err)
	}
	if _, err := resolveShadowHead(context.Background(), nonBranch); err == nil {
		t.Fatal("resolveShadowHead(non-branch symbolic HEAD) succeeded, want error")
	}

	// 4. Shadow config copies validated core.filemode rather than hardcoding false.
	repo := createRepo(t)
	runGit(t, repo, "config", "core.filemode", "true")
	shadow, cleanup, err := createIsolatedGitShadow(context.Background(), repo)
	if err != nil {
		t.Fatalf("createIsolatedGitShadow(filemode=true) error = %v", err)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(shadow.gitDir, "config"))
	cleanup()
	if err != nil {
		t.Fatalf("ReadFile(shadow config) error = %v", err)
	}
	if !strings.Contains(string(cfgBytes), "filemode = true") {
		t.Fatalf("shadow config omitted core.filemode=true:\n%s", cfgBytes)
	}

	// On non-Windows (POSIX), verify an executable-bit-only chmod +x edit is
	// reported by both ReadOnlyGitStatus and ReadOnlyGitDiff when filemode=true.
	if runtime.GOOS != "windows" {
		scriptPath := filepath.Join(repo, "run.sh")
		writeFile(t, scriptPath, "#!/bin/sh\necho ok\n")
		runGit(t, repo, "add", "run.sh")
		runGit(t, repo, "commit", "-m", "add script")
		if err := os.Chmod(scriptPath, 0o755); err != nil {
			t.Fatalf("Chmod(0755) error = %v", err)
		}
		modeStatus, err := ReadOnlyGitStatus(context.Background(), repo)
		if err != nil {
			t.Fatalf("ReadOnlyGitStatus(mode-only edit) error = %v", err)
		}
		if !strings.Contains(string(modeStatus), "run.sh") {
			t.Fatalf("ReadOnlyGitStatus hid executable-bit-only edit: %q", modeStatus)
		}
		modeDiff, err := ReadOnlyGitDiff(context.Background(), repo)
		if err != nil {
			t.Fatalf("ReadOnlyGitDiff(mode-only edit) error = %v", err)
		}
		if !strings.Contains(string(modeDiff), "new mode 100755") {
			t.Fatalf("ReadOnlyGitDiff hid executable-bit-only edit: %q", modeDiff)
		}
	}
}

func createDirectoryAlias(t *testing.T, target string) string {
	t.Helper()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(target, alias); err == nil {
		return alias
	}
	if runtime.GOOS == "windows" {
		command := exec.Command("cmd", "/c", "mklink", "/J", alias, target)
		if output, err := command.CombinedOutput(); err == nil {
			return alias
		} else {
			t.Logf("directory symlink and junction unsupported: %v %s", err, output)
		}
	}
	t.Log("directory symlink unsupported; alias coverage skipped")
	return ""
}

func TestReadOnlyGitHeadReportsBranchAndDetachedState(t *testing.T) {
	repo := createRepo(t)
	identity, err := Resolve(context.Background(), repo)
	if err != nil {
		t.Fatalf("Resolve error = %v", err)
	}

	head, branch, err := ReadOnlyGitHead(context.Background(), identity)
	if err != nil {
		t.Fatalf("ReadOnlyGitHead error = %v", err)
	}
	if branch != "main" {
		t.Fatalf("branch = %q, want main", branch)
	}
	if want := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD")); head != want {
		t.Fatalf("head = %q, want %q", head, want)
	}

	runGit(t, repo, "checkout", "--detach", "HEAD")
	head, branch, err = ReadOnlyGitHead(context.Background(), identity)
	if err != nil {
		t.Fatalf("detached ReadOnlyGitHead error = %v", err)
	}
	if head == "" || branch != "" {
		t.Fatalf("detached head/branch = %q/%q", head, branch)
	}
}

func TestReadOnlyGitHeadHandlesUnbornRepository(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	identity, err := Resolve(context.Background(), repo)
	if err != nil {
		t.Fatalf("Resolve error = %v", err)
	}

	head, branch, err := ReadOnlyGitHead(context.Background(), identity)
	if err != nil {
		t.Fatalf("unborn ReadOnlyGitHead error = %v", err)
	}
	if head != "" || branch != "main" {
		t.Fatalf("unborn head/branch = %q/%q", head, branch)
	}
}

func TestReadOnlyGitHeadRejectsUnresolvedIdentity(t *testing.T) {
	if _, _, err := ReadOnlyGitHead(context.Background(), Identity{}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("unresolved identity error = %v, want ErrInvalidArgument", err)
	}
}
