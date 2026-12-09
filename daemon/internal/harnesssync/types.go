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
	"io/fs"
	"maps"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	digestEncoding     = "harnesssync/artifact/v2"
	manifestEncoding   = "harnesssync/manifest/v2"
	contentEncoding    = "harnesssync/content/v2"
	shebangSignature   = "#!"
	provenanceFileName = ".symmetry-provenance.json"
	bundleManifestsDir = "bundles"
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
// as MCP servers, hooks, or local command runners.
func configFileCanExecute(artifact Artifact, file ArtifactFile) bool {
	if !looksLikeJSONConfig(artifact.TargetPath, file.Path, file.Content) {
		return false
	}
	var document any
	if err := json.Unmarshal(file.Content, &document); err != nil {
		// Unparseable JSON config on an executable-capable config kind is conservatively gated.
		return artifact.Kind == ArtifactMCPServer || artifact.Kind == ArtifactProfile || artifact.MixedConfig
	}
	return documentCanExecute(document)
}

func looksLikeJSONConfig(targetPath, filePath string, content []byte) bool {
	if strings.EqualFold(path.Ext(targetPath), ".json") || strings.EqualFold(path.Ext(filePath), ".json") {
		return true
	}
	trimmed := bytes.TrimSpace(content)
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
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
	rawURL, _ := server["url"].(string)
	if rawURL == "" {
		return false
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return false
	}
	if transport, ok := server["transport"].(string); ok && transport != "" {
		switch strings.ToLower(transport) {
		case "http", "sse", "streamable_http", "streamable-http":
		default:
			return false
		}
	}
	if serverType, ok := server["type"].(string); ok && serverType != "" {
		switch strings.ToLower(serverType) {
		case "http", "sse", "streamable_http", "streamable-http":
		default:
			return false
		}
	}
	for key := range server {
		switch strings.ToLower(key) {
		case "url", "transport", "type", "headers", "enabled", "timeout", "name", "description":
		default:
			return false
		}
	}
	return true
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
		var document any
		if err := json.Unmarshal(file.Content, &document); err != nil {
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
// artifact's target, or alias each other under case folding. Checking every
// segment prefix via a map catches non-adjacent lexicographical overlaps such
// as skills/a, skills/a-other, and skills/a/tool.
func validateNamespace(artifacts []Artifact) error {
	owners := make(map[string]string, len(artifacts))
	for _, artifact := range artifacts {
		key := strings.ToLower(artifact.TargetPath)
		if owner, exists := owners[key]; exists {
			return fmt.Errorf("harnesssync: artifacts %q and %q share target %q", owner, artifact.ID, artifact.TargetPath)
		}
		owners[key] = artifact.ID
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
		folded := strings.ToLower(normalized)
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
	for key := range artifact.CredentialReferences {
		if err := validateManagedKey(key); err != nil {
			return fmt.Errorf("harnesssync: artifact %q credential reference %q: %w", artifact.ID, key, err)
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
	return nil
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
