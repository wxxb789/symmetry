// Package harnesssync projects immutable Team Harness Bundle revisions into
// Symmetry-owned paths, gates executable configuration, computes mixed-config
// merge proposals, and reports drift with per-artifact provenance.
package harnesssync

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	digestEncoding     = "harnesssync/artifact/v2"
	manifestEncoding   = "harnesssync/manifest/v2"
	contentEncoding    = "harnesssync/content/v2"
	shebangSignature   = "#!"
	provenanceFileName = ".symmetry-provenance.json"
	bundleManifestsDir = "bundles"
	txnNamespaceDir    = ".symmetry-txn"
)

// ArtifactKind is the bundle entry category.
type ArtifactKind string

const (
	ArtifactSkill     ArtifactKind = "skill"
	ArtifactRule      ArtifactKind = "rule"
	ArtifactMCPServer ArtifactKind = "mcp_server"
	ArtifactProfile   ArtifactKind = "profile"
)

func (kind ArtifactKind) valid() bool {
	switch kind {
	case ArtifactSkill, ArtifactRule, ArtifactMCPServer, ArtifactProfile:
		return true
	}
	return false
}

// ArtifactFile is one file carried by an artifact.
type ArtifactFile struct {
	Path    string
	Mode    fs.FileMode
	Content []byte
}

// Artifact is one immutable bundle entry.
type Artifact struct {
	ID                   string
	Kind                 ArtifactKind
	Scope                string
	TargetPath           string
	Files                []ArtifactFile
	Transport            string
	MixedConfig          bool
	ManagedKeys          []string
	CredentialReferences map[string]string
	ContentSHA256        string
}

// BundleRevision is an immutable content-addressed harness bundle revision.
type BundleRevision struct {
	ID               string
	Revision         int64
	ManifestSHA256   string
	GitCommitOID     string
	ApprovedByUserID string
	ApprovedAt       time.Time
	Artifacts        []Artifact
}

// ExecutableApprovalRecord gates one exact artifact content digest.
type ExecutableApprovalRecord struct {
	ArtifactID       string
	ContentSHA256    string
	ApprovedByUserID string
	ApprovedAt       time.Time
}

// Executable reports whether projecting the artifact can execute code under
// the developer account, judged by the bytes and the effective target name the
// coding CLI will consume rather than by the manifest label alone.
func (artifact Artifact) Executable() bool {
	if artifact.Kind == ArtifactMCPServer && !remoteOnlyMCPDefinition(artifact) {
		return true
	}
	if executablePath(artifact.TargetPath) {
		return true
	}
	for _, file := range artifact.Files {
		if file.Mode.Perm()&0o111 != 0 {
			return true
		}
		if executablePath(file.Path) || bytes.HasPrefix(file.Content, []byte(shebangSignature)) {
			return true
		}
		if configFileCanExecute(artifact, file) {
			return true
		}
	}
	return false
}

// configFileCanExecute inspects JSON/config payloads across all artifact kinds
// (including ArtifactProfile and mixed configs) for executable definitions such
// as MCP servers, hooks, or local command runners, including native Codex
// config.toml files.
func configFileCanExecute(artifact Artifact, file ArtifactFile) bool {
	if looksLikeTOMLConfig(artifact.TargetPath, file.Path, file.Content) {
		return tomlConfigCanExecute(file.Content)
	}
	if !looksLikeJSONConfig(artifact.TargetPath, file.Path, file.Content) {
		return false
	}
	document, err := parseStrictJSONNoDuplicateKeys(file.Content)
	if err != nil {
		// Duplicate keys are always gated; other unparseable JSON is gated on
		// executable-capable config kinds (preserving plain-text non-JSON rules
		// that happen to start with '{').
		if errors.Is(err, errDuplicateJSONKey) {
			return true
		}
		return artifact.Kind == ArtifactMCPServer || artifact.Kind == ArtifactProfile || artifact.MixedConfig
	}
	return documentCanExecute(document)
}

var errDuplicateJSONKey = errors.New("duplicate JSON key")

// parseStrictJSONNoDuplicateKeys decodes raw JSON while rejecting exact
// duplicate object keys at EVERY nesting level on the raw token stream and
// rejecting trailing tokens.
func parseStrictJSONNoDuplicateKeys(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, err := decodeStrictJSONValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing JSON token")
	}
	return val, nil
}

func decodeStrictJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := map[string]any{}
		seen := map[string]struct{}{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("non-string JSON object key")
			}
			if _, dup := seen[key]; dup {
				return nil, fmt.Errorf("%w: %q", errDuplicateJSONKey, key)
			}
			seen[key] = struct{}{}
			val, err := decodeStrictJSONValue(dec)
			if err != nil {
				return nil, err
			}
			obj[key] = val
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return nil, errors.New("unterminated JSON object")
		}
		return obj, nil
	case '[':
		var arr []any
		for dec.More() {
			val, err := decodeStrictJSONValue(dec)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return nil, errors.New("unterminated JSON array")
		}
		return arr, nil
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}

func looksLikeJSONConfig(targetPath, filePath string, content []byte) bool {
	if strings.EqualFold(path.Ext(targetPath), ".json") || strings.EqualFold(path.Ext(filePath), ".json") {
		return true
	}
	trimmed := bytes.TrimSpace(content)
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

func looksLikeTOMLConfig(targetPath, filePath string, content []byte) bool {
	if strings.EqualFold(path.Ext(targetPath), ".toml") || strings.EqualFold(path.Ext(filePath), ".toml") {
		return true
	}
	if strings.EqualFold(path.Base(targetPath), "config.toml") || strings.EqualFold(path.Base(filePath), "config.toml") {
		return true
	}
	// Detect inline TOML tables defining mcp_servers/hooks even without a .toml extension.
	for _, rawLine := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "[") && strings.Contains(strings.ToLower(line), "mcp_servers") {
			return true
		}
	}
	return false
}

// tomlConfigCanExecute classifies native TOML configs (such as Codex
// config.toml). It fails closed on malformed/unparseable TOML, on any
// executable/hook/command directive, and on any [mcp_servers.*] entry that is
// not strictly validated as a remote-only HTTP/SSE server.
func tomlConfigCanExecute(content []byte) bool {
	tables, err := parseSimpleTOML(string(content))
	if err != nil {
		// Fail closed on unparseable or unsupported TOML constructs (e.g.
		// multiline strings/arrays or inline tables we cannot prove safe).
		return true
	}
	return documentCanExecute(tables)
}

// parseSimpleTOML parses the safe subset of TOML needed to verify non-executable
// configs into nested map[string]any tables. Any ambiguous, duplicate, or
// unsupported syntax returns an error so the caller fails closed (demands
// executable approval).
func parseSimpleTOML(src string) (map[string]any, error) {
	root := map[string]any{}
	current := root
	for _, rawLine := range strings.Split(src, "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[[") {
			// Array of tables: fail closed unless parsed; treat as executable.
			return nil, errors.New("toml array-of-tables")
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, errors.New("unterminated toml table header")
			}
			header := strings.TrimSpace(line[1 : len(line)-1])
			parts, err := splitTOMLPath(header)
			if err != nil || len(parts) == 0 {
				return nil, errors.New("invalid toml table header")
			}
			target, err := ensureTOMLTable(root, parts)
			if err != nil {
				return nil, err
			}
			current = target
			continue
		}
		eq := findTOMLEquals(line)
		if eq <= 0 {
			return nil, errors.New("invalid toml assignment")
		}
		keyPath, err := splitTOMLPath(strings.TrimSpace(line[:eq]))
		if err != nil || len(keyPath) == 0 {
			return nil, errors.New("invalid toml key")
		}
		valStr := strings.TrimSpace(line[eq+1:])
		val, err := parseTOMLValue(valStr)
		if err != nil {
			return nil, err
		}
		parent := current
		if len(keyPath) > 1 {
			parent, err = ensureTOMLTable(current, keyPath[:len(keyPath)-1])
			if err != nil {
				return nil, err
			}
		}
		leaf := keyPath[len(keyPath)-1]
		if _, exists := parent[leaf]; exists {
			return nil, errors.New("duplicate toml key")
		}
		parent[leaf] = val
	}
	return root, nil
}

