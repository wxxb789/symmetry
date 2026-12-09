package harnesssync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const diffContext = 3

// MergeProposal is the non-destructive, user-confirmed patch for a mixed
// user+team config file. Nothing is written until ApplyMerge runs.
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
	MergedContent        []byte
	ManagedValues        map[string]json.RawMessage
	CredentialReferences map[string]string
	CreatedAt            time.Time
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
	merged := cloneJSONValue(currentObject).(map[string]any)
	patch := map[string]any{}
	for _, key := range artifact.ManagedKeys {
		value, ok := getJSONPath(desiredObject, key)
		if !ok {
			deleteJSONPath(merged, key)
			continue
		}
		cloned := cloneJSONValue(value)
		setJSONPath(merged, key, cloned)
		setJSONPath(patch, key, cloneJSONValue(value))
	}
	mergedBytes := marshalJSONObject(merged)
	patchBytes := marshalJSONObject(patch)
	canonicalCurrent := marshalJSONObject(currentObject)
	managedValues, usedReferences, err := sanitizeManagedValues(desiredObject, artifact.ManagedKeys, artifact.CredentialReferences)
	if err != nil {
		return MergeProposal{}, err
	}
	return MergeProposal{
		ArtifactID:           artifact.ID,
		Kind:                 artifact.Kind,
		Scope:                artifact.Scope,
		TargetPath:           artifact.TargetPath,
		BundleRevisionID:     revision.ID,
		BundleRevision:       revision.Revision,
		ManifestSHA256:       revision.ManifestSHA256,
		ContentSHA256:        artifact.ContentSHA256,
		ManagedKeys:          append([]string(nil), artifact.ManagedKeys...),
		BaseContentSHA256:    sha256Hex(current),
		UnifiedDiff:          unifiedDiff(artifact.TargetPath, canonicalCurrent, mergedBytes),
		ManagedPatch:         patchBytes,
		MergedContent:        mergedBytes,
		ManagedValues:        managedValues,
		CredentialReferences: usedReferences,
		CreatedAt:            now,
	}, nil
}

// ApplyMerge writes an explicitly accepted mixed-config proposal after
// verifying the base file did not change since the proposal was generated.
func (engine *Engine) ApplyMerge(proposal MergeProposal, state ManagedState) (ApplyResult, error) {
	if strings.TrimSpace(engine.ManagedRoot) == "" {
		return ApplyResult{}, errors.New("harnesssync: engine has no managed root")
	}
	targetAbsolute, err := secureResolve(engine.ManagedRoot, proposal.TargetPath)
	if err != nil {
		return ApplyResult{}, err
	}
	current, exists, err := readOptionalFile(targetAbsolute)
	if err != nil {
		return ApplyResult{}, err
	}
	if !exists {
		current = nil
	}
	if sha256Hex(current) != proposal.BaseContentSHA256 {
		return ApplyResult{}, ErrStaleMergeProposal
	}
	result := ApplyResult{State: state.Clone()}
	entry := ProvenanceEntry{
		ArtifactID:       proposal.ArtifactID,
		Kind:             proposal.Kind,
		Scope:            proposal.Scope,
		BundleRevisionID: proposal.BundleRevisionID,
		BundleRevision:   proposal.BundleRevision,
		ManifestSHA256:   proposal.ManifestSHA256,
		ContentSHA256:    proposal.ContentSHA256,
		TargetPath:       proposal.TargetPath,
		ReceivedAt:       engine.now(),
	}
	action := ActionNoop
	if !bytes.Equal(current, proposal.MergedContent) {
		if err := writeFileAtomically(targetAbsolute, proposal.MergedContent, 0o644); err != nil {
			return ApplyResult{}, err
		}
		action = ActionMerged
	}
	result.State.setEntry(entry)
	if len(proposal.ManagedValues) > 0 {
		result.State.setManagedValues(proposal.TargetPath, proposal.ManagedValues)
	}
	if len(proposal.CredentialReferences) > 0 {
		result.State.setCredentialReferences(proposal.TargetPath, proposal.CredentialReferences)
	}
	result.Applied = append(result.Applied, AppliedAction{
		ArtifactID:    proposal.ArtifactID,
		Action:        action,
		TargetPath:    targetAbsolute,
		ContentSHA256: proposal.ContentSHA256,
	})
	return result, nil
}

func sanitizeManagedValues(desired map[string]any, keys []string, references map[string]string) (map[string]json.RawMessage, map[string]string, error) {
	values := make(map[string]json.RawMessage, len(keys))
	usedReferences := map[string]string{}
	for _, key := range keys {
		value, ok := getJSONPath(desired, key)
		if !ok {
			continue
		}
		segments := strings.Split(key, ".")
		var sanitized any
		if sensitiveConfigKey(segments[len(segments)-1]) {
			credentialID := references[key]
			if credentialID == "" {
				continue
			}
			sanitized = map[string]any{"team_credential_id": credentialID}
			usedReferences[key] = credentialID
		} else {
			sanitized = sanitizeManagedValue(value, key, references, usedReferences)
		}
		encoded, err := json.Marshal(sanitized)
		if err != nil {
			return nil, nil, err
		}
		values[key] = encoded
	}
	return values, usedReferences, nil
}

func sanitizeManagedValue(value any, path string, references, usedReferences map[string]string) any {
	switch typed := value.(type) {
	case map[string]any:
		sanitized := make(map[string]any, len(typed))
		for key, child := range typed {
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			if sensitiveConfigKey(key) {
				if credentialID, ok := references[childPath]; ok && credentialID != "" {
					sanitized[key] = map[string]any{"team_credential_id": credentialID}
					usedReferences[childPath] = credentialID
				}
				continue
			}
			sanitized[key] = sanitizeManagedValue(child, childPath, references, usedReferences)
		}
		return sanitized
	case []any:
		sanitized := make([]any, len(typed))
		for index, child := range typed {
			sanitized[index] = sanitizeManagedValue(child, path, references, usedReferences)
		}
		return sanitized
	default:
		return value
	}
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

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
