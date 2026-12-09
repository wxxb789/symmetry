package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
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
// Callers that supply a daemon-owned data root should prefer
// ProjectNativeConfigEnvUnderRoot so every intermediate `run-env/<scope>/<run_id>`
// component is opened with no-follow verification relative to the data root.
func ProjectNativeConfigEnv(runEnvRoot string, revision BundleRevision) ([]string, error) {
	if strings.TrimSpace(runEnvRoot) == "" {
		return nil, fmt.Errorf("%w: empty run native env root", ErrUnsafePath)
	}
	root, err := openRoot(runEnvRoot, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return projectNativeConfigIntoRoot(root, revision)
}

// ProjectNativeConfigEnvUnderRoot anchors the entire run-env projection below
// the daemon-owned `dataRoot` by opening `dataRoot` first and descending each
// relative component (e.g. `run-env`, `<scope>`, `<run_id>`) using no-follow
// `openChildDirRoot` verification. A pre-existing symlink or Windows reparse
// point at any component is rejected instead of redirecting native config
// writes outside the intended run namespace.
func ProjectNativeConfigEnvUnderRoot(dataRoot string, relSegments []string, revision BundleRevision) ([]string, error) {
	runRoot, err := openAnchoredRunEnvRoot(dataRoot, relSegments)
	if err != nil {
		return nil, err
	}
	defer runRoot.Close()
	// Always start team-credential projections from a clean directory containing
	// ONLY bundle-planned files so a team_credential child can NEVER inherit
	// stale files (such as personal auth.json) from any previous launch.
	if err := purgeRootContents(runRoot); err != nil {
		return nil, err
	}
	return projectNativeConfigIntoRoot(runRoot, revision)
}

// PurgeRunEnvUnderRoot removes a per-launch run-env directory anchored under
// dataRoot using no-follow traversal on every ancestor component so copied
// personal overlays (e.g. auth.json) are removed on launch exit/abort/release.
func PurgeRunEnvUnderRoot(dataRoot string, relSegments []string) error {
	if len(relSegments) == 0 {
		return fmt.Errorf("%w: empty run-env path segments", ErrUnsafePath)
	}
	if len(relSegments) == 1 {
		root, err := openRoot(dataRoot, false)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		defer root.Close()
		return removeChildDirNoFollow(root, relSegments[0])
	}
	parent, err := openExistingAnchoredRoot(dataRoot, relSegments[:len(relSegments)-1])
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer parent.Close()
	return removeChildDirNoFollow(parent, relSegments[len(relSegments)-1])
}

func openExistingAnchoredRoot(dataRoot string, relSegments []string) (*os.Root, error) {
	if strings.TrimSpace(dataRoot) == "" {
		return nil, fmt.Errorf("%w: empty daemon data root", ErrUnsafePath)
	}
	for _, seg := range relSegments {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) {
			return nil, fmt.Errorf("%w: unsafe run-env segment %q", ErrUnsafePath, seg)
		}
		if err := validatePortableComponent(seg); err != nil {
			return nil, fmt.Errorf("%w: unsafe run-env segment %q: %v", ErrUnsafePath, seg, err)
		}
	}
	current, err := openRoot(dataRoot, false)
	if err != nil {
		return nil, err
	}
	for _, seg := range relSegments {
		next, err := openChildDirRoot(current, seg, 0o700, false)
		_ = current.Close()
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

func removeChildDirNoFollow(parent *os.Root, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("%w: unsafe run-env segment %q", ErrUnsafePath, name)
	}
	if err := validatePortableComponent(name); err != nil {
		return fmt.Errorf("%w: unsafe run-env segment %q: %v", ErrUnsafePath, name, err)
	}
	info, err := parent.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: run-env target %q is not a plain directory", ErrUnsafePath, name)
	}
	return parent.RemoveAll(name)
}

