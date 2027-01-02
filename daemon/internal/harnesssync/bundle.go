package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// StagedBundle is an immutable content-addressed cache entry.
type StagedBundle struct {
	Root           string
	Directory      string
	ManifestSHA256 string
	Artifacts      map[string]string
}

// StageBundle validates and writes an immutable content-addressed bundle under
// <bundleRoot>/bundles/<manifest_sha256>. Existing content is verified, never
// overwritten. The cache root and its bundles directory are opened as trusted
// roots, so an intermediate link cannot redirect staging.
func StageBundle(bundleRoot string, revision BundleRevision) (StagedBundle, error) {
	if strings.TrimSpace(bundleRoot) == "" {
		return StagedBundle{}, errors.New("harnesssync: bundle cache root is required")
	}
	sealed, err := sealedRevision(revision)
	if err != nil {
		return StagedBundle{}, err
	}
	root, err := openRoot(bundleRoot, true)
	if err != nil {
		return StagedBundle{}, fmt.Errorf("harnesssync: open bundle root: %w", err)
	}
	defer root.Close()
	manifests, err := openSubRoot(root, bundleManifestsDir, 0o700)
	if err != nil {
		return StagedBundle{}, fmt.Errorf("harnesssync: open bundle root: %w", err)
	}
	defer manifests.Close()
	return stageInto(manifests, sealed)
}

// VerifyStagedBundle verifies an already-staged content-addressed bundle under
// <bundleRoot>/bundles/<manifest_sha256> against the sealed revision, including
// manifest/artifact digests, exact file bytes, platform-enforced permission modes,
// and absence of symlinks or unexpected extra files (P1-01).
func VerifyStagedBundle(bundleRoot string, revision BundleRevision) error {
	if strings.TrimSpace(bundleRoot) == "" {
		return errors.New("harnesssync: bundle cache root is required")
	}
	sealed, err := sealedRevision(revision)
	if err != nil {
		return err
	}
	root, err := openRoot(bundleRoot, false)
	if err != nil {
		return fmt.Errorf("%w: open bundle root: %v", ErrBundleIntegrity, err)
	}
	defer root.Close()
	manifests, err := openSubRoot(root, bundleManifestsDir, 0o700)
	if err != nil {
		return fmt.Errorf("%w: open bundle root: %v", ErrBundleIntegrity, err)
	}
	defer manifests.Close()
	return verifyStagedBundle(manifests, sealed.ManifestSHA256, sealed)
}

func stageInto(manifests *os.Root, revision BundleRevision) (StagedBundle, error) {
	target := revision.ManifestSHA256
	if info, err := manifests.Lstat(target); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return StagedBundle{}, fmt.Errorf("%w: staged bundle path is a symlink", ErrUnsafePath)
		}
		if err := verifyStagedBundle(manifests, target, revision); err != nil {
			return StagedBundle{}, err
		}
		return stagedResult(manifests.Name(), target, revision), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return StagedBundle{}, err
	}
	temporary, err := newTempDir(manifests, ".", ".stage-")
	if err != nil {
		return StagedBundle{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = manifests.RemoveAll(temporary)
		}
	}()
	for _, artifact := range revision.Artifacts {
		if err := writeArtifactFiles(manifests, path.Join(temporary, "artifacts", artifact.ID), artifact.Files); err != nil {
			return StagedBundle{}, err
		}
	}
	record := manifestRecord{
		ManifestSHA256: revision.ManifestSHA256,
		Artifacts:      make(map[string]string, len(revision.Artifacts)),
	}
	for _, artifact := range revision.Artifacts {
		record.Artifacts[artifact.ID] = artifact.ContentSHA256
	}
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return StagedBundle{}, err
	}
	if err := writeFileInRoot(manifests, path.Join(temporary, "manifest.json"), append(encoded, '\n'), 0o644); err != nil {
		return StagedBundle{}, err
	}
	if err := manifests.Rename(temporary, target); err != nil {
		if info, statErr := manifests.Lstat(target); statErr == nil && info.IsDir() {
			if verifyErr := verifyStagedBundle(manifests, target, revision); verifyErr != nil {
				return StagedBundle{}, verifyErr
			}
			return stagedResult(manifests.Name(), target, revision), nil
		}
		return StagedBundle{}, err
	}
	cleanup = false
	return stagedResult(manifests.Name(), target, revision), nil
}

// manifestRecord carries only content identity. Revision identity lives in
// durable provenance and in the owned receipt, so two revisions with identical
// artifacts cannot inherit whichever revision staged first.
type manifestRecord struct {
	ManifestSHA256 string            `json:"manifest_sha256"`
	Artifacts      map[string]string `json:"artifacts"`
}

func stagedResult(name, target string, revision BundleRevision) StagedBundle {
	staged := StagedBundle{
		Root:           path.Join(name, target),
		Directory:      target,
		ManifestSHA256: revision.ManifestSHA256,
		Artifacts:      make(map[string]string, len(revision.Artifacts)),
	}
	for _, artifact := range revision.Artifacts {
		staged.Artifacts[artifact.ID] = path.Join(staged.Root, "artifacts", artifact.ID)
	}
	return staged
}

func verifyStagedBundle(root *os.Root, base string, revision BundleRevision) error {
	return verifyStagedBundleWithExtras(root, base, revision, nil)
}

func verifyStagedBundleWithExtras(root *os.Root, base string, revision BundleRevision, allowedExtras map[string]struct{}) error {
	manifest := path.Join(base, "manifest.json")
	if info, err := root.Lstat(manifest); err == nil && specialEntry(info) {
		return fmt.Errorf("%w: staged manifest is a special file or link", ErrBundleIntegrity)
	}
	encoded, err := root.ReadFile(manifest)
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
	expected := make(map[string]ArtifactFile, len(revision.Artifacts))
	for _, artifact := range revision.Artifacts {
		if record.Artifacts[artifact.ID] != artifact.ContentSHA256 {
			return fmt.Errorf("%w: staged artifact %q digest mismatch", ErrBundleIntegrity, artifact.ID)
		}
		for _, file := range artifact.Files {
			expected[path.Join("artifacts", artifact.ID, file.Path)] = file
		}
	}
	expected["manifest.json"] = ArtifactFile{}
	for name, file := range expected {
		if name == "manifest.json" {
			continue
		}
		relative := path.Join(base, name)
		info, err := root.Lstat(relative)
		if err != nil {
			return fmt.Errorf("%w: staged file %s is missing: %v", ErrBundleIntegrity, name, err)
		}
		if specialEntry(info) {
			return fmt.Errorf("%w: staged bundle contains special file or link %s", ErrBundleIntegrity, name)
		}
		if !modeEquivalent(file.Mode, info.Mode()) {
			return fmt.Errorf("%w: staged mode mismatch at %s", ErrBundleIntegrity, name)
		}
		content, err := root.ReadFile(relative)
		if err != nil {
			return fmt.Errorf("%w: read staged file %s: %v", ErrBundleIntegrity, name, err)
		}
		if !bytes.Equal(content, file.Content) {
			return fmt.Errorf("%w: staged content mismatch at %s", ErrBundleIntegrity, name)
		}
	}
	return walkTree(root, base, func(name string, info fs.FileInfo) error {
		if specialEntry(info) {
			return fmt.Errorf("%w: staged bundle contains special file or link %s", ErrBundleIntegrity, name)
		}
		if info.IsDir() {
			return nil
		}
		if _, ok := expected[name]; !ok {
			if _, extra := allowedExtras[name]; !extra {
				return fmt.Errorf("%w: unexpected staged file %s", ErrBundleIntegrity, name)
			}
		}
		return nil
	})
}
