package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	diffContext         = 3
	unmanagedMask       = "[UNMANAGED]"
	sensitiveMask       = "[REDACTED]"
	opaqueKeyMask       = "[OPAQUE_KEY]"
	credentialFieldName = "team_credential_id"
)

// MergeProposal is the non-destructive, user-confirmed patch for a mixed
// user+team config file. It carries only a managed, scrubbed presentation: the
// merged document stays unexported so unmanaged content cannot leave the
// daemon through a proposal or diff.
type MergeProposal struct {
	ArtifactID           string
	Kind                 ArtifactKind
	Scope                string
	TargetPath           string
	BundleRevisionID     string
	BundleRevision       int64
	ManifestSHA256       string
	ContentSHA256        string
	ManagedKeys          []string
	BaseContentSHA256    string
	UnifiedDiff          string
	ManagedPatch         []byte
	ManagedValues        map[string]json.RawMessage
	CredentialReferences map[string]string
	CreatedAt            time.Time
	merged               []byte
}

func buildMergeProposal(revision BundleRevision, artifact Artifact, current []byte, now time.Time) (MergeProposal, error) {
	desiredBytes := artifact.Files[0].Content
	currentObject, err := decodeJSONObject(current)
	if err != nil {
		return MergeProposal{}, fmt.Errorf("harnesssync: mixed config %s is not a JSON object: %w", artifact.TargetPath, err)
	}
	desiredObject, err := decodeJSONObject(desiredBytes)
	if err != nil {
		return MergeProposal{}, fmt.Errorf("harnesssync: artifact %q managed fragment is not a JSON object: %w", artifact.ID, err)
	}
	keys := slices.Clone(artifact.ManagedKeys)
	slices.Sort(keys)
	managed := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		managed[key] = struct{}{}
	}
	merged := cloneJSONValue(currentObject).(map[string]any)
	var deletions []string
	var setKeys []string
	for _, key := range keys {
		if value, ok := getJSONPath(desiredObject, key); ok {
			if err := checkAncestorShape(merged, key, managed); err != nil {
				return MergeProposal{}, err
			}
			setJSONPath(merged, key, cloneJSONValue(value))
			setKeys = append(setKeys, key)
			continue
		}
		if _, ok := getJSONPath(merged, key); !ok {
			continue
		}
		deleteJSONPath(merged, key)
		deletions = append(deletions, key)
	}
	safeSet, managedValues, usedReferences, err := projectManagedValues(desiredObject, setKeys, artifact.CredentialReferences)
	if err != nil {
		return MergeProposal{}, err
	}
	patch, err := marshalManagedPatch(safeSet, deletions)
	if err != nil {
		return MergeProposal{}, err
	}
	managedPaths := parsePathSegments(keys)
	refPaths := parseRefPaths(artifact.CredentialReferences)
	maskedCurrent := marshalJSONObject(projectManagedDocument(currentObject, nil, managedPaths, refPaths))
	maskedMerged := marshalJSONObject(projectManagedDocument(merged, nil, managedPaths, refPaths))
	return MergeProposal{
		ArtifactID:           artifact.ID,
		Kind:                 artifact.Kind,
		Scope:                artifact.Scope,
		TargetPath:           artifact.TargetPath,
		BundleRevisionID:     revision.ID,
		BundleRevision:       revision.Revision,
		ManifestSHA256:       revision.ManifestSHA256,
		ContentSHA256:        artifact.ContentSHA256,
		ManagedKeys:          keys,
		BaseContentSHA256:    sha256Hex(current),
		UnifiedDiff:          unifiedDiff(artifact.TargetPath, maskedCurrent, maskedMerged),
		ManagedPatch:         patch,
		ManagedValues:        managedValues,
		CredentialReferences: usedReferences,
		CreatedAt:            now,
		merged:               marshalJSONObject(merged),
	}, nil
}

func effectiveConfigCanExecute(raw []byte) bool {
	document, err := parseStrictJSONNoDuplicateKeys(raw)
	if err != nil {
		return true
	}
	return documentCanExecute(document)
}

