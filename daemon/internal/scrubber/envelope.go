package scrubber

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

func scrubEnvelopeJSON(raw []byte, registry *Registry) ([]byte, ScrubStats, error) {
	var stats ScrubStats
	if !utf8.Valid(raw) {
		stats.OmittedFields++
		return nil, stats, errStructuredEncoding
	}
	node, err := parseStrictJSONEnvelope(raw)
	if err != nil {
		stats.OmittedFields++
		return nil, stats, err
	}
	if node.kind != '{' || node.omitted {
		stats.OmittedFields++
		return nil, stats, errStructuredEncoding
	}
	state := jsonScrubState{credentials: registry.snapshot(), stats: &stats}
	scrubbed := state.scrubEnvelopeNode(node, 0)
	encoded, err := marshalNoEscapeHTML(scrubbed)
	if err != nil {
		stats.OmittedFields++
		return nil, stats, err
	}
	return encoded, stats, nil
}

func marshalNoEscapeHTML(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// parseStrictJSONEnvelope parses a strict UTF-8 JSON object envelope where
// nested objects and arrays (such as heartbeat.harness.provenance) are
// preserved across >16 KiB totals while every scalar leaf (string/number) and
// key is still strictly bounded to MaxStructuredFieldBytes.
func parseStrictJSONEnvelope(raw []byte) (rawJSONNode, error) {
	parser := strictJSONParser{data: raw}
	parser.skipWS()
	if parser.pos >= len(parser.data) || parser.data[parser.pos] != '{' {
		return rawJSONNode{}, errStructuredEncoding
	}
	node, err := parser.parseEnvelopeValue(0)
	if err != nil {
		return rawJSONNode{}, err
	}
	parser.skipWS()
	if parser.pos != len(parser.data) {
		return rawJSONNode{}, errStructuredEncoding
	}
	return node, nil
}

func (p *strictJSONParser) parseEnvelopeValue(depth int) (rawJSONNode, error) {
	p.skipWS()
	if p.pos >= len(p.data) {
		return rawJSONNode{}, errStructuredEncoding
	}
	switch p.data[p.pos] {
	case '{':
		return p.parseEnvelopeObject(depth + 1)
	case '[':
		return p.parseEnvelopeArray(depth + 1)
	default:
		return p.parseValue(depth, false)
	}
}

func (p *strictJSONParser) parseEnvelopeObject(depth int) (rawJSONNode, error) {
	if depth > maxJSONDepth {
		return rawJSONNode{}, errStructuredDepth
	}
	start := p.pos
	p.pos++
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
			valEnd, err := p.scanValueEndStrict(p.pos)
			if err != nil {
				return rawJSONNode{}, err
			}
			field.value = rawJSONNode{omitted: true, raw: p.data[p.pos:valEnd]}
			p.pos = valEnd
		} else {
			val, err := p.parseEnvelopeValue(depth)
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

func (p *strictJSONParser) parseEnvelopeArray(depth int) (rawJSONNode, error) {
	if depth > maxJSONDepth {
		return rawJSONNode{}, errStructuredDepth
	}
	start := p.pos
	p.pos++
	p.skipWS()
	if p.pos < len(p.data) && p.data[p.pos] == ']' {
		p.pos++
		return rawJSONNode{kind: '[', raw: p.data[start:p.pos]}, nil
	}
	var items []rawJSONNode
	for {
		item, err := p.parseEnvelopeValue(depth)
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

func (state jsonScrubState) scrubEnvelopeNode(node rawJSONNode, depth int) any {
	if node.omitted || depth > maxJSONDepth {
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
			scrubbed[field.key] = state.scrubEnvelopeNode(field.value, depth+1)
		}
		return scrubbed
	case '[':
		scrubbed := make([]any, len(node.items))
		for index, item := range node.items {
			scrubbed[index] = state.scrubEnvelopeNode(item, depth+1)
		}
		return scrubbed
	default:
		return state.scrubNode(node, depth, false)
	}
}
