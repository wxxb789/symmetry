package scrubber

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const maxJSONDepth = 128

var (
	errStructuredEncoding = errors.New("scrubber: structured payload is not strict UTF-8 JSON")
	errStructuredDepth    = errors.New("scrubber: structured payload exceeds the depth bound")
)

func scrubJSONValue(raw []byte, registry *Registry) ([]byte, ScrubStats) {
	var stats ScrubStats
	if err := validateStructuredJSON(raw); err != nil {
		stats.OmittedFields++
		return marshalPlaceholderString(OmittedFieldPlaceholder), stats
	}
	value, err := decodeJSONValue(raw)
	if err != nil {
		stats.OmittedFields++
		return marshalPlaceholderString(OmittedFieldPlaceholder), stats
	}
	state := jsonScrubState{credentials: registry.snapshot(), stats: &stats}
	scrubbed, _ := state.scrubValue(value, 0)
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		stats.OmittedFields++
		return marshalPlaceholderString(OmittedFieldPlaceholder), stats
	}
	return encoded, stats
}

type jsonScrubState struct {
	credentials *credentialSet
	stats       *ScrubStats
}

type jsonFrame struct {
	object    bool
	keys      map[string]struct{}
	expectKey bool
}

func topFrame(stack []*jsonFrame) *jsonFrame {
	if len(stack) == 0 {
		return nil
	}
	return stack[len(stack)-1]
}

// validateStructuredJSON rejects payloads encoding/json would silently repair:
// invalid UTF-8, surrogate escapes that decode to U+FFFD, duplicate object
// members, and values nested past the depth bound.
func validateStructuredJSON(raw []byte) error {
	if !utf8.Valid(raw) {
		return errStructuredEncoding
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var stack []*jsonFrame
	rootSeen := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if delimiter, ok := token.(json.Delim); ok {
			if len(stack) == 0 && rootSeen {
				return errStructuredEncoding
			}
			switch delimiter {
			case '{', '[':
				frame := &jsonFrame{object: delimiter == '{', expectKey: delimiter == '{'}
				if frame.object {
					frame.keys = map[string]struct{}{}
				}
				stack = append(stack, frame)
				if len(stack) > maxJSONDepth {
					return errStructuredDepth
				}
			case '}', ']':
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					rootSeen = true
				}
				if top := topFrame(stack); top != nil && top.object {
					top.expectKey = true
				}
			}
			continue
		}
		if len(stack) == 0 {
			if rootSeen {
				return errStructuredEncoding
			}
			rootSeen = true
		}
		text, isText := token.(string)
		if isText && strings.ContainsRune(text, utf8.RuneError) {
			return errStructuredEncoding
		}
		top := topFrame(stack)
		if top == nil || !top.object {
			continue
		}
		if top.expectKey {
			key, ok := token.(string)
			if !ok {
				return errStructuredEncoding
			}
			if _, duplicate := top.keys[key]; duplicate {
				return errStructuredEncoding
			}
			top.keys[key] = struct{}{}
			top.expectKey = false
			continue
		}
		top.expectKey = true
	}
}

func decodeJSONValue(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("scrubber: multiple JSON values")
		}
		return nil, err
	}
	return value, nil
}

