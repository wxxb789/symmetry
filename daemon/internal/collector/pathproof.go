package collector

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ambiguousPath reports path syntax whose meaning depends on the process
// environment (drive-relative Windows paths, root-relative Windows paths,
// UNC-alias spellings, NUL bytes) and therefore cannot be certified.
func ambiguousPath(goos, path string) bool {
	if strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) {
		return true
	}
	if goos != "windows" {
		return false
	}
	slash := strings.ReplaceAll(path, `\`, "/")
	if strings.HasPrefix(slash, "/") && !strings.HasPrefix(slash, "//") {
		return true
	}
	if strings.HasPrefix(slash, "//") {
		return true
	}
	// Drive-relative spellings (`C:foo`) resolve against a per-process drive
	// cwd, so they cannot be certified. `C:\foo` and `C:/foo` stay absolute.
	if len(path) >= 2 && path[1] == ':' && isASCIILetter(path[0]) {
		if len(path) == 2 || (path[2] != '\\' && path[2] != '/') {
			return true
		}
	}
	return false
}

func isASCIILetter(character byte) bool {
	return (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z')
}

// resolvePathComponents resolves an absolute or relative path component by
// component using filesystem symlink semantics before collapsing '..'. When
// allowMissingLeaf is true, a nonexistent final component is returned joined
// onto its resolved existing parent directory (missing=true).
func resolvePathComponents(base, target string, allowMissingLeaf bool) (resolved string, missing bool, ok bool) {
	if ambiguousPath(runtime.GOOS, target) {
		return "", false, false
	}
	native := filepath.FromSlash(target)
	parts := pathComponents(native)
	current := base
	if filepath.IsAbs(native) {
		volume := filepath.VolumeName(native)
		current = volume + string(filepath.Separator)
		if volume != "" && len(parts) > 0 && strings.EqualFold(parts[0], volume) {
			parts = parts[1:]
		}
	}
	if current == "" {
		return "", false, false
	}
	if len(parts) == 0 && !filepath.IsAbs(native) {
		return "", false, false
	}
	for index, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			parent, err := filepath.EvalSymlinks(filepath.Dir(current))
			if err != nil {
				return "", false, false
			}
			current = parent
		default:
			next := filepath.Join(current, part)
			step, err := filepath.EvalSymlinks(next)
			if err != nil {
				if !os.IsNotExist(err) || !allowMissingLeaf || index != len(parts)-1 {
					return "", false, false
				}
				// Ensure next is not a dangling symlink.
				if _, lerr := os.Lstat(next); lerr == nil {
					return "", false, false
				}
				return next, true, true
			}
			current = step
		}
	}
	if _, err := os.Stat(current); err != nil {
		return "", false, false
	}
	return current, false, true
}

// resolveCanonicalExisting resolves an absolute filesystem path component by
// component without cleaning '..' across intermediate symlinks first.
func resolveCanonicalExisting(path string) (string, bool) {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) || ambiguousPath(runtime.GOOS, path) {
		return "", false
	}
	volume := filepath.VolumeName(path)
	root := volume + string(filepath.Separator)
	resolved, missing, ok := resolvePathComponents(root, path, false)
	if !ok || missing {
		return "", false
	}
	return resolved, true
}

// resolveToolPath resolves target against cwd with filesystem symlink
// semantics, including '..' after an intermediate symlink in either cwd or
// target. Missing final leaves are permitted only when allowMissingLeaf is true.
func resolveToolPath(cwd, target string, allowMissingLeaf bool) (string, bool, bool) {
	if ambiguousPath(runtime.GOOS, target) {
		return "", false, false
	}
	native := filepath.FromSlash(target)
	if filepath.IsAbs(native) {
		volume := filepath.VolumeName(native)
		root := volume + string(filepath.Separator)
		return resolvePathComponents(root, target, allowMissingLeaf)
	}
	resolvedCWD, ok := resolveCanonicalExisting(cwd)
	if !ok {
		return "", false, false
	}
	info, err := os.Stat(resolvedCWD)
	if err != nil || !info.IsDir() {
		return "", false, false
	}
	return resolvePathComponents(resolvedCWD, target, allowMissingLeaf)
}

func pathComponents(target string) []string {
	return strings.FieldsFunc(filepath.FromSlash(target), func(r rune) bool {
		return r == '/' || (runtime.GOOS == "windows" && r == '\\')
	})
}

// relativeInsideRoot compares containment by resolved directory identity, so
// a case-insensitive spelling, a case-sensitive Windows directory, or a
// symlinked parent cannot fake membership. It returns the repo-relative path.
func relativeInsideRoot(root, resolved string) (string, bool) {
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return "", false
	}
	parts := make([]string, 0, 8)
	current := resolved
	for {
		info, err := os.Stat(current)
		if err != nil {
			return "", false
		}
		if os.SameFile(rootInfo, info) {
			for left, right := 0, len(parts)-1; left < right; left, right = left+1, right-1 {
				parts[left], parts[right] = parts[right], parts[left]
			}
			return filepath.ToSlash(filepath.Join(parts...)), true
		}
		if !info.IsDir() && len(parts) == 0 {
			parts = append(parts, filepath.Base(current))
			current = filepath.Dir(current)
			continue
		}
		if !info.IsDir() {
			return "", false
		}
		parts = append(parts, filepath.Base(current))
		parent := filepath.Dir(current)
		if parent == current {
			return "", false
		}
		current = parent
	}
}

// verifyTarget certifies one recorded tool target and returns its repo-relative
// resolved path. A missing edit target is certified only through its resolved
// existing parent when allowMissingLeaf is true.
func verifyTarget(root, cwd, target string, allowMissingLeaf bool) (string, bool) {
	resolved, missing, ok := resolveToolPath(cwd, target, allowMissingLeaf)
	if !ok {
		return "", false
	}
	if sensitivePath(resolved) || sensitivePath(target) {
		return "", false
	}
	if !missing {
		if rel, ok := relativeInsideRoot(root, resolved); ok {
			return rel, rel != ""
		}
		return "", false
	}
	if !allowMissingLeaf || !isMissingPath(resolved) {
		return "", false
	}
	parent, ok := relativeInsideRoot(root, filepath.Dir(resolved))
	if !ok {
		return "", false
	}
	base := filepath.Base(resolved)
	if base == "" || base == "." || base == ".." {
		return "", false
	}
	if parent == "" {
		return base, true
	}
	return parent + "/" + base, true
}

func isMissingPath(path string) bool {
	if _, err := os.Stat(path); err == nil {
		return false
	} else if !os.IsNotExist(err) {
		return false
	}
	if _, err := os.Lstat(path); err == nil {
		return false
	}
	return true
}
