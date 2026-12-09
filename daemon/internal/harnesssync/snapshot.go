package harnesssync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"strings"
)

const snapshotMetaFileName = ".symmetry-snapshot.json"

type snapshotMeta struct {
	BundleRevisionID string `json:"bundle_revision_id"`
	BundleRevision   int64  `json:"bundle_revision"`
	ManifestSHA256   string `json:"manifest_sha256"`
}

// snapshotDirName returns a case-unambiguous, confined snapshot directory name
// binding manifest digest, revision ID, and revision number so two revisions
// differing only by case or revision number can never alias on case-insensitive
// filesystems.
func snapshotDirName(revision BundleRevision) string {
	revHash := sha256Hex([]byte(fmt.Sprintf("%s\x00%d", revision.ID, revision.Revision)))[:16]
	return "bundle-" + revision.ManifestSHA256 + "-" + revHash
}

// FreezeForRun copies the content-addressed bundle into a per-run, per-revision
// frozen snapshot under <runSnapshotDir>.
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
	destination := snapshotDirName(sealed)
	if err := ensureNoSymlinkParent(runRoot, destination); err != nil {
		return "", err
	}
	if info, err := runRoot.Lstat(destination); err == nil {
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: frozen snapshot destination is not a directory", ErrUnsafePath)
		}
		if err := verifyFrozenSnapshot(runRoot, destination, sealed); err != nil {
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
	manifests, err := openSubRoot(cacheRoot, bundleManifestsDir, 0o700)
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
	metaBytes, err := json.MarshalIndent(snapshotMeta{
		BundleRevisionID: sealed.ID,
		BundleRevision:   sealed.Revision,
		ManifestSHA256:   sealed.ManifestSHA256,
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeFileInRoot(runRoot, path.Join(temporary, snapshotMetaFileName), append(metaBytes, '\n'), 0o644); err != nil {
		return "", err
	}
	if err := verifyFrozenSnapshot(runRoot, temporary, sealed); err != nil {
		return "", err
	}
	if err := runRoot.Rename(temporary, destination); err != nil {
		if info, statErr := runRoot.Lstat(destination); statErr == nil && info.IsDir() {
			if verifyErr := verifyFrozenSnapshot(runRoot, destination, sealed); verifyErr != nil {
				return "", verifyErr
			}
			return path.Join(runRoot.Name(), destination), nil
		}
		return "", err
	}
	cleanup = false
	return path.Join(runRoot.Name(), destination), nil
}

func verifyFrozenSnapshot(root *os.Root, base string, revision BundleRevision) error {
	metaRaw, err := root.ReadFile(path.Join(base, snapshotMetaFileName))
	if err != nil {
		return fmt.Errorf("%w: read snapshot metadata: %v", ErrBundleIntegrity, err)
	}
	var meta snapshotMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return fmt.Errorf("%w: parse snapshot metadata: %v", ErrBundleIntegrity, err)
	}
	if meta.BundleRevisionID != revision.ID || meta.BundleRevision != revision.Revision || meta.ManifestSHA256 != revision.ManifestSHA256 {
		return fmt.Errorf("%w: snapshot revision mismatch", ErrBundleIntegrity)
	}
	return verifyStagedBundleWithExtras(root, base, revision, map[string]struct{}{snapshotMetaFileName: {}})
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

// ProjectNativeConfigEnv projects a sealed revision's artifacts into a
// separate sibling run-scratch root (`runEnvRoot`) through confined *os.Root
// no-symlink writes, leaving the verified frozen snapshot directory untouched.
// Callers must invoke this ONLY in team_credential mode so instance_local mode
// preserves the member's personal CLI config roots and local OAuth state.
func ProjectNativeConfigEnv(runEnvRoot string, revision BundleRevision) ([]string, error) {
	if strings.TrimSpace(runEnvRoot) == "" {
		return nil, fmt.Errorf("%w: empty run native env root", ErrUnsafePath)
	}
	sealed, err := sealedRevision(revision)
	if err != nil {
		return nil, err
	}
	root, err := openRoot(runEnvRoot, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	type nativeTarget struct {
		envKey string
		subDir string
	}
	targets := []nativeTarget{
		{envKey: "CLAUDE_CONFIG_DIR", subDir: "claude"},
		{envKey: "CODEX_HOME", subDir: "codex"},
		{envKey: "OPENCODE_CONFIG_DIR", subDir: "opencode"},
		{envKey: "PI_CODING_AGENT_DIR", subDir: "pi"},
		{envKey: "OMP_CONFIG_DIR", subDir: "omp"},
	}
	subRoots := make(map[string]*os.Root, len(targets))
	defer func() {
		for _, sr := range subRoots {
			_ = sr.Close()
		}
	}()
	for _, t := range targets {
		sr, err := openSubRoot(root, t.subDir, 0o700)
		if err != nil {
			return nil, fmt.Errorf("open native config root %s: %w", t.subDir, err)
		}
		subRoots[t.envKey] = sr
	}

	for _, artifact := range sealed.Artifacts {
		target := strings.TrimPrefix(strings.TrimPrefix(path.Clean(strings.ReplaceAll(artifact.TargetPath, "\\", "/")), "~/"), "/")
		var destRoot *os.Root
		var rel string
		switch {
		case strings.HasPrefix(target, ".claude/"):
			destRoot = subRoots["CLAUDE_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".claude/")
		case strings.HasPrefix(target, ".codex/"):
			destRoot = subRoots["CODEX_HOME"]
			rel = strings.TrimPrefix(target, ".codex/")
		case strings.HasPrefix(target, ".config/opencode/"):
			destRoot = subRoots["OPENCODE_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".config/opencode/")
		case strings.HasPrefix(target, ".opencode/"):
			destRoot = subRoots["OPENCODE_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".opencode/")
		case strings.HasPrefix(target, ".pi/agent/"):
			destRoot = subRoots["PI_CODING_AGENT_DIR"]
			rel = strings.TrimPrefix(target, ".pi/agent/")
		case strings.HasPrefix(target, ".pi/"):
			destRoot = subRoots["PI_CODING_AGENT_DIR"]
			rel = strings.TrimPrefix(target, ".pi/")
		case strings.HasPrefix(target, ".omp/agent/"):
			destRoot = subRoots["OMP_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".omp/agent/")
		case strings.HasPrefix(target, ".omp/"):
			destRoot = subRoots["OMP_CONFIG_DIR"]
			rel = strings.TrimPrefix(target, ".omp/")
		case strings.HasPrefix(target, ".agents/"):
			sharedRel := strings.TrimPrefix(target, ".agents/")
			for sr := range maps.Values(subRoots) {
				if err := writeArtifactIntoNativeRoot(sr, sharedRel, artifact); err != nil {
					return nil, err
				}
			}
			continue
		default:
			continue
		}
		if err := writeArtifactIntoNativeRoot(destRoot, rel, artifact); err != nil {
			return nil, err
		}
	}

	env := make([]string, 0, len(targets))
	for _, t := range targets {
		env = append(env, t.envKey+"="+subRoots[t.envKey].Name())
	}
	return env, nil
}

func writeArtifactIntoNativeRoot(destRoot *os.Root, relTarget string, artifact Artifact) error {
	normalizedRel, err := validateRelativePath(relTarget)
	if err != nil {
		return err
	}
	isDir := len(artifact.Files) > 1 || strings.HasSuffix(artifact.TargetPath, "/") || artifact.Kind == ArtifactSkill
	for _, file := range artifact.Files {
		destRel := normalizedRel
		if isDir {
			destRel = path.Join(normalizedRel, file.Path)
		}
		if _, err := validateRelativePath(destRel); err != nil {
			return err
		}
		mode := file.Mode & 0o777
		if mode == 0 {
			mode = 0o600
		}
		if err := writeFileAtomically(destRoot, destRel, file.Content, mode, false); err != nil {
			return err
		}
	}
	return nil
}
