package collector

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxContentTextBytes         = 32 << 10
	MaxStructuredPayloadBytes   = 16 << 10
	MaxFilesTouched             = 128
	MaxPathBytes                = 1 << 10
	MaxFileMetadataBytes        = 16 << 10
	MaxFilesTouchedTextBytes    = 4 << 10
	MaxToolNameBytes            = 256
	MaxEntryIDBytes             = 256
	MaxModelBytes               = 128
	MaxHarnessKindBytes         = 64
	MaxHarnessVersionBytes      = 64
	MaxNativeSessionIDBytes     = 256
	MaxRepositorySlugBytes      = 256
	MaxRunIDBytes               = 128
	MaxGitBranchBytes           = 256
	MaxTitleBytes               = 512
	MaxSwitchIDBytes            = 128
	MaxSeedEntryDigests         = 512
	MaxTurnsPerBatch            = 100
	MaxBatchDecompressedBytes   = 2 << 20
	MaxBatchCompressedBytes     = 512 << 10
	ToolOutputExcerptBytes      = 4 << 10
	contentTruncationMarker     = "\n[TRUNCATED]\n"
	OmittedStructuredPayloadRaw = `{"omitted":true,"marker":"[OMITTED:OVERSIZED_STRUCTURED_PAYLOAD]"}`
)

func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func truncateUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func tailUTF8(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return ""
	}
	start := len(s) - max
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// headTailExcerpt returns a head/tail excerpt whose length, marker included,
// never exceeds budget, plus the number of source bytes it dropped.
func headTailExcerpt(s string, budget int) (string, int) {
	if len(s) <= budget {
		return s, 0
	}
	remaining := budget - len(contentTruncationMarker)
	if remaining < 0 {
		remaining = 0
	}
	head := truncateUTF8(s, remaining/2)
	tail := tailUTF8(s, remaining-len(head))
	return head + contentTruncationMarker + tail, len(s) - len(head) - len(tail)
}

// compactJSON is the canonical serialized form of a structured value. The wire
// encoder emits raw payloads with HTML escaping disabled, so these bytes are
// exactly the bytes the decoder measures.
func compactJSON(raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, raw); err != nil {
		return nil, false
	}
	return buffer.Bytes(), true
}

// normalizeTimestamp guarantees that any timestamp emitted into JSON fits
// RFC 3339 year bounds [0000, 9999]; out-of-range native timestamps fall back
// to the provided deterministic fallback (or Unix epoch).
func normalizeTimestamp(ts, fallback time.Time) time.Time {
	if isMarshalableTime(ts) {
		return ts.UTC()
	}
	if isMarshalableTime(fallback) {
		return fallback.UTC()
	}
	return time.Unix(0, 0).UTC()
}

func isMarshalableTime(ts time.Time) bool {
	if ts.IsZero() {
		return false
	}
	year := ts.UTC().Year()
	return year >= 0 && year <= 9999
}

// encodedPayloadBytes is the exact wire length of a structured payload field.
func encodedPayloadBytes(raw json.RawMessage) int {
	compacted, ok := compactJSON(raw)
	if !ok {
		return -1
	}
	return len(compacted)
}

func hashHex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}
