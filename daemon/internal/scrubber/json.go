package scrubber

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxJSONDepth = 128

var (
	errStructuredEncoding = errors.New("scrubber: structured payload is not strict UTF-8 JSON")
	errStructuredDepth    = errors.New("scrubber: structured payload exceeds the depth bound")
)

// rawJSONNode is one validated JSON value retaining its exact original encoded
// byte span so the MaxStructuredFieldBytes bound is enforced on the source
// encoding before any decoding or redaction can shorten it.
type rawJSONNode struct {
	kind   byte // '{', '[', '"', 'n', 'p' (primitive: true/false/null)
	raw    []byte
	text   string
	fields []rawJSONField
	items  []rawJSONNode
}

type rawJSONField struct {
	keyRaw []byte
	key    string
	value  rawJSONNode
}

func scrubJSONValue(raw []byte, registry *Registry) ([]byte, ScrubStats) {
	return scrubJSON(raw, registry, true)
}

// scrubStructuredPayload enforces MaxStructuredFieldBytes on the entire
// structured field payload directly (non-envelope mode).
func scrubStructuredPayload(raw []byte, registry *Registry) ([]byte, ScrubStats) {
	return scrubJSON(raw, registry, false)
}

func scrubJSON(raw []byte, registry *Registry, isEnvelope bool) ([]byte, ScrubStats) {
	var stats ScrubStats
	node, err := parseStrictJSON(raw)
	if err != nil {
		stats.OmittedFields++
		return marshalPlaceholderString(OmittedFieldPlaceholder), stats
	}
	state := jsonScrubState{credentials: registry.snapshot(), stats: &stats}
	scrubbed := state.scrubNode(node, 0, isEnvelope)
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

type strictJSONParser struct {
	data []byte
	pos  int
}

// parseStrictJSON validates strict UTF-8 JSON without silent repairs: invalid
// UTF-8, unpaired UTF-16 surrogate escapes, duplicate object keys, trailing
// garbage, and excessive nesting are rejected, while legitimate U+FFFD (both
// literal UTF-8 and \ufffd) is preserved.
func parseStrictJSON(raw []byte) (rawJSONNode, error) {
	if !utf8.Valid(raw) {
		return rawJSONNode{}, errStructuredEncoding
	}
	parser := strictJSONParser{data: raw}
	parser.skipWS()
	node, err := parser.parseValue(0)
	if err != nil {
		return rawJSONNode{}, err
	}
	parser.skipWS()
	if parser.pos != len(parser.data) {
		return rawJSONNode{}, errStructuredEncoding
	}
	return node, nil
}

func (p *strictJSONParser) skipWS() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *strictJSONParser) parseValue(depth int) (rawJSONNode, error) {
	p.skipWS()
	if p.pos >= len(p.data) {
		return rawJSONNode{}, errStructuredEncoding
	}
	switch p.data[p.pos] {
	case '{':
		return p.parseObject(depth + 1)
	case '[':
		return p.parseArray(depth + 1)
	case '"':
		raw, decoded, err := p.parseString()
		if err != nil {
			return rawJSONNode{}, err
		}
		return rawJSONNode{kind: '"', raw: raw, text: decoded}, nil
	case 't':
		return p.parseLiteral("true")
	case 'f':
		return p.parseLiteral("false")
	case 'n':
		return p.parseLiteral("null")
	default:
		return p.parseNumber()
	}
}

func (p *strictJSONParser) parseObject(depth int) (rawJSONNode, error) {
	if depth > maxJSONDepth {
		return rawJSONNode{}, errStructuredDepth
	}
	start := p.pos
	p.pos++ // '{'
	p.skipWS()
	if p.pos < len(p.data) && p.data[p.pos] == '}' {
		p.pos++
		return rawJSONNode{kind: '{', raw: p.data[start:p.pos]}, nil
	}
	seen := map[string]struct{}{}
	var fields []rawJSONField
	for {
		p.skipWS()
		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return rawJSONNode{}, errStructuredEncoding
		}
		keyRaw, key, err := p.parseString()
		if err != nil {
			return rawJSONNode{}, err
		}
		if _, duplicate := seen[key]; duplicate {
			return rawJSONNode{}, errStructuredEncoding
		}
		seen[key] = struct{}{}
		p.skipWS()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return rawJSONNode{}, errStructuredEncoding
		}
		p.pos++
		val, err := p.parseValue(depth)
		if err != nil {
			return rawJSONNode{}, err
		}
		fields = append(fields, rawJSONField{keyRaw: keyRaw, key: key, value: val})
		p.skipWS()
		if p.pos >= len(p.data) {
			return rawJSONNode{}, errStructuredEncoding
		}
		if p.data[p.pos] == '}' {
			p.pos++
			return rawJSONNode{kind: '{', raw: p.data[start:p.pos], fields: fields}, nil
		}
		if p.data[p.pos] != ',' {
			return rawJSONNode{}, errStructuredEncoding
		}
		p.pos++
	}
}

