package agentswitch

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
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

	kept := make([]CandidateEntry, 0)
	excluded := make([]string, 0)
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
	candidate, _, cleanup, err := ImportCandidateBundleTransactional(ctx, destWorktreeDir, bundlePath, expectedCandidateOID, expectedManifestSHA)
	if cleanup != nil {
		cleanup()
	}
	return candidate, err
}

// ImportCandidateBundleTransactional performs the full no-follow staged import and returns
// BOTH a `rollback` function (restoring every overwritten/deleted file if Control completion
// rejects!) and a `cleanup` function (deleting the backup directory once settled) (R3 New P1).
func ImportCandidateBundleTransactional(ctx context.Context, destWorktreeDir, bundlePath, expectedCandidateOID, expectedManifestSHA string) (RelayCandidate, func() error, func(), error) {
	return ImportCandidateBundleRecoverable(ctx, destWorktreeDir, bundlePath, expectedCandidateOID, expectedManifestSHA, "", nil, "")
}

// ImportCandidateBundleRecoverable stages blobs, backs up ALL destination files that will
// be overwritten or deleted, persists a durable recovery record in `journal` BEFORE touching
// ANY destination file, promotes files through anchored no-follow component opens, and
// returns `(candidate, rollbackDest, cleanupBackup, err)` (R3 New P1). Backups live under
// `backupRoot`; recovery state lives only in the caller's single-writer state store.
func ImportCandidateBundleRecoverable(
	ctx context.Context,
	destWorktreeDir, bundlePath, expectedCandidateOID, expectedManifestSHA string,
	transferID string, journal RelayRecoveryJournalStore, backupRoot string,
	worktreeIDs ...string,
) (RelayCandidate, func() error, func(), error) {
	if strings.TrimSpace(destWorktreeDir) == "" || strings.TrimSpace(bundlePath) == "" {
		return RelayCandidate{}, nil, nil, errors.New("destination worktree and bundle path are required")
	}
	if strings.TrimSpace(expectedCandidateOID) == "" || strings.TrimSpace(expectedManifestSHA) == "" {
		return RelayCandidate{}, nil, nil, errors.New("expected candidate_oid and file_manifest_sha256 are required")
	}
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, destWorktreeDir)
	if err != nil {
		return RelayCandidate{}, nil, nil, fmt.Errorf("create isolated git shadow for relay import: %w", err)
	}
	defer cleanupShadow()
	destWorktreeDir = shadow.WorkTree

	// Fetch strictly inside the ephemeral isolated shadow repo (never mutates real repo config/refs).
	if _, err := runShadowGit(ctx, shadow, "", nil, "bundle", "verify", bundlePath); err != nil {
		return RelayCandidate{}, nil, nil, fmt.Errorf("verify relay bundle: %w", err)
	}
	sourceRef := "refs/symmetry-relay/" + expectedCandidateOID[:12]
	destRef := "refs/symmetry-relay/import-" + expectedCandidateOID[:12]
	if _, err := runShadowGit(ctx, shadow, "", nil, "fetch", "--no-tags", bundlePath, sourceRef+":"+destRef); err != nil {
		return RelayCandidate{}, nil, nil, fmt.Errorf("fetch relay bundle: %w", err)
	}
	defer func() {
		_, _ = runShadowGit(ctx, shadow, "", nil, "update-ref", "-d", destRef)
	}()

	actualOID, err := runShadowGit(ctx, shadow, "", nil, "rev-parse", "--verify", destRef)
	if err != nil {
		return RelayCandidate{}, nil, nil, fmt.Errorf("resolve imported candidate oid: %w", err)
	}
	actualOID = strings.TrimSpace(actualOID)
	if actualOID != expectedCandidateOID {
		return RelayCandidate{}, nil, nil, fmt.Errorf("imported candidate_oid %q != expected %q", actualOID, expectedCandidateOID)
	}

	// Verify the imported commit is strictly an orphan commit (0 parents).
	parentsOut, err := runShadowGit(ctx, shadow, "", nil, "rev-list", "--parents", "-n", "1", actualOID)
	if err != nil {
		return RelayCandidate{}, nil, nil, fmt.Errorf("inspect imported commit parents: %w", err)
	}
	if len(strings.Fields(strings.TrimSpace(parentsOut))) != 1 {
		return RelayCandidate{}, nil, nil, errors.New("refusing to import non-orphan candidate commit")
	}

	// Recompute manifest from imported tree blobs and confirm exact digest match!
	lsOut, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "ls-tree", "-r", "-l", "-z", actualOID)
	if err != nil {
		return RelayCandidate{}, nil, nil, fmt.Errorf("list imported blobs: %w", err)
	}
	var entries []CandidateEntry
	var totalBytes int64
	for _, rec := range bytes.Split(lsOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaBytes, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return RelayCandidate{}, nil, nil, errors.New("malformed imported ls-tree record")
		}
		fields := strings.Fields(string(metaBytes))
		if len(fields) < 4 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return RelayCandidate{}, nil, nil, errors.New("imported tree contains non-blob or unsupported mode object")
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return RelayCandidate{}, nil, nil, err
		}
		entries = append(entries, CandidateEntry{Path: string(pathBytes), Mode: fields[0], BlobOID: fields[2], Size: size})
		totalBytes += size
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	actualManifest := manifestDigest(actualOID, entries)
	if actualManifest != expectedManifestSHA {
		return RelayCandidate{}, nil, nil, fmt.Errorf("imported manifest digest %q != expected %q", actualManifest, expectedManifestSHA)
	}

	// Stage and verify every blob in a clean fenced temp directory BEFORE touching
	// any destination file, preserving exact Git file modes (0644 / 0755) (New P1).
	stageDir, err := os.MkdirTemp("", "symmetry-relay-import-stage-*")
	if err != nil {
		return RelayCandidate{}, nil, nil, err
	}
	defer os.RemoveAll(stageDir)
	var localWTID, controlWTID string
	if len(worktreeIDs) > 0 {
		localWTID = worktreeIDs[0]
	}
	if len(worktreeIDs) > 1 {
		controlWTID = worktreeIDs[1]
	}

	type stagedFile struct {
		relPath    string
		stagedPath string
		perm       os.FileMode
	}
	staged := make([]stagedFile, 0, len(entries))
	for _, entry := range entries {
		if err := validateRelativeImportPath(entry.Path); err != nil {
			return RelayCandidate{}, nil, nil, err
		}
		blob, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "cat-file", "blob", entry.BlobOID)
		if err != nil {
			return RelayCandidate{}, nil, nil, fmt.Errorf("read imported blob %s: %w", entry.Path, err)
		}
		if int64(len(blob)) != entry.Size {
			return RelayCandidate{}, nil, nil, fmt.Errorf("imported blob %s size %d != manifest size %d", entry.Path, len(blob), entry.Size)
		}
		perm := os.FileMode(0o644)
		if entry.Mode == "100755" {
			perm = 0o755
		}
		sp := filepath.Join(stageDir, filepath.FromSlash(entry.Path))
		if err := os.MkdirAll(filepath.Dir(sp), 0o755); err != nil {
			return RelayCandidate{}, nil, nil, err
		}
		if err := os.WriteFile(sp, blob, perm); err != nil {
			return RelayCandidate{}, nil, nil, err
		}
		staged = append(staged, stagedFile{relPath: entry.Path, stagedPath: sp, perm: perm})
	}

	// Pre-flight EVERY destination path component for symlinks/reparse points BEFORE
	// writing a single byte to the destination checkout (New P1).
	destRoot, err := os.OpenRoot(destWorktreeDir)
	if err != nil {
		return RelayCandidate{}, nil, nil, fmt.Errorf("open destination root %q: %w", destWorktreeDir, err)
	}
	if err := scanDestinationNoSymlinks(destWorktreeDir); err != nil {
		_ = destRoot.Close()
		return RelayCandidate{}, nil, nil, err
	}

	wantPaths := make(map[string]struct{}, len(staged))
	for _, sf := range staged {
		if err := rejectDestinationSymlinks(destRoot, sf.relPath); err != nil {
			_ = destRoot.Close()
			return RelayCandidate{}, nil, nil, err
		}
		wantPaths[sf.relPath] = struct{}{}
	}

	// R3 New P1: Capture a clean backup of ALL affected destination files (overwritten AND
	// extra deleted paths) and persist a durable recovery journal BEFORE mutating ANY
	// destination file so crashes mid-promotion are deterministically recoverable!
	backupParent := ""
	if backupRoot != "" {
		backupParent = backupRoot
		if err := os.MkdirAll(backupParent, 0o700); err != nil {
			_ = destRoot.Close()
			return RelayCandidate{}, nil, nil, err
		}
	}
	backupDir, err := os.MkdirTemp(backupParent, "symmetry-relay-backup-*")
	if err != nil {
		_ = destRoot.Close()
		return RelayCandidate{}, nil, nil, err
	}

	extraPaths, err := findExtraDestinationFiles(destWorktreeDir, wantPaths)
	if err != nil {
		_ = destRoot.Close()
		_ = os.RemoveAll(backupDir)
		return RelayCandidate{}, nil, nil, err
	}

	var backups []RelayRecoveryEntry
	backupOne := func(rel string, requireExisting bool) error {
		parentRoot, leaf, err := openAnchoredParentNoFollow(destRoot, rel, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && !requireExisting {
				backups = append(backups, RelayRecoveryEntry{RelPath: rel, Existed: false})
				return nil
			}
			return err
		}
		defer parentRoot.Close()
		raw, perm, existed, err := readRegularFileNoFollow(parentRoot, leaf)
		if err != nil {
			return fmt.Errorf("backup destination path %q: %w", rel, err)
		}
		rec := RelayRecoveryEntry{RelPath: rel, Existed: existed, Perm: perm}
		if existed {
			bp := filepath.Join(backupDir, filepath.FromSlash(rel))
			if mkErr := os.MkdirAll(filepath.Dir(bp), 0o700); mkErr != nil {
				return mkErr
			}
			bf, bErr := os.OpenFile(bp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if bErr != nil {
				return bErr
			}
			if _, wErr := bf.Write(raw); wErr != nil {
				_ = bf.Close()
				return wErr
			}
			if sErr := bf.Sync(); sErr != nil {
				_ = bf.Close()
				return sErr
			}
			if cErr := bf.Close(); cErr != nil {
				return cErr
			}
			rec.BackupPath = bp
		}
		backups = append(backups, rec)
		return nil
	}
	for _, sf := range staged {
		if err := backupOne(sf.relPath, false); err != nil {
			_ = destRoot.Close()
			_ = os.RemoveAll(backupDir)
			return RelayCandidate{}, nil, nil, err
		}
	}
	for _, extra := range extraPaths {
		if err := backupOne(extra, true); err != nil {
			_ = destRoot.Close()
			_ = os.RemoveAll(backupDir)
			return RelayCandidate{}, nil, nil, err
		}
	}

	// Collect any parent directories that do not yet exist so rollback can remove them cleanly.
	var createdDirs []string
	seenNewDir := map[string]struct{}{}
	for _, sf := range staged {
		parts := strings.Split(sf.relPath, "/")
		cur := ""
		for _, seg := range parts[:len(parts)-1] {
			if cur == "" {
				cur = seg
			} else {
				cur = cur + "/" + seg
			}
			if _, seen := seenNewDir[cur]; seen {
				continue
			}
			if _, stErr := destRoot.Lstat(cur); errors.Is(stErr, os.ErrNotExist) {
				seenNewDir[cur] = struct{}{}
				createdDirs = append(createdDirs, cur)
			}
		}
	}

	if err := SaveRelayRecoveryJournal(ctx, journal, RelayRecoveryJournal{
		TransferID:        transferID,
		DestDir:           destWorktreeDir,
		LocalWorktreeID:   localWTID,
		ControlWorktreeID: controlWTID,
		BackupDir:         backupDir,
		CandidateOID:      actualOID,
		ManifestSHA256:    expectedManifestSHA,
		Entries:           backups,
		CreatedDirs:       createdDirs,
	}); err != nil {
		_ = destRoot.Close()
		_ = os.RemoveAll(backupDir)
		return RelayCandidate{}, nil, nil, fmt.Errorf("persist relay recovery journal before mutation: %w", err)
	}

	rollbackDest := func() error {
		// Destructive rollback is the last operation that needs the anchored
		// destination root; close it so a retained backup on Windows does not
		// pin the destination directory handle after a failed marker write.
		defer func() { _ = destRoot.Close() }()
		return rollbackWithEntries(destRoot, backups, createdDirs)
	}

	cleanupFn := func() {
		_ = destRoot.Close()
		// Settlement cleanup must still run when the caller's context was cancelled by a
		// completed turn, otherwise a stale recovery record would block the next import.
		_ = DeleteRelayRecoveryJournal(context.WithoutCancel(ctx), journal, transferID)
		_ = os.RemoveAll(backupDir)
	}

	failWithRollback := func(cause error) (RelayCandidate, func() error, func(), error) {
		if rbErr := rollbackDest(); rbErr != nil {
			_ = destRoot.Close()
			return RelayCandidate{}, nil, nil, fmt.Errorf("%w (rollback failed; backup retained at %s: %v)", cause, backupDir, rbErr)
		}
		_ = destRoot.Close()
		// R3 New P1: Retain a durable `rollback_completed: true` record when a journal store is
		// configured so the outer layer can settle Control + local SQLite fence first and
		// remove the record only after BOTH settlements succeed!
		// If writing the `RollbackCompleted: true` record fails, return the error immediately
		// and DO NOT delete BackupDir so recovery can safely retry!
		if journal != nil {
			j := RelayRecoveryJournal{
				TransferID:        transferID,
				DestDir:           destWorktreeDir,
				LocalWorktreeID:   localWTID,
				ControlWorktreeID: controlWTID,
				BackupDir:         backupDir,
				CandidateOID:      actualOID,
				ManifestSHA256:    expectedManifestSHA,
				RollbackCompleted: true,
				Entries:           backups,
				CreatedDirs:       createdDirs,
			}
			if wErr := SaveRelayRecoveryJournal(ctx, journal, j); wErr != nil {
				return RelayCandidate{}, nil, nil, fmt.Errorf("%w (persist rollback_completed marker failed; backup retained at %s: %v)", cause, backupDir, wErr)
			}
			_ = os.RemoveAll(backupDir)
		} else {
			_ = os.RemoveAll(backupDir)
		}
		return RelayCandidate{}, nil, nil, cause
	}

	// Materialize into the destination strictly through anchored no-follow parent *os.Root
	// handles + O_EXCL temp-file + Rename inside the anchored parent (R3 New P1).
	for _, sf := range staged {
		if err := copyStagedIntoRootAtomic(destRoot, sf.relPath, sf.stagedPath, sf.perm); err != nil {
			return failWithRollback(err)
		}
	}

	// R3 New P1: Remove extra non-.git files in destination not present in the consented orphan tree!
	for _, extra := range extraPaths {
		parentRoot, leaf, err := openAnchoredParentNoFollow(destRoot, extra, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return failWithRollback(err)
		}
		if info, stErr := parentRoot.Lstat(leaf); stErr == nil && (info.Mode()&os.ModeSymlink != 0 || info.IsDir()) {
			_ = parentRoot.Close()
			return failWithRollback(fmt.Errorf("refusing to delete non-regular/symlink extra path %q", extra))
		}
		rmErr := parentRoot.Remove(leaf)
		_ = parentRoot.Close()
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return failWithRollback(fmt.Errorf("remove extra destination path %q: %w", extra, rmErr))
		}
	}

	// R3 New P1: Compute the returned manifest digest by READING BACK the actual resulting
	// destination tree strictly through anchored no-follow handles (NEVER bare pathname opens)!
	expectedModes := make(map[string]string, len(entries))
	for _, e := range entries {
		expectedModes[e.Path] = e.Mode
	}
	readbackEntries, readbackBytes, err := readBackDestinationTreeNoFollow(destRoot, expectedModes, shadow.ObjectFormat)
	if err != nil {
		return failWithRollback(fmt.Errorf("read back destination checkout: %w", err))
	}
	readbackManifest := manifestDigest(actualOID, readbackEntries)
	if readbackManifest != expectedManifestSHA {
		return failWithRollback(fmt.Errorf("destination readback manifest %q != expected %q", readbackManifest, expectedManifestSHA))
	}

	return RelayCandidate{
		CandidateOID:   actualOID,
		ManifestSHA256: readbackManifest,
		Entries:        readbackEntries,
		TotalBytes:     readbackBytes,
	}, rollbackDest, cleanupFn, nil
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

