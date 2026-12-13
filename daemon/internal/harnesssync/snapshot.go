package harnesssync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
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
// dataRoot using no-follow traversal on every ancestor component so disposable
// launch projection directories are removed on launch exit/abort/release.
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
	kind       ArtifactKind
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
				kind:       artifact.Kind,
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
	// (e.g. Codex `-c key=value`, Claude `--settings`/`--mcp-config`/`--append-system-prompt-file`,
	// Pi `--skill`/`--append-system-prompt`/`--model`/`--thinking`,
	// OMP `--config`/`--skill`/`--append-system-prompt`).
	ExtraArgs []string
	// ExtraEnv are documented non-auth env overrides (e.g. `OPENCODE_CONFIG`,
	// `OPENCODE_CONFIG_DIR`). Personal auth roots (`PI_CODING_AGENT_DIR`,
	// `PI_CONFIG_DIR`, `CODEX_HOME`, `CLAUDE_CONFIG_DIR`) are NEVER overridden
	// and personal auth files are NEVER copied into disposable run-env overlays.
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
//     `.opencode/opencode.json` via `OPENCODE_CONFIG` and `OPENCODE_CONFIG_DIR`
//     (keeping personal XDG data/auth state intact).
//   - Pi (`pi`): keeps the member's native `PI_CODING_AGENT_DIR` / `~/.pi/agent`
//     writable so OAuth refresh-token rotation persists directly to the single
//     native `auth.json`, and binds frozen run bundle skills (`--skill`),
//     rules (`--append-system-prompt`), prompt templates (`--prompt-template`),
//     themes (`--theme`), and supported settings flags (`--model`, `--thinking`,
//     `--models`, `--use-theme`) via documented non-auth CLI flags.
//   - OMP (`omp`): keeps the member's native `PI_CONFIG_DIR` / `PI_CODING_AGENT_DIR`
//     / `OMP_PROFILE` intact so both default and named profiles open their native
//     SQLite `agent.db` directly, and binds frozen run bundle config overlays
//     (`--config`), skills (`--skill`), and rules (`--append-system-prompt`) via
//     documented non-auth CLI flags.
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

	var binding LocalRunBinding
	if adapter, known := registry.Default().ByExecutable(commandPath); known {
		req := harness.NativeConfigRequest{
			RunRoot:       runRoot.Name(),
			ProjectedDirs: projectedDirs,
			WriteFile: func(rel string, content []byte) error {
				return writeFileAtomically(runRoot, rel, content, 0o600, false)
			},
			ContainsAtImport: ompRuleContainsAtImport,
		}
		for _, item := range planned {
			req.Files = append(req.Files, harness.NativeConfigFile{
				EnvKey:  item.envKey,
				DestRel: item.destRel,
				Content: item.content,
				Skill:   item.kind == ArtifactSkill,
				Rule:    item.kind == ArtifactRule,
			})
		}
		bound, err := adapter.BindNativeConfig(req)
		if err != nil {
			return LocalRunBinding{}, err
		}
		binding.ExtraArgs = append(binding.ExtraArgs, bound.ExtraArgs...)
		binding.ExtraEnv = append(binding.ExtraEnv, bound.ExtraEnv...)
	} else {
		// For custom/wrapper binaries in instance_local mode, expose documented
		// non-auth OpenCode config pointers without overriding personal
		// CODEX_HOME/CLAUDE_CONFIG_DIR OAuth roots.
		binding.ExtraEnv = append(binding.ExtraEnv, opencodeFallbackEnv(projectedDirs, planned)...)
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

// opencodeFallbackEnv exposes documented non-auth OpenCode config pointers for
// custom/wrapper binaries that have no registered adapter.
func opencodeFallbackEnv(projectedDirs map[string]string, planned []plannedNativeFile) []string {
	directory := projectedDirs["OPENCODE_CONFIG_DIR"]
	hasConfigFile := false
	var env []string
	for _, item := range planned {
		if item.envKey != "OPENCODE_CONFIG_DIR" {
			continue
		}
		lower := strings.ToLower(item.destRel)
		if lower == "opencode.json" || lower == "opencode.jsonc" || lower == "config.json" {
			env = append(env, "OPENCODE_CONFIG="+filepath.Join(directory, filepath.FromSlash(item.destRel)))
			hasConfigFile = true
			break
		}
	}
	if directory != "" && (hasConfigFile || hasPlannedFor(planned, "OPENCODE_CONFIG_DIR")) {
		env = append(env, "OPENCODE_CONFIG_DIR="+directory)
	}
	return env
}
