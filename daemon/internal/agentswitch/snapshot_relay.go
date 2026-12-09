package agentswitch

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
	"sort"
	"strconv"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// CandidateEntry is one immutable staged Git blob entry inspected for snapshot relay.
type CandidateEntry struct {
	Path    string `json:"path"`
	BlobOID string `json:"blob_oid"`
	Size    int64  `json:"size"`
}

// RelayCandidate is the immutable Git commit candidate staged and blob-scanned
// before user preview and consent (Goal 0013 §6.1 / P2-09).
type RelayCandidate struct {
	CandidateOID   string           `json:"candidate_oid"`
	ManifestSHA256 string           `json:"file_manifest_sha256"`
	Entries        []CandidateEntry `json:"entries"`
	ExcludedPaths  []string         `json:"excluded_paths"`
	TotalBytes     int64            `json:"total_bytes"`
}

// RelayStageOptions bounds candidate staging and blob inspection.
type RelayStageOptions struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
	ExcludeGlobs  []string
}

const (
	defaultMaxFileBytes  = 2 << 20  // 2 MiB per file
	defaultMaxTotalBytes = 16 << 20 // 16 MiB total
)

// isolatedGitConfig matches Goal 0012's hardened git invocation so staging/export
// cannot invoke clean/smudge filters, external diffs, hooks, or global/system config (New P1).
var isolatedGitConfig = []string{
	"--no-optional-locks",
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

func isolatedGitEnv(extra ...string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+len(extra)+6)
	for _, entry := range base {
		key := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			key = entry[:idx]
		}
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "GIT_") || upper == "GIT_CONFIG" {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
	return append(env, extra...)
}

