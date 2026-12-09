package agentswitch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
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
	Mode    string `json:"mode,omitempty"`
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
	// Boundary is the enrolled daemon's egress scrubbing boundary (with registered
	// instance/team credentials). When nil, a default scrubber registry is used.
	Boundary *egress.Boundary
}

const (
	defaultMaxFileBytes  = 2 << 20  // 2 MiB per file
	defaultMaxTotalBytes = 16 << 20 // 16 MiB total
)

// StageRelayCandidate stages a local immutable Git commit candidate FIRST using a
// Goal 0012 private shadow GIT_DIR (`worktreeid.NewIsolatedGitShadow`) + `--attr-source`
// + temporary GIT_INDEX_FILE so `.git/config`, `info/attributes`, and working-tree
// `.gitattributes` are NEVER read and the real repo index is NEVER touched (R2 Git snapshot P1).
// It then scrubs/inspects ONLY the staged candidate's immutable blobs through the enrolled
// egress boundary, failing closed on non-blob entries or prune errors, and creates an ORPHAN
// commit (zero parent history) so `git bundle` NEVER exports unscanned ancestor objects.
func StageRelayCandidate(ctx context.Context, worktreeDir string, opts RelayStageOptions) (RelayCandidate, error) {
	if strings.TrimSpace(worktreeDir) == "" {
		return RelayCandidate{}, errors.New("worktree directory is required")
	}
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, worktreeDir)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("create isolated git shadow for relay candidate: %w", err)
	}
	defer cleanupShadow()

	boundary := opts.Boundary
	if boundary == nil {
		boundary = egress.New(scrubber.NewRegistry())
	}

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

	// Seed the temp index from HEAD inside the private shadow repo, then stage working tree.
	if _, err := runShadowGit(ctx, shadow, tempIndex, nil, "read-tree", "HEAD"); err != nil {
		return RelayCandidate{}, fmt.Errorf("seed temp index: %w", err)
	}
	if _, err := runShadowGit(ctx, shadow, tempIndex, nil, "add", "--all", "."); err != nil {
		return RelayCandidate{}, fmt.Errorf("stage working tree into temp index: %w", err)
	}

	rawTreeOID, err := runShadowGit(ctx, shadow, tempIndex, nil, "write-tree")
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("write initial candidate tree: %w", err)
	}
	rawTreeOID = strings.TrimSpace(rawTreeOID)

	// Inspect ONLY the immutable blobs referenced by rawTreeOID using NUL-delimited ls-tree -z.
	lsOut, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, tempIndex, nil, "ls-tree", "-r", "-l", "-z", rawTreeOID)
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

		blobBytes, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, tempIndex, nil, "cat-file", "blob", blobOID)
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("read candidate blob %s (%s): %w", blobOID, relPath, err)
		}
		scrubbed, stats, scrubErr := boundary.Text(blobBytes)
		if scrubErr != nil || stats.RedactedCount > 0 || stats.OmittedFields > 0 || stats.WithheldSpans > 0 || !bytes.Equal(scrubbed, blobBytes) {
			excluded = append(excluded, relPath)
			continue
		}

		kept = append(kept, CandidateEntry{Path: relPath, Mode: mode, BlobOID: blobOID, Size: size})
		totalBytes += size
	}

	// Prune excluded paths from the temp index and fail closed on ANY prune error.
	finalTreeOID := rawTreeOID
	if len(excluded) > 0 {
		for _, path := range excluded {
			if _, err := runShadowGit(ctx, shadow, tempIndex, nil, "rm", "--cached", "--force", "--quiet", "--", path); err != nil {
				return RelayCandidate{}, fmt.Errorf("prune excluded path %q: %w", path, err)
			}
		}
		finalTreeOID, err = runShadowGit(ctx, shadow, tempIndex, nil, "write-tree")
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("write scrubbed candidate tree: %w", err)
		}
		finalTreeOID = strings.TrimSpace(finalTreeOID)
	}

	// Verify the final tree contains ONLY the exact kept blob manifest & modes before committing.
	if err := verifyShadowTreeMatchesManifest(ctx, shadow, tempIndex, finalTreeOID, kept); err != nil {
		return RelayCandidate{}, err
	}

	// Create an ORPHAN commit (NO `-p parentOID`) inside the isolated shadow repo!
	commitEnv := []string{
		"GIT_AUTHOR_NAME=Symmetry Relay",
		"GIT_AUTHOR_EMAIL=relay@symmetry.local",
		"GIT_COMMITTER_NAME=Symmetry Relay",
		"GIT_COMMITTER_EMAIL=relay@symmetry.local",
	}
	candidateOID, err := runShadowGit(ctx, shadow, tempIndex, commitEnv, "commit-tree", finalTreeOID, "-m", "symmetry relay snapshot candidate")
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

