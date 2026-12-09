package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	provenanceFileName = ".symmetry-provenance.json"
	bundleManifestsDir = "bundles"
)

// StagedBundle is an immutable content-addressed cache entry.
type StagedBundle struct {
	Root           string
	ManifestSHA256 string
	Artifacts      map[string]string
}

// StageBundle validates and writes an immutable content-addressed bundle under
// <bundleRoot>/bundles/<manifest_sha256>. Existing content is verified, never
// overwritten.
func StageBundle(bundleRoot string, revision BundleRevision) (StagedBundle, error) {
	if strings.TrimSpace(bundleRoot) == "" {
		return StagedBundle{}, errors.New("harnesssync: bundle cache root is required")
	}
	if !filepath.IsAbs(bundleRoot) {
		absolute, err := filepath.Abs(bundleRoot)
		if err != nil {
			return StagedBundle{}, err
		}
		bundleRoot = absolute
	}
	if err := SealBundle(&revision); err != nil {
		return StagedBundle{}, err
	}
	manifestsRoot := filepath.Join(bundleRoot, bundleManifestsDir)
	if err := os.MkdirAll(manifestsRoot, 0o700); err != nil {
		return StagedBundle{}, fmt.Errorf("harnesssync: create bundle root: %w", err)
	}
	target := filepath.Join(manifestsRoot, revision.ManifestSHA256)
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return StagedBundle{}, fmt.Errorf("%w: staged bundle path is a symlink", ErrUnsafePath)
		}
		if err := verifyStagedBundle(target, revision); err != nil {
			return StagedBundle{}, err
		}
		return stagedResult(target, revision), nil
	} else if !os.IsNotExist(err) {
		return StagedBundle{}, err
	}
	temporary, err := os.MkdirTemp(manifestsRoot, ".stage-")
	if err != nil {
		return StagedBundle{}, err
	}
	cleanup := temporary
	defer func() {
		if cleanup != "" {
			_ = os.RemoveAll(cleanup)
		}
	}()
	for _, artifact := range revision.Artifacts {
		artifactRoot := filepath.Join(temporary, "artifacts", artifact.ID)
		if err := os.MkdirAll(artifactRoot, 0o755); err != nil {
			return StagedBundle{}, err
		}
		for _, file := range artifact.Files {
			destination, err := filePathWithin(artifactRoot, file.Path)
			if err != nil {
				return StagedBundle{}, err
			}
			if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
				return StagedBundle{}, err
			}
			mode := file.Mode.Perm()
			if mode == 0 {
				mode = 0o644
			}
			if err := os.WriteFile(destination, file.Content, mode); err != nil {
				return StagedBundle{}, err
			}
			if err := os.Chmod(destination, mode); err != nil {
				return StagedBundle{}, err
			}
		}
	}
	record := manifestRecord{
		ManifestSHA256: revision.ManifestSHA256,
		RevisionID:     revision.ID,
		Revision:       revision.Revision,
		GitCommitOID:   revision.GitCommitOID,
		Artifacts:      make(map[string]string, len(revision.Artifacts)),
	}
	for _, artifact := range revision.Artifacts {
		record.Artifacts[artifact.ID] = artifact.ContentSHA256
	}
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return StagedBundle{}, err
	}
	if err := os.WriteFile(filepath.Join(temporary, "manifest.json"), append(encoded, '\n'), 0o644); err != nil {
		return StagedBundle{}, err
	}
	if err := os.Rename(temporary, target); err != nil {
		if info, statErr := os.Lstat(target); statErr == nil && info.IsDir() {
			if verifyErr := verifyStagedBundle(target, revision); verifyErr != nil {
				return StagedBundle{}, verifyErr
			}
			return stagedResult(target, revision), nil
		}
		return StagedBundle{}, err
	}
	cleanup = ""
	return stagedResult(target, revision), nil
}

type manifestRecord struct {
	ManifestSHA256 string            `json:"manifest_sha256"`
	RevisionID     string            `json:"revision_id"`
	Revision       int64             `json:"revision"`
	GitCommitOID   string            `json:"git_commit_oid,omitempty"`
	Artifacts      map[string]string `json:"artifacts"`
}

func stagedResult(root string, revision BundleRevision) StagedBundle {
	staged := StagedBundle{
		Root:           root,
		ManifestSHA256: revision.ManifestSHA256,
		Artifacts:      make(map[string]string, len(revision.Artifacts)),
	}
	for _, artifact := range revision.Artifacts {
		staged.Artifacts[artifact.ID] = filepath.Join(root, "artifacts", artifact.ID)
	}
	return staged
}

func verifyStagedBundle(root string, revision BundleRevision) error {
	encoded, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		return fmt.Errorf("%w: read staged manifest: %v", ErrBundleIntegrity, err)
	}
	var record manifestRecord
	if err := json.Unmarshal(encoded, &record); err != nil {
		return fmt.Errorf("%w: parse staged manifest: %v", ErrBundleIntegrity, err)
	}
	if record.ManifestSHA256 != revision.ManifestSHA256 {
		return fmt.Errorf("%w: staged manifest digest %q, want %q", ErrBundleIntegrity, record.ManifestSHA256, revision.ManifestSHA256)
	}
	expected := map[string]ArtifactFile{}
	for _, artifact := range revision.Artifacts {
		for _, file := range artifact.Files {
			relative := filepath.ToSlash(filepath.Join("artifacts", artifact.ID, file.Path))
			expected[relative] = file
		}
	}
	expected["manifest.json"] = ArtifactFile{}
	for _, artifact := range revision.Artifacts {
		if record.Artifacts[artifact.ID] != artifact.ContentSHA256 {
			return fmt.Errorf("%w: staged artifact %q digest mismatch", ErrBundleIntegrity, artifact.ID)
		}
	}
	for relative, file := range expected {
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relative)))
		if err != nil {
			return fmt.Errorf("%w: staged file %s is missing: %v", ErrBundleIntegrity, relative, err)
		}
		if relative != "manifest.json" && !bytes.Equal(content, file.Content) {
			return fmt.Errorf("%w: staged content mismatch at %s", ErrBundleIntegrity, relative)
		}
	}
	return filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if relative == "." {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: staged bundle contains symlink %s", ErrBundleIntegrity, relative)
		}
		if entry.IsDir() {
			return nil
		}
		file, ok := expected[relative]
		if !ok {
			return fmt.Errorf("%w: unexpected staged file %s", ErrBundleIntegrity, relative)
		}
		if relative == "manifest.json" {
			return nil
		}
		content, err := os.ReadFile(current)
		if err != nil {
			return err
		}
		if !bytes.Equal(content, file.Content) {
			return fmt.Errorf("%w: staged content mismatch at %s", ErrBundleIntegrity, relative)
		}
		return nil
	})
}

func sortedArtifacts(revision BundleRevision) []Artifact {
	sorted := append([]Artifact(nil), revision.Artifacts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	return sorted
}