func scanDestinationNoSymlinks(destWorktreeDir string) error {
	return filepath.WalkDir(destWorktreeDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(destWorktreeDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to import into destination containing symlink %q", filepath.ToSlash(rel))
		}
		return nil
	})
}

func findExtraDestinationFiles(destWorktreeDir string, want map[string]struct{}) ([]string, error) {
	var extras []string
	err := filepath.WalkDir(destWorktreeDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(destWorktreeDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if _, ok := want[slash]; !ok {
			extras = append(extras, slash)
		}
		return nil
	})
	sort.Strings(extras)
	return extras, err
}

// copyStagedIntoRootAtomic opens the anchored parent *os.Root component-by-component with
// strict OS no-follow verification (O_NOFOLLOW|O_DIRECTORY + dev/ino on Linux; NtCreateFile
// FILE_OPEN_REPARSE_POINT + handle identity on Windows) and atomically replaces leaf with
// a brand-new inode via unique attempt-scoped O_CREAT|O_EXCL temp file + atomic rename
// (so hard links outside the consented checkout can NEVER be mutated in-place, and ONLY
// this attempt's own temp file is cleaned up on error!) (R3 New P1).
func copyStagedIntoRootAtomic(root *os.Root, rel, stagedPath string, perm os.FileMode) error {
	parentRoot, leaf, err := openAnchoredParentNoFollow(root, rel, true)
	if err != nil {
		return fmt.Errorf("anchor destination parent for %q: %w", rel, err)
	}
	defer parentRoot.Close()

	if info, err := parentRoot.Lstat(leaf); err == nil && (info.Mode()&os.ModeSymlink != 0 || info.IsDir()) {
		return fmt.Errorf("refusing to overwrite symlink %q", rel)
	}
	raw, err := os.ReadFile(stagedPath)
	if err != nil {
		return err
	}
	return writeRegularFileNoFollow(parentRoot, leaf, raw, perm)
}