// ApplyMerge writes an explicitly accepted mixed-config proposal. It re-derives
// the proposal from the sealed revision, the current file, and the current
// approval, so a caller-supplied merged document is never trusted.
func (engine *Engine) ApplyMerge(revision BundleRevision, proposal MergeProposal, state ManagedState) (ApplyResult, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return ApplyResult{}, err
	}
	var artifact Artifact
	found := false
	for _, candidate := range sealed.Artifacts {
		if candidate.ID == proposal.ArtifactID {
			artifact, found = candidate, true
			break
		}
	}
	if !found || !artifact.MixedConfig {
		return ApplyResult{}, fmt.Errorf("%w: no mixed artifact %q", ErrStaleMergeProposal, proposal.ArtifactID)
	}
	if proposal.BundleRevisionID != sealed.ID ||
		proposal.BundleRevision != sealed.Revision ||
		proposal.ManifestSHA256 != sealed.ManifestSHA256 ||
		proposal.ContentSHA256 != artifact.ContentSHA256 ||
		proposal.TargetPath != artifact.TargetPath {
		return ApplyResult{}, fmt.Errorf("%w: artifact %q changed", ErrStaleMergeProposal, artifact.ID)
	}
	if artifact.Executable() && !engine.approved(artifact) {
		return ApplyResult{}, fmt.Errorf("%w: artifact %q", ErrApprovalRequired, artifact.ID)
	}
	root, err := engine.managedRoot()
	if err != nil {
		return ApplyResult{}, err
	}
	defer root.Close()
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return ApplyResult{}, err
	}
	info, statErr := root.Lstat(artifact.TargetPath)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return ApplyResult{}, statErr
	}
	var current []byte
	if exists {
		if info.Mode()&os.ModeSymlink != 0 {
			return ApplyResult{}, fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, artifact.TargetPath)
		}
		if !info.Mode().IsRegular() {
			return ApplyResult{}, ErrUnmanagedCollision
		}
		if current, err = root.ReadFile(artifact.TargetPath); err != nil {
			return ApplyResult{}, err
		}
	}
	if sha256Hex(current) != proposal.BaseContentSHA256 {
		return ApplyResult{}, ErrStaleMergeProposal
	}
	derived, err := buildMergeProposal(sealed, artifact, current, engine.now())
	if err != nil {
		return ApplyResult{}, err
	}
	if effectiveConfigCanExecute(derived.merged) && !engine.approved(artifact) {
		return ApplyResult{}, fmt.Errorf("%w: artifact %q", ErrApprovalRequired, artifact.ID)
	}
	if derived.UnifiedDiff != proposal.UnifiedDiff || !bytes.Equal(derived.ManagedPatch, proposal.ManagedPatch) {
		return ApplyResult{}, fmt.Errorf("%w: proposal does not match the sealed artifact", ErrStaleMergeProposal)
	}
	mode := os.FileMode(0o600)
	if exists {
		mode = info.Mode().Perm()
	}
	action := ActionNoop
	if !bytes.Equal(current, derived.merged) {
		if err := writeMixedConfigAtomically(root, artifact.TargetPath, derived.merged, mode, exists); err != nil {
			return ApplyResult{}, err
		}
		action = ActionMerged
	}
	result := ApplyResult{State: state.Clone()}
	result.State.setEntry(provenanceFor(sealed, artifact, engine.now()))
	result.State.setManagedValues(derived.TargetPath, derived.ManagedValues)
	result.State.setCredentialReferences(derived.TargetPath, derived.CredentialReferences)
	result.Applied = append(result.Applied, AppliedAction{
		ArtifactID:    artifact.ID,
		Action:        action,
		TargetPath:    artifact.TargetPath,
		ContentSHA256: artifact.ContentSHA256,
	})
	return result, nil
}

// checkAncestorShape rejects a managed descendant whose user-side ancestor is
// not an object and is not itself managed, because replacing it would delete
// settings outside the approved path.
func checkAncestorShape(object map[string]any, key string, managed map[string]struct{}) error {
	segments := strings.Split(key, ".")
	current := object
	for index := 0; index < len(segments)-1; index++ {
		child, ok := current[segments[index]]
		if !ok {
			return nil
		}
		next, isObject := child.(map[string]any)
		if !isObject {
			ancestor := strings.Join(segments[:index+1], ".")
			if _, isManaged := managed[ancestor]; isManaged {
				return nil
			}
			return fmt.Errorf("%w: %q holds a user value that %q would replace", ErrShapeConflict, ancestor, key)
		}
		current = next
	}
	return nil
}

