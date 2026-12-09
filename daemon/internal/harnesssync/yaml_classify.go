package harnesssync

import (
	"path"
	"strings"
)

// looksLikeYAMLConfig detects YAML configuration files by extension so OMP
// `--config` overlays (`.omp/config.yml`, `.omp/agent/config.yaml`, etc.) are
// classified conservatively on both Control and daemon rather than falling
// through as inert plain text.
func looksLikeYAMLConfig(targetPath, filePath string) bool {
	for _, candidate := range []string{targetPath, filePath} {
		ext := strings.ToLower(path.Ext(candidate))
		if ext == ".yml" || ext == ".yaml" {
			return true
		}
	}
	return false
}

// yamlInertScalarKeys lists the narrow allowlist of scalar-only YAML keys that
// are proven strictly non-executable in OMP config overlays. Every other key
// (such as `extensions`, `hooks`, `mcp`, `plugins`, `commands`, `tools`, or any
// nested mapping, sequence, multiline block, anchor, or unparseable YAML) fails
// closed as executable so an OMP YAML overlay can NEVER activate executable
// settings without `executable_change_acknowledged` and artifact approval.
var yamlInertScalarKeys = map[string]struct{}{
	"model":           {},
	"defaultmodel":    {},
	"provider":        {},
	"thinking":        {},
	"thinkinglevel":   {},
	"theme":           {},
	"servicetier":     {},
	"hidethinking":    {},
	"maxfps":          {},
	"motion":          {},
	"prepaint":        {},
	"notitle":         {},
	"spinnerinterval": {},
}

// yamlConfigCanExecute returns true unless every non-empty, non-comment line
// in the YAML document is a top-level (zero-indentation) `key: scalar`
// assignment whose normalized key is in yamlInertScalarKeys and whose value is
// a single-line plain or quoted scalar (no sequences, flow collections, block
// scalars, anchors/aliases, merge keys, document markers, or duplicate keys).
func yamlConfigCanExecute(content []byte) bool {
	seen := map[string]struct{}{}
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n") {
		trimmedRight := strings.TrimRight(rawLine, " \t")
		trimmed := strings.TrimSpace(trimmedRight)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if rawLine[0] == ' ' || rawLine[0] == '\t' || rawLine[0] == '-' || rawLine[0] == '%' {
			return true
		}
		if trimmed == "---" || trimmed == "..." {
			return true
		}
		colonIdx := strings.IndexByte(trimmedRight, ':')
		if colonIdx <= 0 {
			return true
		}
		key := strings.TrimSpace(trimmedRight[:colonIdx])
		if key == "" || !isSimpleYAMLKey(key) {
			return true
		}
		normKey := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", ""))
		if _, allowed := yamlInertScalarKeys[normKey]; !allowed {
			return true
		}
		if _, dup := seen[normKey]; dup {
			return true
		}
		seen[normKey] = struct{}{}

		rest := trimmedRight[colonIdx+1:]
		if len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
			return true
		}
		val := strings.TrimSpace(stripYAMLInlineComment(rest))
		if !isSafeYAMLInlineScalar(val) {
			return true
		}
	}
	return false
}

func isSimpleYAMLKey(key string) bool {
	for i := range len(key) {
		ch := key[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			continue
		}
		return false
	}
	return true
}

func stripYAMLInlineComment(raw string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := range len(raw) {
		ch := raw[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			if i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t' {
				return raw[:i]
			}
		}
	}
	return raw
}

func isSafeYAMLInlineScalar(val string) bool {
	if val == "" {
		return false
	}
	switch val[0] {
	case '[', '{', '|', '>', '&', '*', '!', '?', '%', '@', '`':
		return false
	case '"':
		if len(val) < 2 || val[len(val)-1] != '"' {
			return false
		}
		escaped := false
		for i := 1; i < len(val)-1; i++ {
			if escaped {
				escaped = false
				continue
			}
			if val[i] == '\\' {
				escaped = true
				continue
			}
			if val[i] == '"' {
				return false
			}
		}
		return !escaped
	case '\'':
		if len(val) < 2 || val[len(val)-1] != '\'' {
			return false
		}
		return !strings.ContainsRune(val[1:len(val)-1], '\'')
	}
	if strings.ContainsAny(val, "[]{}\t\r\n") || strings.Contains(val, ": ") || strings.HasSuffix(val, ":") {
		return false
	}
	return true
}