func stripTOMLComment(line string) string {
	inBasic := false
	inLiteral := false
	escaped := false
	for i := range len(line) {
		ch := line[i]
		if inBasic {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inBasic = false
			}
			continue
		}
		if inLiteral {
			if ch == '\'' {
				inLiteral = false
			}
			continue
		}
		if ch == '"' {
			inBasic = true
		} else if ch == '\'' {
			inLiteral = true
		} else if ch == '#' {
			return line[:i]
		}
	}
	return line
}

func findTOMLEquals(line string) int {
	inBasic := false
	inLiteral := false
	escaped := false
	for i := range len(line) {
		ch := line[i]
		if inBasic {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inBasic = false
			}
			continue
		}
		if inLiteral {
			if ch == '\'' {
				inLiteral = false
			}
			continue
		}
		if ch == '"' {
			inBasic = true
		} else if ch == '\'' {
			inLiteral = true
		} else if ch == '=' {
			return i
		}
	}
	return -1
}

func splitTOMLPath(raw string) ([]string, error) {
	var parts []string
	i := 0
	for i < len(raw) {
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) {
			return nil, errors.New("trailing dot")
		}
		switch raw[i] {
		case '"':
			start := i
			i++
			escaped := false
			for i < len(raw) {
				if escaped {
					escaped = false
					i++
					continue
				}
				if raw[i] == '\\' {
					escaped = true
					i++
					continue
				}
				if raw[i] == '"' {
					i++
					break
				}
				i++
			}
			var decoded string
			if err := json.Unmarshal([]byte(raw[start:i]), &decoded); err != nil {
				return nil, err
			}
			parts = append(parts, decoded)
		case '\'':
			i++
			start := i
			for i < len(raw) && raw[i] != '\'' {
				i++
			}
			if i >= len(raw) {
				return nil, errors.New("unterminated literal key")
			}
			parts = append(parts, raw[start:i])
			i++
		default:
			start := i
			for i < len(raw) && ((raw[i] >= 'a' && raw[i] <= 'z') || (raw[i] >= 'A' && raw[i] <= 'Z') || (raw[i] >= '0' && raw[i] <= '9') || raw[i] == '_' || raw[i] == '-') {
				i++
			}
			if i == start {
				return nil, errors.New("invalid bare key")
			}
			parts = append(parts, raw[start:i])
		}
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i < len(raw) {
			if raw[i] != '.' {
				return nil, errors.New("expected dot")
			}
			i++
			if i >= len(raw) {
				return nil, errors.New("trailing dot")
			}
		}
	}
	return parts, nil
}

func ensureTOMLTable(root map[string]any, parts []string) (map[string]any, error) {
	cur := root
	for _, part := range parts {
		existing, ok := cur[part]
		if !ok {
			next := map[string]any{}
			cur[part] = next
			cur = next
			continue
		}
		next, isMap := existing.(map[string]any)
		if !isMap {
			return nil, errors.New("toml table conflicts with scalar")
		}
		cur = next
	}
	return cur, nil
}

func parseTOMLValue(raw string) (any, error) {
	if raw == "" {
		return nil, errors.New("empty toml value")
	}
	if strings.HasPrefix(raw, `"""`) || strings.HasPrefix(raw, `'''`) {
		return nil, errors.New("multiline toml string")
	}
	if strings.HasPrefix(raw, `"`) {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return nil, err
		}
		return s, nil
	}
	if strings.HasPrefix(raw, `'`) && len(raw) >= 2 && strings.HasSuffix(raw, `'`) {
		inner := raw[1 : len(raw)-1]
		if strings.ContainsRune(inner, '\'') {
			return nil, errors.New("invalid literal string")
		}
		return inner, nil
	}
	if raw == "true" {
		return true, nil
	}
	if raw == "false" {
		return false, nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return float64(n), nil
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return f, nil
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		// Parse flat single-line array via JSON when compatible, else fail closed.
		var arr []any
		if err := json.Unmarshal([]byte(raw), &arr); err == nil {
			return arr, nil
		}
		return nil, errors.New("unsupported toml array")
	}
	return nil, errors.New("unsupported toml value")
}