// ExportCandidateBundle creates a Git bundle inside a Goal 0012 private shadow repo
// containing ONLY the already-scanned immutable orphan `candidate_oid`, failing closed
// if the commit has any parents or if the exported object set does not match the manifest.
func ExportCandidateBundle(ctx context.Context, worktreeDir string, candidate RelayCandidate, bundlePath string) error {
	if strings.TrimSpace(candidate.CandidateOID) == "" || strings.TrimSpace(bundlePath) == "" {
		return errors.New("candidate_oid and bundle_path are required")
	}
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, worktreeDir)
	if err != nil {
		return fmt.Errorf("create isolated git shadow for relay export: %w", err)
	}
	defer cleanupShadow()

	// Fail closed if candidate_oid is NOT an orphan commit (must have 0 parents).
	parentsOut, err := runShadowGit(ctx, shadow, "", nil, "rev-list", "--parents", "-n", "1", candidate.CandidateOID)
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
	if err := verifyShadowTreeMatchesManifest(ctx, shadow, "", candidate.CandidateOID, candidate.Entries); err != nil {
		return err
	}

	ref := "refs/symmetry-relay/" + candidate.CandidateOID[:12]
	if _, err := runShadowGit(ctx, shadow, "", nil, "update-ref", ref, candidate.CandidateOID); err != nil {
		return fmt.Errorf("pin relay candidate ref: %w", err)
	}
	defer func() {
		_, _ = runShadowGit(ctx, shadow, "", nil, "update-ref", "-d", ref)
	}()
	if _, err := runShadowGit(ctx, shadow, "", nil, "bundle", "create", bundlePath, ref); err != nil {
		return fmt.Errorf("create relay bundle: %w", err)
	}
	return nil
}

// ImportCandidateBundle verifies and imports a consented Git bundle into a destination
// worktree using Goal 0012 shadow-repo isolation, stages & verifies all blobs + file modes
// in a clean fenced temp directory FIRST, and copies into the destination using `os.OpenRoot`
// (no-follow symlink/reparse containment) so a symlink can NEVER escape the destination checkout
// and partial errors never leave half-written destination files (New P1, P2-09).
func ImportCandidateBundle(ctx context.Context, destWorktreeDir, bundlePath, expectedCandidateOID, expectedManifestSHA string) (RelayCandidate, error) {
	if strings.TrimSpace(destWorktreeDir) == "" || strings.TrimSpace(bundlePath) == "" {
		return RelayCandidate{}, errors.New("destination worktree and bundle path are required")
	}
	if strings.TrimSpace(expectedCandidateOID) == "" || strings.TrimSpace(expectedManifestSHA) == "" {
		return RelayCandidate{}, errors.New("expected candidate_oid and file_manifest_sha256 are required")
	}
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, destWorktreeDir)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("create isolated git shadow for relay import: %w", err)
	}
	defer cleanupShadow()
	destWorktreeDir = shadow.WorkTree

	// Fetch strictly inside the ephemeral isolated shadow repo (never mutates real repo config/refs).
	if _, err := runShadowGit(ctx, shadow, "", nil, "bundle", "verify", bundlePath); err != nil {
		return RelayCandidate{}, fmt.Errorf("verify relay bundle: %w", err)
	}
	sourceRef := "refs/symmetry-relay/" + expectedCandidateOID[:12]
	destRef := "refs/symmetry-relay/import-" + expectedCandidateOID[:12]
	if _, err := runShadowGit(ctx, shadow, "", nil, "fetch", "--no-tags", bundlePath, sourceRef+":"+destRef); err != nil {
		return RelayCandidate{}, fmt.Errorf("fetch relay bundle: %w", err)
	}
	defer func() {
		_, _ = runShadowGit(ctx, shadow, "", nil, "update-ref", "-d", destRef)
	}()

	actualOID, err := runShadowGit(ctx, shadow, "", nil, "rev-parse", "--verify", destRef)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("resolve imported candidate oid: %w", err)
	}
	actualOID = strings.TrimSpace(actualOID)
	if actualOID != expectedCandidateOID {
		return RelayCandidate{}, fmt.Errorf("imported candidate_oid %q != expected %q", actualOID, expectedCandidateOID)
	}

	// Verify the imported commit is strictly an orphan commit (0 parents).
	parentsOut, err := runShadowGit(ctx, shadow, "", nil, "rev-list", "--parents", "-n", "1", actualOID)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("inspect imported commit parents: %w", err)
	}
	if len(strings.Fields(strings.TrimSpace(parentsOut))) != 1 {
		return RelayCandidate{}, errors.New("refusing to import non-orphan candidate commit")
	}

	// Recompute manifest from imported tree blobs and confirm exact digest match!
	lsOut, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "ls-tree", "-r", "-l", "-z", actualOID)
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
		if len(fields) < 4 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return RelayCandidate{}, errors.New("imported tree contains non-blob or unsupported mode object")
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return RelayCandidate{}, err
		}
		entries = append(entries, CandidateEntry{Path: string(pathBytes), Mode: fields[0], BlobOID: fields[2], Size: size})
		totalBytes += size
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	actualManifest := manifestDigest(actualOID, entries)
	if actualManifest != expectedManifestSHA {
		return RelayCandidate{}, fmt.Errorf("imported manifest digest %q != expected %q", actualManifest, expectedManifestSHA)
	}

	// Stage and verify every blob in a clean fenced temp directory BEFORE touching
	// any destination file, preserving exact Git file modes (0644 / 0755) (New P1).
	stageDir, err := os.MkdirTemp("", "symmetry-relay-import-stage-*")
	if err != nil {
		return RelayCandidate{}, err
	}
	defer os.RemoveAll(stageDir)

	type stagedFile struct {
		relPath    string
		stagedPath string
		perm       os.FileMode
	}
	staged := make([]stagedFile, 0, len(entries))
	for _, entry := range entries {
		if err := validateRelativeImportPath(entry.Path); err != nil {
			return RelayCandidate{}, err
		}
		blob, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "cat-file", "blob", entry.BlobOID)
		if err != nil {
			return RelayCandidate{}, fmt.Errorf("read imported blob %s: %w", entry.Path, err)
		}
		if int64(len(blob)) != entry.Size {
			return RelayCandidate{}, fmt.Errorf("imported blob %s size %d != manifest size %d", entry.Path, len(blob), entry.Size)
		}
		perm := os.FileMode(0o644)
		if entry.Mode == "100755" {
			perm = 0o755
		}
		sp := filepath.Join(stageDir, filepath.FromSlash(entry.Path))
		if err := os.MkdirAll(filepath.Dir(sp), 0o755); err != nil {
			return RelayCandidate{}, err
		}
		if err := os.WriteFile(sp, blob, perm); err != nil {
			return RelayCandidate{}, err
		}
		staged = append(staged, stagedFile{relPath: entry.Path, stagedPath: sp, perm: perm})
	}

	// Pre-flight EVERY destination path component for symlinks/reparse points BEFORE
	// writing a single byte to the destination checkout (New P1).
	destRoot, err := os.OpenRoot(destWorktreeDir)
	if err != nil {
		return RelayCandidate{}, fmt.Errorf("open destination root %q: %w", destWorktreeDir, err)
	}
	defer destRoot.Close()

	for _, sf := range staged {
		if err := rejectDestinationSymlinks(destRoot, sf.relPath); err != nil {
			return RelayCandidate{}, err
		}
	}

	// Materialize into the destination strictly through os.Root (no-follow containment)
	// and preserve exact file mode!
	for _, sf := range staged {
		if err := copyStagedIntoRoot(destRoot, sf.relPath, sf.stagedPath, sf.perm); err != nil {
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

func validateRelativeImportPath(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || strings.ContainsRune(rel, 0) {
		return fmt.Errorf("invalid imported path %q", rel)
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || part == ".git" {
			return fmt.Errorf("unsafe imported path component in %q", rel)
		}
	}
	return nil
}

// rejectDestinationSymlinks walks every existing path component inside destRoot via
// root.Lstat and fails closed if ANY existing directory component or target path is
// a symlink or reparse point (or if an intermediate component is a non-directory).
func rejectDestinationSymlinks(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for i, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("inspect destination path %q: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to follow symlink at destination path %q", cur)
		}
		isLeaf := i == len(parts)-1
		if !isLeaf && !info.IsDir() {
			return fmt.Errorf("destination parent %q is not a directory", cur)
		}
		if isLeaf && info.IsDir() {
			return fmt.Errorf("destination file %q collides with existing directory", cur)
		}
	}
	return nil
}

