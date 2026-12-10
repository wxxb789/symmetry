package gdd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Checkpoint adopts ONLY the explicitly consented deliverable paths from dir into
// one checkpoint commit on a fresh branch without overwriting an existing branch
// or absorbing unrelated staged/untracked files.
func Checkpoint(ctx context.Context, runner Runner, dir, branch, message string, consentedPaths []string) (string, error) {
	if err := ValidateBranch(branch); err != nil {
		return "", err
	}
	if len(consentedPaths) == 0 {
		return "", errors.New("gdd: checkpoint requires at least one consented deliverable path")
	}
	if message == "" {
		message = "symmetry: GDD checkpoint"
	}

	cleaned := make([]string, 0, len(consentedPaths))
	seen := make(map[string]struct{}, len(consentedPaths))
	for _, raw := range consentedPaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsAny(trimmed, "*?[]") || strings.HasPrefix(trimmed, ":(") || strings.HasPrefix(trimmed, ":") {
			return "", fmt.Errorf("gdd: pathspec magic/glob not allowed in checkpoint path %q", raw)
		}
		p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") || filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
			return "", fmt.Errorf("gdd: invalid checkpoint path %q", raw)
		}
		absPath := filepath.Join(dir, filepath.FromSlash(p))
		info, err := os.Lstat(absPath)
		if err != nil {
			return "", fmt.Errorf("gdd: consented checkpoint path %q not accessible: %w", p, err)
		}
		if info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", fmt.Errorf("gdd: consented checkpoint path %q must be a regular file", p)
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		cleaned = append(cleaned, p)
	}
	slices.Sort(cleaned)

	// Never overwrite a pre-existing branch (no `checkout -B`).
	if _, err := runner.Run(ctx, dir, "git", "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		return "", fmt.Errorf("%w: %s", ErrBranchExists, branch)
	}

	// Reject pre-existing staged changes outside the consented set so unrelated staged
	// work is never silently absorbed into the frozen checkpoint commit.
	// P1-03: Use the exact same NUL-delimited unquoted path parser (`core.quotepath=false`, `-z`)
	// at the pre-check boundary as on post-commit `diff-tree` so already-staged Unicode/spaced
	// consented paths are never falsely rejected.
	stagedOut, err := runner.Run(ctx, dir, "git", "-c", "core.quotepath=false", "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return "", err
	}
	consentedSet := make(map[string]struct{}, len(cleaned))
	for _, p := range cleaned {
		consentedSet[p] = struct{}{}
	}
	for _, stagedPath := range parseGitNulPaths(stagedOut) {
		if _, ok := consentedSet[stagedPath]; !ok {
			return "", fmt.Errorf("gdd: unrelated staged path %q is outside consented deliverables", stagedPath)
		}
	}

	if _, err := runner.Run(ctx, dir, "git", "checkout", "-b", branch); err != nil {
		return "", err
	}

	addArgs := append([]string{"--literal-pathspecs", "add", "--"}, cleaned...)
	if _, err := runner.Run(ctx, dir, "git", addArgs...); err != nil {
		return "", err
	}

	// Commit only the consented paths (`--only` + `--literal-pathspecs` guarantees no
	// glob expansion or other index entries slip in).
	stagedAfter, err := runner.Run(ctx, dir, "git", "diff", "--cached", "--name-only", "--")
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(stagedAfter)) > 0 {
		commitArgs := []string{
			"--literal-pathspecs",
			"-c", "user.name=Symmetry",
			"-c", "user.email=symmetry@localhost",
			"commit", "--only", "-m", message, "--",
		}
		commitArgs = append(commitArgs, cleaned...)
		if _, err := runner.Run(ctx, dir, "git", commitArgs...); err != nil {
			return "", err
		}
	}

	// Verify HEAD is a valid commit OID and the committed diff-tree equals the EXACT
	// consented file set using NUL-delimited, unquoted output (`-z`, `core.quotepath=false`)
	// so filenames with spaces, quotes, or Unicode are NEVER misparsed or falsely rejected (P1-03).
	head, err := runner.Run(ctx, dir, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	oid := trimOutput(head)
	if err := ValidateOID(oid); err != nil {
		return "", fmt.Errorf("gdd: checkpoint head is not a commit: %w", err)
	}
	if len(bytes.TrimSpace(stagedAfter)) > 0 {
		diffOut, err := runner.Run(ctx, dir, "git", "-c", "core.quotepath=false", "diff-tree", "-z", "--no-commit-id", "--name-only", "-r", oid)
		if err != nil {
			return "", fmt.Errorf("gdd: verify committed tree: %w", err)
		}
		committed := parseGitNulPaths(diffOut)
		slices.Sort(committed)
		if !slices.Equal(committed, cleaned) {
			return "", fmt.Errorf("gdd: committed file set %v does not match consented set %v", committed, cleaned)
		}
	}
	return oid, nil
}

