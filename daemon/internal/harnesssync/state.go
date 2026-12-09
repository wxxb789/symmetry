package harnesssync

import (
	"encoding/json"
	"fmt"
	"maps"
	"time"
)

// ProvenanceEntry explains exactly which bundle revision delivered an
// artifact to an instance.
type ProvenanceEntry struct {
	ArtifactID       string       `json:"artifact_id"`
	Kind             ArtifactKind `json:"kind"`
	Scope            string       `json:"scope"`
	BundleRevisionID string       `json:"bundle_revision_id"`
	BundleRevision   int64        `json:"bundle_revision"`
	ManifestSHA256   string       `json:"manifest_sha256"`
	ContentSHA256    string       `json:"content_sha256"`
	TargetPath       string       `json:"target_path"`
	ReceivedAt       time.Time    `json:"received_at"`
	// SwapToken binds a directory provenance receipt to the exact per-transaction
	// staged directory that produced it so a separate copy carrying identical
	// revision/digest metadata (e.g. during same-revision drift repair) cannot
	// masquerade as a committed swap during replay recovery.
	SwapToken string `json:"swap_token,omitempty"`
}

// Summary renders the human-facing provenance line.
func (entry ProvenanceEntry) Summary() string {
	return fmt.Sprintf("received from bundle revision v%d, scope %s", entry.BundleRevision, entry.Scope)
}

// ManagedState is the only persisted sync state. It never carries unmanaged
// user keys, their values, or raw secrets: managed values are non-secret and
// secrets are represented only by team_credential_id references.
type ManagedState struct {
	Entries              map[string]ProvenanceEntry            `json:"entries,omitempty"`
	ManagedValues        map[string]map[string]json.RawMessage `json:"managed_values,omitempty"`
	CredentialReferences map[string]map[string]string          `json:"credential_references,omitempty"`
}

// NewManagedState returns an empty state.
func NewManagedState() ManagedState {
	return ManagedState{
		Entries:              map[string]ProvenanceEntry{},
		ManagedValues:        map[string]map[string]json.RawMessage{},
		CredentialReferences: map[string]map[string]string{},
	}
}

// Clone deep-copies state so apply results never alias prior snapshots.
func (state ManagedState) Clone() ManagedState {
	cloned := NewManagedState()
	maps.Copy(cloned.Entries, state.Entries)
	for target, values := range state.ManagedValues {
		cloned.ManagedValues[target] = cloneRawMessages(values)
	}
	for target, references := range state.CredentialReferences {
		cloned.CredentialReferences[target] = maps.Clone(references)
	}
	return cloned
}

// ProvenanceFor finds the installed provenance of one artifact at its current
// canonical target. Resolving by target keeps a moved artifact from being read
// through a stale entry that only sorts earlier.
func (state ManagedState) ProvenanceFor(artifactID, targetPath string) (ProvenanceEntry, bool) {
	entry, ok := state.Entries[targetPath]
	if !ok || entry.ArtifactID != artifactID {
		return ProvenanceEntry{}, false
	}
	return entry, true
}

func (state *ManagedState) ensure() {
	if state.Entries == nil {
		state.Entries = map[string]ProvenanceEntry{}
	}
	if state.ManagedValues == nil {
		state.ManagedValues = map[string]map[string]json.RawMessage{}
	}
	if state.CredentialReferences == nil {
		state.CredentialReferences = map[string]map[string]string{}
	}
}

func (state *ManagedState) setEntry(entry ProvenanceEntry) {
	state.ensure()
	state.Entries[entry.TargetPath] = entry
}

func (state *ManagedState) setManagedValues(target string, values map[string]json.RawMessage) {
	state.ensure()
	if len(values) == 0 {
		delete(state.ManagedValues, target)
		return
	}
	state.ManagedValues[target] = cloneRawMessages(values)
}

func (state *ManagedState) setCredentialReferences(target string, references map[string]string) {
	state.ensure()
	if len(references) == 0 {
		delete(state.CredentialReferences, target)
		return
	}
	state.CredentialReferences[target] = maps.Clone(references)
}

func cloneRawMessages(values map[string]json.RawMessage) map[string]json.RawMessage {
	copied := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		copied[key] = append(json.RawMessage(nil), value...)
	}
	return copied
}
