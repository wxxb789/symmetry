// Package native holds the pure, provider-independent decoding toolkit shared
// by the harness adapters' transcript decoders. It owns JSON field access,
// tool-call ledgers, target extraction, discovery walking, and opaque record
// reads. It never owns engine checkpoints, watermarks, or deferral state.
package native

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// JSONObject is one decoded native record object with raw field values.
type JSONObject map[string]json.RawMessage

// DecodeObject decodes raw bytes into a JSON object.
func DecodeObject(raw []byte) (JSONObject, bool) {
	var object JSONObject
	if len(raw) == 0 || json.Unmarshal(raw, &object) != nil {
		return nil, false
	}
	return object, true
}

// FieldRaw returns the raw value of key.
func FieldRaw(object JSONObject, key string) json.RawMessage {
	if object == nil {
		return nil
	}
	return object[key]
}

// FieldString returns the string value of key, or "" when absent/mistyped.
func FieldString(object JSONObject, key string) string {
	var value string
	if json.Unmarshal(FieldRaw(object, key), &value) != nil {
		return ""
	}
	return value
}

// FieldBool returns the boolean value of key, or false when absent/mistyped.
func FieldBool(object JSONObject, key string) bool {
	var value bool
	if json.Unmarshal(FieldRaw(object, key), &value) != nil {
		return false
	}
	return value
}

// FieldInt returns the integer value of key, or 0 when absent/mistyped.
func FieldInt(object JSONObject, key string) int64 {
	var value int64
	if json.Unmarshal(FieldRaw(object, key), &value) != nil {
		return 0
	}
	return value
}

// Nested decodes the object value of key.
func Nested(object JSONObject, key string) JSONObject {
	child, _ := DecodeObject(FieldRaw(object, key))
	return child
}

// BlocksOf decodes a JSON array of objects.
func BlocksOf(raw json.RawMessage) ([]JSONObject, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return nil, false
	}
	objects := make([]JSONObject, 0, len(blocks))
	for _, block := range blocks {
		if object, ok := DecodeObject(block); ok {
			objects = append(objects, object)
		}
	}
	return objects, true
}

// ContentText joins text blocks from a native content value, or returns a
// plain string value unchanged.
func ContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	blocks, ok := BlocksOf(raw)
	if !ok {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		switch FieldString(block, "type") {
		case "text", "input_text", "output_text":
			if value := FieldString(block, "text"); value != "" {
				parts = append(parts, value)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// NormalizeArguments returns the canonical compacted structured value of a
// tool argument payload. Text-only or unparseable arguments have no structured
// value; the assembly layer derives every text projection from the scrubbed
// value.
func NormalizeArguments(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		trimmed := strings.TrimSpace(text)
		var compacted bytes.Buffer
		if trimmed == "" || json.Compact(&compacted, []byte(trimmed)) != nil {
			return nil
		}
		return compacted.Bytes()
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, raw) != nil {
		return nil
	}
	return compacted.Bytes()
}

// DecodeStructuredOrText distinguishes actual prose from structured JSON tool
// values at decode time so structured object/array outputs always pass through
// ScrubPayload instead of bypassing it as raw prose.
func DecodeStructuredOrText(raw json.RawMessage) (text string, structured json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	if value := ContentText(raw); value != "" {
		return value, nil
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, raw) == nil {
		return "", compacted.Bytes()
	}
	return "", nil
}

// TimestampFromAny parses RFC 3339 strings or positive unix second/millisecond
// numbers into a bounded UTC timestamp.
func TimestampFromAny(raw json.RawMessage) time.Time {
	if len(raw) == 0 {
		return time.Time{}
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return ValidRFC3339Time(parsed)
		}
		return time.Time{}
	}
	var millis int64
	if json.Unmarshal(raw, &millis) == nil && millis > 0 {
		var ts time.Time
		if millis > 1e12 {
			ts = time.UnixMilli(millis).UTC()
		} else {
			ts = time.Unix(millis, 0).UTC()
		}
		return ValidRFC3339Time(ts)
	}
	return time.Time{}
}

// ValidRFC3339Time rejects timestamps whose year leaves the RFC 3339 domain.
func ValidRFC3339Time(ts time.Time) time.Time {
	if ts.IsZero() {
		return time.Time{}
	}
	year := ts.UTC().Year()
	if year < 0 || year > 9999 {
		return time.Time{}
	}
	return ts.UTC()
}

// NormalizeMillisTime converts a positive native millisecond/second timestamp.
func NormalizeMillisTime(raw int64) time.Time {
	if raw <= 0 {
		return time.Time{}
	}
	if raw > 1e12 {
		return ValidRFC3339Time(time.UnixMilli(raw).UTC())
	}
	return ValidRFC3339Time(time.Unix(raw, 0).UTC())
}