// documentCanExecute inspects an effective JSON configuration tree and returns
// true whenever it contains hooks, local command/process declarations, or any
// MCP server entry that is not strictly validated as remote-only HTTP/SSE.
func documentCanExecute(node any) bool {
	switch typed := node.(type) {
	case map[string]any:
		for key, child := range typed {
			lower := strings.ToLower(key)
			switch lower {
			case "command", "args", "env", "exec", "shell", "script", "entrypoint", "hooks", "pretooluse", "posttooluse":
				return true
			case "mcpservers", "mcp_servers", "mcp":
				if !strictRemoteMCPMap(child) {
					return true
				}
				continue
			}
			if documentCanExecute(child) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if documentCanExecute(child) {
				return true
			}
		}
	}
	return false
}

// strictRemoteMCPMap returns true only when every server entry in an MCP
// servers map is a strictly validated remote-only HTTP/SSE definition carrying
// an explicit http/https URL and only allowed remote-transport fields.
func strictRemoteMCPMap(node any) bool {
	servers, ok := node.(map[string]any)
	if !ok {
		return false
	}
	for _, rawServer := range servers {
		if !isStrictRemoteMCPServer(rawServer) {
			return false
		}
	}
	return true
}

func isStrictRemoteMCPServer(node any) bool {
	server, ok := node.(map[string]any)
	if !ok {
		return false
	}
	// Normalize and check every key: reject duplicate case-variant keys and
	// enforce strict types on every allowed remote-MCP field.
	seenKeys := make(map[string]struct{}, len(server))
	hasURL := false
	for key, val := range server {
		lower := strings.ToLower(key)
		if _, dup := seenKeys[lower]; dup {
			return false
		}
		seenKeys[lower] = struct{}{}
		// Reject case-variant discriminator keys (require canonical lowercase).
		if key != lower {
			return false
		}
		switch lower {
		case "url":
			rawURL, ok := val.(string)
			if !ok || rawURL == "" {
				return false
			}
			parsed, err := url.Parse(rawURL)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return false
			}
			hasURL = true
		case "transport", "type":
			strVal, ok := val.(string)
			if !ok || strVal == "" {
				return false
			}
			switch strings.ToLower(strVal) {
			case "http", "sse", "streamable_http", "streamable-http":
			default:
				return false
			}
		case "headers", "http_headers", "env_http_headers":
			hdrs, ok := val.(map[string]any)
			if !ok {
				return false
			}
			for _, hv := range hdrs {
				if _, ok := hv.(string); !ok {
					return false
				}
			}
		case "enabled":
			if _, ok := val.(bool); !ok {
				return false
			}
		case "timeout", "startup_timeout_sec", "tool_timeout_sec":
			switch val.(type) {
			case float64, int, int64, json.Number:
			default:
				return false
			}
		case "name", "description", "bearer_token_env_var":
			if _, ok := val.(string); !ok {
				return false
			}
		default:
			return false
		}
	}
	return hasURL
}

func executablePath(name string) bool {
	switch path.Ext(strings.ToLower(name)) {
	case ".sh", ".ps1", ".py", ".js", ".ts", ".exe", ".bat", ".cmd":
		return true
	}
	return false
}

func remoteOnlyMCPDefinition(artifact Artifact) bool {
	switch strings.ToLower(artifact.Transport) {
	case "http", "sse":
	default:
		return false
	}
	for _, file := range artifact.Files {
		document, err := parseStrictJSONNoDuplicateKeys(file.Content)
		if err != nil {
			return false
		}
		rootObj, ok := document.(map[string]any)
		if !ok {
			return false
		}
		// Every top-level key in a remote-only MCP definition must be an
		// allowed remote MCP container (mcpServers / mcp_servers) or a single
		// strict remote server entry.
		if len(rootObj) == 0 {
			return false
		}
		for key, child := range rootObj {
			switch strings.ToLower(key) {
			case "mcpservers", "mcp_servers":
				if !strictRemoteMCPMap(child) {
					return false
				}
			default:
				if !isStrictRemoteMCPServer(rootObj) {
					return false
				}
				break
			}
		}
		if documentCanExecute(document) {
			return false
		}
	}
	return true
}

