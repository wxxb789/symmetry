package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

const (
	switchMarkerName    = ".symmetry-switch-marker.json"
	maxSwitchMarkerSize = 64 << 10
)

// SwitchMarker is the installation marker written by a Symmetry agent switch
// beside a seeded target session home (`{switch_id, seeded_target_session_id,
// sha256}` per design §6.2). The marker alone is untrusted filesystem metadata;
// it grants seed lineage only when authenticated against a trusted
// SwitchReceiptStore whose receipt matches switch_id, target session id, and
// digest.
type SwitchMarker struct {
	SwitchID              string `json:"switch_id"`
	SeededTargetSessionID string `json:"seeded_target_session_id"`
	SHA256                string `json:"sha256"`
}

// SwitchReceipt is the daemon/control-trusted record for one completed switch
// installation. Lookup by switch_id authenticates an on-disk SwitchMarker and
// supplies the authoritative source lineage and target import boundary.
// TargetIncarnationSeq binds the receipt to one target incarnation (defaults
// to 1 when omitted; values other than 1 are rejected).
type SwitchReceipt struct {
	SwitchID              string
	SeededTargetSessionID string
	MarkerSHA256          string
	SourceSessionID       string
	SourceHarnessKind     string
	SourceIncarnationSeq  int
	TargetIncarnationSeq  int
	TargetUpToTurnSeq     int
	EntryDigests          []string
}

// SwitchReceiptStore resolves trusted switch receipts by switch_id.
type SwitchReceiptStore interface {
	LookupSwitchReceipt(ctx context.Context, switchID string) (SwitchReceipt, bool, error)
}

// MemorySwitchReceiptStore is an in-memory SwitchReceiptStore for tests and
// daemon wiring.
type MemorySwitchReceiptStore struct {
	Receipts map[string]SwitchReceipt
}

func (s MemorySwitchReceiptStore) LookupSwitchReceipt(ctx context.Context, switchID string) (SwitchReceipt, bool, error) {
	if err := ctx.Err(); err != nil {
		return SwitchReceipt{}, false, err
	}
	if s.Receipts == nil {
		return SwitchReceipt{}, false, nil
	}
	receipt, ok := s.Receipts[switchID]
	return receipt, ok, nil
}

// SeedEntryDigest computes the canonical digest of an imported target entry
// from its role, native entry id, and scrubbed content digest.
func SeedEntryDigest(role Role, nativeEntryID, contentSHA256 string) string {
	h := sha256.New()
	h.Write([]byte(role))
	h.Write([]byte{0})
	h.Write([]byte(nativeEntryID))
	h.Write([]byte{0})
	h.Write([]byte(contentSHA256))
	return hex.EncodeToString(h.Sum(nil))
}

// VerifySwitchMarker validates an installed marker against the trusted receipt
// store. It requires matching switch_id, target session id, SHA-256 digest,
// non-empty source lineage (source session id and positive incarnation), target
// incarnation 1, and an explicit target boundary (UpToTurnSeq > 0 or
// authenticated EntryDigests).
func VerifySwitchMarker(
	ctx context.Context,
	marker *SwitchMarker,
	targetSessionID string,
	store SwitchReceiptStore,
) (*SeedLineage, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if marker == nil || store == nil || strings.TrimSpace(targetSessionID) == "" {
		return nil, false, nil
	}
	switchID := strings.TrimSpace(marker.SwitchID)
	markerTarget := strings.TrimSpace(marker.SeededTargetSessionID)
	markerSHA := strings.ToLower(strings.TrimSpace(marker.SHA256))
	if switchID == "" || markerTarget == "" || markerTarget != targetSessionID || !isHexSHA256(markerSHA) {
		return nil, false, nil
	}
	receipt, ok, err := store.LookupSwitchReceipt(ctx, switchID)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	if strings.TrimSpace(receipt.SwitchID) != switchID ||
		strings.TrimSpace(receipt.SeededTargetSessionID) != targetSessionID ||
		strings.ToLower(strings.TrimSpace(receipt.MarkerSHA256)) != markerSHA {
		return nil, false, nil
	}
	if strings.TrimSpace(receipt.SourceSessionID) == "" || receipt.SourceIncarnationSeq < 1 {
		return nil, false, nil
	}
	targetInc := receipt.TargetIncarnationSeq
	if targetInc == 0 {
		targetInc = 1
	}
	if targetInc != 1 {
		return nil, false, nil
	}
	// Reject over-cap digest-only receipts atomically instead of silently
	// slicing them to MaxSeedEntryDigests and altering the authoritative
	// import boundary.
	if len(receipt.EntryDigests) > MaxSeedEntryDigests {
		return nil, false, fmt.Errorf("%w: switch receipt %q exceeds %d entry digests", ErrInvalidReceipt, switchID, MaxSeedEntryDigests)
	}
	digests := make([]string, 0, len(receipt.EntryDigests))
	for _, digest := range receipt.EntryDigests {
		normalized := strings.ToLower(strings.TrimSpace(digest))
		if !isHexSHA256(normalized) {
			return nil, false, fmt.Errorf("%w: switch receipt %q contains invalid entry digest", ErrInvalidReceipt, switchID)
		}
		digests = append(digests, normalized)
	}
	if len(digests) == 0 && receipt.TargetUpToTurnSeq <= 0 {
		return nil, false, nil
	}
	return &SeedLineage{
		SwitchID:             switchID,
		ReceiptSHA256:        markerSHA,
		SourceSessionID:      strings.TrimSpace(receipt.SourceSessionID),
		SourceHarnessKind:    strings.TrimSpace(receipt.SourceHarnessKind),
		SourceIncarnationSeq: receipt.SourceIncarnationSeq,
		TargetSessionID:      targetSessionID,
		TargetIncarnationSeq: targetInc,
		UpToTurnSeq:          receipt.TargetUpToTurnSeq,
		EntryDigests:         digests,
	}, true, nil
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ReadSwitchMarker decodes an on-disk installation marker using a non-blocking
// regular-file open so a FIFO swapped at the marker path cannot stall discovery.
func ReadSwitchMarker(path string) (*SwitchMarker, error) {
	file, _, err := openRegularNonBlocking(path)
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
		SHA256:                markerString(fields, "sha256"),
	}
	if marker.SeededTargetSessionID == "" || marker.SwitchID == "" || marker.SHA256 == "" {
		return nil, errors.New("collector: switch marker missing required fields")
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

// AttachSeedMarker records an on-disk installation marker candidate beside the
// native session file. It never grants SeedLineage on its own: Engine verifies
// ref.SwitchMarker against SwitchReceiptStore before authorizing lineage.
func AttachSeedMarker(ref *SourceRef, path string) {
	if ref == nil || ref.NativeSessionID == "" {
		return
	}
	targetID := ref.OwnerSessionID
	if targetID == "" {
		targetID = ref.NativeSessionID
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
		if marker.SeededTargetSessionID == ref.NativeSessionID || marker.SeededTargetSessionID == targetID {
			ref.SwitchMarker = marker
			return
		}
	}
}