// parseGitNulPaths decodes NUL-delimited literal paths from `git -c core.quotepath=false ... -z`.
func parseGitNulPaths(out []byte) []string {
	var paths []string
	for _, rawPath := range bytes.Split(out, []byte{0}) {
		if len(rawPath) > 0 {
			paths = append(paths, string(rawPath))
		}
	}
	return paths
}

// Checkout is a disposable read-only materialization of one subject commit.
type Checkout struct {
	Path               string
	ScratchDir         string
	ownerRoot          string
	runner             Runner
	sourceDir          string
	subjectOID         string
	readOnly           bool
	registeredWorktree bool
	treeDigest         string
}

// Materialize reserves a run-private directory via os.MkdirTemp, verifies the source
// repository has no uncommitted drift, materializes raw committed blobs of exact
// subjectOID directly via Git plumbing (`git ls-tree -r -z` + `git cat-file --batch`),
// which is immune to ALL `.gitattributes` worktree/archive transformations (`export-ignore`,
// `export-subst`, `text eol=crlf`, `ident`, `smudge` filters) and creates ZERO `.git`
// file/dir or linked worktree, hashes the snapshot, locks it read-only, and creates a
// separate writable ScratchDir (P1-03).
func Materialize(ctx context.Context, runner Runner, sourceDir, runID, subjectOID string) (*Checkout, error) {
	if err := ValidateRunID(runID); err != nil {
		return nil, err
	}
	if err := ValidateOID(subjectOID); err != nil {
		return nil, err
	}

	// Freeze boundary: reject dirty source repository drift before materializing.
	srcStatus, err := runner.Run(ctx, sourceDir, "git", "status", "--porcelain=v1")
	if err != nil {
		return nil, fmt.Errorf("gdd: check source drift: %w", err)
	}
	if len(bytes.TrimSpace(srcStatus)) != 0 {
		return nil, errors.New("gdd: source repository has uncommitted drift; checkpoint before materializing")
	}

	// Verify subjectOID resolves to an exact commit object in sourceDir before archiving.
	verifiedCommit, err := runner.Run(ctx, sourceDir, "git", "rev-parse", "--verify", subjectOID+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("gdd: verify subject commit %s: %w", subjectOID, err)
	}
	if trimOutput(verifiedCommit) != subjectOID {
		return nil, ErrHeadMismatch
	}

	gitDirOut, err := runner.Run(ctx, sourceDir, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, fmt.Errorf("gdd: resolve source git dir: %w", err)
	}
	sourceGitDir := trimOutput(gitDirOut)
	if sourceGitDir == "" {
		return nil, errors.New("gdd: resolved source git dir is empty")
	}

	ownerRoot, err := os.MkdirTemp("", "symmetry-verify-"+runID+"-")
	if err != nil {
		return nil, fmt.Errorf("gdd: reserve disposable checkout root: %w", err)
	}
	checkoutPath := filepath.Join(ownerRoot, "subject")
	scratchDir := filepath.Join(ownerRoot, "scratch")
	if err := os.MkdirAll(checkoutPath, 0o700); err != nil {
		return nil, errors.Join(fmt.Errorf("gdd: create disposable subject dir: %w", err), os.RemoveAll(ownerRoot))
	}
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		return nil, errors.Join(fmt.Errorf("gdd: create isolated scratch dir: %w", err), os.RemoveAll(ownerRoot))
	}

	checkout := &Checkout{
		Path:               checkoutPath,
		ScratchDir:         scratchDir,
		ownerRoot:          ownerRoot,
		runner:             runner,
		sourceDir:          sourceDir,
		subjectOID:         subjectOID,
		registeredWorktree: false,
	}

	// P1-03: Materialize raw committed blobs directly via `git ls-tree -r -z` +
	// `git cat-file --batch` into checkoutPath (zero temporary index, zero `.git` pointer,
	// and zero `.gitattributes` EOL/ident/filter/export transformations possible!).
	if err := materializeExactTree(ctx, runner, sourceDir, sourceGitDir, ownerRoot, checkoutPath, subjectOID); err != nil {
		return nil, errors.Join(err, checkout.Cleanup(context.Background()))
	}

	if err := setTreeReadOnly(checkoutPath, true); err != nil {
		return nil, errors.Join(fmt.Errorf("gdd: lock disposable checkout read-only: %w", err), checkout.Cleanup(context.Background()))
	}
	checkout.readOnly = true

	digest, err := hashCheckoutTree(checkoutPath)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("gdd: hash disposable checkout: %w", err), checkout.Cleanup(context.Background()))
	}
	checkout.treeDigest = digest

	if err := checkout.Verify(ctx, subjectOID); err != nil {
		return nil, errors.Join(err, checkout.Cleanup(context.Background()))
	}
	return checkout, nil
}