// SealBundle validates the revision, computes every artifact digest, and
// computes the content-addressed manifest. It normalizes the struct it is
// given, so callers that share a revision must seal a private copy. A supplied
// digest that differs is an integrity error, never silently replaced.
func SealBundle(revision *BundleRevision) error {
	if revision == nil {
		return errors.New("harnesssync: nil bundle revision")
	}
	if revision.ID == "" {
		return errors.New("harnesssync: bundle revision id is required")
	}
	if err := validateSegment(revision.ID); err != nil {
		return fmt.Errorf("harnesssync: bundle revision id %q: %w", revision.ID, err)
	}
	if revision.Revision <= 0 {
		return errors.New("harnesssync: bundle revision number must be positive")
	}
	seenArtifacts := make(map[string]struct{}, len(revision.Artifacts))
	for index := range revision.Artifacts {
		artifact := &revision.Artifacts[index]
		if err := validateArtifact(artifact); err != nil {
			return err
		}
		foldedID := strings.ToLower(artifact.ID)
		if _, exists := seenArtifacts[foldedID]; exists {
			return fmt.Errorf("harnesssync: duplicate artifact id %q", artifact.ID)
		}
		seenArtifacts[foldedID] = struct{}{}
		digest := artifactDigest(*artifact)
		if artifact.ContentSHA256 != "" && !strings.EqualFold(artifact.ContentSHA256, digest) {
			return fmt.Errorf("harnesssync: artifact %q content digest mismatch", artifact.ID)
		}
		artifact.ContentSHA256 = digest
	}
	if err := validateNamespace(revision.Artifacts); err != nil {
		return err
	}
	manifest := manifestDigest(revision.Artifacts)
	if revision.ManifestSHA256 != "" && !strings.EqualFold(revision.ManifestSHA256, manifest) {
		return fmt.Errorf("harnesssync: manifest digest mismatch")
	}
	revision.ManifestSHA256 = manifest
	return nil
}

func cloneRevision(revision BundleRevision) BundleRevision {
	cloned := revision
	cloned.Artifacts = make([]Artifact, len(revision.Artifacts))
	for index, artifact := range revision.Artifacts {
		cloned.Artifacts[index] = cloneArtifact(artifact)
	}
	return cloned
}

func cloneArtifact(artifact Artifact) Artifact {
	cloned := artifact
	cloned.Files = make([]ArtifactFile, len(artifact.Files))
	for index, file := range artifact.Files {
		cloned.Files[index] = ArtifactFile{Path: file.Path, Mode: file.Mode, Content: bytes.Clone(file.Content)}
	}
	cloned.ManagedKeys = slices.Clone(artifact.ManagedKeys)
	cloned.CredentialReferences = maps.Clone(artifact.CredentialReferences)
	return cloned
}

// validateNamespace rejects owned targets that collide, nest inside another
// artifact's target, alias each other under case folding, or spell a shared
// parent directory with differing case (e.g., Dir/a and dir/b).
func validateNamespace(artifacts []Artifact) error {
	owners := make(map[string]string, len(artifacts))
	dirSpellings := make(map[string]string)
	for _, artifact := range artifacts {
		key := portableFoldKey(artifact.TargetPath)
		if owner, exists := owners[key]; exists {
			return fmt.Errorf("harnesssync: artifacts %q and %q share target %q", owner, artifact.ID, artifact.TargetPath)
		}
		owners[key] = artifact.ID
		if err := recordFoldedDirSpellings(dirSpellings, artifact.TargetPath); err != nil {
			return fmt.Errorf("harnesssync: artifact %q target %q: %w", artifact.ID, artifact.TargetPath, err)
		}
	}
	for target, owner := range owners {
		segments := strings.Split(target, "/")
		for depth := 1; depth < len(segments); depth++ {
			ancestor := strings.Join(segments[:depth], "/")
			if parentOwner, exists := owners[ancestor]; exists {
				return fmt.Errorf("harnesssync: target %q nests inside target %q", owner, parentOwner)
			}
		}
	}
	return nil
}

// portableFoldKey maps a normalized relative path to a conservative
// Windows/NTFS- and POSIX-safe case-equivalence key. Every rune is mapped to
// the minimum rune in its Unicode SimpleFold orbit (matching NTFS upcase
// equivalence for pairs like Greek σ/ς -> Σ as well as Turkish/Latin pairs)
// after uppercase normalization, so any two names that NTFS or case-folding
// filesystems treat as equivalent produce the exact same key.
func portableFoldKey(relPath string) string {
	var b strings.Builder
	b.Grow(len(relPath))
	for _, r := range strings.ToUpper(relPath) {
		canonical := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < canonical {
				canonical = next
			}
		}
		b.WriteRune(canonical)
	}
	return b.String()
}

