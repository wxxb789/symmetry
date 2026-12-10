package harnesssync

import (
	"bytes"
	"errors"
	"io"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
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

// yamlConfigCanExecute returns true unless the document is a single block
// mapping whose keys are allowlisted yamlInertScalarKeys and whose values are
// single-line inert scalars. Anchors, aliases, merge keys, custom tags,
// duplicate keys, flow/block collections, indented continuation lines,
// directives, document markers, BOMs, multi-document streams, and non-UTF-8
// bytes all fail closed as executable.
func yamlConfigCanExecute(content []byte) bool {
	lines, outsideSubset := yamlConservativeLines(content)
	if outsideSubset {
		return true
	}
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	documents := 0
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil {
			return true
		}
		documents++
		if documents > 1 || yamlDocumentCanExecute(&document, lines) {
			return true
		}
	}
}

// yamlConservativeLines rejects syntax whose line breaks or document framing
// Bun.YAML.parse and go.yaml.in/yaml/v3 may resolve differently.
func yamlConservativeLines(content []byte) ([]string, bool) {
	if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
		return nil, true
	}
	for _, bom := range [][]byte{{0xEF, 0xBB, 0xBF}, {0xFF, 0xFE}, {0xFE, 0xFF}} {
		if bytes.HasPrefix(content, bom) {
			return nil, true
		}
	}

	text := strings.ReplaceAll(strings.ReplaceAll(string(content), "\r\n", "\n"), "\r", "\n")
	if strings.ContainsAny(text, "\u0085\u2028\u2029") {
		return nil, true
	}
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			return nil, true
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "---") || strings.HasPrefix(trimmed, "...") || strings.HasPrefix(trimmed, "%") {
			return nil, true
		}
	}
	return lines, false
}

func yamlDocumentCanExecute(document *yaml.Node, lines []string) bool {
	if document.Kind != yaml.DocumentNode || document.Anchor != "" || len(document.Content) != 1 {
		return true
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode || root.Style != 0 || root.Anchor != "" || len(root.Content)%2 != 0 {
		return true
	}
	seen := make(map[string]struct{}, len(root.Content)/2)
	for i := 0; i < len(root.Content); i += 2 {
		normKey, ok := yamlInertMappingKey(root.Content[i])
		if !ok {
			return true
		}
		if _, duplicate := seen[normKey]; duplicate {
			return true
		}
		seen[normKey] = struct{}{}
		if !yamlInertMappingValue(root.Content[i], root.Content[i+1], lines) {
			return true
		}
	}
	return false
}

func yamlInertMappingKey(key *yaml.Node) (string, bool) {
	if key.Kind != yaml.ScalarNode || key.Style != 0 || key.Tag != "!!str" || key.Anchor != "" || !isSimpleYAMLKey(key.Value) {
		return "", false
	}
	normKey := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key.Value, "_", ""), "-", ""))
	if _, allowed := yamlInertScalarKeys[normKey]; !allowed {
		return "", false
	}
	return normKey, true
}

func yamlInertMappingValue(key, value *yaml.Node, lines []string) bool {
	if value.Kind != yaml.ScalarNode || value.Anchor != "" || value.Line != key.Line {
		return false
	}
	if value.Style&yaml.TaggedStyle != 0 || strings.ContainsAny(value.Value, "\r\n") {
		return false
	}
	switch value.Style &^ (yaml.TaggedStyle | yaml.FlowStyle) {
	case 0:
		switch value.Tag {
		case "!!str":
			return true
		case "!!bool", "!!int", "!!float":
			return value.Value != ""
		}
		return false
	case yaml.DoubleQuotedStyle, yaml.SingleQuotedStyle:
		return value.Tag == "!!str" && yamlSingleLineQuoted(value, lines)
	default:
		return false
	}
}

func yamlSingleLineQuoted(value *yaml.Node, lines []string) bool {
	if value.Line <= 0 || value.Line > len(lines) || value.Column <= 0 {
		return false
	}
	line := lines[value.Line-1]
	start := value.Column - 1
	if start >= len(line) {
		return false
	}

	quote := byte('"')
	if value.Style&yaml.SingleQuotedStyle != 0 {
		quote = '\''
	}
	if line[start] != quote {
		return false
	}
	for i := start + 1; i < len(line); i++ {
		switch {
		case quote == '"' && line[i] == '\\':
			i++
		case quote == '"' && line[i] == '"':
			return true
		case quote == '\'' && line[i] == '\'':
			if i+1 < len(line) && line[i+1] == '\'' {
				i++
				continue
			}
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
