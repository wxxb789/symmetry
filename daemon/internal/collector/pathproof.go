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
	if volume := filepath.VolumeName(path); volume != "" && !filepath.IsAbs(path) {
		return true
	}
	return false
}

// resolveToolPath resolves target against cwd with filesystem symlink
// semantics, including '..' after an intermediate symlink. A missing final
// component is allowed because an edit or write target may not exist yet; its
// parent must still resolve.
func resolveToolPath(cwd, target string) (string, bool) {
	if ambiguousPath(runtime.GOOS, target) {
		return "", false
	}
	native := filepath.FromSlash(target)
	base := cwd
	parts := pathComponents(native)
	if filepath.IsAbs(native) {
		volume := filepath.VolumeName(native)
		base = volume + string(filepath.Separator)
		if volume != "" && len(parts) > 0 && strings.EqualFold(parts[0], volume) {
			parts = parts[1:]
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	current := base
	if current != "" {
		resolvedBase, ok := resolveExistingDirOrFile(current)
		if !ok {
			return "", false
		}
		current = resolvedBase
	}
	for index, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			if current == "" {
				return "", false
			}
			parent, err := filepath.EvalSymlinks(filepath.Dir(current))
			if err != nil {
				return "", false
			}
			current = parent
		default:
			next := filepath.Join(current, part)
			resolved, err := filepath.EvalSymlinks(next)
			if err != nil {
				if !os.IsNotExist(err) || index != len(parts)-1 {
					return "", false
				}
				return next, true
			}
			current = resolved
		}
	}
	if current == "" {
		return "", false
	}
	return current, true
}

func pathComponents(target string) []string {
	return strings.FieldsFunc(filepath.FromSlash(target), func(r rune) bool {
		return r == '/' || (runtime.GOOS == "windows" && r == '\\')
	})
}

func resolveExistingDirOrFile(path string) (string, bool) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", false
	}
	if _, err := os.Stat(resolved); err != nil {
		return "", false
	}
	return resolved, true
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
// existing parent.
func verifyTarget(root, cwd, target string) (string, bool) {
	resolved, ok := resolveToolPath(cwd, target)
	if !ok {
		return "", false
	}
	if sensitivePath(resolved) || sensitivePath(target) {
		return "", false
	}
	if rel, ok := relativeInsideRoot(root, resolved); ok {
		return rel, rel != ""
	}
	if !isMissingPath(resolved) {
		return "", false
	}
	parent, ok := relativeInsideRoot(root, filepath.Dir(resolved))
	if !ok || parent == "" {
		parent = ""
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
