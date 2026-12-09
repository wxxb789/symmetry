package harnesssync

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var (
	// ErrUnsafePath rejects traversal, absolute targets, and symlink escapes.
	ErrUnsafePath = errors.New("harnesssync: unsafe path")
	// ErrUnmanagedCollision rejects overwriting a path without a matching
	// Symmetry provenance receipt.
	ErrUnmanagedCollision = errors.New("harnesssync: unmanaged path collision")
	// ErrStaleMergeProposal reports that a mixed config changed after the
	// proposal was computed; the user must regenerate it.
	ErrStaleMergeProposal = errors.New("harnesssync: stale merge proposal")
	// ErrBundleIntegrity reports staged or supplied content that does not
	// match its manifest digest.
	ErrBundleIntegrity = errors.New("harnesssync: bundle integrity failure")
	// ErrApprovalRequired reports an executable artifact without a current
	// exact approval.
	ErrApprovalRequired = errors.New("harnesssync: executable approval required")
	// ErrStalePlan reports a plan that no longer matches the sealed revision
	// and the current on-disk state.
	ErrStalePlan = errors.New("harnesssync: plan is stale")
	// ErrShapeConflict reports a managed key whose ancestor is not an object,
	// where replacing it would delete unmanaged settings.
	ErrShapeConflict = errors.New("harnesssync: managed key shape conflict")
)

var reservedDeviceNames = map[string]struct{}{
	"con": {}, "prn": {}, "aux": {}, "nul": {}, "conin$": {}, "conout$": {},
	"com1": {}, "com2": {}, "com3": {}, "com4": {}, "com5": {}, "com6": {}, "com7": {}, "com8": {}, "com9": {},
	"lpt1": {}, "lpt2": {}, "lpt3": {}, "lpt4": {}, "lpt5": {}, "lpt6": {}, "lpt7": {}, "lpt8": {}, "lpt9": {},
}

func reservedDeviceName(segment string) bool {
	base := segment
	if index := strings.IndexByte(base, '.'); index >= 0 {
		base = base[:index]
	}
	_, reserved := reservedDeviceNames[strings.ToLower(strings.TrimSuffix(base, ":"))]
	return reserved
}

// validateRelativePath normalizes a manifest path and rejects absolute paths,
// dot segments, backslash traversal, drive letters, alternate data streams,
// Win32 device names, and empty segments.
func validateRelativePath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: empty or NUL path", ErrUnsafePath)
	}
	normalized := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrUnsafePath, raw)
	}
	if filepath.IsAbs(raw) || filepath.VolumeName(raw) != "" {
		return "", fmt.Errorf("%w: absolute path %q", ErrUnsafePath, raw)
	}
	for _, segment := range strings.Split(normalized, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("%w: traversal or empty segment in %q", ErrUnsafePath, raw)
		}
		if strings.Contains(segment, ":") {
			return "", fmt.Errorf("%w: drive or stream syntax in %q", ErrUnsafePath, raw)
		}
		if strings.HasSuffix(segment, " ") || strings.HasSuffix(segment, ".") {
			return "", fmt.Errorf("%w: trailing space or dot in %q", ErrUnsafePath, raw)
		}
		if reservedDeviceName(segment) {
			return "", fmt.Errorf("%w: reserved device name %q", ErrUnsafePath, raw)
		}
	}
	if path.Clean(normalized) != normalized {
		return "", fmt.Errorf("%w: non-canonical path %q", ErrUnsafePath, raw)
	}
	return normalized, nil
}

func validateSegment(raw string) error {
	if raw == "" {
		return errors.New("empty path segment")
	}
	for _, character := range raw {
		switch {
		case character >= 'a' && character <= 'z':
		case character >= 'A' && character <= 'Z':
		case character >= '0' && character <= '9':
		case character == '-', character == '_', character == '.':
		default:
			return fmt.Errorf("unsupported character %q", character)
		}
	}
	if raw == "." || raw == ".." || strings.HasSuffix(raw, ".") {
		return errors.New("dot segment")
	}
	if reservedDeviceName(raw) {
		return errors.New("reserved device name")
	}
	return nil
}

