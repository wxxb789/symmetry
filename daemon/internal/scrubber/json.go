package scrubber

import (
	"crypto/sha256"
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
// byte span. When omitted is true, the raw span exceeded MaxStructuredFieldBytes
// and was skipped without decoding or allocating child nodes.
type rawJSONNode struct {
	kind    byte // '{', '[', '"', 'n', 'p' (primitive: true/false/null)
	omitted bool
	raw     []byte
	text    string
	fields  []rawJSONField
	items   []rawJSONNode
}

type rawJSONField struct {
	keyOmitted bool
	keyRaw     []byte
	key        string
	value      rawJSONNode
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
	if !utf8.Valid(raw) {
		stats.OmittedFields++
		return marshalPlaceholderString(OmittedFieldPlaceholder), stats
	}
	node, err := parseStrictJSON(raw, isEnvelope)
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
// Raw span sizes are bounded BEFORE decoding or allocating child nodes:
//   - In non-envelope mode, a root value whose raw span exceeds
//     MaxStructuredFieldBytes is omitted directly without decoding/allocating.
//   - In envelope mode with an object root, each member key or value whose raw
//     span exceeds MaxStructuredFieldBytes is skipped syntactically without
//     decoding or allocating child nodes (and without failing on deep nesting
//     inside an already-oversized member).
func parseStrictJSON(raw []byte, isEnvelope bool) (rawJSONNode, error) {
	parser := strictJSONParser{data: raw}
	parser.skipWS()
	if parser.pos >= len(parser.data) {
		return rawJSONNode{}, errStructuredEncoding
	}
	valueStart := parser.pos
	if !isEnvelope || parser.data[valueStart] != '{' {
		end, err := parser.scanValueEnd(valueStart)
		if err != nil {
			return rawJSONNode{}, err
		}
		if end-valueStart > MaxStructuredFieldBytes {
			parser.pos = end
			parser.skipWS()
			if parser.pos != len(parser.data) {
				return rawJSONNode{}, errStructuredEncoding
			}
			return rawJSONNode{omitted: true, raw: parser.data[valueStart:end]}, nil
		}
	}
	node, err := parser.parseValue(0, isEnvelope)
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

func (p *strictJSONParser) parseValue(depth int, envelopeRoot bool) (rawJSONNode, error) {
	p.skipWS()
	if p.pos >= len(p.data) {
		return rawJSONNode{}, errStructuredEncoding
	}
	if !envelopeRoot {
		start := p.pos
		end, err := p.scanValueEnd(start)
		if err != nil {
			return rawJSONNode{}, err
		}
		if end-start > MaxStructuredFieldBytes {
			p.pos = end
			return rawJSONNode{omitted: true, raw: p.data[start:end]}, nil
		}
	}
	switch p.data[p.pos] {
	case '{':
		return p.parseObject(depth+1, envelopeRoot)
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

func (p *strictJSONParser) parseObject(depth int, envelopeRoot bool) (rawJSONNode, error) {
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
	seenHashes := map[[32]byte]struct{}{}
	var fields []rawJSONField
	for {
		p.skipWS()
		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return rawJSONNode{}, errStructuredEncoding
		}
		keyStart := p.pos
		keyEnd, err := p.scanStringEnd(keyStart)
		if err != nil {
			return rawJSONNode{}, err
		}
		var field rawJSONField
		rawKey := p.data[keyStart:keyEnd]
		keyHash, err := hashDecodedJSONString(rawKey)
		if err != nil {
			return rawJSONNode{}, err
		}
		if _, dup := seenHashes[keyHash]; dup {
			return rawJSONNode{}, errStructuredEncoding
		}
		seenHashes[keyHash] = struct{}{}
		if keyEnd-keyStart > MaxStructuredFieldBytes {
			p.pos = keyEnd
			field.keyOmitted = true
			field.keyRaw = rawKey
		} else {
			keyRaw, key, err := p.parseString()
			if err != nil {
				return rawJSONNode{}, err
			}
			field.keyRaw = keyRaw
			field.key = key
		}
		p.skipWS()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return rawJSONNode{}, errStructuredEncoding
		}
		p.pos++
		p.skipWS()
		if field.keyOmitted {
			valEnd, err := p.scanValueEnd(p.pos)
			if err != nil {
				return rawJSONNode{}, err
			}
			field.value = rawJSONNode{omitted: true, raw: p.data[p.pos:valEnd]}
			p.pos = valEnd
		} else {
			val, err := p.parseValue(depth, false)
			if err != nil {
				return rawJSONNode{}, err
			}
			field.value = val
		}
		fields = append(fields, field)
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
		item, err := p.parseValue(depth, false)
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

// scanValueEnd finds the exact end offset of one syntactically valid JSON
// value starting at pos without decoding strings or allocating AST nodes.
// Container scanning uses an explicit byte stack so an oversized deep member
// can be skipped without hitting the recursion depth cap or blowing the Go
// call stack.
func (p *strictJSONParser) scanValueEnd(pos int) (int, error) {
	return p.scanValueEndWithMode(pos, false)
}

// scanValueEndStrict validates syntax, encoding, AND recursive duplicate object
// member names across the entire skipped subtree.
func (p *strictJSONParser) scanValueEndStrict(pos int) (int, error) {
	return p.scanValueEndWithMode(pos, true)
}

func (p *strictJSONParser) scanValueEndWithMode(pos int, checkDuplicates bool) (int, error) {
	data := p.data
	if pos >= len(data) {
		return 0, errStructuredEncoding
	}
	// Fast path for non-containers (scalars).
	switch data[pos] {
	case '"':
		return p.scanStringEnd(pos)
	case 't':
		return p.scanLiteralEnd(pos, "true")
	case 'f':
		return p.scanLiteralEnd(pos, "false")
	case 'n':
		return p.scanLiteralEnd(pos, "null")
	case '{', '[':
	default:
		return p.scanNumberEnd(pos)
	}

	// Iterative container scanner with explicit stack ('{' or '[').
	// Expects either a value or a closing delimiter depending on state.
	type containerState uint8
	const (
		objStart containerState = iota // expecting '}' or key
		objKey                         // expecting key after ','
		objAfter                       // expecting ',' or '}'
		arrStart                       // expecting ']' or value
		arrVal                         // expecting value after ','
		arrAfter                       // expecting ',' or ']'
	)
	type containerFrame struct {
		state containerState
		seen  map[[32]byte]struct{}
	}
	var stack []containerFrame
	if data[pos] == '{' {
		frame := containerFrame{state: objStart}
		if checkDuplicates {
			frame.seen = map[[32]byte]struct{}{}
		}
		stack = append(stack, frame)
	} else {
		stack = append(stack, containerFrame{state: arrStart})
	}
	pos++
	for len(stack) > 0 {
		pos = skipWSAt(data, pos)
		if pos >= len(data) {
			return 0, errStructuredEncoding
		}
		top := &stack[len(stack)-1]
		switch top.state {
		case objStart:
			if data[pos] == '}' {
				pos++
				stack = stack[:len(stack)-1]
				continue
			}
			fallthrough
		case objKey:
			if data[pos] != '"' {
				return 0, errStructuredEncoding
			}
			end, err := p.scanStringEnd(pos)
			if err != nil {
				return 0, err
			}
			if checkDuplicates {
				keyHash, err := hashDecodedJSONString(data[pos:end])
				if err != nil {
					return 0, err
				}
				if _, dup := top.seen[keyHash]; dup {
					return 0, errStructuredEncoding
				}
				top.seen[keyHash] = struct{}{}
			}
			pos = skipWSAt(data, end)
			if pos >= len(data) || data[pos] != ':' {
				return 0, errStructuredEncoding
			}
			pos = skipWSAt(data, pos+1)
			if pos >= len(data) {
				return 0, errStructuredEncoding
			}
			top.state = objAfter
			switch data[pos] {
			case '{':
				frame := containerFrame{state: objStart}
				if checkDuplicates {
					frame.seen = map[[32]byte]struct{}{}
				}
				stack = append(stack, frame)
				pos++
			case '[':
				stack = append(stack, containerFrame{state: arrStart})
				pos++
			case '"':
				end, err := p.scanStringEnd(pos)
				if err != nil {
					return 0, err
				}
				pos = end
			case 't':
				end, err := p.scanLiteralEnd(pos, "true")
				if err != nil {
					return 0, err
				}
				pos = end
			case 'f':
				end, err := p.scanLiteralEnd(pos, "false")
				if err != nil {
					return 0, err
				}
				pos = end
			case 'n':
				end, err := p.scanLiteralEnd(pos, "null")
				if err != nil {
					return 0, err
				}
				pos = end
			default:
				end, err := p.scanNumberEnd(pos)
				if err != nil {
					return 0, err
				}
				pos = end
			}
		case objAfter:
			if data[pos] == '}' {
				pos++
				stack = stack[:len(stack)-1]
				continue
			}
			if data[pos] != ',' {
				return 0, errStructuredEncoding
			}
			pos++
			top.state = objKey
		case arrStart:
			if data[pos] == ']' {
				pos++
				stack = stack[:len(stack)-1]
				continue
			}
			fallthrough
		case arrVal:
			top.state = arrAfter
			switch data[pos] {
			case '{':
				frame := containerFrame{state: objStart}
				if checkDuplicates {
					frame.seen = map[[32]byte]struct{}{}
				}
				stack = append(stack, frame)
				pos++
			case '[':
				stack = append(stack, containerFrame{state: arrStart})
				pos++
			case '"':
				end, err := p.scanStringEnd(pos)
				if err != nil {
					return 0, err
				}
				pos = end
			case 't':
				end, err := p.scanLiteralEnd(pos, "true")
				if err != nil {
					return 0, err
				}
				pos = end
			case 'f':
				end, err := p.scanLiteralEnd(pos, "false")
				if err != nil {
					return 0, err
				}
				pos = end
			case 'n':
				end, err := p.scanLiteralEnd(pos, "null")
				if err != nil {
					return 0, err
				}
				pos = end
			default:
				end, err := p.scanNumberEnd(pos)
				if err != nil {
					return 0, err
				}
				pos = end
			}
		case arrAfter:
			if data[pos] == ']' {
				pos++
				stack = stack[:len(stack)-1]
				continue
			}
			if data[pos] != ',' {
				return 0, errStructuredEncoding
			}
			pos++
			top.state = arrVal
		}
	}
	return pos, nil
}

func skipWSAt(data []byte, pos int) int {
	for pos < len(data) {
		switch data[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func (p *strictJSONParser) scanStringEnd(start int) (int, error) {
	data := p.data
	if start >= len(data) || data[start] != '"' {
		return 0, errStructuredEncoding
	}
	pos := start + 1
	for pos < len(data) {
		ch := data[pos]
		if ch == '"' {
			pos++
			if err := validateStringSurrogates(data[start:pos]); err != nil {
				return 0, err
			}
			return pos, nil
		}
		if ch < 0x20 {
			return 0, errStructuredEncoding
		}
		if ch == '\\' {
			pos++
			if pos >= len(data) {
				return 0, errStructuredEncoding
			}
			switch data[pos] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				pos++
			case 'u':
				if pos+4 >= len(data) {
					return 0, errStructuredEncoding
				}
				for i := 1; i <= 4; i++ {
					if !isHexDigit(data[pos+i]) {
						return 0, errStructuredEncoding
					}
				}
				pos += 5
			default:
				return 0, errStructuredEncoding
			}
			continue
		}
		pos++
	}
	return 0, errStructuredEncoding
}

func (p *strictJSONParser) scanLiteralEnd(start int, literal string) (int, error) {
	if start+len(literal) > len(p.data) || string(p.data[start:start+len(literal)]) != literal {
		return 0, errStructuredEncoding
	}
	return start + len(literal), nil
}

func (p *strictJSONParser) scanNumberEnd(start int) (int, error) {
	data := p.data
	pos := start
	if pos < len(data) && data[pos] == '-' {
		pos++
	}
	if pos >= len(data) {
		return 0, errStructuredEncoding
	}
	if data[pos] == '0' {
		pos++
	} else if data[pos] >= '1' && data[pos] <= '9' {
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	} else {
		return 0, errStructuredEncoding
	}
	if pos < len(data) && data[pos] == '.' {
		pos++
		if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
			return 0, errStructuredEncoding
		}
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	}
	if pos < len(data) && (data[pos] == 'e' || data[pos] == 'E') {
		pos++
		if pos < len(data) && (data[pos] == '+' || data[pos] == '-') {
			pos++
		}
		if pos >= len(data) || data[pos] < '0' || data[pos] > '9' {
			return 0, errStructuredEncoding
		}
		for pos < len(data) && data[pos] >= '0' && data[pos] <= '9' {
			pos++
		}
	}
	return pos, nil
}

func (p *strictJSONParser) parseString() ([]byte, string, error) {
	end, err := p.scanStringEnd(p.pos)
	if err != nil {
		return nil, "", err
	}
	raw := p.data[p.pos:end]
	p.pos = end
	var decoded string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, "", errStructuredEncoding
	}
	return raw, decoded, nil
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

// hashDecodedJSONString computes a bounded 32-byte SHA-256 fingerprint of the
// decoded UTF-8 character stream of a validated JSON string literal without
// materializing or copying the full string. This catches exact and
// escape-equivalent duplicate keys (including when one spelling exceeds
// MaxStructuredFieldBytes) in O(1) memory per key.
func hashDecodedJSONString(raw []byte) ([32]byte, error) {
	var zero [32]byte
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return zero, errStructuredEncoding
	}
	h := sha256.New()
	var utf8Buf [utf8.UTFMax]byte
	inner := raw[1 : len(raw)-1]
	chunkStart := 0
	for i := 0; i < len(inner); {
		if inner[i] != '\\' {
			i++
			continue
		}
		if i > chunkStart {
			_, _ = h.Write(inner[chunkStart:i])
		}
		if i+1 >= len(inner) {
			return zero, errStructuredEncoding
		}
		switch inner[i+1] {
		case '"':
			_, _ = h.Write([]byte{'"'})
			i += 2
		case '\\':
			_, _ = h.Write([]byte{'\\'})
			i += 2
		case '/':
			_, _ = h.Write([]byte{'/'})
			i += 2
		case 'b':
			_, _ = h.Write([]byte{'\b'})
			i += 2
		case 'f':
			_, _ = h.Write([]byte{'\f'})
			i += 2
		case 'n':
			_, _ = h.Write([]byte{'\n'})
			i += 2
		case 'r':
			_, _ = h.Write([]byte{'\r'})
			i += 2
		case 't':
			_, _ = h.Write([]byte{'\t'})
			i += 2
		case 'u':
			if i+6 > len(inner) {
				return zero, errStructuredEncoding
			}
			code, err := strconv.ParseUint(string(inner[i+2:i+6]), 16, 16)
			if err != nil {
				return zero, errStructuredEncoding
			}
			r := rune(code)
			i += 6
			if code >= 0xDC00 && code <= 0xDFFF {
				return zero, errStructuredEncoding
			}
			if code >= 0xD800 && code <= 0xDBFF {
				if i+6 > len(inner) || inner[i] != '\\' || inner[i+1] != 'u' {
					return zero, errStructuredEncoding
				}
				low, err := strconv.ParseUint(string(inner[i+2:i+6]), 16, 16)
				if err != nil || low < 0xDC00 || low > 0xDFFF {
					return zero, errStructuredEncoding
				}
				r = 0x10000 + ((rune(code)-0xD800)<<10 | (rune(low) - 0xDC00))
				i += 6
			}
			n := utf8.EncodeRune(utf8Buf[:], r)
			_, _ = h.Write(utf8Buf[:n])
		default:
			return zero, errStructuredEncoding
		}
		chunkStart = i
	}
	if chunkStart < len(inner) {
		_, _ = h.Write(inner[chunkStart:])
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

func (p *strictJSONParser) parseLiteral(literal string) (rawJSONNode, error) {
	end, err := p.scanLiteralEnd(p.pos, literal)
	if err != nil {
		return rawJSONNode{}, err
	}
	raw := p.data[p.pos:end]
	p.pos = end
	return rawJSONNode{kind: 'p', raw: raw, text: literal}, nil
}

func (p *strictJSONParser) parseNumber() (rawJSONNode, error) {
	end, err := p.scanNumberEnd(p.pos)
	if err != nil {
		return rawJSONNode{}, err
	}
	raw := p.data[p.pos:end]
	p.pos = end
	return rawJSONNode{kind: 'n', raw: raw, text: string(raw)}, nil
}

// scrubNode enforces the MaxStructuredFieldBytes bound on the original source
// encoding before any redaction or decoding can shorten it. When isEnvelope is
// true and the root is an object, its members are the bounded structured fields
// (including their keys); non-object roots are bounded directly.
func (state jsonScrubState) scrubNode(node rawJSONNode, depth int, isEnvelope bool) any {
	if node.omitted {
		state.stats.OmittedFields++
		return OmittedFieldPlaceholder
	}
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
			if field.keyOmitted || len(field.keyRaw) > MaxStructuredFieldBytes || jsonStringSize(field.key) > MaxStructuredFieldBytes {
				state.stats.OmittedFields++
				continue
			}
			if state.keyIsSecret(field.key) {
				state.stats.OmittedFields++
				continue
			}
			if sensitiveKey(field.key) {
				if field.value.omitted || len(field.value.raw) > MaxStructuredFieldBytes {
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
	_, candidate := firstCandidate(buf, scanComplete, state.credentials)
	return candidate
}

func scrubCompleteString(buf []byte, credentials *credentialSet) (string, int, int) {
	var out []byte
	redacted := 0
	withheld := 0
	for len(buf) > 0 {
		chosen, ok := resolveNextSpan(buf, scanComplete, credentials)
		if ok {
			out = append(out, buf[:chosen.start]...)
			end := chosen.end
			if end <= chosen.start || end > len(buf) {
				end = len(buf)
			}
			if chosen.open {
				out = append(out, WithheldSpanPlaceholder...)
				withheld++
			} else {
				out = append(out, redactionPlaceholder(chosen.kind)...)
				redacted++
			}
			buf = buf[end:]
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
