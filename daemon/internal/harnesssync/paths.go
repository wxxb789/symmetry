package harnesssync

import (
	"errors"
	"fmt"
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
)

// validateRelativePath normalizes a manifest path and rejects absolute paths,
// dot segments, backslash traversal, drive letters, alternate data streams,
// and empty segments.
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
		if info.Mode()&os.ModeSymlink != 0 {
			if final {
				return "", fmt.Errorf("%w: refusing symlink target %s", ErrUnsafePath, candidate)
			}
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

func filePathWithin(root, relative string) (string, error) {
	normalized, err := validateRelativePath(relative)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, filepath.FromSlash(normalized)), nil
}