// Verify proves the exported snapshot matches the frozen subjectOID, has ZERO `.git`
// pointer/directory, all files are read-only, and the snapshot tree digest is unchanged (P1-03).
func (c *Checkout) Verify(ctx context.Context, subjectOID string) error {
	if c == nil || c.Path == "" {
		return errors.New("gdd: disposable checkout is not initialized")
	}
	if c.subjectOID != subjectOID {
		return ErrHeadMismatch
	}
	if !c.registeredWorktree {
		if _, err := os.Lstat(filepath.Join(c.Path, ".git")); err == nil {
			return errors.New("gdd: self-contained snapshot must not contain a .git entry")
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("gdd: inspect snapshot .git absence: %w", err)
		}
	} else {
		head, err := c.runner.Run(ctx, c.Path, "git", "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if trimOutput(head) != subjectOID {
			return ErrHeadMismatch
		}
		if sym, err := c.runner.Run(ctx, c.Path, "git", "symbolic-ref", "-q", "HEAD"); err == nil && trimOutput(sym) != "" {
			return errors.New("gdd: disposable checkout must be on a detached HEAD")
		}
		status, err := c.runner.Run(ctx, c.Path, "git", "status", "--porcelain=v1")
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(status)) != 0 {
			return errors.New("gdd: disposable checkout is not clean")
		}
	}
	if err := verifyTreeReadOnly(c.Path); err != nil {
		return err
	}
	if c.treeDigest != "" {
		currentDigest, err := hashCheckoutTree(c.Path)
		if err != nil {
			return fmt.Errorf("gdd: verify snapshot integrity: %w", err)
		}
		if currentDigest != c.treeDigest {
			return errors.New("gdd: disposable checkout snapshot content digest mutated")
		}
	}
	return nil
}

// ReviewEnv returns a read-only execution environment for review/gate commands that
// detaches Git from the parent repository's shared `.git` metadata (`GIT_DIR=/dev/null`,
// `GIT_CEILING_DIRECTORIES`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`)
// and directs temporary outputs into the isolated writable ScratchDir (P1-03).
func (c *Checkout) ReviewEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		switch {
		case upper == "GIT_DIR", upper == "GIT_WORK_TREE", upper == "GIT_COMMON_DIR",
			upper == "GIT_INDEX_FILE", upper == "GIT_OBJECT_DIRECTORY",
			upper == "GIT_ALTERNATE_OBJECT_DIRECTORIES", upper == "GIT_CONFIG_GLOBAL",
			upper == "GIT_CONFIG_PARAMETERS", upper == "GIT_SSH_COMMAND",
			upper == "GIT_ASKPASS", upper == "SSH_ASKPASS",
			upper == "TMP", upper == "TEMP", upper == "TMPDIR":
			continue
		default:
			env = append(env, kv)
		}
	}
	env = append(env,
		"GIT_DIR="+os.DevNull,
		"GIT_WORK_TREE="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GH_PROMPT_DISABLED=1",
		"SYMMETRY_READONLY_CHECKOUT=1",
	)
	if c != nil && c.ownerRoot != "" {
		env = append(env, "GIT_CEILING_DIRECTORIES="+c.ownerRoot)
	}
	if c != nil && c.ScratchDir != "" {
		env = append(env, "TMP="+c.ScratchDir, "TEMP="+c.ScratchDir, "TMPDIR="+c.ScratchDir)
	}
	return env
}

