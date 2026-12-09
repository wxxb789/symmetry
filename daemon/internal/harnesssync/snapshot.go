package harnesssync

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FreezeForRun copies the content-addressed bundle into a per-run frozen
// snapshot at <runSnapshotDir>/bundle-<manifest_sha256>. A run binds that path
// so background sync can never mutate files under a live CLI.
func (engine *Engine) FreezeForRun(revision BundleRevision, runSnapshotDir string) (string, error) {
	if strings.TrimSpace(engine.BundleRoot) == "" {
		return "", errors.New("harnesssync: engine has no bundle cache root")
	}
	if strings.TrimSpace(runSnapshotDir) == "" {
		return "", errors.New("harnesssync: run snapshot directory is required")
	}
	if err := SealBundle(&revision); err != nil {
		return "", err
	}
	staged, err := StageBundle(engine.BundleRoot, revision)
	if err != nil {
		return "", err
	}
	runRoot, err := filepath.Abs(runSnapshotDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(runRoot, 0o700); err != nil {
		return "", err
	}
	destination, err := secureResolve(runRoot, "bundle-"+staged.ManifestSHA256)
	if err != nil {
		return "", err
	}
	if info, err := os.Lstat(destination); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: frozen snapshot destination is not a directory", ErrUnsafePath)
		}
		if err := verifyStagedBundle(destination, revision); err != nil {
			return "", err
		}
		return destination, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	temporary, err := os.MkdirTemp(runRoot, ".freeze-")
	if err != nil {
		return "", err
	}
	cleanup := temporary
	defer func() {
		if cleanup != "" {
			_ = os.RemoveAll(cleanup)
		}
	}()
	if err := copyTree(staged.Root, temporary); err != nil {
		return "", err
	}
	if err := verifyStagedBundle(temporary, revision); err != nil {
		return "", err
	}
	if err := os.Rename(temporary, destination); err != nil {
		if info, statErr := os.Lstat(destination); statErr == nil && info.IsDir() {
			if verifyErr := verifyStagedBundle(destination, revision); verifyErr != nil {
				return "", verifyErr
			}
			return destination, nil
		}
		return "", err
	}
	cleanup = ""
	return destination, nil
}

// Stage pushes one revision into the engine's immutable bundle cache.
func (engine *Engine) Stage(revision BundleRevision) (StagedBundle, error) {
	if strings.TrimSpace(engine.BundleRoot) == "" {
		return StagedBundle{}, errors.New("harnesssync: engine has no bundle cache root")
	}
	return StageBundle(engine.BundleRoot, revision)
}

func copyTree(source, destination string) error {
	return filepath.WalkDir(source, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, current)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		target := filepath.Join(destination, relative)
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: source tree contains symlink %s", ErrBundleIntegrity, current)
		}
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		content, err := os.ReadFile(current)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		return os.WriteFile(target, content, mode)
	})
}
