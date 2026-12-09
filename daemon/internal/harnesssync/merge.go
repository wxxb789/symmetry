package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	diffContext         = 3
	unmanagedMask       = "[UNMANAGED]"
	sensitiveMask       = "[REDACTED]"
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
	setValues := make(map[string]any, len(keys))
	var deletions []string
	for _, key := range keys {
		if value, ok := getJSONPath(desiredObject, key); ok {
			if err := checkAncestorShape(merged, key, managed); err != nil {
				return MergeProposal{}, err
			}
			setJSONPath(merged, key, cloneJSONValue(value))
			setValues[key] = cloneJSONValue(value)
			continue
		}
		if _, ok := getJSONPath(merged, key); !ok {
			continue
		}
		deleteJSONPath(merged, key)
		deletions = append(deletions, key)
	}
	managedValues, usedReferences, err := sanitizeManagedValues(desiredObject, keys, artifact.CredentialReferences)
	if err != nil {
		return MergeProposal{}, err
	}
	patch, err := marshalManagedPatch(setValues, deletions)
	if err != nil {
		return MergeProposal{}, err
	}
	maskedCurrent := marshalJSONObject(maskValue(currentObject, "", keys, artifact.CredentialReferences).(map[string]any))
	maskedMerged := marshalJSONObject(maskValue(merged, "", keys, artifact.CredentialReferences).(map[string]any))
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
	if proposal.ManifestSHA256 != sealed.ManifestSHA256 ||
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
	if derived.UnifiedDiff != proposal.UnifiedDiff || !bytes.Equal(derived.ManagedPatch, proposal.ManagedPatch) {
		return ApplyResult{}, fmt.Errorf("%w: proposal does not match the sealed artifact", ErrStaleMergeProposal)
	}
	mode := os.FileMode(0o600)
	if exists {
		mode = info.Mode().Perm()
	}
	action := ActionNoop
	if !bytes.Equal(current, derived.merged) {
		if err := writeFileAtomically(root, artifact.TargetPath, derived.merged, mode); err != nil {
			return ApplyResult{}, err
		}
		action = ActionMerged
	}
	result := ApplyResult{State: state.Clone()}
	result.State.setEntry(provenanceFor(sealed, artifact, engine.now()))
	if len(derived.ManagedValues) > 0 {
		result.State.setManagedValues(derived.TargetPath, derived.ManagedValues)
	}
	if len(derived.CredentialReferences) > 0 {
		result.State.setCredentialReferences(derived.TargetPath, derived.CredentialReferences)
	}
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

// maskValue keeps the managed projection readable and replaces every unmanaged
// value with a fixed marker, so a diff can never copy unmanaged content.
func maskValue(value any, prefix string, keys []string, references map[string]string) any {
	if !pathTouchesManaged(prefix, keys) {
		return unmanagedMask
	}
	if credentialID := references[prefix]; credentialID != "" {
		return map[string]any{credentialFieldName: credentialID}
	}
	switch typed := value.(type) {
	case map[string]any:
		masked := make(map[string]any, len(typed))
		for key, child := range typed {
			masked[key] = maskValue(child, joinKey(prefix, key), keys, references)
		}
		return masked
	case []any:
		masked := make([]any, 0, len(typed))
		for _, child := range typed {
			masked = append(masked, maskValue(child, prefix, keys, references))
		}
		return masked
	case string:
		if sensitiveConfigKey(lastSegment(prefix)) {
			return sensitiveMask
		}
		return typed
	default:
		return value
	}
}

func pathTouchesManaged(prefix string, keys []string) bool {
	if prefix == "" {
		return true
	}
	for _, key := range keys {
		if prefix == key || strings.HasPrefix(prefix, key+".") || strings.HasPrefix(key, prefix+".") {
			return true
		}
	}
	return false
}

// sanitizeManagedValues admits only typed scalar data to durable state and
// honors a credential reference at the exact managed path, whatever the leaf
// is called.
func sanitizeManagedValues(desired map[string]any, keys []string, references map[string]string) (map[string]json.RawMessage, map[string]string, error) {
	values := make(map[string]json.RawMessage, len(keys))
	usedReferences := map[string]string{}
	for _, key := range keys {
		value, ok := getJSONPath(desired, key)
		if !ok {
			continue
		}
		sanitized, admitted := sanitizeManagedValue(value, key, references, usedReferences)
		if !admitted {
			continue
		}
		encoded, err := json.Marshal(sanitized)
		if err != nil {
			return nil, nil, err
		}
		values[key] = encoded
	}
	return values, usedReferences, nil
}

