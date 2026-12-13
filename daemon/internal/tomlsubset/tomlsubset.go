// Package tomlsubset parses the safe TOML subset Symmetry accepts for config classification.
package tomlsubset

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// Parse parses the safe subset of TOML needed to verify non-executable
// configs into nested map[string]any tables. Any ambiguous, duplicate, or
// unsupported syntax returns an error so the caller fails closed (demands
// executable approval).
func Parse(src string) (map[string]any, error) {
	root := map[string]any{}
	current := root
	for _, rawLine := range strings.Split(src, "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[[") {
			// Array of tables: fail closed unless parsed; treat as executable.
			return nil, errors.New("toml array-of-tables")
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, errors.New("unterminated toml table header")
			}
			header := strings.TrimSpace(line[1 : len(line)-1])
			parts, err := splitTOMLPath(header)
			if err != nil || len(parts) == 0 {
				return nil, errors.New("invalid toml table header")
			}
			target, err := ensureTOMLTable(root, parts)
			if err != nil {
				return nil, err
			}
			current = target
			continue
		}
		eq := findTOMLEquals(line)
		if eq <= 0 {
			return nil, errors.New("invalid toml assignment")
		}
		keyPath, err := splitTOMLPath(strings.TrimSpace(line[:eq]))
		if err != nil || len(keyPath) == 0 {
			return nil, errors.New("invalid toml key")
		}
		valStr := strings.TrimSpace(line[eq+1:])
		val, err := parseTOMLValue(valStr)
		if err != nil {
			return nil, err
		}
		parent := current
		if len(keyPath) > 1 {
			parent, err = ensureTOMLTable(current, keyPath[:len(keyPath)-1])
			if err != nil {
				return nil, err
			}
		}
		leaf := keyPath[len(keyPath)-1]
		if _, exists := parent[leaf]; exists {
			return nil, errors.New("duplicate toml key")
		}
		parent[leaf] = val
	}
	return root, nil
}

func stripTOMLComment(line string) string {
	inBasic := false
	inLiteral := false
	escaped := false
	for i := range len(line) {
		ch := line[i]
		if inBasic {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inBasic = false
			}
			continue
		}
		if inLiteral {
			if ch == '\'' {
				inLiteral = false
			}
			continue
		}
		if ch == '"' {
			inBasic = true
		} else if ch == '\'' {
			inLiteral = true
		} else if ch == '#' {
			return line[:i]
		}
	}
	return line
}

func findTOMLEquals(line string) int {
	inBasic := false
	inLiteral := false
	escaped := false
	for i := range len(line) {
		ch := line[i]
		if inBasic {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inBasic = false
			}
			continue
		}
		if inLiteral {
			if ch == '\'' {
				inLiteral = false
			}
			continue
		}
		if ch == '"' {
			inBasic = true
		} else if ch == '\'' {
			inLiteral = true
		} else if ch == '=' {
			return i
		}
	}
	return -1
}

func splitTOMLPath(raw string) ([]string, error) {
	var parts []string
	i := 0
	for i < len(raw) {
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) {
			return nil, errors.New("trailing dot")
		}
		switch raw[i] {
		case '"':
			start := i
			i++
			escaped := false
			terminated := false
			for i < len(raw) {
				if escaped {
					escaped = false
					i++
					continue
				}
				if raw[i] == '\\' {
					escaped = true
					i++
					continue
				}
				if raw[i] == '"' {
					i++
					terminated = true
					break
				}
				i++
			}
			if !terminated {
				return nil, errors.New("unterminated quoted key")
			}
			var decoded string
			if err := json.Unmarshal([]byte(raw[start:i]), &decoded); err != nil {
				return nil, err
			}
			parts = append(parts, decoded)
		case '\'':
			i++
			start := i
			for i < len(raw) && raw[i] != '\'' {
				i++
			}
			if i >= len(raw) {
				return nil, errors.New("unterminated literal key")
			}
			parts = append(parts, raw[start:i])
			i++
		default:
			start := i
			for i < len(raw) && ((raw[i] >= 'a' && raw[i] <= 'z') || (raw[i] >= 'A' && raw[i] <= 'Z') || (raw[i] >= '0' && raw[i] <= '9') || raw[i] == '_' || raw[i] == '-') {
				i++
			}
			if i == start {
				return nil, errors.New("invalid bare key")
			}
			parts = append(parts, raw[start:i])
		}
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i < len(raw) {
			if raw[i] != '.' {
				return nil, errors.New("expected dot")
			}
			i++
			if i >= len(raw) {
				return nil, errors.New("trailing dot")
			}
		}
	}
	return parts, nil
}

func ensureTOMLTable(root map[string]any, parts []string) (map[string]any, error) {
	cur := root
	for _, part := range parts {
		existing, ok := cur[part]
		if !ok {
			next := map[string]any{}
			cur[part] = next
			cur = next
			continue
		}
		next, isMap := existing.(map[string]any)
		if !isMap {
			return nil, errors.New("toml table conflicts with scalar")
		}
		cur = next
	}
	return cur, nil
}

func parseTOMLValue(raw string) (any, error) {
	if raw == "" {
		return nil, errors.New("empty toml value")
	}
	if strings.HasPrefix(raw, `"""`) || strings.HasPrefix(raw, `'''`) {
		return nil, errors.New("multiline toml string")
	}
	if strings.HasPrefix(raw, `"`) {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return nil, err
		}
		return s, nil
	}
	if strings.HasPrefix(raw, `'`) && len(raw) >= 2 && strings.HasSuffix(raw, `'`) {
		inner := raw[1 : len(raw)-1]
		if strings.ContainsRune(inner, '\'') {
			return nil, errors.New("invalid literal string")
		}
		return inner, nil
	}
	if raw == "true" {
		return true, nil
	}
	if raw == "false" {
		return false, nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		// Keep int64 so values beyond 2^53 and their decimal form survive.
		return n, nil
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return f, nil
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		// Parse flat single-line array via JSON when compatible, else fail closed.
		var arr []any
		if err := json.Unmarshal([]byte(raw), &arr); err == nil {
			return arr, nil
		}
		return nil, errors.New("unsupported toml array")
	}
	return nil, errors.New("unsupported toml value")
}