func purgeRootContents(root *os.Root) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := root.RemoveAll(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// openAnchoredRunEnvRoot opens dataRoot and traverses/creates every segment in
// relSegments using no-follow handle-identity verification so symlinks and
// Windows junctions at any `run-env/<scope>/<run_id>` component fail closed.
func openAnchoredRunEnvRoot(dataRoot string, relSegments []string) (*os.Root, error) {
	if strings.TrimSpace(dataRoot) == "" {
		return nil, fmt.Errorf("%w: empty daemon data root", ErrUnsafePath)
	}
	if len(relSegments) == 0 {
		return nil, fmt.Errorf("%w: empty run-env path segments", ErrUnsafePath)
	}
	for _, seg := range relSegments {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) {
			return nil, fmt.Errorf("%w: unsafe run-env segment %q", ErrUnsafePath, seg)
		}
		if err := validatePortableComponent(seg); err != nil {
			return nil, fmt.Errorf("%w: unsafe run-env segment %q: %v", ErrUnsafePath, seg, err)
		}
	}
	current, err := openRoot(dataRoot, true)
	if err != nil {
		return nil, err
	}
	for _, seg := range relSegments {
		next, err := openChildDirRoot(current, seg, 0o700, true)
		_ = current.Close()
		if err != nil {
			return nil, fmt.Errorf("open anchored run-env component %s: %w", seg, err)
		}
		current = next
	}
	return current, nil
}

type nativeTargetSpec struct {
	envKey string
	subDir string
}

var nativeTargetSpecs = []nativeTargetSpec{
	{envKey: "CLAUDE_CONFIG_DIR", subDir: "claude"},
	{envKey: "CODEX_HOME", subDir: "codex"},
	{envKey: "OPENCODE_CONFIG_DIR", subDir: "opencode"},
	{envKey: "PI_CODING_AGENT_DIR", subDir: "pi"},
	{envKey: "PI_CONFIG_DIR", subDir: "omp"},
}

type plannedNativeFile struct {
	envKey     string
	destRel    string
	artifactID string
	content    []byte
	mode       fs.FileMode
}

