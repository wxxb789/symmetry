// Package switch performs one fenced same-worktree agent handoff with durable stop proof.
package agentswitch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MarkerName is the switch-private installation marker written after a successful ccc conversion.
const MarkerName = ".symmetry-switch-marker.json"

// ErrForeignMarker reports a marker bound to a different switch.
var ErrForeignMarker = errors.New("switch installation marker belongs to another switch")

// ErrNoMarker reports an absent switch-bound installation marker.
var ErrNoMarker = errors.New("switch installation marker is absent")

// Marker binds an installed target session strictly to one switch id.
type Marker struct {
	SwitchID            string `json:"switch_id"`
	SeededTargetSession string `json:"seeded_target_session_id"`
	SHA256              string `json:"sha256"`
}

// MarkerDigest is the canonical digest for a switch-bound session identity.
func MarkerDigest(switchID, seededTargetSessionID string) string {
	digest := sha256.Sum256([]byte(switchID + "\n" + seededTargetSessionID))
	return hex.EncodeToString(digest[:])
}

// WriteMarker atomically installs the marker inside the switch-private directory.
func WriteMarker(dir string, marker Marker) (string, error) {
	if !validUUID(marker.SwitchID) {
		return "", errors.New("switch marker requires a UUID switch id")
	}
	if strings.TrimSpace(marker.SeededTargetSession) == "" {
		return "", errors.New("switch marker requires a seeded target session")
	}

	marker.SHA256 = MarkerDigest(marker.SwitchID, marker.SeededTargetSession)
	encoded, err := json.Marshal(marker)
	if err != nil {
		return "", err
	}

	path := filepath.Join(dir, MarkerName)
	temp, err := os.CreateTemp(dir, ".switch-marker-*")
	if err != nil {
		return "", fmt.Errorf("create marker temp: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)

	if _, err := temp.Write(encoded); err != nil {
		_ = temp.Close()
		return "", err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return "", err
	}
	if err := temp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return "", err
	}
	return path, nil
}

// ReadMarker validates the marker digest and that it names the expected switch.
func ReadMarker(dir, expectedSwitchID string) (Marker, error) {
	encoded, err := os.ReadFile(filepath.Join(dir, MarkerName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Marker{}, ErrNoMarker
		}
		return Marker{}, err
	}

	var marker Marker
	if err := json.Unmarshal(encoded, &marker); err != nil {
		return Marker{}, fmt.Errorf("decode switch marker: %w", err)
	}
	if marker.SwitchID != expectedSwitchID {
		return Marker{}, ErrForeignMarker
	}
	if marker.SHA256 != MarkerDigest(marker.SwitchID, marker.SeededTargetSession) {
		return Marker{}, errors.New("switch marker digest mismatch")
	}
	if !validUUID(marker.SwitchID) {
		return Marker{}, errors.New("switch marker has an invalid switch id")
	}
	return marker, nil
}

// Reconcile recovers only through a switch-bound marker; it never adopts by timestamp or path.
func Reconcile(dir, switchID string) (Marker, error) {
	return ReadMarker(dir, switchID)
}

func validUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index, char := range value {
		switch index {
		case 8, 13, 18, 23:
			if char != '-' {
				return false
			}
		default:
			if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
				return false
			}
		}
	}
	return true
}