// RunReadOnly executes one review/gate command inside the self-contained snapshot
// with isolated read-only Git/env boundaries and re-verifies snapshot integrity afterward (P1-03).
func (c *Checkout) RunReadOnly(ctx context.Context, subjectOID, name string, args ...string) ([]byte, error) {
	return c.RunReadOnlyWithEnv(ctx, subjectOID, nil, name, args...)
}

// RunReadOnlyWithEnv runs a review/gate command inside the self-contained snapshot with
// optional extra frozen-binding env vars (e.g. SYMMETRY_FROZEN_CHECK_POLICY_PATH) merged
// cleanly without allowing Git override injection (P1-01, P1-03).
func (c *Checkout) RunReadOnlyWithEnv(ctx context.Context, subjectOID string, extraEnv []string, name string, args ...string) ([]byte, error) {
	if c == nil || c.runner == nil {
		return nil, errors.New("gdd: checkout runner is not configured")
	}
	envRunner, ok := c.runner.(EnvRunner)
	if !ok {
		return nil, errors.New("gdd: read-only review execution requires an EnvRunner")
	}
	env := c.ReviewEnv()
	for _, kv := range extraEnv {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(key) == "" || isForbiddenGitTransportEnv(strings.ToUpper(strings.TrimSpace(key))) {
			continue
		}
		env = append(env, kv)
	}
	out, err := envRunner.RunWithEnv(ctx, c.Path, env, nil, name, args...)
	if verifyErr := c.Verify(ctx, subjectOID); verifyErr != nil {
		return out, errors.Join(err, verifyErr)
	}
	return out, err
}

type gitTreeEntry struct {
	mode string
	kind string
	oid  string
	path string
}