func (p *strictJSONParser) parseArray(depth int) (rawJSONNode, error) {
	if depth > maxJSONDepth {
		return rawJSONNode{}, errStructuredDepth
	}
	start := p.pos
	p.pos++ // '['
	p.skipWS()
	if p.pos < len(p.data) && p.data[p.pos] == ']' {
		p.pos++
		return rawJSONNode{kind: '[', raw: p.data[start:p.pos]}, nil
	}
	var items []rawJSONNode
	for {
		item, err := p.parseValue(depth)
		if err != nil {
			return rawJSONNode{}, err
		}
		items = append(items, item)
		p.skipWS()
		if p.pos >= len(p.data) {
			return rawJSONNode{}, errStructuredEncoding
		}
		if p.data[p.pos] == ']' {
			p.pos++
			return rawJSONNode{kind: '[', raw: p.data[start:p.pos], items: items}, nil
		}
		if p.data[p.pos] != ',' {
			return rawJSONNode{}, errStructuredEncoding
		}
		p.pos++
	}
}

func (p *strictJSONParser) parseString() ([]byte, string, error) {
	start := p.pos
	if p.pos >= len(p.data) || p.data[p.pos] != '"' {
		return nil, "", errStructuredEncoding
	}
	p.pos++
	for p.pos < len(p.data) {
		ch := p.data[p.pos]
		if ch == '"' {
			p.pos++
			raw := p.data[start:p.pos]
			if err := validateStringSurrogates(raw); err != nil {
				return nil, "", err
			}
			var decoded string
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return nil, "", errStructuredEncoding
			}
			return raw, decoded, nil
		}
		if ch < 0x20 {
			return nil, "", errStructuredEncoding
		}
		if ch == '\\' {
			p.pos++
			if p.pos >= len(p.data) {
				return nil, "", errStructuredEncoding
			}
			switch p.data[p.pos] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				p.pos++
			case 'u':
				if p.pos+4 >= len(p.data) {
					return nil, "", errStructuredEncoding
				}
				for i := 1; i <= 4; i++ {
					if !isHexDigit(p.data[p.pos+i]) {
						return nil, "", errStructuredEncoding
					}
				}
				p.pos += 5
			default:
				return nil, "", errStructuredEncoding
			}
			continue
		}
		p.pos++
	}
	return nil, "", errStructuredEncoding
}

// validateStringSurrogates inspects raw JSON \uXXXX escapes before Go decodes
// them, rejecting unpaired UTF-16 surrogates while permitting valid U+FFFD.
func validateStringSurrogates(raw []byte) error {
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		if i+1 >= len(raw)-1 {
			return errStructuredEncoding
		}
		if raw[i+1] != 'u' {
			i++
			continue
		}
		if i+5 >= len(raw)-1 {
			return errStructuredEncoding
		}
		code, err := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
		if err != nil {
			return errStructuredEncoding
		}
		if code >= 0xDC00 && code <= 0xDFFF {
			return errStructuredEncoding
		}
		if code >= 0xD800 && code <= 0xDBFF {
			if i+11 >= len(raw)-1 || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return errStructuredEncoding
			}
			low, err := strconv.ParseUint(string(raw[i+8:i+12]), 16, 16)
			if err != nil || low < 0xDC00 || low > 0xDFFF {
				return errStructuredEncoding
			}
			i += 11
			continue
		}
		i += 5
	}
	return nil
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func (p *strictJSONParser) parseLiteral(literal string) (rawJSONNode, error) {
	if p.pos+len(literal) > len(p.data) || string(p.data[p.pos:p.pos+len(literal)]) != literal {
		return rawJSONNode{}, errStructuredEncoding
	}
	raw := p.data[p.pos : p.pos+len(literal)]
	p.pos += len(literal)
	return rawJSONNode{kind: 'p', raw: raw, text: literal}, nil
}

