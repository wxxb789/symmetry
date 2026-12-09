// Package harnesssync projects immutable Team Harness Bundle revisions into
// Symmetry-owned paths, gates executable configuration, computes mixed-config
// merge proposals, and reports drift with per-artifact provenance.
package harnesssync

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"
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
// the developer account.
func (artifact Artifact) Executable() bool {
	if artifact.Kind == ArtifactMCPServer && strings.EqualFold(artifact.Transport, "stdio") {
		return true
	}
	for _, file := range artifact.Files {
		if file.Mode.Perm()&0o111 != 0 {
			return true
		}
		if executableExtension(path.Ext(strings.ToLower(file.Path))) {
			return true
		}
	}
	return false
}

func executableExtension(extension string) bool {
	switch extension {
	case ".sh", ".ps1", ".py", ".js", ".ts", ".exe", ".bat", ".cmd":
		return true
	}
	return false
}

// SealBundle validates the revision, computes every artifact digest, and
// computes the content-addressed manifest. A supplied digest that differs is
// an integrity error, never silently replaced.
func SealBundle(revision *BundleRevision) error {
	if revision == nil {
		return errors.New("harnesssync: nil bundle revision")
	}
	if revision.ID == "" {
		return errors.New("harnesssync: bundle revision id is required")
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
		if _, exists := seenArtifacts[artifact.ID]; exists {
			return fmt.Errorf("harnesssync: duplicate artifact id %q", artifact.ID)
		}
		seenArtifacts[artifact.ID] = struct{}{}
		digest := artifactDigest(*artifact)
		if artifact.ContentSHA256 != "" && !strings.EqualFold(artifact.ContentSHA256, digest) {
			return fmt.Errorf("harnesssync: artifact %q content digest mismatch", artifact.ID)
		}
		artifact.ContentSHA256 = digest
	}
	manifest := manifestDigest(revision.Artifacts)
	if revision.ManifestSHA256 != "" && !strings.EqualFold(revision.ManifestSHA256, manifest) {
		return fmt.Errorf("harnesssync: manifest digest mismatch")
	}
	revision.ManifestSHA256 = manifest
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
	if _, err := validateRelativePath(artifact.TargetPath); err != nil {
		return fmt.Errorf("harnesssync: artifact %q target: %w", artifact.ID, err)
	}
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
		if _, exists := seenFiles[normalized]; exists {
			return fmt.Errorf("harnesssync: artifact %q has duplicate file %q", artifact.ID, normalized)
		}
		seenFiles[normalized] = struct{}{}
		file.Mode = file.Mode.Perm()
		if file.Mode == 0 {
			file.Mode = 0o644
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
	}
	if artifact.MixedConfig {
		if len(artifact.Files) != 1 {
			return fmt.Errorf("harnesssync: mixed artifact %q must carry exactly one file", artifact.ID)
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

func artifactDigest(artifact Artifact) string {
	digest := sha256.New()
	writeField(digest, "harnesssync/artifact/v1")
	writeField(digest, artifact.ID)
	writeField(digest, string(artifact.Kind))
	writeField(digest, artifact.Scope)
	writeField(digest, artifact.TargetPath)
	writeField(digest, strings.ToLower(artifact.Transport))
	writeField(digest, boolField(artifact.MixedConfig))
	keys := append([]string(nil), artifact.ManagedKeys...)
	sort.Strings(keys)
	for _, key := range keys {
		writeField(digest, key)
	}
	credentialKeys := make([]string, 0, len(artifact.CredentialReferences))
	for key := range artifact.CredentialReferences {
		credentialKeys = append(credentialKeys, key)
	}
	sort.Strings(credentialKeys)
	for _, key := range credentialKeys {
		writeField(digest, key)
		writeField(digest, artifact.CredentialReferences[key])
	}
	files := append([]ArtifactFile(nil), artifact.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	for _, file := range files {
		writeField(digest, file.Path)
		writeField(digest, fmt.Sprintf("%o", file.Mode.Perm()))
		writeField(digest, fmt.Sprintf("%x", sha256.Sum256(file.Content)))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func manifestDigest(artifacts []Artifact) string {
	digest := sha256.New()
	writeField(digest, "harnesssync/manifest/v1")
	sorted := append([]Artifact(nil), artifacts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, artifact := range sorted {
		writeField(digest, artifact.ID)
		writeField(digest, artifact.ContentSHA256)
		writeField(digest, string(artifact.Kind))
		writeField(digest, artifact.TargetPath)
	}
	return hex.EncodeToString(digest.Sum(nil))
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
