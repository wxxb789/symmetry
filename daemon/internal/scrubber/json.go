package scrubber

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

const maxJSONDepth = 128

func scrubJSONValue(raw []byte, registry *Registry) ([]byte, ScrubStats) {
	var stats ScrubStats
	value, err := decodeJSONValue(raw)
	if err != nil {
		stats.OmittedFields++
		return marshalPlaceholderString(OmittedFieldPlaceholder), stats
	}
	state := jsonScrubState{credentials: registry.snapshot(), stats: &stats}
	scrubbed := state.scrubValue(value, 0)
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

func (state jsonScrubState) scrubValue(value any, depth int) any {
	if depth > maxJSONDepth {
		state.stats.OmittedFields++
		return OmittedFieldPlaceholder
	}
	switch typed := value.(type) {
	case map[string]any:
		scrubbed := make(map[string]any, len(typed))
		for key, child := range typed {
			if sensitiveKey(key) {
				scrubbed[key] = StructuralFieldPlaceholder
				state.stats.RedactedCount++
				continue
			}
			scrubbed[key] = state.scrubValue(child, depth+1)
		}
		return scrubbed
	case []any:
		scrubbed := make([]any, len(typed))
		for index, child := range typed {
			scrubbed[index] = state.scrubValue(child, depth+1)
		}
		return scrubbed
	case string:
		if len(typed) > MaxStructuredFieldBytes {
			state.stats.OmittedFields++
			return OmittedFieldPlaceholder
		}
		scrubbed, redacted, withheld := scrubCompleteString([]byte(typed), state.credentials)
		state.stats.RedactedCount += redacted
		state.stats.WithheldSpans += withheld
		return scrubbed
	default:
		return value
	}
}

func scrubCompleteString(buf []byte, credentials *credentialSet) (string, int, int) {
	var out []byte
	redacted := 0
	withheld := 0
	for len(buf) > 0 {
		foundMatch, hasMatch := firstMatch(buf, credentials)
		foundCandidate, hasCandidate := firstCandidate(buf, true)
		if hasCandidate && (!hasMatch || foundCandidate.start < foundMatch.start) {
			out = append(out, buf[:foundCandidate.start]...)
			end := foundCandidate.end
			if end <= foundCandidate.start || end > len(buf) {
				end = len(buf)
			}
			if end == len(buf) && foundCandidate.open {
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

func sensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case "authorization", "cookie", "x-api-key":
		return true
	}
	if strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "password") {
		return true
	}
	return false
}

func marshalPlaceholderString(value string) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		return []byte(`"[OMITTED:UNRESOLVED_OR_OVERSIZED_FIELD]"`)
	}
	return encoded
}