// StageRelayCandidate stages a local immutable Git commit candidate FIRST using a
// temporary GIT_INDEX_FILE (never touching the repo's real index or git stash),
// then scrubs/inspects ONLY the staged candidate's immutable blobs (`git ls-tree -z`
// + `git cat-file blob`), failing closed on non-blob entries or prune errors, and
// creates an ORPHAN commit (zero parent history) so `git bundle` NEVER exports
// unscanned ancestor objects (New P1).
func StageRelayCandidate(ctx context.Context, worktreeDir string, opts RelayStageOptions) (RelayCandidate, error) {
	if strings.TrimSpace(worktreeDir) == "" {
		return RelayCandidate{}, errors.New("worktree directory is required")
	}
	// Reuse Goal 0012's hardened preflight (rejects executable clean/smudge/process filters).
	identity, err := worktreeid.Resolve(ctx, worktreeDir)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("resolve worktree for relay candidate: %w", err)
	}
	if _, err := worktreeid.ReadOnlyGitStatus(ctx, identity.Toplevel); err != nil {
		return RelayCandidate{}, fmt.Errorf("preflight hardened git status: %w", err)
	}
	worktreeDir = identity.Toplevel

	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = defaultMaxFileBytes
	}
	maxTotal := opts.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = defaultMaxTotalBytes
	}

	tmpDir, err := os.MkdirTemp("", "symmetry-relay-index-*")
	if err != nil {
		return RelayCandidate{}, err
	}
	defer os.RemoveAll(tmpDir)

	tempIndex := filepath.Join(tmpDir, "index")
	env := isolatedGitEnv("GIT_INDEX_FILE=" + tempIndex)

	// Seed the temp index from HEAD, then stage tracked + non-ignored untracked files.
	if _, err := runGitEnv(ctx, worktreeDir, env, "read-tree", "HEAD"); err != nil {
		return RelayCandidate{}, fmt.Errorf("seed temp index: %w", err)
	}
	if _, err := runGitEnv(ctx, worktreeDir, env, "add", "--all", "."); err != nil {
		return RelayCandidate{}, fmt.Errorf("stage working tree into temp index: %w", err)
	}

	rawTreeOID, err := runGitEnv(ctx, worktreeDir, env, "write-tree")
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("write initial candidate tree: %w", err)
	}
	rawTreeOID = strings.TrimSpace(rawTreeOID)

	// Inspect ONLY the immutable blobs referenced by rawTreeOID using NUL-delimited ls-tree -z (New P1).
	lsOut, err := runGitBytesEnv(ctx, worktreeDir, env, "ls-tree", "-r", "-l", "-z", rawTreeOID)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("list candidate blobs: %w", err)
	}

	var kept []CandidateEntry
	var excluded []string
	var totalBytes int64

	for _, rec := range bytes.Split(lsOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaBytes, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return RelayCandidate{}, fmt.Errorf("malformed ls-tree -z record: %q", string(rec))
		}
		relPath := string(pathBytes)
		fields := strings.Fields(string(metaBytes))
		if len(fields) < 4 {
			return RelayCandidate{}, fmt.Errorf("malformed ls-tree -z metadata for %q", relPath)
		}
		mode := fields[0]
		objType := fields[1]
		blobOID := fields[2]
		// Fail closed on any non-blob entry (e.g. gitlink/submodule 160000 or symlink 120000).
		if objType != "blob" || (mode != "100644" && mode != "100755") {
			excluded = append(excluded, relPath)
			continue
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("invalid blob size for %q: %w", relPath, err)
		}

		if matchesExclude(relPath, opts.ExcludeGlobs) || size > maxFile || totalBytes+size > maxTotal {
			excluded = append(excluded, relPath)
			continue
		}

		blobBytes, err := runGitBytesEnv(ctx, worktreeDir, env, "cat-file", "blob", blobOID)
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("read candidate blob %s (%s): %w", blobOID, relPath, err)
		}
		boundary := egress.New(scrubber.NewRegistry())
		scrubbed, stats, scrubErr := boundary.Text(blobBytes)
		if scrubErr != nil || stats.RedactedCount > 0 || stats.OmittedFields > 0 || stats.WithheldSpans > 0 || !bytes.Equal(scrubbed, blobBytes) {
			excluded = append(excluded, relPath)
			continue
		}

		kept = append(kept, CandidateEntry{Path: relPath, BlobOID: blobOID, Size: size})
		totalBytes += size
	}

	// If any staged blobs were excluded, prune them from the temp index and write a clean tree.
	// Fail closed on ANY prune error so an excluded path can never remain in the final tree (New P1).
	finalTreeOID := rawTreeOID
	if len(excluded) > 0 {
		for _, path := range excluded {
			if _, err := runGitEnv(ctx, worktreeDir, env, "rm", "--cached", "--force", "--quiet", "--", path); err != nil {
				return RelayCandidate{}, fmt.Errorf("prune excluded path %q: %w", path, err)
			}
		}
		finalTreeOID, err = runGitEnv(ctx, worktreeDir, env, "write-tree")
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("write scrubbed candidate tree: %w", err)
		}
		finalTreeOID = strings.TrimSpace(finalTreeOID)
	}

	// Verify the final tree contains ONLY the exact kept blob manifest before committing (New P1).
	if err := verifyTreeMatchesManifest(ctx, worktreeDir, env, finalTreeOID, kept); err != nil {
		return RelayCandidate{}, err
	}

	// Create an ORPHAN commit (NO `-p parentOID`) so `git bundle` contains strictly
	// the scanned tree & blobs and NEVER exports unscanned ancestor history (New P1)!
	commitEnv := append(env,
		"GIT_AUTHOR_NAME=Symmetry Relay",
		"GIT_AUTHOR_EMAIL=relay@symmetry.local",
		"GIT_COMMITTER_NAME=Symmetry Relay",
		"GIT_COMMITTER_EMAIL=relay@symmetry.local",
	)
	candidateOID, err := runGitEnv(ctx, worktreeDir, commitEnv, "commit-tree", finalTreeOID, "-m", "symmetry relay snapshot candidate")
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("commit immutable relay candidate: %w", err)
	}
	candidateOID = strings.TrimSpace(candidateOID)

	sort.Slice(kept, func(i, j int) bool { return kept[i].Path < kept[j].Path })
	sort.Strings(excluded)

	return RelayCandidate{
		CandidateOID:   candidateOID,
		ManifestSHA256: manifestDigest(candidateOID, kept),
		Entries:        kept,
		ExcludedPaths:  excluded,
		TotalBytes:     totalBytes,
	}, nil
}

