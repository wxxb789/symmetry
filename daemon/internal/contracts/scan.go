// Package contracts validates v2 wire payloads after a strict raw-JSON scan.
package contracts

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// Failure classifies a raw wire rejection.
type Failure struct {
	Code    string
	Offset  int
	Message string
}

func (f *Failure) Error() string {
	return fmt.Sprintf("%s at byte %d: %s", f.Code, f.Offset, f.Message)
}

const (
	codeInvalidUTF8 = "invalid_utf8"
	codeInvalidJSON = "invalid_json"
	codeDuplicate   = "duplicate_key"
	codeUnsafeInt   = "unsafe_integer"
	codeTrailing    = "trailing_data"
	codeTooLarge    = "payload_too_large"
)

const maxDepth = 256

const maxInputBytes = 1 << 20

const maxSafeInteger = "9007199254740991"

// ScanWireJSON rejects documents above the shared byte cap, invalid UTF-8, duplicate
// object members at any depth, bare integers outside the IEEE-754 safe range, numbers
// outside the finite double range, and trailing bytes.
func ScanWireJSON(data []byte) *Failure {
	return ScanJSONWithLimit(data, maxInputBytes)
}

// ScanJSONWithLimit applies the same strict raw-JSON scan as ScanWireJSON using a
// caller-specified byte cap (for example, unpaginated offline CLI fleet inventories
// that may legitimately exceed the 1 MiB HTTP wire cap).
func ScanJSONWithLimit(data []byte, limit int) *Failure {
	if limit > 0 && len(data) > limit {
		return &Failure{Code: codeTooLarge, Message: fmt.Sprintf("payload exceeds the %d-byte JSON cap", limit)}
	}
	if !utf8.Valid(data) {
		return &Failure{Code: codeInvalidUTF8, Message: "payload is not valid UTF-8"}
	}

	s := &scanner{data: data}
	if failure := s.document(); failure != nil {
		return failure
	}
	return nil
}

type scanner struct {
	data  []byte
	index int
}

func (s *scanner) fail(code, message string) *Failure {
	return &Failure{Code: code, Offset: s.index, Message: message}
}

func (s *scanner) document() *Failure {
	s.skipWhitespace()
	if failure := s.value(0); failure != nil {
		return failure
	}
	s.skipWhitespace()
	if s.index != len(s.data) {
		return s.fail(codeTrailing, "JSON document has trailing data")
	}
	return nil
}

func (s *scanner) skipWhitespace() {
	for s.index < len(s.data) {
		switch s.data[s.index] {
		case ' ', '\t', '\n', '\r':
			s.index++
		default:
			return
		}
	}
}

func (s *scanner) value(depth int) *Failure {
	if depth > maxDepth {
		return s.fail(codeInvalidJSON, "JSON nesting exceeds the supported depth")
	}
	if s.index >= len(s.data) {
		return s.fail(codeInvalidJSON, "unexpected end of JSON document")
	}

	switch s.data[s.index] {
	case '{':
		return s.object(depth)
	case '[':
		return s.array(depth)
	case '"':
		_, failure := s.str()
		return failure
	case 't':
		return s.literal("true")
	case 'f':
		return s.literal("false")
	case 'n':
		return s.literal("null")
	default:
		if s.data[s.index] == '-' || (s.data[s.index] >= '0' && s.data[s.index] <= '9') {
			return s.number()
		}
		return s.fail(codeInvalidJSON, "invalid JSON value")
	}
}

func (s *scanner) literal(literal string) *Failure {
	if len(s.data)-s.index < len(literal) || string(s.data[s.index:s.index+len(literal)]) != literal {
		return s.fail(codeInvalidJSON, "invalid JSON literal")
	}
	s.index += len(literal)
	return nil
}

func (s *scanner) object(depth int) *Failure {
	s.index++
	s.skipWhitespace()
	if s.index < len(s.data) && s.data[s.index] == '}' {
		s.index++
		return nil
	}

	seen := make(map[string]struct{})
	for {
		s.skipWhitespace()
		if s.index >= len(s.data) || s.data[s.index] != '"' {
			return s.fail(codeInvalidJSON, "object member name must be a string")
		}
		name, failure := s.str()
		if failure != nil {
			return failure
		}
		if _, duplicate := seen[name]; duplicate {
			return s.fail(codeDuplicate, fmt.Sprintf("duplicate JSON object member %q", name))
		}
		seen[name] = struct{}{}

		s.skipWhitespace()
		if s.index >= len(s.data) || s.data[s.index] != ':' {
			return s.fail(codeInvalidJSON, "expected ':' after object member name")
		}
		s.index++
		s.skipWhitespace()

		if failure := s.value(depth + 1); failure != nil {
			return failure
		}
		s.skipWhitespace()
		if s.index >= len(s.data) {
			return s.fail(codeInvalidJSON, "unexpected end of JSON object")
		}

		switch s.data[s.index] {
		case ',':
			s.index++
		case '}':
			s.index++
			return nil
		default:
			return s.fail(codeInvalidJSON, "expected ',' or '}' in object")
		}
	}
}

func (s *scanner) array(depth int) *Failure {
	s.index++
	s.skipWhitespace()
	if s.index < len(s.data) && s.data[s.index] == ']' {
		s.index++
		return nil
	}

	for {
		s.skipWhitespace()
		if failure := s.value(depth + 1); failure != nil {
			return failure
		}
		s.skipWhitespace()
		if s.index >= len(s.data) {
			return s.fail(codeInvalidJSON, "unexpected end of JSON array")
		}

		switch s.data[s.index] {
		case ',':
			s.index++
		case ']':
			s.index++
			return nil
		default:
			return s.fail(codeInvalidJSON, "expected ',' or ']' in array")
		}
	}
}