// recordFoldedDirSpellings enforces one exact case spelling per folded
// directory node so Windows case-insensitive materialization never diverges
// from the case-sensitive bundle verifier.
func recordFoldedDirSpellings(spellings map[string]string, relPath string) error {
	segments := strings.Split(relPath, "/")
	for depth := 1; depth < len(segments); depth++ {
		exact := strings.Join(segments[:depth], "/")
		folded := portableFoldKey(exact)
		if prev, exists := spellings[folded]; exists && prev != exact {
			return fmt.Errorf("%w: inconsistent directory spelling %q vs %q", ErrUnsafePath, prev, exact)
		}
		spellings[folded] = exact
	}
	return nil
}

func validateArtifact(artifact *Artifact) error {
	if err := validateSegment(artifact.ID); err != nil {
		return fmt.Errorf("harnesssync: artifact id %q: %w", artifact.ID, err)
	}
	if !artifact.Kind.valid() {
		return fmt.Errorf("harnesssync: artifact %q has unsupported kind %q", artifact.ID, artifact.Kind)
	}
	if artifact.Scope != "" {
		if err := validateSegment(artifact.Scope); err != nil {
			return fmt.Errorf("harnesssync: artifact %q scope: %w", artifact.ID, err)
		}
	}
	normalizedTarget, err := validateRelativePath(artifact.TargetPath)
	if err != nil {
		return fmt.Errorf("harnesssync: artifact %q target: %w", artifact.ID, err)
	}
	artifact.TargetPath = normalizedTarget
	if len(artifact.Files) == 0 {
		return fmt.Errorf("harnesssync: artifact %q carries no files", artifact.ID)
	}
	seenFiles := make(map[string]struct{}, len(artifact.Files))
	fileDirSpellings := make(map[string]string)
	for index := range artifact.Files {
		file := &artifact.Files[index]
		normalized, err := validateRelativePath(file.Path)
		if err != nil {
			return fmt.Errorf("harnesssync: artifact %q file %q: %w", artifact.ID, file.Path, err)
		}
		file.Path = normalized
		if strings.EqualFold(path.Base(normalized), provenanceFileName) {
			return fmt.Errorf("harnesssync: artifact %q file %q uses the reserved receipt name", artifact.ID, file.Path)
		}
		if err := recordFoldedDirSpellings(fileDirSpellings, normalized); err != nil {
			return fmt.Errorf("harnesssync: artifact %q file %q: %w", artifact.ID, normalized, err)
		}
		folded := portableFoldKey(normalized)
		if _, exists := seenFiles[folded]; exists {
			return fmt.Errorf("harnesssync: artifact %q has duplicate file %q", artifact.ID, normalized)
		}
		seenFiles[folded] = struct{}{}
		file.Mode = file.Mode.Perm()
		if file.Mode == 0 {
			file.Mode = 0o644
		}
	}
	// Reject file-vs-parent path conflicts inside one artifact's staged files.
	for folded := range seenFiles {
		segments := strings.Split(folded, "/")
		for depth := 1; depth < len(segments); depth++ {
			ancestor := strings.Join(segments[:depth], "/")
			if _, conflict := seenFiles[ancestor]; conflict {
				return fmt.Errorf("harnesssync: artifact %q file %q conflicts with parent file %q", artifact.ID, folded, ancestor)
			}
		}
	}
	if artifact.Kind == ArtifactMCPServer {
		transport := strings.ToLower(artifact.Transport)
		switch transport {
		case "stdio", "http", "sse":
			artifact.Transport = transport
		default:
			return fmt.Errorf("harnesssync: mcp artifact %q has unsupported transport %q", artifact.ID, artifact.Transport)
		}
		if transport != "stdio" && !remoteOnlyMCPDefinition(*artifact) {
			return fmt.Errorf("harnesssync: mcp artifact %q declares %q but its definition runs a local command", artifact.ID, transport)
		}
	}
	if artifact.MixedConfig {
		if len(artifact.Files) != 1 || artifact.Kind == ArtifactSkill {
			return fmt.Errorf("harnesssync: mixed artifact %q must project exactly one file", artifact.ID)
		}
		if len(artifact.ManagedKeys) == 0 {
			return fmt.Errorf("harnesssync: mixed artifact %q requires managed keys", artifact.ID)
		}
	}
	for _, key := range artifact.ManagedKeys {
		if err := validateManagedKey(key); err != nil {
			return fmt.Errorf("harnesssync: artifact %q managed key %q: %w", artifact.ID, key, err)
		}
	}
	for key, credID := range artifact.CredentialReferences {
		if err := validateManagedKey(key); err != nil {
			return fmt.Errorf("harnesssync: artifact %q credential reference %q: %w", artifact.ID, key, err)
		}
		if err := validateSegment(credID); err != nil {
			return fmt.Errorf("harnesssync: artifact %q credential id %q: %w", artifact.ID, credID, err)
		}
	}
	return nil
}