// materializeExactTree materializes the exact raw committed blob bytes of subjectOID
// directly from Git's object store using `git ls-tree -r -z` + `git cat-file --batch`.
// Because it reads raw blob objects directly rather than running `checkout-index` or
// `git archive`, NO `.gitattributes` rule (`export-ignore`, `export-subst`,
// `text eol=crlf`, `ident`, `smudge` filters) can omit or alter any committed byte,
// and ZERO `.git` entry or temporary index is ever created (P1-03).
func materializeExactTree(ctx context.Context, runner Runner, sourceDir, sourceGitDir, _ string, destRoot, subjectOID string) error {
	envRunner, ok := runner.(EnvRunner)
	if !ok {
		return errors.New("gdd: exact tree materialization requires an EnvRunner")
	}
	plumbingEnv := sanitizedGitPlumbingEnv(sourceGitDir, "")
	lsOut, err := envRunner.RunWithEnv(ctx, sourceDir, plumbingEnv, nil, "git",
		"-c", "core.hooksPath="+nullHooksPath(),
		"ls-tree", "-r", "-z", subjectOID)
	if err != nil {
		return fmt.Errorf("gdd: list subject tree entries: %w", err)
	}
	entries, err := parseGitLsTreeZ(lsOut)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	// Request all unique blob OIDs in a single `git cat-file --batch` call.
	var batchIn bytes.Buffer
	var orderedOIDs []string
	seenOID := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if e.kind == "commit" || e.mode == "160000" {
			return fmt.Errorf("gdd: gitlink/submodule entry %q is not supported in raw snapshot materialization", e.path)
		}
		if e.kind != "blob" {
			return fmt.Errorf("gdd: unsupported tree object type %q for %q", e.kind, e.path)
		}
		if _, seen := seenOID[e.oid]; !seen {
			seenOID[e.oid] = struct{}{}
			orderedOIDs = append(orderedOIDs, e.oid)
			batchIn.WriteString(e.oid)
			batchIn.WriteByte('\n')
		}
	}

	batchOut, err := envRunner.RunWithEnv(ctx, sourceDir, plumbingEnv, &batchIn, "git",
		"-c", "core.hooksPath="+nullHooksPath(),
		"cat-file", "--batch")
	if err != nil {
		return fmt.Errorf("gdd: read subject blobs via cat-file --batch: %w", err)
	}
	blobs, err := parseGitCatFileBatch(batchOut, orderedOIDs)
	if err != nil {
		return err
	}

	// P1-03: Detect case-folding/host-alias collisions BEFORE writing AND record exact
	// expected relative paths so we verify the materialized filesystem matches the tree 1:1.
	expectedPaths := make(map[string]struct{}, len(entries))
	foldedPaths := make(map[string]string, len(entries))
	for _, e := range entries {
		cleanRel, err := validateSnapshotRelativePath(e.path)
		if err != nil {
			return err
		}
		if _, dup := expectedPaths[cleanRel]; dup {
			return fmt.Errorf("gdd: duplicate path %q in subject tree", cleanRel)
		}
		if isWindows() {
			folded := strings.ToLower(cleanRel)
			if prev, exists := foldedPaths[folded]; exists {
				return fmt.Errorf("gdd: case-folding path collision between %q and %q on case-insensitive host", prev, cleanRel)
			}
			foldedPaths[folded] = cleanRel
		}
		expectedPaths[cleanRel] = struct{}{}
		data, ok := blobs[e.oid]
		if !ok {
			return fmt.Errorf("gdd: missing blob %s for %q", e.oid, e.path)
		}
		dstPath := filepath.Join(destRoot, filepath.FromSlash(cleanRel))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
			return fmt.Errorf("gdd: create parent dir for %q: %w", cleanRel, err)
		}
		switch e.mode {
		case "100644", "100755":
			perm := os.FileMode(0o644)
			if e.mode == "100755" {
				perm = 0o755
			}
			if err := writeSnapshotFileExclusive(dstPath, data, perm); err != nil {
				return fmt.Errorf("gdd: materialize raw blob %q: %w", cleanRel, err)
			}
		case "120000":
			linkTarget := string(data)
			if filepath.IsAbs(linkTarget) || strings.HasPrefix(linkTarget, "/") || strings.HasPrefix(linkTarget, "\\") {
				return fmt.Errorf("gdd: absolute symlink %q -> %q in snapshot rejected", cleanRel, linkTarget)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(dstPath), filepath.FromSlash(linkTarget)))
			rel, relErr := filepath.Rel(destRoot, resolved)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("gdd: escaping symlink %q -> %q rejected", cleanRel, linkTarget)
			}
			if err := os.Symlink(linkTarget, dstPath); err != nil {
				return fmt.Errorf("gdd: materialize symlink %q: %w", cleanRel, err)
			}
		default:
			return fmt.Errorf("gdd: unsupported git tree mode %q for %q", e.mode, cleanRel)
		}
	}

	// Final guard against any unexpected `.git` entry or escaping symlink.
	realizedPaths := make(map[string]struct{}, len(expectedPaths))
	walkErr := filepath.WalkDir(destRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			return fmt.Errorf("gdd: materialized snapshot contains unexpected .git entry %s", path)
		}
		linfo, lErr := os.Lstat(path)
		if lErr != nil {
			return lErr
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			linkTarget, rErr := os.Readlink(path)
			if rErr != nil {
				return rErr
			}
			if filepath.IsAbs(linkTarget) {
				return fmt.Errorf("gdd: absolute symlink %q in snapshot rejected", path)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(path), linkTarget))
			rel, relErr := filepath.Rel(destRoot, resolved)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("gdd: escaping symlink %q -> %q rejected", path, linkTarget)
			}
		}
		if !linfo.IsDir() {
			rel, rErr := filepath.Rel(destRoot, path)
			if rErr != nil {
				return rErr
			}
			realizedPaths[filepath.ToSlash(rel)] = struct{}{}
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	// P1-03: Compare exact realized file count & relative path set against the Git tree
	// before marking the snapshot valid (catches any OS aliasing / dropped entries!).
	if len(realizedPaths) != len(expectedPaths) {
		return fmt.Errorf("gdd: materialized file count %d does not match git tree entry count %d", len(realizedPaths), len(expectedPaths))
	}
	for expected := range expectedPaths {
		if _, ok := realizedPaths[expected]; !ok {
			return fmt.Errorf("gdd: materialized snapshot missing committed path %q", expected)
		}
	}
	return nil
}

// writeSnapshotFileExclusive creates dst with O_CREATE|O_EXCL|O_WRONLY so an existing
// filesystem alias (case-insensitive or normalized filename collision) can NEVER be
// silently truncated or overwritten (P1-03).
func writeSnapshotFileExclusive(dst string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func parseGitLsTreeZ(out []byte) ([]gitTreeEntry, error) {
	var entries []gitTreeEntry
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaBytes, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok || len(pathBytes) == 0 {
			return nil, fmt.Errorf("gdd: malformed ls-tree record %q", string(rec))
		}
		fields := strings.Fields(string(metaBytes))
		if len(fields) != 3 {
			return nil, fmt.Errorf("gdd: malformed ls-tree metadata %q", string(metaBytes))
		}
		if err := ValidateOID(fields[2]); err != nil {
			return nil, fmt.Errorf("gdd: invalid tree entry oid %q: %w", fields[2], err)
		}
		entries = append(entries, gitTreeEntry{
			mode: fields[0],
			kind: fields[1],
			oid:  fields[2],
			path: string(pathBytes),
		})
	}
	return entries, nil
}