func (s *scanner) str() (string, *Failure) {
	s.index++
	var out []byte
	for {
		if s.index >= len(s.data) {
			return "", s.fail(codeInvalidJSON, "unterminated JSON string")
		}
		b := s.data[s.index]
		switch {
		case b == '"':
			s.index++
			return string(out), nil
		case b < 0x20:
			return "", s.fail(codeInvalidJSON, "unescaped control character in JSON string")
		case b != '\\':
			out = append(out, b)
			s.index++
		default:
			s.index++
			if s.index >= len(s.data) {
				return "", s.fail(codeInvalidJSON, "unterminated JSON escape")
			}
			escaped := s.data[s.index]
			s.index++
			switch escaped {
			case '"', '\\', '/':
				out = append(out, escaped)
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'u':
				unit, failure := s.hexUnit()
				if failure != nil {
					return "", failure
				}
				if utf16.IsSurrogate(rune(unit)) {
					if unit >= 0xdc00 || s.index+1 >= len(s.data) || s.data[s.index] != '\\' || s.data[s.index+1] != 'u' {
						return "", s.fail(codeInvalidUTF8, "lone UTF-16 surrogate escape")
					}
					s.index += 2
					low, failure := s.hexUnit()
					if failure != nil {
						return "", failure
					}
					decoded := utf16.DecodeRune(rune(unit), rune(low))
					if decoded == utf8.RuneError {
						return "", s.fail(codeInvalidUTF8, "invalid UTF-16 surrogate pair escape")
					}
					out = utf8.AppendRune(out, decoded)
				} else {
					out = utf8.AppendRune(out, rune(unit))
				}
			default:
				return "", s.fail(codeInvalidJSON, "invalid JSON escape")
			}
		}
	}
}

func (s *scanner) hexUnit() (int, *Failure) {
	if s.index+4 > len(s.data) {
		return 0, s.fail(codeInvalidJSON, "truncated \\u escape")
	}
	unit := 0
	for position := range 4 {
		digit, ok := hexValue(s.data[s.index+position])
		if !ok {
			return 0, s.fail(codeInvalidJSON, "invalid \\u escape hex digit")
		}
		unit = unit*16 + digit
	}
	s.index += 4
	return unit, nil
}

func hexValue(b byte) (int, bool) {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0'), true
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10, true
	default:
		return 0, false
	}
}

func (s *scanner) number() *Failure {
	start := s.index
	for s.index < len(s.data) {
		b := s.data[s.index]
		if b == '-' || b == '+' || b == '.' || b == 'e' || b == 'E' || (b >= '0' && b <= '9') {
			s.index++
		} else {
			break
		}
	}

	lexeme := string(s.data[start:s.index])
	integerOnly, valid := validateNumberLexeme(lexeme)
	if !valid {
		return s.fail(codeInvalidJSON, "invalid JSON number")
	}
	if integerOnly {
		if unsafeIntegerLexeme(lexeme) {
			return s.fail(codeUnsafeInt, "integer exceeds the JSON safe-integer range")
		}
		return nil
	}
	parsed, _ := strconv.ParseFloat(lexeme, 64)
	if math.IsInf(parsed, 0) || math.IsNaN(parsed) {
		return s.fail(codeInvalidJSON, "number exceeds the finite double range")
	}
	return nil
}

func validateNumberLexeme(lexeme string) (integerOnly bool, ok bool) {
	i := 0
	n := len(lexeme)
	if i < n && lexeme[i] == '-' {
		i++
	}
	if i >= n {
		return false, false
	}
	if lexeme[i] == '0' {
		i++
	} else if lexeme[i] >= '1' && lexeme[i] <= '9' {
		for i < n && lexeme[i] >= '0' && lexeme[i] <= '9' {
			i++
		}
	} else {
		return false, false
	}
	integerOnly = true
	if i < n && lexeme[i] == '.' {
		integerOnly = false
		i++
		if i >= n || lexeme[i] < '0' || lexeme[i] > '9' {
			return false, false
		}
		for i < n && lexeme[i] >= '0' && lexeme[i] <= '9' {
			i++
		}
	}
	if i < n && (lexeme[i] == 'e' || lexeme[i] == 'E') {
		integerOnly = false
		i++
		if i < n && (lexeme[i] == '+' || lexeme[i] == '-') {
			i++
		}
		if i >= n || lexeme[i] < '0' || lexeme[i] > '9' {
			return false, false
		}
		for i < n && lexeme[i] >= '0' && lexeme[i] <= '9' {
			i++
		}
	}
	return integerOnly, i == n
}

func unsafeIntegerLexeme(lexeme string) bool {
	digits := lexeme
	if len(digits) > 0 && digits[0] == '-' {
		digits = digits[1:]
	}
	if len(digits) != len(maxSafeInteger) {
		return len(digits) > len(maxSafeInteger)
	}
	return digits > maxSafeInteger
}

// Decode runs the raw scan, JSON decode, and Draft 2020-12 validation in order.
func Decode(validator *Validator, schemaName string, data []byte) (map[string]any, error) {
	if failure := ScanWireJSON(data); failure != nil {
		return nil, failure
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, &Failure{Code: codeInvalidJSON, Message: err.Error()}
	}
	if err := validator.Validate(schemaName, decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}