func marshalManagedPatch(set map[string]any, deletions []string) ([]byte, error) {
	if set == nil {
		set = map[string]any{}
	}
	slices.Sort(deletions)
	patch := struct {
		Set    map[string]any `json:"set"`
		Delete []string       `json:"delete,omitempty"`
	}{Set: set, Delete: deletions}
	encoded, err := json.MarshalIndent(patch, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

type refPathEntry struct {
	segments []string
	dotted   string
	credID   string
}

func parsePathSegments(keys []string) [][]string {
	parsed := make([][]string, len(keys))
	for i, key := range keys {
		parsed[i] = strings.Split(key, ".")
	}
	return parsed
}

func parseRefPaths(references map[string]string) []refPathEntry {
	if len(references) == 0 {
		return nil
	}
	entries := make([]refPathEntry, 0, len(references))
	for key, credID := range references {
		if credID == "" {
			continue
		}
		entries = append(entries, refPathEntry{
			segments: strings.Split(key, "."),
			dotted:   key,
			credID:   credID,
		})
	}
	return entries
}

func lookupRefPath(path []string, refs []refPathEntry) (string, string, bool) {
	for _, entry := range refs {
		if slices.Equal(path, entry.segments) {
			return entry.dotted, entry.credID, true
		}
	}
	return "", "", false
}

// segmentsTouchManaged returns true only when the real JSON segment path is an
// ancestor of, equal to, or descendant of a managed path. Because comparison is
// by segment slice rather than joined dotted string, a literal object key
// "a.b" (path ["a.b"]) never matches nested managed path a.b (["a", "b"]).
func segmentsTouchManaged(path []string, managedPaths [][]string) (exactOrDescendant bool, ancestorOnly bool) {
	for _, managed := range managedPaths {
		if len(path) >= len(managed) && slices.Equal(path[:len(managed)], managed) {
			return true, false
		}
		if len(path) < len(managed) && slices.Equal(managed[:len(path)], path) {
			ancestorOnly = true
		}
	}
	return false, ancestorOnly
}

// projectManagedDocument projects only managed JSON paths from doc into a
// credential-safe object for diff presentation. Unmanaged keys and their values
// are omitted completely (never copied by name or value), and if any unmanaged
// keys existed at an object level a single fixed placeholder marker records
// their presence without revealing key names or contents.
func projectManagedDocument(obj map[string]any, prefix []string, managedPaths [][]string, refs []refPathEntry) map[string]any {
	projected := make(map[string]any)
	hasUnmanaged := false
	for key, child := range obj {
		childPath := append(slices.Clone(prefix), key)
		inside, ancestor := segmentsTouchManaged(childPath, managedPaths)
		if !inside && !ancestor {
			hasUnmanaged = true
			continue
		}
		if inside {
			projected[key] = projectSafeValue(child, childPath, refs, nil, true)
			continue
		}
		// Ancestor of a managed path: only descend into nested objects.
		if nested, ok := child.(map[string]any); ok {
			projected[key] = projectManagedDocument(nested, childPath, managedPaths, refs)
		} else {
			hasUnmanaged = true
		}
	}
	if hasUnmanaged {
		projected[unmanagedMask] = unmanagedMask
	}
	return projected
}

// projectManagedValues builds both the credential-safe ManagedPatch set map and
// the durable ManagedValues / CredentialReferences maps from one single
// explicit non-secret projection so raw secrets never reach exported patch,
// diff, or durable state.
func projectManagedValues(desired map[string]any, setKeys []string, references map[string]string) (map[string]any, map[string]json.RawMessage, map[string]string, error) {
	refs := parseRefPaths(references)
	safeSet := make(map[string]any, len(setKeys))
	durableValues := make(map[string]json.RawMessage, len(setKeys))
	usedReferences := map[string]string{}
	for _, key := range setKeys {
		value, ok := getJSONPath(desired, key)
		if !ok {
			continue
		}
		pathSegs := strings.Split(key, ".")
		safeVal := projectSafeValue(value, pathSegs, refs, usedReferences, true)
		safeSet[key] = safeVal
		durableVal, admitted := projectDurableValue(value, pathSegs, refs, usedReferences)
		if !admitted {
			continue
		}
		encoded, err := json.Marshal(durableVal)
		if err != nil {
			return nil, nil, nil, err
		}
		durableValues[key] = encoded
	}
	return safeSet, durableValues, usedReferences, nil
}

// projectSafeValue renders a managed value for exported ManagedPatch and
// UnifiedDiff using the single typed safe-path + value validator:
//   - credential-referenced paths become typed {team_credential_id} objects (with
//     validated credential IDs),
//   - scalar/container shapes are enforced BEFORE recursing via the single
//     unified schema policy: scalar paths reject objects and arrays, and arrays
//     are admitted ONLY where an explicit array schema is declared,
//   - dynamic/unknown map keys under a managed subtree are replaced by a fixed
//     redaction marker so arbitrary key names cannot leak secrets, and
//   - all other opaque values become [REDACTED].
func projectSafeValue(value any, path []string, refs []refPathEntry, usedRefs map[string]string, maskStrings bool) any {
	projected, ok := projectTypedValue(value, path, refs, usedRefs, maskStrings, false)
	if !ok {
		if maskStrings {
			return sensitiveMask
		}
		return nil
	}
	return projected
}

// projectDurableValue admits only typed non-secret values at known safe paths
// and typed {team_credential_id} references to durable ManagedState using the
// exact same shape/admission policy as projectSafeValue.
func projectDurableValue(value any, path []string, refs []refPathEntry, usedRefs map[string]string) (any, bool) {
	return projectTypedValue(value, path, refs, usedRefs, false, true)
}

// projectTypedValue enforces the single unified JSON shape and scalar admission
// policy for both exported diffs/patches (durable=false) and durable state
// (durable=true). Declared scalar paths reject containers (objects/arrays)
// BEFORE recursing, and arrays are rejected everywhere unless an explicit array
// schema is declared for path.
func projectTypedValue(value any, path []string, refs []refPathEntry, usedRefs map[string]string, maskStrings bool, durable bool) (any, bool) {
	if dotted, credID, ok := lookupRefPath(path, refs); ok {
		if usedRefs != nil {
			usedRefs[dotted] = credID
		}
		return map[string]any{credentialFieldName: credID}, true
	}
	schemaKind := safePathSchema(path)
	switch typed := value.(type) {
	case map[string]any:
		// Declared scalar paths reject objects unless an explicit credential
		// reference exists underneath this path.
		if schemaKind != safeKindNone && !hasDescendantRefPath(path, refs) {
			if durable {
				return nil, false
			}
			if maskStrings {
				return sensitiveMask, true
			}
			return nil, true
		}
		out := make(map[string]any, len(typed))
		hasDynamic := false
		for k, v := range typed {
			childPath := append(slices.Clone(path), k)
			if !isKnownSafeMapKey(path, k, refs) {
				// Dynamic/untyped map key under a managed subtree: do not echo
				// the key name or raw value; collapse under a fixed marker.
				hasDynamic = true
				continue
			}
			if admitted, ok := projectTypedValue(v, childPath, refs, usedRefs, maskStrings, durable); ok {
				out[k] = admitted
			}
		}
		if !durable && hasDynamic {
			out[opaqueKeyMask] = sensitiveMask
		}
		if durable {
			return out, len(out) > 0
		}
		return out, true
	case []any:
		// Arrays are permitted ONLY when an explicit array schema is declared
		// for path; never recurse with a scalar path and inherit scalar approval.
		elemKind, ok := safeArrayElemSchema(path)
		if !ok {
			if durable {
				return nil, false
			}
			if maskStrings {
				return sensitiveMask, true
			}
			return nil, true
		}
		out := make([]any, 0, len(typed))
		for _, elem := range typed {
			if admitted, ok := admitScalarByKind(elemKind, elem); ok {
				out = append(out, admitted)
			} else if !durable && maskStrings {
				out = append(out, sensitiveMask)
			}
		}
		if durable {
			return out, len(out) > 0
		}
		return out, true
	case string, json.Number, bool:
		if admitted, ok := admitScalarByKind(schemaKind, typed); ok {
			return admitted, true
		}
		if durable {
			return nil, false
		}
		if maskStrings {
			return sensitiveMask, true
		}
		return nil, true
	case nil:
		return nil, true
	default:
		if durable {
			return nil, false
		}
		return sensitiveMask, true
	}
}

func hasDescendantRefPath(path []string, refs []refPathEntry) bool {
	for _, ref := range refs {
		if len(ref.segments) > len(path) && slices.Equal(ref.segments[:len(path)], path) {
			return true
		}
	}
	return false
}

// safeArrayElemSchema returns the admitted scalar element kind for paths that
// explicitly declare an array schema. Currently no managed schema path is an
// array, so arrays are rejected at all scalar and untyped paths.
func safeArrayElemSchema(path []string) (safeScalarKind, bool) {
	_ = path
	return safeKindNone, false
}

// admitScalarByKind validates a JSON scalar value against a single declared
// safeScalarKind.
func admitScalarByKind(kind safeScalarKind, value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		if admitSafeStringKind(kind, typed) {
			return typed, true
		}
	case json.Number:
		if admitSafeNumberKind(kind, typed) {
			return typed, true
		}
	case bool:
		if kind == safeKindBool {
			return typed, true
		}
	}
	return nil, false
}

// safeScalarKind names the strict value grammar required for an admitted
// plaintext scalar field at an explicit safe schema path.
type safeScalarKind uint8

const (
	safeKindNone safeScalarKind = iota
	safeKindBool
	safeKindBoundedTimeout // integer seconds/ms bounded to [0, 3600000]
	safeKindBoundedRetries // integer retry count bounded to [0, 20]
	safeKindEnumMode
	safeKindEnumTheme
	safeKindEnumTransport
	safeKindEnumScope
	safeKindEnumLevel
	safeKindEnumFormat
	safeKindKnownModel   // positively known public model identifier
	safeKindKnownChannel // positively known release channel enum
	safeKindKnownRegion  // positively known cloud region identifier
	safeKindSemver       // strict numeric semantic version (v?MAJOR.MINOR.PATCH)
	safeKindPublicOrigin // positively known public http(s) origin only (no arbitrary hostnames/tenant labels/paths/queries)
)

// knownManagedSafeKeys defines the closed set of structural map keys allowed to
// appear verbatim inside a managed subtree. Any other key is treated as a
// dynamic/arbitrary map key unless it is an explicit ancestor of a declared
// CredentialReferences path.
var knownManagedSafeKeys = map[string]struct{}{
	"enabled":   {},
	"disabled":  {},
	"timeout":   {},
	"retries":   {},
	"mode":      {},
	"theme":     {},
	"transport": {},
	"type":      {},
	"scope":     {},
	"level":     {},
	"format":    {},
	"model":     {},
	"profile":   {},
	"channel":   {},
	"region":    {},
	"version":   {},
	"url":       {},
	"endpoint":  {},
}

// isKnownSafeMapKey reports whether key at parent path may be echoed verbatim
// in exported patch/diff/state. A key is admitted if it is in the closed
// structural schema allowlist OR is an exact/ancestor segment of a declared
// CredentialReferences path (so referenced credentials keep their declared
// structural location with {team_credential_id}).
func isKnownSafeMapKey(parentPath []string, key string, refs []refPathEntry) bool {
	childPath := append(slices.Clone(parentPath), key)
	for _, ref := range refs {
		if len(childPath) <= len(ref.segments) && slices.Equal(ref.segments[:len(childPath)], childPath) {
			return true
		}
	}
	_, ok := knownManagedSafeKeys[key]
	return ok
}

// safePathSchema maps explicit canonical schema paths (not arbitrary leaf names
// anywhere in a document) to their strict scalar validator.
// Free-form fields like "description" or arbitrary nested paths are never
// admitted in plaintext.
func safePathSchema(path []string) safeScalarKind {
	if len(path) == 0 {
		return safeKindNone
	}
	// Explicit typed schema path table: only named 1- or 2-segment paths under
	// known managed config namespaces are admitted in plaintext. Arbitrary leaf
	// names inside unknown subtrees are never admitted.
	if len(path) > 2 {
		return safeKindNone
	}
	if len(path) == 2 {
		switch path[0] {
		case "teamHarness", "profile", "defaults", "harness", "symmetry":
		default:
			return safeKindNone
		}
	}
	switch path[len(path)-1] {
	case "enabled", "disabled":
		return safeKindBool
	case "timeout":
		return safeKindBoundedTimeout
	case "retries":
		return safeKindBoundedRetries
	case "mode":
		return safeKindEnumMode
	case "theme":
		return safeKindEnumTheme
	case "transport", "type":
		return safeKindEnumTransport
	case "scope":
		return safeKindEnumScope
	case "level":
		return safeKindEnumLevel
	case "format":
		return safeKindEnumFormat
	case "model":
		return safeKindKnownModel
	case "channel":
		return safeKindKnownChannel
	case "region":
		return safeKindKnownRegion
	case "version":
		return safeKindSemver
	case "url", "endpoint":
		return safeKindPublicOrigin
	default:
		return safeKindNone
	}
}

// knownPublicModelIDs is the positively enumerated set of well-known public
// model identifiers permitted in plaintext across exported diffs, patches, and
// durable ManagedValues. Any unlisted or custom/opaque string (even lowercase
// <= 48 bytes) is redacted/omitted so credentials can never pass as a model ID.
var knownPublicModelIDs = map[string]struct{}{
	"gpt-4o":            {},
	"gpt-4o-mini":       {},
	"gpt-4.1":           {},
	"gpt-5":             {},
	"gpt-5-mini":        {},
	"gpt-5.2":           {},
	"gpt-5.4":           {},
	"o3":                {},
	"o3-mini":           {},
	"o4-mini":           {},
	"claude-sonnet-4":   {},
	"claude-sonnet-4.5": {},
	"claude-opus-4":     {},
	"claude-opus-4.5":   {},
	"claude-haiku-4.5":  {},
	"gemini-2.5-pro":    {},
	"gemini-2.5-flash":  {},
}

var knownPublicChannels = map[string]struct{}{
	"stable":  {},
	"beta":    {},
	"nightly": {},
	"canary":  {},
	"rc":      {},
	"lts":     {},
}

var knownPublicRegions = map[string]struct{}{
	"us-east-1":      {},
	"us-east-2":      {},
	"us-west-1":      {},
	"us-west-2":      {},
	"eu-west-1":      {},
	"eu-west-2":      {},
	"eu-central-1":   {},
	"ap-northeast-1": {},
	"ap-southeast-1": {},
	"global":         {},
	"us":             {},
	"eu":             {},
}

// knownPublicOrigins is the positively enumerated set of well-known public
// provider origins admitted in plaintext across exported diffs, patches, and
// durable ManagedValues. Any unrecognized origin (such as tenant-specific or
// bearer-bearing hostnames) is redacted/omitted so opaque hostname labels can
// never leak through exported merge surfaces.
var knownPublicOrigins = map[string]struct{}{
	"https://api.openai.com":                    {},
	"https://api.anthropic.com":                 {},
	"https://generativelanguage.googleapis.com": {},
	"https://api.github.com":                    {},
	"https://api.githubcopilot.com":             {},
	"https://mcp.github.com":                    {},
}

// admitSafeNumberKind admits JSON numbers ONLY for explicit numeric schema
// paths and strictly within narrow integer bounds (preventing numeric secrets
// or arbitrary integers in model/endpoint/unknown paths).
func admitSafeNumberKind(kind safeScalarKind, raw json.Number) bool {
	if kind != safeKindBoundedTimeout && kind != safeKindBoundedRetries {
		return false
	}
	s := raw.String()
	if s == "" || len(s) > 10 || strings.ContainsAny(s, ".eE+-") {
		return false
	}
	val, err := raw.Int64()
	if err != nil {
		return false
	}
	switch kind {
	case safeKindBoundedTimeout:
		return val >= 0 && val <= 3_600_000
	case safeKindBoundedRetries:
		return val >= 0 && val <= 20
	default:
		return false
	}
}

// admitSafeStringKind validates both the explicit schema kind AND the exact
// value format against positively known public sets/origins so arbitrary
// lowercase opaque credentials, path-bearing endpoint credentials, query
// credentials, userinfo, and free-form secrets can never pass through
// ManagedPatch, ManagedValues, or UnifiedDiff.
func admitSafeStringKind(kind safeScalarKind, value string) bool {
	switch kind {
	case safeKindEnumMode:
		switch value {
		case "auto", "manual", "strict", "read-only", "workspace-write", "plan", "default":
			return true
		}
		return false
	case safeKindEnumTheme:
		switch value {
		case "dark", "light", "system", "auto", "high-contrast":
			return true
		}
		return false
	case safeKindEnumTransport:
		switch strings.ToLower(value) {
		case "http", "sse", "streamable_http", "streamable-http", "stdio":
			return true
		}
		return false
	case safeKindEnumScope:
		switch value {
		case "team", "org", "repo", "user", "project", "global", "workspace":
			return true
		}
		return false
	case safeKindEnumLevel:
		switch value {
		case "debug", "info", "warn", "warning", "error", "off", "low", "medium", "high":
			return true
		}
		return false
	case safeKindEnumFormat:
		switch value {
		case "json", "toml", "yaml", "text", "markdown", "compact":
			return true
		}
		return false
	case safeKindKnownModel:
		_, ok := knownPublicModelIDs[value]
		return ok
	case safeKindKnownChannel:
		_, ok := knownPublicChannels[value]
		return ok
	case safeKindKnownRegion:
		_, ok := knownPublicRegions[value]
		return ok
	case safeKindSemver:
		return isStrictNumericSemver(value)
	case safeKindPublicOrigin:
		return isKnownPublicHTTPOrigin(value)
	default:
		return false
	}
}

// isStrictNumericSemver admits only pure numeric semantic versions such as
// "1.2.3" or "v1.2.3" with bounded short digit components (no arbitrary
// suffixes or opaque tokens).
func isStrictNumericSemver(value string) bool {
	trimmed := strings.TrimPrefix(value, "v")
	parts := strings.Split(trimmed, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, part := range parts {
		if len(part) == 0 || len(part) > 4 {
			return false
		}
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

// isKnownPublicHTTPOrigin admits ONLY positively enumerated public HTTPS
// origins (scheme + canonical host, optional root "/") with NO userinfo, NO
// path segments, NO query string, NO fragment, and NO unrecognized/tenant
// hostname labels.
func isKnownPublicHTTPOrigin(raw string) bool {
	if raw == "" || len(raw) > 256 {
		return false
	}
	if strings.ContainsAny(raw, "?#@") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if parsed.Scheme != "https" {
		return false
	}
	if parsed.Host == "" || parsed.User != nil {
		return false
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return false
	}
	if parsed.RawPath != "" && parsed.RawPath != "/" {
		return false
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return false
	}
	canonical := parsed.Scheme + "://" + strings.ToLower(parsed.Host)
	_, ok := knownPublicOrigins[canonical]
	return ok
}

func decodeJSONObject(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("multiple JSON values")
		}
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("top-level JSON value is not an object")
	}
	return object, nil
}

func marshalJSONObject(value map[string]any) []byte {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return []byte("{}\n")
	}
	return append(encoded, '\n')
}

func getJSONPath(object map[string]any, dotted string) (any, bool) {
	var current any = object
	for _, segment := range strings.Split(dotted, ".") {
		next, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = next[segment]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func setJSONPath(object map[string]any, dotted string, value any) {
	segments := strings.Split(dotted, ".")
	current := object
	for _, segment := range segments[:len(segments)-1] {
		next, ok := current[segment].(map[string]any)
		if !ok {
			next = map[string]any{}
			current[segment] = next
		}
		current = next
	}
	current[segments[len(segments)-1]] = value
}

func deleteJSONPath(object map[string]any, dotted string) {
	segments := strings.Split(dotted, ".")
	current := object
	for _, segment := range segments[:len(segments)-1] {
		next, ok := current[segment].(map[string]any)
		if !ok {
			return
		}
		current = next
	}
	delete(current, segments[len(segments)-1])
}

func cloneJSONValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(typed))
		for key, child := range typed {
			cloned[key] = cloneJSONValue(child)
		}
		return cloned
	case []any:
		cloned := make([]any, len(typed))
		for index, child := range typed {
			cloned[index] = cloneJSONValue(child)
		}
		return cloned
	default:
		return value
	}
}
