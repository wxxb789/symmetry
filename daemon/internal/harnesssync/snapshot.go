package harnesssync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// FreezeForRun copies the content-addressed bundle into a per-run, per-revision
// frozen snapshot at <runSnapshotDir>/bundle-<manifest_sha256>-<revision_id>.
// A run binds that path so background sync can never mutate files under a live
// CLI, and an executable artifact without a current approval never reaches it.
func (engine *Engine) FreezeForRun(revision BundleRevision, runSnapshotDir string) (string, error) {
	if strings.TrimSpace(engine.BundleRoot) == "" {
		return "", errors.New("harnesssync: engine has no bundle cache root")
	}
	if strings.TrimSpace(runSnapshotDir) == "" {
		return "", errors.New("harnesssync: run snapshot directory is required")
	}
	sealed, err := sealedRevision(revision)
	if err != nil {
		return "", err
	}
	for _, artifact := range sealed.Artifacts {
		if artifact.Executable() && !engine.approved(artifact) {
			return "", fmt.Errorf("%w: artifact %q", ErrApprovalRequired, artifact.ID)
		}
	}
	staged, err := StageBundle(engine.BundleRoot, sealed)
	if err != nil {
		return "", err
	}
	runRoot, err := openRoot(runSnapshotDir, true)
	if err != nil {
		return "", err
	}
	defer runRoot.Close()
	destination := "bundle-" + staged.ManifestSHA256 + "-" + sealed.ID
	if info, err := runRoot.Lstat(destination); err == nil {
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: frozen snapshot destination is not a directory", ErrUnsafePath)
		}
		if err := verifyStagedBundle(runRoot, destination, sealed); err != nil {
			return "", err
		}
		return path.Join(runRoot.Name(), destination), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	cacheRoot, err := openRoot(engine.BundleRoot, false)
	if err != nil {
		return "", err
	}
	defer cacheRoot.Close()
	manifests, err := cacheRoot.OpenRoot(bundleManifestsDir)
	if err != nil {
		return "", err
	}
	defer manifests.Close()
	temporary, err := newTempDir(runRoot, ".", ".freeze-")
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = runRoot.RemoveAll(temporary)
		}
	}()
	if err := copyTree(manifests, staged.Directory, runRoot, temporary); err != nil {
		return "", err
	}
	if err := verifyStagedBundle(runRoot, temporary, sealed); err != nil {
		return "", err
	}
	if err := runRoot.Rename(temporary, destination); err != nil {
		if info, statErr := runRoot.Lstat(destination); statErr == nil && info.IsDir() {
			if verifyErr := verifyStagedBundle(runRoot, destination, sealed); verifyErr != nil {
				return "", verifyErr
			}
			return path.Join(runRoot.Name(), destination), nil
		}
		return "", err
	}
	cleanup = false
	return path.Join(runRoot.Name(), destination), nil
}

// Stage pushes one revision into the engine's immutable bundle cache.
func (engine *Engine) Stage(revision BundleRevision) (StagedBundle, error) {
	if strings.TrimSpace(engine.BundleRoot) == "" {
		return StagedBundle{}, errors.New("harnesssync: engine has no bundle cache root")
	}
	return StageBundle(engine.BundleRoot, revision)
}

func copyTree(source *os.Root, sourceBase string, destination *os.Root, destinationBase string) error {
	return walkTree(source, sourceBase, func(name string, info fs.FileInfo) error {
		target := path.Join(destinationBase, name)
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: source tree contains symlink %s", ErrBundleIntegrity, name)
		}
		if info.IsDir() {
			return destination.Mkdir(target, 0o700)
		}
		content, err := source.ReadFile(path.Join(sourceBase, name))
		if err != nil {
			return err
		}
		return writeFileInRoot(destination, target, content, info.Mode().Perm())
	})
}