func parseGitCatFileBatch(raw []byte, expectedOIDs []string) (map[string][]byte, error) {
	reader := bufio.NewReader(bytes.NewReader(raw))
	blobs := make(map[string][]byte, len(expectedOIDs))
	for _, wantOID := range expectedOIDs {
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("gdd: read cat-file header for %s: %w", wantOID, err)
		}
		fields := strings.Fields(strings.TrimRight(header, "\r\n"))
		if len(fields) != 3 || fields[0] != wantOID || fields[1] != "blob" {
			return nil, fmt.Errorf("gdd: unexpected cat-file header %q for %s", strings.TrimSpace(header), wantOID)
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("gdd: invalid blob size %q for %s", fields[2], wantOID)
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, fmt.Errorf("gdd: read %d blob bytes for %s: %w", size, wantOID, err)
		}
		delim, err := reader.ReadByte()
		if err != nil || delim != '\n' {
			return nil, fmt.Errorf("gdd: missing cat-file trailing newline for %s", wantOID)
		}
		blobs[wantOID] = buf
	}
	return blobs, nil
}

var windowsReservedDeviceNames = map[string]struct{}{
	"con": {}, "prn": {}, "aux": {}, "nul": {}, "conin$": {}, "conout$": {},
	"com1": {}, "com2": {}, "com3": {}, "com4": {}, "com5": {}, "com6": {}, "com7": {}, "com8": {}, "com9": {},
	"com¹": {}, "com²": {}, "com³": {},
	"lpt1": {}, "lpt2": {}, "lpt3": {}, "lpt4": {}, "lpt5": {}, "lpt6": {}, "lpt7": {}, "lpt8": {}, "lpt9": {},
	"lpt¹": {}, "lpt²": {}, "lpt³": {},
}

func isWindowsReservedSegment(seg string) bool {
	if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
		return true
	}
	for _, r := range seg {
		if r < 0x20 || r == 0x7f {
			return true
		}
		switch r {
		case '<', '>', ':', '"', '|', '?', '*':
			return true
		}
	}
	base := seg
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.TrimRight(base, " ")
	_, reserved := windowsReservedDeviceNames[strings.ToLower(strings.TrimSuffix(base, ":"))]
	return reserved
}

func validateSnapshotRelativePath(raw string) (string, error) {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("gdd: unsafe path %q in subject tree", raw)
	}
	cleaned := filepath.ToSlash(filepath.Clean(raw))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("gdd: escaping path %q in subject tree", raw)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return "", fmt.Errorf("gdd: forbidden path segment %q in subject tree %q", seg, raw)
		}
		if isWindowsReservedSegment(seg) {
			return "", fmt.Errorf("gdd: host-unrepresentable or Windows reserved path segment %q in subject tree %q", seg, raw)
		}
	}
	return cleaned, nil
}

func sanitizedGitPlumbingEnv(gitDir, indexFile string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if upper == "GIT_DIR" || upper == "GIT_WORK_TREE" || upper == "GIT_COMMON_DIR" ||
			upper == "GIT_INDEX_FILE" || upper == "GIT_CONFIG_GLOBAL" || upper == "GIT_CONFIG_PARAMETERS" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_DIR="+gitDir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
	if indexFile != "" {
		env = append(env, "GIT_INDEX_FILE="+indexFile)
	}
	return env
}

// Cleanup restores write bits on owned files, removes any registered linked worktree
// unconditionally when `registeredWorktree == true` (even if the directory was already
// removed!), and deletes ownerRoot without dropping any error (P1-03).
func (c *Checkout) Cleanup(_ context.Context) error {
	if c == nil || c.ownerRoot == "" {
		return nil
	}
	cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var statErr error
	var restoreErr error
	var removeErr error
	if c.Path != "" {
		_, err := os.Stat(c.Path)
		switch {
		case err == nil:
			restoreErr = setTreeReadOnly(c.Path, false)
		case errors.Is(err, os.ErrNotExist):
			// Directory already absent; if a linked worktree was registered, still remove it below.
		default:
			statErr = fmt.Errorf("gdd: stat disposable checkout during cleanup: %w", err)
		}
		if c.registeredWorktree && c.runner != nil {
			_, removeErr = c.runner.Run(cleanCtx, c.sourceDir, "git", "worktree", "remove", "--force", c.Path)
		}
	}
	dirErr := os.RemoveAll(c.ownerRoot)
	if statErr != nil || restoreErr != nil || removeErr != nil || dirErr != nil {
		return errors.Join(statErr, restoreErr, removeErr, dirErr)
	}
	return nil
}