func copyStagedIntoRoot(root *os.Root, rel, stagedPath string, perm os.FileMode) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for i := range len(parts) - 1 {
		if cur == "" {
			cur = parts[i]
		} else {
			cur = cur + "/" + parts[i]
		}
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create destination dir %q: %w", cur, err)
		}
		info, err := root.Lstat(cur)
		if err != nil {
			return fmt.Errorf("verify destination dir %q: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("refusing to traverse non-directory/symlink %q", cur)
		}
	}
	// Re-check leaf right before open to prevent TOCTOU symlink swaps.
	if info, err := root.Lstat(rel); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlink %q", rel)
	}
	src, err := os.Open(stagedPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("open destination file %q: %w", rel, err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	_ = dst.Chmod(perm)
	return dst.Close()
}

func verifyShadowTreeMatchesManifest(ctx context.Context, shadow worktreeid.IsolatedShadow, indexFile, treeish string, kept []CandidateEntry) error {
	lsOut, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, indexFile, nil, "ls-tree", "-r", "-l", "-z", treeish)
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
		if !ok || want.BlobOID != fields[2] || (want.Mode != "" && want.Mode != fields[0]) {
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
		mode := entry.Mode
		if mode == "" {
			mode = "100644"
		}
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d\n", entry.Path, mode, entry.BlobOID, entry.Size)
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

func runShadowGit(ctx context.Context, shadow worktreeid.IsolatedShadow, indexFile string, extraEnv []string, subcommand string, args ...string) (string, error) {
	out, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, indexFile, extraEnv, subcommand, args...)
	return string(out), err
}
