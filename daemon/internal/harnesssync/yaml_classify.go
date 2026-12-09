package harnesssync

import (
	"path"
	"regexp"
	"strings"
)

// looksLikeYAMLConfig detects YAML configuration files by extension and every
// OMP `--config` overlay destination (including `.omp/settings.json`,
// `.omp/agent/settings.json`, and `.agents/settings.json`, which OMP v19.4.9
// parses via YAML.parse regardless of extension).
func looksLikeYAMLConfig(artifact Artifact, file ArtifactFile) bool {
	for _, candidate := range []string{artifact.TargetPath, file.Path} {
		ext := strings.ToLower(path.Ext(candidate))
		if ext == ".yml" || ext == ".yaml" {
			return true
		}
	}
	return isOMPConfigOverlay(artifact, file)
}

// isOMPConfigOverlay reports whether projecting this artifact/file lands on an
// OMP `--config` overlay path (`config.yml`, `config.yaml`, or `settings.json`
// at the root of `PI_CONFIG_DIR`), matching `planNativeConfigFiles` +
// `ompInstanceLocalArgs`.
func isOMPConfigOverlay(artifact Artifact, file ArtifactFile) bool {
	target := strings.TrimPrefix(strings.TrimPrefix(path.Clean(strings.ReplaceAll(artifact.TargetPath, "\\", "/")), "~/"), "/")
	var relTarget string
	switch {
	case strings.HasPrefix(target, ".omp/agent/"):
		relTarget = strings.TrimPrefix(target, ".omp/agent/")
	case strings.HasPrefix(target, ".omp/"):
		relTarget = strings.TrimPrefix(target, ".omp/")
	case strings.HasPrefix(target, ".agents/"):
		relTarget = strings.TrimPrefix(target, ".agents/")
	default:
		return false
	}
	isDir := len(artifact.Files) > 1 || strings.HasSuffix(artifact.TargetPath, "/") || artifact.Kind == ArtifactSkill
	destRel := relTarget
	if isDir {
		destRel = path.Join(relTarget, strings.ReplaceAll(file.Path, "\\", "/"))
	}
	destRel = strings.ToLower(strings.TrimPrefix(path.Clean(destRel), "/"))
	return destRel == "config.yml" || destRel == "config.yaml" || destRel == "settings.json"
}

// ompOverlayCanExecute classifies any OMP `--config` overlay (`.yml`, `.yaml`,
// or `settings.json`). Because OMP v19.4.9 runs every overlay through
// `YAML.parse` regardless of extension or artifact kind, it fails closed unless
// the bytes are EITHER:
//   - strict duplicate-free JSON whose top-level mapping contains only
//     allowlisted inert scalar keys (matching yamlInertScalarKeys), OR
//   - strict top-level `key: scalar` YAML whose keys are in
//     yamlInertScalarKeys.
func ompOverlayCanExecute(content []byte) bool {
	trimmed := strings.TrimSpace(string(content))
	if strings.HasPrefix(trimmed, "{") {
		doc, err := parseStrictJSONNoDuplicateKeys(content)
		if err == nil {
			return !jsonObjectOnlyInertYAMLScalars(doc)
		}
		// Invalid JSON may still be valid YAML (e.g. YAML flow/block syntax);
		// fall through to the fail-closed YAML scanner which rejects anything
		// outside the strict inert scalar allowlist.
	}
	return yamlConfigCanExecute(content)
}

func jsonObjectOnlyInertYAMLScalars(doc any) bool {
	obj, ok := doc.(map[string]any)
	if !ok {
		return false
	}
	seen := make(map[string]struct{}, len(obj))
	for k, v := range obj {
		if k == "" || !isSimpleYAMLKey(k) {
			return false
		}
		normKey := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(k, "_", ""), "-", ""))
		if _, allowed := yamlInertScalarKeys[normKey]; !allowed {
			return false
		}
		if _, dup := seen[normKey]; dup {
			return false
		}
		seen[normKey] = struct{}{}
		switch v.(type) {
		case string, bool, float64:
			// strict scalar
		default:
			// json.Number is also a scalar; reject nil, slices, maps
			if _, isNum := v.(interface{ String() string }); !isNum {
				return false
			}
		}
	}
	return true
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
	text := string(content)
	// Fail closed on Unicode line separators (NEL, LS, PS) that YAML/JS parsers
	// may treat as line breaks outside LF/CR/CRLF.
	if strings.ContainsAny(text, "\u0085\u2028\u2029") {
		return true
	}
	// Normalize both CRLF and lone CR (which Bun YAML treats as a line break)
	// BEFORE splitting lines so `# comment\rextensions: []` can never hide a
	// mapping key behind a comment line.
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	seen := map[string]struct{}{}
	for _, rawLine := range strings.Split(normalized, "\n") {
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

// ompAtImportRegex and ompAtImportTrailingPunct mirror OMP v19.4.9's
// `packages/coding-agent/src/discovery/at-imports.ts` grammar exactly.
// The token body stops at any ECMAScript `\s` whitespace character (ASCII
// `\t\n\v\f\r `, NBSP `\u00a0`, `\u1680`, `\u2000-\u200a`, `\u2028`, `\u2029`,
// `\u202f`, `\u205f`, `\u3000`, `\ufeff`), while preserving the upstream
// ASCII-only leading boundary `(^|[ \t])`.
var (
	ompAtImportRegex         = regexp.MustCompile("(^|[ \t])@([./~A-Za-z0-9_-](?:\\\\ |[^\t\n\v\f\r \u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000\ufeff])*)")
	ompAtImportTrailingPunct = regexp.MustCompile(`[.,;:!?)\]}"']+$`)
)

// ompRuleContainsAtImport detects whether an OMP rule file contains any
// `@<path>` import token recognized by OMP v19.4.9's `expandAtImports`:
// - a leading UTF-8 BOM (`\uFEFF`) is stripped, matching `Bun.file(input).text()`,
// - fenced code blocks (``` or ~~~) are skipped verbatim,
// - inline code spans (`...`) are skipped verbatim,
// - `@` must sit at start-of-line or after ASCII space/tab (` ` or `\t`),
// - the first character after `@` must match `[./~A-Za-z0-9_-]`,
// - after stripping trailing sentence punctuation, the path token must be non-empty.
func ompRuleContainsAtImport(content []byte) bool {
	text := strings.TrimPrefix(string(content), "\uFEFF")
	lines := strings.Split(text, "\n")
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for _, line := range lines {
		if ch, n, ok := ompMatchFence(line); ok {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			if ch == fenceChar && n >= fenceLen {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				continue
			}
		}
		if inFence || !strings.ContainsRune(line, '@') {
			continue
		}
		matches := ompAtImportRegex.FindAllStringSubmatchIndex(line, -1)
		for _, loc := range matches {
			// loc[2]:loc[3] is group 1 (leading boundary), loc[4]:loc[5] is group 2 (raw token).
			atPos := loc[3]
			if ompIsInsideInlineCode(line, atPos) {
				continue
			}
			rawToken := line[loc[4]:loc[5]]
			if ompAtImportTrailingPunct.ReplaceAllString(rawToken, "") != "" {
				return true
			}
		}
	}
	return false
}

func ompMatchFence(line string) (byte, int, bool) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) {
		return 0, 0, false
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for i+n < len(line) && line[i+n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

func ompIsInsideInlineCode(line string, position int) bool {
	inSpan := false
	for i := 0; i < position && i < len(line); {
		if line[i] == '`' {
			for i < len(line) && line[i] == '`' {
				i++
			}
			inSpan = !inSpan
		} else {
			i++
		}
	}
	return inSpan
}
