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
)

// SwitchMarker is the explicit installation marker written by a Symmetry
// agent switch next to the seeded target session home.
type SwitchMarker struct {
	SwitchID              string `json:"switch_id"`
	SeededTargetSessionID string `json:"seeded_target_session_id"`
	SourceSessionID       string `json:"seeded_from_session_id"`
	SourceIncarnationSeq  int    `json:"seeded_from_incarnation_seq"`
	SeededUpToTurnSeq     int    `json:"seeded_up_to_turn_seq"`
	SeedLength            int    `json:"seed_length"`
	SHA256                string `json:"sha256"`
}

// SeedTurnLimit is the imported-prefix length in collected turn sequence.
func (m SwitchMarker) SeedTurnLimit() int {
	if m.SeededUpToTurnSeq > m.SeedLength {
		return m.SeededUpToTurnSeq
	}
	return m.SeedLength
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
		SeededUpToTurnSeq:     markerInt(fields, "seeded_up_to_turn_seq", "seed_turn_count"),
		SeedLength:            markerInt(fields, "seed_length"),
		SHA256:                markerString(fields, "sha256"),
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

// AttachSeedMarker binds a matching switch marker found beside the native
// session file. Mismatched markers are ignored rather than guessed.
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
		if marker.SeededTargetSessionID != ref.NativeSessionID {
			continue
		}
		limit := marker.SeedTurnLimit()
		if limit <= 0 {
			continue
		}
		ref.Seed = &SeedLineage{
			SourceSessionID:      marker.SourceSessionID,
			SourceIncarnationSeq: marker.SourceIncarnationSeq,
			UpToTurnSeq:          limit,
		}
		ref.SwitchMarkerSHA256 = strings.TrimSpace(marker.SHA256)
		return
	}
}