func sanitizeManagedValue(value any, key string, references, usedReferences map[string]string) (any, bool) {
	if credentialID := references[key]; credentialID != "" {
		usedReferences[key] = credentialID
		return map[string]any{credentialFieldName: credentialID}, true
	}
	switch typed := value.(type) {
	case map[string]any:
		sanitized := make(map[string]any, len(typed))
		for child, childValue := range typed {
			if admitted, ok := sanitizeManagedValue(childValue, joinKey(key, child), references, usedReferences); ok {
				sanitized[child] = admitted
			}
		}
		return sanitized, len(sanitized) > 0
	case []any:
		sanitized := make([]any, 0, len(typed))
		for _, childValue := range typed {
			if admitted, ok := sanitizeManagedValue(childValue, key, references, usedReferences); ok {
				sanitized = append(sanitized, admitted)
			}
		}
		return sanitized, len(sanitized) > 0
	case string:
		if sensitiveConfigKey(lastSegment(key)) {
			return nil, false
		}
		return typed, true
	case json.Number, bool, nil:
		return typed, true
	}
	return nil, false
}

func sensitiveConfigKey(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case "authorization", "cookie", "x-api-key":
		return true
	}
	for _, fragment := range []string{"token", "secret", "password", "apikey", "api_key", "credential"} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

func joinKey(prefix, segment string) string {
	if prefix == "" {
		return segment
	}
	return prefix + "." + segment
}

func lastSegment(key string) string {
	if index := strings.LastIndexByte(key, '.'); index >= 0 {
		return key[index+1:]
	}
	return key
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

type diffLine struct {
	kind byte
	text string
}

func unifiedDiff(name string, before, after []byte) string {
	operations := diffLines(splitDiffLines(before), splitDiffLines(after))
	var changes []int
	for index, operation := range operations {
		if operation.kind != ' ' {
			changes = append(changes, index)
		}
	}
	if len(changes) == 0 {
		return ""
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "--- a/%s\n+++ b/%s\n", name, name)
	for start := 0; start < len(changes); {
		end := start
		for end+1 < len(changes) && changes[end+1]-changes[end] <= 2*diffContext {
			end++
		}
		hunkStart := max(0, changes[start]-diffContext)
		hunkEnd := min(len(operations), changes[end]+1+diffContext)
		oldStart, newStart := 1, 1
		for _, operation := range operations[:hunkStart] {
			if operation.kind != '+' {
				oldStart++
			}
			if operation.kind != '-' {
				newStart++
			}
		}
		oldCount, newCount := 0, 0
		for _, operation := range operations[hunkStart:hunkEnd] {
			if operation.kind != '+' {
				oldCount++
			}
			if operation.kind != '-' {
				newCount++
			}
		}
		if oldCount == 0 {
			oldStart--
		}
		if newCount == 0 {
			newStart--
		}
		fmt.Fprintf(&builder, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for _, operation := range operations[hunkStart:hunkEnd] {
			builder.WriteByte(operation.kind)
			builder.WriteString(operation.text)
			builder.WriteByte('\n')
		}
		start = end + 1
	}
	return builder.String()
}

func splitDiffLines(content []byte) []string {
	if len(content) == 0 {
		return nil
	}
	lines := strings.Split(string(content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func diffLines(before, after []string) []diffLine {
	if int64(len(before))*int64(len(after)) > 4_000_000 {
		operations := make([]diffLine, 0, len(before)+len(after))
		for _, line := range before {
			operations = append(operations, diffLine{kind: '-', text: line})
		}
		for _, line := range after {
			operations = append(operations, diffLine{kind: '+', text: line})
		}
		return operations
	}
	table := make([][]int, len(before)+1)
	for index := range table {
		table[index] = make([]int, len(after)+1)
	}
	for i := len(before) - 1; i >= 0; i-- {
		for j := len(after) - 1; j >= 0; j-- {
			if before[i] == after[j] {
				table[i][j] = table[i+1][j+1] + 1
			} else if table[i+1][j] >= table[i][j+1] {
				table[i][j] = table[i+1][j]
			} else {
				table[i][j] = table[i][j+1]
			}
		}
	}
	operations := make([]diffLine, 0, len(before)+len(after))
	i, j := 0, 0
	for i < len(before) || j < len(after) {
		switch {
		case i < len(before) && j < len(after) && before[i] == after[j]:
			operations = append(operations, diffLine{kind: ' ', text: before[i]})
			i++
			j++
		case j < len(after) && (i == len(before) || table[i][j+1] >= table[i+1][j]):
			operations = append(operations, diffLine{kind: '+', text: after[j]})
			j++
		default:
			operations = append(operations, diffLine{kind: '-', text: before[i]})
			i++
		}
	}
	return operations
}