// planNativeConfigFiles maps every artifact in sealed to its projected native
// destination path(s) and validates ALL projected native namespaces BEFORE any
// file is written, rejecting exact, portable-case, directory-spelling, and
// parent/file collisions (e.g. `.pi/agent/settings.json` colliding with
// `.pi/settings.json` under `PI_CODING_AGENT_DIR`).
func planNativeConfigFiles(sealed BundleRevision) ([]plannedNativeFile, error) {
	var planned []plannedNativeFile
	addFor := func(envKey, relTarget string, artifact Artifact) error {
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
			cleanDest, err := validateRelativePath(destRel)
			if err != nil {
				return err
			}
			mode := file.Mode & 0o777
			if mode == 0 {
				mode = 0o600
			}
			planned = append(planned, plannedNativeFile{
				envKey:     envKey,
				destRel:    cleanDest,
				artifactID: artifact.ID,
				content:    file.Content,
				mode:       mode,
			})
		}
		return nil
	}

	for _, artifact := range sealed.Artifacts {
		target := strings.TrimPrefix(strings.TrimPrefix(path.Clean(strings.ReplaceAll(artifact.TargetPath, "\\", "/")), "~/"), "/")
		switch {
		case strings.HasPrefix(target, ".claude/"):
			if err := addFor("CLAUDE_CONFIG_DIR", strings.TrimPrefix(target, ".claude/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".codex/"):
			if err := addFor("CODEX_HOME", strings.TrimPrefix(target, ".codex/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".config/opencode/"):
			if err := addFor("OPENCODE_CONFIG_DIR", strings.TrimPrefix(target, ".config/opencode/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".opencode/"):
			if err := addFor("OPENCODE_CONFIG_DIR", strings.TrimPrefix(target, ".opencode/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".pi/agent/"):
			if err := addFor("PI_CODING_AGENT_DIR", strings.TrimPrefix(target, ".pi/agent/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".pi/"):
			if err := addFor("PI_CODING_AGENT_DIR", strings.TrimPrefix(target, ".pi/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".omp/agent/"):
			if err := addFor("PI_CONFIG_DIR", strings.TrimPrefix(target, ".omp/agent/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".omp/"):
			if err := addFor("PI_CONFIG_DIR", strings.TrimPrefix(target, ".omp/"), artifact); err != nil {
				return nil, err
			}
		case strings.HasPrefix(target, ".agents/"):
			sharedRel := strings.TrimPrefix(target, ".agents/")
			for _, spec := range nativeTargetSpecs {
				if err := addFor(spec.envKey, sharedRel, artifact); err != nil {
					return nil, err
				}
			}
		default:
			continue
		}
	}

	if err := validateProjectedNativeNamespace(planned); err != nil {
		return nil, err
	}
	return planned, nil
}

func validateProjectedNativeNamespace(planned []plannedNativeFile) error {
	byEnv := make(map[string]map[string]plannedNativeFile, len(nativeTargetSpecs))
	dirSpellings := make(map[string]map[string]string, len(nativeTargetSpecs))
	for _, item := range planned {
		owners := byEnv[item.envKey]
		if owners == nil {
			owners = make(map[string]plannedNativeFile)
			byEnv[item.envKey] = owners
		}
		spellings := dirSpellings[item.envKey]
		if spellings == nil {
			spellings = make(map[string]string)
			dirSpellings[item.envKey] = spellings
		}
		folded := portableFoldKey(item.destRel)
		if prev, exists := owners[folded]; exists {
			return fmt.Errorf("%w: native config collision in %s: artifacts %q and %q both project to %q",
				ErrUnsafePath, item.envKey, prev.artifactID, item.artifactID, item.destRel)
		}
		owners[folded] = item
		if err := recordFoldedDirSpellings(spellings, item.destRel); err != nil {
			return fmt.Errorf("%w: native config namespace %s (%s): %v", ErrUnsafePath, item.envKey, item.destRel, err)
		}
	}
	for envKey, owners := range byEnv {
		for folded, item := range owners {
			segments := strings.Split(folded, "/")
			for depth := 1; depth < len(segments); depth++ {
				ancestor := strings.Join(segments[:depth], "/")
				if parentItem, exists := owners[ancestor]; exists {
					return fmt.Errorf("%w: native config path collision in %s: %q (%s) nests inside file %q (%s)",
						ErrUnsafePath, envKey, item.destRel, item.artifactID, parentItem.destRel, parentItem.artifactID)
				}
			}
		}
	}
	return nil
}

func projectNativeConfigIntoRoot(root *os.Root, revision BundleRevision) ([]string, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return nil, err
	}
	planned, err := planNativeConfigFiles(sealed)
	if err != nil {
		return nil, err
	}
	return writePlannedNativeConfig(root, planned)
}

func writePlannedNativeConfig(root *os.Root, planned []plannedNativeFile) ([]string, error) {
	subRoots := make(map[string]*os.Root, len(nativeTargetSpecs))
	defer func() {
		for _, sr := range subRoots {
			_ = sr.Close()
		}
	}()
	for _, t := range nativeTargetSpecs {
		sr, err := openSubRoot(root, t.subDir, 0o700)
		if err != nil {
			return nil, fmt.Errorf("open native config root %s: %w", t.subDir, err)
		}
		subRoots[t.envKey] = sr
	}
	for _, item := range planned {
		if err := writeFileAtomically(subRoots[item.envKey], item.destRel, item.content, item.mode, false); err != nil {
			return nil, err
		}
	}
	env := make([]string, 0, len(nativeTargetSpecs))
	for _, t := range nativeTargetSpecs {
		env = append(env, t.envKey+"="+subRoots[t.envKey].Name())
	}
	return env, nil
}

// LocalRunBinding holds the per-run CLI argv flags and env variables needed
// for an instance_local launch to consume the frozen team bundle while
// preserving the member's personal OAuth/login roots untouched.
type LocalRunBinding struct {
	// ExtraArgs are documented CLI flags to insert right after argv[0]
	// (e.g. Codex `-c key=value`, Claude `--settings`/`--mcp-config`/`--append-system-prompt-file`).
	ExtraArgs []string
	// ExtraEnv are documented non-auth env overrides (e.g. `OPENCODE_CONFIG`,
	// or an overlay config root seeded with personal auth files).
	ExtraEnv []string
}

// BindInstanceLocalRun projects the frozen bundle's approved run config into
// an anchored run-env scratch root below dataRoot and computes documented
// harness-native CLI flags/env bindings for commandPath (argv[0]) WITHOUT
// clobbering the member's personal OAuth/login state:
//   - Codex (`codex`): binds `.codex/config.toml` keys via documented `-c k=v`
//     flags (keeping personal `~/.codex/auth.json` / `CODEX_HOME` intact).
//   - Claude (`claude`): binds `.claude/settings.json` (`--settings`), MCP
//     configs (`--mcp-config`), and rules (`--append-system-prompt-file`) via
//     documented CLI flags (keeping personal `CLAUDE_CONFIG_DIR` / OAuth intact).
//   - OpenCode (`opencode`): binds `.config/opencode/opencode.json` /
//     `.opencode/opencode.json` via documented `OPENCODE_CONFIG` (keeping
//     personal XDG auth state intact).
//   - Pi (`pi`) & OMP (`omp`): projects frozen run config into an anchored
//     run-env root and preserves the member's personal `auth.json` /
//     `oauth.json` credentials into that overlay root (never mutating the
//     personal directory) so the child consumes BOTH frozen config and local OAuth.
func BindInstanceLocalRun(
	dataRoot string,
	relSegments []string,
	commandPath string,
	revision BundleRevision,
	baseEnv []string,
) (LocalRunBinding, error) {
	runRoot, err := openAnchoredRunEnvRoot(dataRoot, relSegments)
	if err != nil {
		return LocalRunBinding{}, err
	}
	defer runRoot.Close()
	if err := purgeRootContents(runRoot); err != nil {
		return LocalRunBinding{}, err
	}
	return bindInstanceLocalIntoRoot(runRoot, commandPath, revision, baseEnv)
}

func bindInstanceLocalIntoRoot(
	runRoot *os.Root,
	commandPath string,
	revision BundleRevision,
	baseEnv []string,
) (LocalRunBinding, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return LocalRunBinding{}, err
	}
	planned, err := planNativeConfigFiles(sealed)
	if err != nil {
		return LocalRunBinding{}, err
	}
	envPairs, err := writePlannedNativeConfig(runRoot, planned)
	if err != nil {
		return LocalRunBinding{}, err
	}
	projectedDirs := make(map[string]string, len(envPairs))
	for _, pair := range envPairs {
		if k, v, ok := strings.Cut(pair, "="); ok {
			projectedDirs[k] = v
		}
	}

	cli := normalizedCLIName(commandPath)
	var binding LocalRunBinding

	switch cli {
	case "codex":
		for _, item := range planned {
			if item.envKey == "CODEX_HOME" && strings.EqualFold(item.destRel, "config.toml") {
				overrides, err := codexCLIOverridesFromTOML(item.content)
				if err != nil {
					return LocalRunBinding{}, fmt.Errorf("bind codex instance_local config.toml: %w", err)
				}
				for _, ov := range overrides {
					binding.ExtraArgs = append(binding.ExtraArgs, "-c", ov)
				}
			}
		}
	case "claude":
		claudeDir := projectedDirs["CLAUDE_CONFIG_DIR"]
		for _, item := range planned {
			if item.envKey != "CLAUDE_CONFIG_DIR" {
				continue
			}
			full := filepath.Join(claudeDir, filepath.FromSlash(item.destRel))
			lower := strings.ToLower(item.destRel)
			switch {
			case lower == "settings.json":
				binding.ExtraArgs = append(binding.ExtraArgs, "--settings", full)
			case lower == "mcp.json" || strings.HasSuffix(lower, ".mcp.json"):
				binding.ExtraArgs = append(binding.ExtraArgs, "--mcp-config", full)
			case strings.HasSuffix(lower, ".md") && !strings.Contains(lower, "/skills/") && !strings.HasPrefix(lower, "skills/"):
				binding.ExtraArgs = append(binding.ExtraArgs, "--append-system-prompt-file", full)
			}
		}
	case "opencode":
		ocDir := projectedDirs["OPENCODE_CONFIG_DIR"]
		hasConfigFile := false
		for _, item := range planned {
			if item.envKey != "OPENCODE_CONFIG_DIR" {
				continue
			}
			lower := strings.ToLower(item.destRel)
			if lower == "opencode.json" || lower == "opencode.jsonc" || lower == "config.json" {
				binding.ExtraEnv = append(binding.ExtraEnv, "OPENCODE_CONFIG="+filepath.Join(ocDir, filepath.FromSlash(item.destRel)))
				hasConfigFile = true
				break
			}
		}
		// Bind OPENCODE_CONFIG_DIR whenever any OpenCode bundle file (including
		// skills-only bundles such as `.config/opencode/skills/...` without a
		// JSON config file) was projected so OpenCode natively loads the
		// projected directory while preserving personal data/auth state.
		if ocDir != "" && (hasConfigFile || hasPlannedFor(planned, "OPENCODE_CONFIG_DIR")) {
			binding.ExtraEnv = append(binding.ExtraEnv, "OPENCODE_CONFIG_DIR="+ocDir)
		}
	case "pi":
		if piDir := projectedDirs["PI_CODING_AGENT_DIR"]; hasPlannedFor(planned, "PI_CODING_AGENT_DIR") {
			if err := seedPersonalAuthFiles(baseEnv, []string{"PI_CODING_AGENT_DIR"}, []string{".pi", "agent"}, runRoot, "pi"); err != nil {
				return LocalRunBinding{}, err
			}
			binding.ExtraEnv = append(binding.ExtraEnv, "PI_CODING_AGENT_DIR="+piDir)
		}
	case "omp":
		// OMP's native directory resolver reads PI_CONFIG_DIR and
		// PI_CODING_AGENT_DIR (not OMP_CONFIG_DIR). Seed personal auth from
		// PI_CONFIG_DIR / PI_CODING_AGENT_DIR / ~/.omp/agent into this
		// per-launch isolated overlay and bind both native env vars.
		if ompDir := projectedDirs["PI_CONFIG_DIR"]; hasPlannedFor(planned, "PI_CONFIG_DIR") {
			if err := seedPersonalAuthFiles(baseEnv, []string{"PI_CONFIG_DIR", "PI_CODING_AGENT_DIR"}, []string{".omp", "agent"}, runRoot, "omp"); err != nil {
				return LocalRunBinding{}, err
			}
			binding.ExtraEnv = append(binding.ExtraEnv,
				"PI_CONFIG_DIR="+ompDir,
				"PI_CODING_AGENT_DIR="+ompDir,
			)
		}
	default:
		// For custom/wrapper binaries in instance_local mode, also expose
		// documented non-auth config file pointers where available without
		// overriding personal CODEX_HOME/CLAUDE_CONFIG_DIR OAuth roots.
		ocDir := projectedDirs["OPENCODE_CONFIG_DIR"]
		hasConfigFile := false
		for _, item := range planned {
			if item.envKey == "OPENCODE_CONFIG_DIR" {
				lower := strings.ToLower(item.destRel)
				if lower == "opencode.json" || lower == "opencode.jsonc" || lower == "config.json" {
					binding.ExtraEnv = append(binding.ExtraEnv, "OPENCODE_CONFIG="+filepath.Join(ocDir, filepath.FromSlash(item.destRel)))
					hasConfigFile = true
					break
				}
			}
		}
		if ocDir != "" && (hasConfigFile || hasPlannedFor(planned, "OPENCODE_CONFIG_DIR")) {
			binding.ExtraEnv = append(binding.ExtraEnv, "OPENCODE_CONFIG_DIR="+ocDir)
		}
	}

	binding.ExtraEnv = append(binding.ExtraEnv, "SYMMETRY_HARNESS_RUN_ENV="+runRoot.Name())
	return binding, nil
}

func hasPlannedFor(planned []plannedNativeFile, envKey string) bool {
	for _, p := range planned {
		if p.envKey == envKey {
			return true
		}
	}
	return false
}

func normalizedCLIName(commandPath string) string {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(commandPath)))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".sh"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// codexCLIOverridesFromTOML extracts dotted TOML key=value pairs from a frozen
// Codex config.toml suitable for Codex's documented `-c key=value` flag.
func codexCLIOverridesFromTOML(raw []byte) ([]string, error) {
	root, err := parseSimpleTOML(string(raw))
	if err != nil {
		return nil, err
	}
	var overrides []string
	var walk func(prefix string, obj map[string]any) error
	walk = func(prefix string, obj map[string]any) error {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := obj[k]
			fullKey := k
			if prefix != "" {
				fullKey = prefix + "." + k
			}
			if sub, ok := val.(map[string]any); ok && len(sub) > 0 {
				if err := walk(fullKey, sub); err != nil {
					return err
				}
				continue
			}
			encoded, err := encodeTOMLOverrideValue(val)
			if err != nil {
				return err
			}
			overrides = append(overrides, fullKey+"="+encoded)
		}
		return nil
	}
	if err := walk("", root); err != nil {
		return nil, err
	}
	return overrides, nil
}

// encodeTOMLOverrideValue renders a parsed TOML scalar/array/inline-table
// value as valid TOML literal syntax for Codex `-c key=value` overrides.
func encodeTOMLOverrideValue(v any) (string, error) {
	switch typed := v.(type) {
	case string, bool, int64, float64:
		raw, err := json.Marshal(typed)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	case []any:
		parts := make([]string, len(typed))
		for i, elem := range typed {
			enc, err := encodeTOMLOverrideValue(elem)
			if err != nil {
				return "", err
			}
			parts[i] = enc
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			enc, err := encodeTOMLOverrideValue(typed[k])
			if err != nil {
				return "", err
			}
			parts = append(parts, k+" = "+enc)
		}
		return "{ " + strings.Join(parts, ", ") + " }", nil
	default:
		return "", fmt.Errorf("unsupported TOML override value type %T", v)
	}
}

// seedPersonalAuthFiles copies read-only personal OAuth/auth credential files
// (auth.json / oauth.json) from the member's personal CLI config dir into the
// isolated run-env overlay ONLY if the frozen bundle did not write that file.
func seedPersonalAuthFiles(baseEnv []string, envVars []string, homeRel []string, runRoot *os.Root, subDir string) error {
	var sourceDir string
	for _, k := range envVars {
		if v := envLookup(baseEnv, k); v != "" {
			sourceDir = v
			break
		}
	}
	if sourceDir == "" {
		home := envLookup(baseEnv, "HOME")
		if home == "" {
			home = envLookup(baseEnv, "USERPROFILE")
		}
		if home == "" {
			return nil
		}
		parts := append([]string{home}, homeRel...)
		sourceDir = filepath.Join(parts...)
	}
	info, err := os.Stat(sourceDir)
	if err != nil || !info.IsDir() {
		return nil
	}
	destRoot, err := openSubRoot(runRoot, subDir, 0o700)
	if err != nil {
		return err
	}
	defer destRoot.Close()
	for _, name := range []string{"auth.json", "oauth.json", "credentials.json"} {
		if _, err := destRoot.Lstat(name); err == nil {
			continue
		}
		srcPath := filepath.Join(sourceDir, name)
		fi, err := os.Lstat(srcPath)
		if err != nil || fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		content, err := os.ReadFile(srcPath)
		if err != nil || len(bytes.TrimSpace(content)) == 0 {
			continue
		}
		if err := writeFileAtomically(destRoot, name, content, 0o600, false); err != nil {
			return err
		}
	}
	return nil
}

func envLookup(entries []string, key string) string {
	for i := len(entries) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(entries[i], "=")
		if ok && strings.EqualFold(k, key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