// secureResolve validates a relative path against a managed root, resolves
// every existing parent through symlinks, refuses symlinks that leave the
// root, and refuses a final path that is itself a symlink.
func secureResolve(root, relative string) (string, error) {
	normalized, err := validateRelativePath(relative)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("%w: empty managed root", ErrUnsafePath)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnsafePath, err)
	}
	realRoot := rootAbs
	if resolved, resolveErr := filepath.EvalSymlinks(rootAbs); resolveErr == nil {
		realRoot = resolved
	} else if !os.IsNotExist(resolveErr) {
		return "", fmt.Errorf("%w: managed root %s: %v", ErrUnsafePath, rootAbs, resolveErr)
	}
	segments := strings.Split(normalized, "/")
	current := realRoot
	for index, segment := range segments {
		final := index == len(segments)-1
		candidate := filepath.Join(current, segment)
		info, statErr := os.Lstat(candidate)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				remainder := filepath.FromSlash(strings.Join(segments[index:], "/"))
				return filepath.Join(current, remainder), nil
			}
			return "", fmt.Errorf("%w: stat %s: %v", ErrUnsafePath, candidate, statErr)
		}
		if final && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing symlink target %s", ErrUnsafePath, candidate)
		}
		// Resolve every existing component, not only entries Go reports as
		// symlinks: Windows junctions can appear as ordinary directories in
		// Lstat, and Linux bind mounts are invisible to Lstat entirely.
		resolved, resolveErr := filepath.EvalSymlinks(candidate)
		if resolveErr != nil {
			return "", fmt.Errorf("%w: resolve %s: %v", ErrUnsafePath, candidate, resolveErr)
		}
		if !withinRoot(realRoot, resolved) {
			return "", fmt.Errorf("%w: %s escapes %s", ErrUnsafePath, candidate, realRoot)
		}
		if final {
			return resolved, nil
		}
		target, statErr := os.Stat(resolved)
		if statErr != nil || !target.IsDir() {
			return "", fmt.Errorf("%w: parent %s is not a directory", ErrUnsafePath, candidate)
		}
		current = resolved
	}
	return current, nil
}

func withinRoot(root, target string) bool {
	relative, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(relative) {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func artifactTarget(root string, artifact Artifact) (string, bool, error) {
	isDirectory := artifact.Kind == ArtifactSkill || len(artifact.Files) > 1
	target, err := secureResolve(root, artifact.TargetPath)
	return target, isDirectory, err
}

// openRoot creates and opens one trusted root so every subsequent read and
// mutation is confined to it.
func openRoot(directory string, create bool) (*os.Root, error) {
	if strings.TrimSpace(directory) == "" {
		return nil, fmt.Errorf("%w: empty root directory", ErrUnsafePath)
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(absolute, 0o700); err != nil {
			return nil, err
		}
	}
	return os.OpenRoot(absolute)
}

// openSubRoot opens a subdirectory of one trusted root without following a
// link that leaves it.
func openSubRoot(root *os.Root, relative string, perm fs.FileMode) (*os.Root, error) {
	if _, err := root.Lstat(relative); errors.Is(err, fs.ErrNotExist) {
		if err := root.Mkdir(relative, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return root.OpenRoot(relative)
}

func newTempDir(root *os.Root, parent, prefix string) (string, error) {
	for range 32 {
		candidate := path.Join(parent, prefix+randomSuffix())
		if err := root.Mkdir(candidate, 0o700); err == nil {
			return candidate, nil
		} else if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("harnesssync: cannot allocate a temporary directory")
}

func randomSuffix() string {
	var buffer [8]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer[:])
}

// walkTree visits every entry below base in one trusted root, naming each entry
// relative to base. Directories are read through the root, so a tree can never
// be walked outside it.
func walkTree(root *os.Root, base string, visit func(name string, info fs.FileInfo) error) error {
	if err := walkTreeFrom(root, base, "", visit); err != nil {
		return err
	}
	return nil
}

func walkTreeFrom(root *os.Root, base, prefix string, visit func(name string, info fs.FileInfo) error) error {
	directory, err := root.Open(path.Join(base, prefix))
	if err != nil {
		return err
	}
	defer directory.Close()
	entries, err := directory.ReadDir(-1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for _, entry := range entries {
		name := path.Join(prefix, entry.Name())
		info, err := root.Lstat(path.Join(base, name))
		if err != nil {
			return err
		}
		if err := visit(name, info); err != nil {
			return err
		}
		if info.IsDir() {
			if err := walkTreeFrom(root, base, name, visit); err != nil {
				return err
			}
		}
	}
	return nil
}