// scrubValue returns the scrubbed value and its encoded size, saturated at
// MaxStructuredFieldBytes+1 so a parent can omit an oversized field without
// re-measuring the subtree.
func (state jsonScrubState) scrubValue(value any, depth int) (any, int) {
	if depth > maxJSONDepth {
		state.stats.OmittedFields++
		return OmittedFieldPlaceholder, jsonStringSize(OmittedFieldPlaceholder)
	}
	switch typed := value.(type) {
	case map[string]any:
		size := 2
		scrubbed := make(map[string]any, len(typed))
		for key, child := range typed {
			if sensitiveKey(key) {
				scrubbed[key] = StructuralFieldPlaceholder
				state.stats.RedactedCount++
				size += jsonStringSize(key) + jsonStringSize(StructuralFieldPlaceholder) + 2
				size = saturateSize(size)
				continue
			}
			if state.keyIsSecret(key) {
				state.stats.OmittedFields++
				continue
			}
			scrubbedChild, childSize := state.scrubValue(child, depth+1)
			if childSize > MaxStructuredFieldBytes {
				scrubbedChild = OmittedFieldPlaceholder
				childSize = jsonStringSize(OmittedFieldPlaceholder)
				state.stats.OmittedFields++
			}
			scrubbed[key] = scrubbedChild
			size += jsonStringSize(key) + childSize + 2
			size = saturateSize(size)
		}
		return scrubbed, size
	case []any:
		size := 2
		scrubbed := make([]any, len(typed))
		for index, child := range typed {
			scrubbedChild, childSize := state.scrubValue(child, depth+1)
			if childSize > MaxStructuredFieldBytes {
				scrubbedChild = OmittedFieldPlaceholder
				childSize = jsonStringSize(OmittedFieldPlaceholder)
				state.stats.OmittedFields++
			}
			scrubbed[index] = scrubbedChild
			size += childSize + 1
			size = saturateSize(size)
		}
		return scrubbed, size
	case string:
		size := jsonStringSize(typed)
		if size > MaxStructuredFieldBytes {
			return OmittedFieldPlaceholder, size
		}
		scrubbed, redacted, withheld := scrubCompleteString([]byte(typed), state.credentials)
		state.stats.RedactedCount += redacted
		state.stats.WithheldSpans += withheld
		return scrubbed, jsonStringSize(scrubbed)
	case json.Number:
		if len(typed) > MaxStructuredFieldBytes {
			state.stats.OmittedFields++
			return OmittedFieldPlaceholder, jsonStringSize(OmittedFieldPlaceholder)
		}
		if _, matched := firstMatch([]byte(typed), state.credentials); matched {
			state.stats.RedactedCount++
			return StructuralFieldPlaceholder, jsonStringSize(StructuralFieldPlaceholder)
		}
		return typed, len(typed)
	default:
		return value, 5
	}
}

func (state jsonScrubState) keyIsSecret(key string) bool {
	buf := []byte(key)
	if _, matched := firstMatch(buf, state.credentials); matched {
		return true
	}
	_, candidate := firstCandidate(buf, true, state.credentials)
	return candidate
}

func scrubCompleteString(buf []byte, credentials *credentialSet) (string, int, int) {
	var out []byte
	redacted := 0
	withheld := 0
	for len(buf) > 0 {
		foundMatch, hasMatch := firstMatch(buf, credentials)
		foundCandidate, hasCandidate := firstCandidate(buf, true, credentials)
		if hasCandidate && (!hasMatch || foundCandidate.start <= foundMatch.start) {
			out = append(out, buf[:foundCandidate.start]...)
			end := foundCandidate.end
			if end <= foundCandidate.start || end > len(buf) {
				end = len(buf)
			}
			if foundCandidate.open {
				out = append(out, WithheldSpanPlaceholder...)
				withheld++
			} else {
				out = append(out, redactionPlaceholder(foundCandidate.kind)...)
				redacted++
			}
			buf = buf[end:]
			continue
		}
		if hasMatch {
			out = append(out, buf[:foundMatch.start]...)
			out = append(out, redactionPlaceholder(foundMatch.kind)...)
			redacted++
			buf = buf[foundMatch.end:]
			continue
		}
		out = append(out, buf...)
		break
	}
	return string(out), redacted, withheld
}

func saturateSize(size int) int {
	if size > MaxStructuredFieldBytes {
		return MaxStructuredFieldBytes + 1
	}
	return size
}

func jsonStringSize(value string) int {
	size := 2
	for _, character := range value {
		switch {
		case character == '"' || character == '\\':
			size += 2
		case character == '\n' || character == '\r' || character == '\t' || character == '\b' || character == '\f':
			size += 2
		case character < 0x20:
			size += 6
		case character == 0x2028 || character == 0x2029:
			size += 6
		case character < 0x80:
			size++
		case character < 0x800:
			size += 2
		case character < 0x10000:
			size += 3
		default:
			size += 4
		}
		if size > MaxStructuredFieldBytes {
			return MaxStructuredFieldBytes + 1
		}
	}
	return size
}

func sensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case "authorization", "cookie", "x-api-key":
		return true
	}
	return strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "password")
}

func marshalPlaceholderString(value string) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		return []byte(`"[OMITTED:UNRESOLVED_OR_OVERSIZED_FIELD]"`)
	}
	return encoded
}