// ExportCandidateBundle creates a Git bundle containing ONLY the already-scanned
// immutable orphan `candidate_oid`, failing closed if the commit has any parents or
// if the exported object set does not match the scanned manifest (New P1).
func ExportCandidateBundle(ctx context.Context, worktreeDir string, candidate RelayCandidate, bundlePath string) error {
	if strings.TrimSpace(candidate.CandidateOID) == "" || strings.TrimSpace(bundlePath) == "" {
		return errors.New("candidate_oid and bundle_path are required")
	}
	env := isolatedGitEnv()

	// Fail closed if candidate_oid is NOT an orphan commit (must have 0 parents).
	parentsOut, err := runGitEnv(ctx, worktreeDir, env, "rev-list", "--parents", "-n", "1", candidate.CandidateOID)
	if err != nil {
		return fmt.Errorf("inspect candidate commit parents: %w", err)
	}
	if len(strings.Fields(strings.TrimSpace(parentsOut))) != 1 {
		return errors.New("refusing to export non-orphan candidate commit with ancestor history")
	}

	// Verify the commit's tree strictly matches the consented manifest & digest.
	if manifestDigest(candidate.CandidateOID, candidate.Entries) != candidate.ManifestSHA256 {
		return errors.New("candidate manifest digest mismatch")
	}
	if err := verifyTreeMatchesManifest(ctx, worktreeDir, env, candidate.CandidateOID, candidate.Entries); err != nil {
		return err
	}

	ref := "refs/symmetry-relay/" + candidate.CandidateOID[:12]
	if _, err := runGitEnv(ctx, worktreeDir, env, "update-ref", ref, candidate.CandidateOID); err != nil {
		return fmt.Errorf("pin relay candidate ref: %w", err)
	}
	defer func() {
		_, _ = runGitEnv(ctx, worktreeDir, env, "update-ref", "-d", ref)
	}()
	if _, err := runGitEnv(ctx, worktreeDir, env, "bundle", "create", bundlePath, ref); err != nil {
		return fmt.Errorf("create relay bundle: %w", err)
	}
	return nil
}

// ImportCandidateBundle imports a verified Git bundle into a destination worktree,
// verifying the exact consented `candidate_oid` and `file_manifest_sha256` before
// materializing files into the destination checkout (P2-09).
func ImportCandidateBundle(ctx context.Context, destWorktreeDir, bundlePath, expectedCandidateOID, expectedManifestSHA string) (RelayCandidate, error) {
	if strings.TrimSpace(destWorktreeDir) == "" || strings.TrimSpace(bundlePath) == "" {
		return RelayCandidate{}, errors.New("destination worktree and bundle path are required")
	}
	if strings.TrimSpace(expectedCandidateOID) == "" || strings.TrimSpace(expectedManifestSHA) == "" {
		return RelayCandidate{}, errors.New("expected candidate_oid and file_manifest_sha256 are required")
	}
	env := isolatedGitEnv()

	// Verify bundle integrity and fetch strictly into an isolated ref namespace.
	if _, err := runGitEnv(ctx, destWorktreeDir, env, "bundle", "verify", bundlePath); err != nil {
		return RelayCandidate{}, fmt.Errorf("verify relay bundle: %w", err)
	}
	sourceRef := "refs/symmetry-relay/" + expectedCandidateOID[:12]
	destRef := "refs/symmetry-relay/import-" + expectedCandidateOID[:12]
	if _, err := runGitEnv(ctx, destWorktreeDir, env, "fetch", "--no-tags", bundlePath, sourceRef+":"+destRef); err != nil {
		return RelayCandidate{}, fmt.Errorf("fetch relay bundle: %w", err)
	}
	defer func() {
		_, _ = runGitEnv(ctx, destWorktreeDir, env, "update-ref", "-d", destRef)
	}()

	actualOID, err := runGitEnv(ctx, destWorktreeDir, env, "rev-parse", "--verify", destRef)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("resolve imported candidate oid: %w", err)
	}
	actualOID = strings.TrimSpace(actualOID)
	if actualOID != expectedCandidateOID {
		return RelayCandidate{}, fmt.Errorf("imported candidate_oid %q != expected %q", actualOID, expectedCandidateOID)
	}

	// Recompute manifest from imported tree blobs and confirm exact digest match!
	lsOut, err := runGitBytesEnv(ctx, destWorktreeDir, env, "ls-tree", "-r", "-l", "-z", actualOID)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("list imported blobs: %w", err)
	}
	var entries []CandidateEntry
	var totalBytes int64
	for _, rec := range bytes.Split(lsOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaBytes, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return RelayCandidate{}, errors.New("malformed imported ls-tree record")
		}
		fields := strings.Fields(string(metaBytes))
		if len(fields) < 4 || fields[1] != "blob" {
			return RelayCandidate{}, errors.New("imported tree contains non-blob object")
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return RelayCandidate{}, err
		}
		entries = append(entries, CandidateEntry{Path: string(pathBytes), BlobOID: fields[2], Size: size})
		totalBytes += size
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	actualManifest := manifestDigest(actualOID, entries)
	if actualManifest != expectedManifestSHA {
		return RelayCandidate{}, fmt.Errorf("imported manifest digest %q != expected %q", actualManifest, expectedManifestSHA)
	}

	// Materialize the verified blobs into the destination worktree safely.
	for _, entry := range entries {
		targetPath := filepath.Join(destWorktreeDir, filepath.FromSlash(entry.Path))
		if !within(destWorktreeDir, targetPath) {
			return RelayCandidate{}, fmt.Errorf("imported path %q escapes destination worktree", entry.Path)
		}
		blob, err := runGitBytesEnv(ctx, destWorktreeDir, env, "cat-file", "blob", entry.BlobOID)
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("read imported blob %s: %w", entry.Path, err)
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return RelayCandidate{}, err
		}
		if err := os.WriteFile(targetPath, blob, 0o644); err != nil {
			return RelayCandidate{}, err
		}
	}

	return RelayCandidate{
		CandidateOID:   actualOID,
		ManifestSHA256: actualManifest,
		Entries:        entries,
		TotalBytes:     totalBytes,
	}, nil
}

