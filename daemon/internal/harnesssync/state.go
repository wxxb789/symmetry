package harnesssync

import (
	"encoding/json"
	"fmt"
	"sort"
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
	for key, entry := range state.Entries {
		cloned.Entries[key] = entry
	}
	for target, values := range state.ManagedValues {
		copied := make(map[string]json.RawMessage, len(values))
		for key, value := range values {
			copied[key] = append(json.RawMessage(nil), value...)
		}
		cloned.ManagedValues[target] = copied
	}
	for target, references := range state.CredentialReferences {
		copied := make(map[string]string, len(references))
		for key, value := range references {
			copied[key] = value
		}
		cloned.CredentialReferences[target] = copied
	}
	return cloned
}

// ProvenanceFor finds the installed provenance for one artifact id.
func (state ManagedState) ProvenanceFor(artifactID string) (ProvenanceEntry, bool) {
	targets := make([]string, 0, len(state.Entries))
	for target := range state.Entries {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	for _, target := range targets {
		entry := state.Entries[target]
		if entry.ArtifactID == artifactID {
			return entry, true
		}
	}
	return ProvenanceEntry{}, false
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
	copied := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		copied[key] = append(json.RawMessage(nil), value...)
	}
	state.ManagedValues[target] = copied
}

func (state *ManagedState) setCredentialReferences(target string, references map[string]string) {
	state.ensure()
	copied := make(map[string]string, len(references))
	for key, value := range references {
		copied[key] = value
	}
	state.CredentialReferences[target] = copied
}
