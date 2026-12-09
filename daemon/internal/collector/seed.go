package collector

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	switchMarkerName    = ".symmetry-switch-marker.json"
	maxSwitchMarkerSize = 64 << 10
	maxSeedEntryDigests = 512
)

// SwitchMarker is the installation receipt written by a Symmetry agent switch
// next to the seeded target session home. Only a receipt that names the target,
// carries its own digest, and states the imported prefix in target
// collected-turn coordinates is accepted as ancestry evidence.
type SwitchMarker struct {
	SwitchID              string   `json:"switch_id"`
	SeededTargetSessionID string   `json:"seeded_target_session_id"`
	SourceSessionID       string   `json:"seeded_from_session_id"`
	SourceIncarnationSeq  int      `json:"seeded_from_incarnation_seq"`
	SeededUpToTurnSeq     int      `json:"seeded_up_to_turn_seq"`
	SHA256                string   `json:"sha256"`
	EntryDigests          []string `json:"seeded_entry_digests"`
}

// Lineage returns the ancestry this receipt proves for targetSessionID. A bare
// source-side seed count is not proof of a target boundary, so a receipt with
// neither target turn coordinates nor imported entry digests grants nothing.
func (m SwitchMarker) Lineage(targetSessionID string) (*SeedLineage, bool) {
	if m.SeededTargetSessionID == "" || m.SeededTargetSessionID != targetSessionID {
		return nil, false
	}
	if strings.TrimSpace(m.SHA256) == "" || strings.TrimSpace(m.SwitchID) == "" {
		return nil, false
	}
	digests := make([]string, 0, len(m.EntryDigests))
	for _, digest := range m.EntryDigests {
		trimmed := strings.TrimSpace(digest)
		if trimmed == "" {
			continue
		}
		digests = append(digests, trimmed)
		if len(digests) == maxSeedEntryDigests {
			break
		}
	}
	if len(digests) == 0 && m.SeededUpToTurnSeq <= 0 {
		return nil, false
	}
	return &SeedLineage{
		SwitchID:             strings.TrimSpace(m.SwitchID),
		ReceiptSHA256:        strings.TrimSpace(m.SHA256),
		SourceSessionID:      m.SourceSessionID,
		SourceIncarnationSeq: m.SourceIncarnationSeq,
		TargetSessionID:      targetSessionID,
		UpToTurnSeq:          m.SeededUpToTurnSeq,
		EntryDigests:         digests,
	}, true
}

// ReadSwitchMarker decodes a marker file tolerantly; unknown fields and
// alternate source field names are accepted.
func ReadSwitchMarker(path string) (*SwitchMarker, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxSwitchMarkerSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSwitchMarkerSize {
		return nil, errors.New("collector: switch marker exceeds size limit")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, errors.New("collector: switch marker is not a JSON object")
	}
	marker := &SwitchMarker{
		SwitchID:              markerString(fields, "switch_id"),
		SeededTargetSessionID: markerString(fields, "seeded_target_session_id", "target_session_id"),
		SourceSessionID:       markerString(fields, "seeded_from_session_id", "source_session_id"),
		SourceIncarnationSeq:  markerInt(fields, "seeded_from_incarnation_seq", "source_incarnation_seq"),
		SeededUpToTurnSeq:     markerInt(fields, "seeded_up_to_turn_seq"),
		SHA256:                markerString(fields, "sha256"),
		EntryDigests:          markerStrings(fields, "seeded_entry_digests"),
	}
	if marker.SeededTargetSessionID == "" && marker.SwitchID == "" {
		return nil, errors.New("collector: switch marker has no target identity")
	}
	return marker, nil
}

func markerString(fields map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) == nil && value != "" {
			return value
		}
	}
	return ""
}

func markerInt(fields map[string]json.RawMessage, keys ...string) int {
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var value int
		if json.Unmarshal(raw, &value) == nil && value > 0 {
			return value
		}
	}
	return 0
}

func markerStrings(fields map[string]json.RawMessage, key string) []string {
	raw, ok := fields[key]
	if !ok {
		return nil
	}
	var values []string
	if json.Unmarshal(raw, &values) != nil {
		return nil
	}
	return values
}

// AttachSeedMarker binds a matching switch receipt found beside the native
// session file. Mismatched or unverified receipts grant no ancestry.
func AttachSeedMarker(ref *SourceRef, path string) {
	if ref == nil || ref.NativeSessionID == "" {
		return
	}
	dir := filepath.Dir(path)
	candidates := []string{
		filepath.Join(dir, switchMarkerName),
		filepath.Join(filepath.Dir(dir), switchMarkerName),
	}
	for _, candidate := range candidates {
		marker, err := ReadSwitchMarker(candidate)
		if err != nil {
			continue
		}
		if lineage, ok := marker.Lineage(ref.NativeSessionID); ok {
			ref.Seed = lineage
			return
		}
	}
}
