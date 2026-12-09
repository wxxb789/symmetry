package collector

import (
	"path/filepath"
	"sort"
	"strings"
)

// NormalizeFilesTouched deduplicates, sorts, and caps touched paths. Paths are
// stored slash-normalized so PostgreSQL path filters agree across platforms.
func NormalizeFilesTouched(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	unique := make([]string, 0, len(paths))
	for _, raw := range paths {
		path := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
		if path == "" || path == "." {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		unique = append(unique, path)
	}
	sort.Strings(unique)
	if len(unique) > MaxFilesTouched {
		unique = unique[:MaxFilesTouched]
	}
	return unique
}

// FilesTouchedText builds the GENERATED search input: the full paths plus the
// '/' and '.' split components, bounded to 4 KB on token boundaries.
func FilesTouchedText(files []string) string {
	tokens := make([]string, 0, len(files)*4)
	seen := make(map[string]struct{}, len(files)*4)
	add := func(token string) {
		token = strings.TrimSpace(token)
		if token == "" || token == "." {
			return
		}
		if _, ok := seen[token]; ok {
			return
		}
		seen[token] = struct{}{}
		tokens = append(tokens, token)
	}
	for _, file := range files {
		add(file)
		for _, part := range strings.FieldsFunc(file, func(r rune) bool {
			return r == '/' || r == '\\' || r == '.'
		}) {
			add(part)
		}
	}
	var out strings.Builder
	for _, token := range tokens {
		if out.Len()+len(token)+1 > MaxFilesTouchedTextBytes {
			break
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(token)
	}
	return out.String()
}

func normalizeToolPath(path string) string {
	return strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
}

func isRelativePath(path string) bool {
	if filepath.IsAbs(path) {
		return false
	}
	volume := filepath.VolumeName(path)
	return volume == ""
}