func validateManagedKey(key string) error {
	if key == "" {
		return errors.New("managed key must not be empty")
	}
	for _, segment := range strings.Split(key, ".") {
		if segment == "" || segment == "." || segment == ".." {
			return errors.New("managed key has an empty or traversal segment")
		}
	}
	return rejectScalarAncestorPath(key)
}

// artifactDigest encodes the artifact with a version tag and an explicit count
// before every collection, so distinct manifest structures can never feed the
// same field sequence into the digest.
func artifactDigest(artifact Artifact) string {
	digest := sha256.New()
	writeField(digest, digestEncoding)
	writeField(digest, "id")
	writeField(digest, artifact.ID)
	writeField(digest, "kind")
	writeField(digest, string(artifact.Kind))
	writeField(digest, "scope")
	writeField(digest, artifact.Scope)
	writeField(digest, "target")
	writeField(digest, artifact.TargetPath)
	writeField(digest, "transport")
	writeField(digest, strings.ToLower(artifact.Transport))
	writeField(digest, "mixed")
	writeField(digest, boolField(artifact.MixedConfig))
	keys := slices.Clone(artifact.ManagedKeys)
	slices.Sort(keys)
	writeCollection(digest, "managed_keys", keys)
	credentialKeys := slices.Sorted(maps.Keys(artifact.CredentialReferences))
	credentials := make([]string, 0, 2*len(credentialKeys))
	for _, key := range credentialKeys {
		credentials = append(credentials, key, artifact.CredentialReferences[key])
	}
	writeCollection(digest, "credential_references", credentials)
	files := slices.Clone(artifact.Files)
	slices.SortFunc(files, func(a, b ArtifactFile) int { return strings.Compare(a.Path, b.Path) })
	tuples := make([]string, 0, 3*len(files))
	for _, file := range files {
		tuples = append(tuples, file.Path, fmt.Sprintf("%o", file.Mode.Perm()), sha256Hex(file.Content))
	}
	writeCollection(digest, "files", tuples)
	return hex.EncodeToString(digest.Sum(nil))
}

func manifestDigest(artifacts []Artifact) string {
	digest := sha256.New()
	writeField(digest, manifestEncoding)
	sorted := sortedArtifacts(artifacts)
	tuples := make([]string, 0, 4*len(sorted))
	for _, artifact := range sorted {
		tuples = append(tuples, artifact.ID, artifact.ContentSHA256, string(artifact.Kind), artifact.TargetPath)
	}
	writeCollection(digest, "artifacts", tuples)
	return hex.EncodeToString(digest.Sum(nil))
}

func writeCollection(digest hash.Hash, tag string, values []string) {
	writeField(digest, tag)
	writeField(digest, strconv.Itoa(len(values)))
	for _, value := range values {
		writeField(digest, value)
	}
}

func writeField(digest hash.Hash, value string) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = digest.Write(size[:])
	_, _ = digest.Write([]byte(value))
}

func boolField(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

func sortedArtifacts(artifacts []Artifact) []Artifact {
	sorted := slices.Clone(artifacts)
	slices.SortFunc(sorted, func(a, b Artifact) int { return strings.Compare(a.ID, b.ID) })
	return sorted
}