func setTreeReadOnly(root string, readOnly bool) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			// Lock linked worktree `.git` pointer file read-only too so review commands
			// cannot redirect gitdir pointers (P1-03).
			linfo, lerr := os.Lstat(path)
			if lerr != nil {
				return lerr
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			mode := linfo.Mode().Perm()
			if readOnly {
				mode &^= 0o222
			} else {
				mode |= 0o200
			}
			return os.Chmod(path, mode)
		}
		// Never traverse or chmod symlink targets (POSIX chmod follows symlinks!).
		linfo, lerr := os.Lstat(path)
		if lerr != nil {
			return lerr
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			if !readOnly {
				if cerr := os.Chmod(path, linfo.Mode().Perm()|0o200); cerr != nil {
					return cerr
				}
			}
			return nil
		}
		mode := linfo.Mode().Perm()
		if readOnly {
			mode &^= 0o222
		} else {
			mode |= 0o200
		}
		return os.Chmod(path, mode)
	})
	if err != nil {
		return err
	}
	if readOnly {
		for i := len(dirs) - 1; i >= 0; i-- {
			linfo, lerr := os.Lstat(dirs[i])
			if lerr != nil {
				return lerr
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if cerr := os.Chmod(dirs[i], linfo.Mode().Perm()&^0o222); cerr != nil {
				return cerr
			}
		}
	}
	return nil
}

// hashCheckoutTree computes a deterministic SHA-256 over all paths, modes, and file contents
// inside root (excluding `.git`), detecting in-place tampering even if timestamps or modes are restored.
func hashCheckoutTree(root string) (string, error) {
	var entries []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			return rErr
		}
		if rel == "." {
			return nil
		}
		entries = append(entries, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.Sort(entries)
	h := sha256.New()
	for _, rel := range entries {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, lErr := os.Lstat(full)
		if lErr != nil {
			return "", lErr
		}
		_, _ = fmt.Fprintf(h, "%s|%o|", rel, info.Mode()&(os.ModeType|os.ModePerm))
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, tErr := os.Readlink(full)
			if tErr != nil {
				return "", tErr
			}
			_, _ = fmt.Fprintf(h, "link:%s\n", target)
		case info.Mode().IsRegular():
			data, rErr := os.ReadFile(full)
			if rErr != nil {
				return "", rErr
			}
			sum := sha256.Sum256(data)
			_, _ = fmt.Fprintf(h, "file:%x\n", sum)
		default:
			_, _ = fmt.Fprintln(h, "dir")
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func verifyTreeReadOnly(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			linfo, lerr := os.Lstat(path)
			if lerr != nil {
				return lerr
			}
			if linfo.Mode()&os.ModeSymlink == 0 && linfo.Mode().Perm()&0o222 != 0 {
				return fmt.Errorf("gdd: disposable checkout .git marker %s is writable", path)
			}
			return nil
		}
		linfo, lerr := os.Lstat(path)
		if lerr != nil {
			return lerr
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			target, terr := filepath.EvalSymlinks(path)
			if terr != nil {
				return fmt.Errorf("gdd: unreadable symlink in disposable checkout %s: %w", path, terr)
			}
			rel, rerr := filepath.Rel(root, target)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("gdd: symlink %s escapes disposable checkout root", path)
			}
			return nil
		}
		if entry.IsDir() {
			// P1-03: Check directory write bits on POSIX (Windows NTFS directory mode bits
			// always report 0777 from os.Lstat, so only enforce directory write bits on POSIX).
			if !isWindows() && linfo.Mode().Perm()&0o222 != 0 {
				return fmt.Errorf("gdd: disposable checkout directory %s is writable", path)
			}
			return nil
		}
		if linfo.Mode().Perm()&0o222 != 0 {
			return fmt.Errorf("gdd: disposable checkout file %s is writable", path)
		}
		return nil
	})
}

func isWindows() bool {
	return os.PathSeparator == '\\'
}
