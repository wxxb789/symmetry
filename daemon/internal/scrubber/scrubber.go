// Package scrubber implements fail-closed pre-emission secret scrubbing for
// daemon-owned egress paths: WebSocket deltas, SQLite outbox writes, archive
// uploads, fidelity excerpts, and MCP replies.
package scrubber

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
)

const (
	// MaxStructuredFieldBytes is the structured JSON field bound, measured per
	// encoded field for every JSON type. A larger field is omitted wholesale
	// because a truncated secret cannot be verified safely. The document root
	// is treated as the transport envelope, so its members are the fields.
	MaxStructuredFieldBytes = 16 * 1024
	// MaxStreamCandidateBytes is the unresolved streaming candidate bound.
	// A candidate that grows beyond this without a safe delimiter is withheld
	// rather than emitted raw.
	MaxStreamCandidateBytes = 4 * 1024

	OmittedFieldPlaceholder    = "[OMITTED:UNRESOLVED_OR_OVERSIZED_FIELD]"
	WithheldSpanPlaceholder    = "[REDACTED:UNRESOLVED_STREAM_SPAN]"
	StructuralFieldPlaceholder = "[REDACTED:STRUCTURAL_FIELD]"
)

// ScrubStats reports what a single scrub call changed. Counts are not a proof
// of zero false negatives; heuristic detection cannot see arbitrary opaque
// secrets that match no rule and no active credential.
type ScrubStats struct {
	RedactedCount int `json:"redacted_count"`
	OmittedFields int `json:"omitted_fields"`
	WithheldSpans int `json:"withheld_spans"`
}

// Add accumulates other into s.
func (s *ScrubStats) Add(other ScrubStats) {
	s.RedactedCount += other.RedactedCount
	s.OmittedFields += other.OmittedFields
	s.WithheldSpans += other.WithheldSpans
}

// Registry holds active and recently rotated team_credential values. Values
// are matched exactly and never logged. Replace atomically swaps the snapshot
// so concurrent scrubbing never observes a torn set.
type Registry struct {
	current atomic.Pointer[credentialSet]
}

type credentialSet struct {
	values [][]byte
	starts [256][]int32
}

func newCredentialSet(values [][]byte) *credentialSet {
	set := &credentialSet{values: values}
	for index, value := range values {
		set.starts[value[0]] = append(set.starts[value[0]], int32(index))
	}
	return set
}

// mergeCredentialSets unions two snapshots, longest value first, so a stream
// keeps matching credentials an atomic registry replacement retired.
func mergeCredentialSets(base, current *credentialSet) *credentialSet {
	if base == nil {
		return current
	}
	if current == nil {
		return base
	}
	seen := make(map[string]struct{}, len(base.values)+len(current.values))
	merged := make([][]byte, 0, len(base.values)+len(current.values))
	for _, set := range []*credentialSet{base, current} {
		for _, value := range set.values {
			if _, ok := seen[string(value)]; ok {
				continue
			}
			seen[string(value)] = struct{}{}
			merged = append(merged, value)
		}
	}
	slices.SortFunc(merged, func(a, b []byte) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return bytes.Compare(a, b)
	})
	return newCredentialSet(merged)
}

// NewRegistry returns an empty credential registry.
func NewRegistry() *Registry {
	return &Registry{}
}

// Replace atomically installs exact credential values. Duplicate values
// collapse; empty values are rejected.
func (r *Registry) Replace(values []string) error {
	seen := make(map[string]struct{}, len(values))
	kept := make([][]byte, 0, len(values))
	for _, value := range values {
		if value == "" {
			return errors.New("scrubber: credential value must not be empty")
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		kept = append(kept, []byte(value))
	}
	slices.SortFunc(kept, func(a, b []byte) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return bytes.Compare(a, b)
	})
	r.current.Store(newCredentialSet(kept))
	return nil
}

// Reload fetches a fresh snapshot from load and installs it. A loader error
// leaves the prior snapshot active.
func (r *Registry) Reload(load func() ([]string, error)) error {
	if load == nil {
		return errors.New("scrubber: reload requires a loader")
	}
	values, err := load()
	if err != nil {
		return err
	}
	return r.Replace(values)
}

// Values returns a copy of the active snapshot.
func (r *Registry) Values() []string {
	set := r.snapshot()
	if set == nil {
		return nil
	}
	values := make([]string, len(set.values))
	for index, value := range set.values {
		values[index] = string(value)
	}
	return values
}

func (r *Registry) snapshot() *credentialSet {
	if r == nil {
		return nil
	}
	return r.current.Load()
}

// Scrubber binds structured scrubbing and streaming scrubbers to one
// registry snapshot source.
type Scrubber struct {
	Registry *Registry
}

// New returns a Scrubber; registry may be nil when no exact credential values
// are known.
func New(registry *Registry) *Scrubber {
	return &Scrubber{Registry: registry}
}

// NewStream returns a streaming prose scrubber sharing this registry.
func (s *Scrubber) NewStream() *StreamScrubber {
	return NewStreamScrubber(s.Registry)
}

// ScrubJSONValue scrubs one complete JSON value using the registry.
func (s *Scrubber) ScrubJSONValue(raw []byte) ([]byte, ScrubStats) {
	return scrubJSONValue(raw, s.Registry)
}

// ScrubEnvelopeJSON scrubs one strict UTF-8 JSON object transport envelope
// using the exact same structural, sensitive-key, numeric-credential, and
// per-field 16 KiB withholding rules as ScrubJSONValue, while preserving the
// top-level object shape even when the combined envelope exceeds 16 KiB.
// Invalid UTF-8, duplicate object keys, non-object roots, or unparseable JSON
// fail closed with an error.
func (s *Scrubber) ScrubEnvelopeJSON(raw []byte) ([]byte, ScrubStats, error) {
	return scrubEnvelopeJSON(raw, s.Registry)
}

// ScrubStructuredPayload is the tool/MCP field entry point.
func (s *Scrubber) ScrubStructuredPayload(raw []byte) ([]byte, ScrubStats) {
	return scrubStructuredPayload(raw, s.Registry)
}

// ScrubJSONValue scrubs one complete JSON value without exact credentials.
func ScrubJSONValue(raw []byte) ([]byte, ScrubStats) {
	return scrubJSONValue(raw, nil)
}

// ScrubStructuredPayload scrubs one complete JSON tool/MCP field payload.
func ScrubStructuredPayload(raw []byte) ([]byte, ScrubStats) {
	return scrubStructuredPayload(raw, nil)
}

func redactionPlaceholder(kind string) string {
	if kind == "" {
		return "[REDACTED:SECRET]"
	}
	return "[REDACTED:" + strings.ToUpper(kind) + "]"
}