func verifyTreeMatchesManifest(ctx context.Context, dir string, env []string, treeish string, kept []CandidateEntry) error {
	lsOut, err := runGitBytesEnv(ctx, dir, env, "ls-tree", "-r", "-l", "-z", treeish)
	if err != nil {
		return fmt.Errorf("verify tree manifest: %w", err)
	}
	expected := make(map[string]CandidateEntry, len(kept))
	for _, e := range kept {
		expected[e.Path] = e
	}
	seen := 0
	for _, rec := range bytes.Split(lsOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaBytes, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return errors.New("verify tree: malformed ls-tree record")
		}
		fields := strings.Fields(string(metaBytes))
		if len(fields) < 4 || fields[1] != "blob" {
			return fmt.Errorf("verify tree: unexpected non-blob entry %q", string(pathBytes))
		}
		relPath := string(pathBytes)
		want, ok := expected[relPath]
		if !ok || want.BlobOID != fields[2] {
			return fmt.Errorf("verify tree: unscanned or mismatched object for %q", relPath)
		}
		seen++
	}
	if seen != len(expected) {
		return fmt.Errorf("verify tree: object count %d != scanned manifest count %d", seen, len(expected))
	}
	return nil
}
func manifestDigest(candidateOID string, entries []CandidateEntry) string {
	h := sha256.New()
	_, _ = h.Write([]byte(candidateOID + "\n"))
	for _, entry := range entries {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\n", entry.Path, entry.BlobOID, entry.Size)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func matchesExclude(relPath string, globs []string) bool {
	base := filepath.Base(relPath)
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") {
		return true
	}
	for _, pattern := range globs {
		if matched, _ := filepath.Match(pattern, relPath); matched {
			return true
		}
		if matched, _ := filepath.Match(pattern, base); matched {
			return true
		}
	}
	return false
}

func runGitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	out, err := runGitBytesEnv(ctx, dir, env, args...)
	return string(out), err
}

func runGitBytesEnv(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	argv := make([]string, 0, len(isolatedGitConfig)+len(args))
	argv = append(argv, isolatedGitConfig...)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}
