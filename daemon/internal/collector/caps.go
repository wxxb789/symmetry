package collector

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

const (
	MaxContentTextBytes         = 32 << 10
	MaxStructuredPayloadBytes   = 16 << 10
	MaxFilesTouched             = 128
	MaxFilesTouchedTextBytes    = 4 << 10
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

func headTailExcerpt(s string, head, tail int) (string, int) {
	if len(s) <= head+tail {
		return s, 0
	}
	h := truncateUTF8(s, head)
	t := tailUTF8(s, tail)
	excerpt := h + contentTruncationMarker + t
	return excerpt, len(s) - len(h) - len(t)
}

func hashHex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}
