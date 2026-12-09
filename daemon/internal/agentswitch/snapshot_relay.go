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

// StageRelayCandidate stages a local immutable Git commit candidate FIRST using a
// temporary GIT_INDEX_FILE (never touching the repo's real index or git stash),
// then scrubs/inspects ONLY the staged candidate's immutable blobs (`git ls-tree`
// + `git cat-file -p`), pruning any blob that trips secret or size rules and
// producing a clean immutable `candidate_oid`. Subsequent working-tree edits
// CANNOT alter `candidate_oid` or its scanned blobs.
func StageRelayCandidate(ctx context.Context, worktreeDir string, opts RelayStageOptions) (RelayCandidate, error) {
	if strings.TrimSpace(worktreeDir) == "" {
		return RelayCandidate{}, errors.New("worktree directory is required")
	}
	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = defaultMaxFileBytes
	}
	maxTotal := opts.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = defaultMaxTotalBytes
	}

	parentOID, err := runGit(ctx, worktreeDir, "rev-parse", "HEAD")
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("resolve HEAD for relay candidate: %w", err)
	}
	parentOID = strings.TrimSpace(parentOID)

	tmpDir, err := os.MkdirTemp("", "symmetry-relay-index-*")
	if err != nil {
		return RelayCandidate{}, err
	}
	defer os.RemoveAll(tmpDir)

	tempIndex := filepath.Join(tmpDir, "index")
	env := append(os.Environ(), "GIT_INDEX_FILE="+tempIndex, "GIT_OPTIONAL_LOCKS=0")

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

	// Inspect ONLY the immutable blobs referenced by rawTreeOID.
	lsOut, err := runGitEnv(ctx, worktreeDir, env, "ls-tree", "-r", "-l", rawTreeOID)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("list candidate blobs: %w", err)
	}

	var kept []CandidateEntry
	var excluded []string
	var totalBytes int64

	for _, line := range strings.Split(strings.TrimRight(lsOut, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		meta, relPath, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 4 {
			continue
		}
		blobOID := fields[2]
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			continue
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
	finalTreeOID := rawTreeOID
	if len(excluded) > 0 {
		for _, path := range excluded {
			_, _ = runGitEnv(ctx, worktreeDir, env, "rm", "--cached", "--force", "--quiet", "--", path)
		}
		finalTreeOID, err = runGitEnv(ctx, worktreeDir, env, "write-tree")
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("write scrubbed candidate tree: %w", err)
		}
		finalTreeOID = strings.TrimSpace(finalTreeOID)
	}

	commitEnv := append(env,
		"GIT_AUTHOR_NAME=Symmetry Relay",
		"GIT_AUTHOR_EMAIL=relay@symmetry.local",
		"GIT_COMMITTER_NAME=Symmetry Relay",
		"GIT_COMMITTER_EMAIL=relay@symmetry.local",
	)
	candidateOID, err := runGitEnv(ctx, worktreeDir, commitEnv, "commit-tree", finalTreeOID, "-p", parentOID, "-m", "symmetry relay snapshot candidate")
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
// immutable `candidate_oid`, never re-reading the working tree.
func ExportCandidateBundle(ctx context.Context, worktreeDir, candidateOID, bundlePath string) error {
	if strings.TrimSpace(candidateOID) == "" || strings.TrimSpace(bundlePath) == "" {
		return errors.New("candidate_oid and bundle_path are required")
	}
	ref := "refs/symmetry-relay/" + candidateOID[:12]
	env := append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	if _, err := runGitEnv(ctx, worktreeDir, env, "update-ref", ref, candidateOID); err != nil {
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
	cmd := exec.CommandContext(ctx, "git", args...)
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