// readBackDestinationTreeNoFollow walks and hashes every resulting non-.git file strictly
// through anchored no-follow *os.Root / kernel handles (O_NOFOLLOW on Linux,
// NtCreateFile(FILE_OPEN_REPARSE_POINT) on Windows) and computes exact Git blob OIDs in the
// repository's object format directly from the verified handle bytes without reopening
// pathnames (R3 New P1).
func readBackDestinationTreeNoFollow(destRoot *os.Root, expectedModes map[string]string, objectFormat string) ([]CandidateEntry, int64, error) {
	var entries []CandidateEntry
	var totalBytes int64
	var walk func(cur *os.Root, prefix string) error
	walk = func(cur *os.Root, prefix string) error {
		dir, err := cur.Open(".")
		if err != nil {
			return err
		}
		names, err := dir.Readdirnames(-1)
		_ = dir.Close()
		if err != nil {
			return err
		}
		sort.Strings(names)
		for _, name := range names {
			if name == ".git" {
				continue
			}
			rel := name
			if prefix != "" {
				rel = prefix + "/" + name
			}
			info, err := cur.Lstat(name)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("destination readback encountered symlink %q", rel)
			}
			if info.IsDir() {
				childRoot, err := openChildDirNoFollow(cur, name, false)
				if err != nil {
					return err
				}
				wErr := walk(childRoot, rel)
				_ = childRoot.Close()
				if wErr != nil {
					return wErr
				}
				continue
			}
			raw, perm, existed, err := readRegularFileNoFollow(cur, name)
			if err != nil {
				return fmt.Errorf("read back destination file %q: %w", rel, err)
			}
			if !existed {
				return fmt.Errorf("destination file %q vanished during readback", rel)
			}
			mode := "100644"
			if perm&0o111 != 0 || (expectedModes[rel] == "100755" && os.PathSeparator == '\\') {
				mode = "100755"
			}
			entries = append(entries, CandidateEntry{
				Path:    rel,
				Mode:    mode,
				BlobOID: gitBlobHash(raw, objectFormat),
				Size:    int64(len(raw)),
			})
			totalBytes += int64(len(raw))
		}
		return nil
	}
	err := walk(destRoot, "")
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, totalBytes, nil
}

// gitBlobHash hashes content the way the repository's object format does, so a readback
// manifest is comparable with `ls-tree` OIDs in both SHA-1 and SHA-256 repositories.
func gitBlobHash(content []byte, objectFormat string) string {
	var h hash.Hash
	if objectFormat == "sha256" {
		h = sha256.New()
	} else {
		h = sha1.New()
	}
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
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