func (p *strictJSONParser) parseNumber() (rawJSONNode, error) {
	start := p.pos
	if p.pos < len(p.data) && p.data[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.data) {
		return rawJSONNode{}, errStructuredEncoding
	}
	if p.data[p.pos] == '0' {
		p.pos++
	} else if p.data[p.pos] >= '1' && p.data[p.pos] <= '9' {
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return rawJSONNode{}, errStructuredEncoding
	}
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++
		if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return rawJSONNode{}, errStructuredEncoding
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}
		if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return rawJSONNode{}, errStructuredEncoding
		}
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	}
	raw := p.data[start:p.pos]
	return rawJSONNode{kind: 'n', raw: raw, text: string(raw)}, nil
}

// scrubNode enforces the MaxStructuredFieldBytes bound on the original source
// encoding before any redaction or decoding can shorten it. When isEnvelope is
// true and the root is an object, its members are the bounded structured fields
// (including their keys); non-object roots are bounded directly.
func (state jsonScrubState) scrubNode(node rawJSONNode, depth int, isEnvelope bool) any {
	if depth > maxJSONDepth {
		state.stats.OmittedFields++
		return OmittedFieldPlaceholder
	}
	if (!isEnvelope || node.kind != '{') && len(node.raw) > MaxStructuredFieldBytes {
		state.stats.OmittedFields++
		return OmittedFieldPlaceholder
	}
	switch node.kind {
	case '{':
		scrubbed := make(map[string]any, len(node.fields))
		for _, field := range node.fields {
			if len(field.keyRaw) > MaxStructuredFieldBytes || jsonStringSize(field.key) > MaxStructuredFieldBytes {
				state.stats.OmittedFields++
				continue
			}
			if state.keyIsSecret(field.key) {
				state.stats.OmittedFields++
				continue
			}
			if sensitiveKey(field.key) {
				if len(field.value.raw) > MaxStructuredFieldBytes {
					scrubbed[field.key] = OmittedFieldPlaceholder
					state.stats.OmittedFields++
					continue
				}
				scrubbed[field.key] = StructuralFieldPlaceholder
				state.stats.RedactedCount++
				continue
			}
			scrubbed[field.key] = state.scrubNode(field.value, depth+1, false)
		}
		return scrubbed
	case '[':
		scrubbed := make([]any, len(node.items))
		for index, item := range node.items {
			scrubbed[index] = state.scrubNode(item, depth+1, false)
		}
		return scrubbed
	case '"':
		if jsonStringSize(node.text) > MaxStructuredFieldBytes {
			state.stats.OmittedFields++
			return OmittedFieldPlaceholder
		}
		scrubbed, redacted, withheld := scrubCompleteString([]byte(node.text), state.credentials)
		state.stats.RedactedCount += redacted
		state.stats.WithheldSpans += withheld
		return scrubbed
	case 'n':
		if _, matched := firstMatch(node.raw, state.credentials); matched {
			state.stats.RedactedCount++
			return StructuralFieldPlaceholder
		}
		return json.Number(node.text)
	default:
		switch node.text {
		case "true":
			return true
		case "false":
			return false
		default:
			return nil
		}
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
		if hasCandidate && (!hasMatch || foundCandidate.start < foundMatch.start ||
			(foundCandidate.start == foundMatch.start && (foundCandidate.open || foundCandidate.end >= foundMatch.end))) {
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

// jsonStringSize matches encoding/json's HTML-escaped UTF-8 output length.
func jsonStringSize(value string) int {
	size := 2
	for _, character := range value {
		switch {
		case character == '"' || character == '\\':
			size += 2
		case character == '\n' || character == '\r' || character == '\t' || character == '\b' || character == '\f':
			size += 2
		case character == '<' || character == '>' || character == '&':
			size += 6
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
