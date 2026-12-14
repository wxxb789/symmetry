package codex

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/tomlsubset"
)

// cliOverridesFromTOML extracts dotted TOML key=value pairs from a frozen
// Codex config.toml suitable for Codex's documented `-c key=value` flag.
func cliOverridesFromTOML(raw []byte) ([]string, error) {
	root, err := tomlsubset.Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var overrides []string
	var walk func(prefix string, obj map[string]any) error
	walk = func(prefix string, obj map[string]any) error {
		keys := make([]string, 0, len(obj))
		for key := range obj {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			value := obj[key]
			fullKey := quoteTOMLKey(key)
			if prefix != "" {
				fullKey = prefix + "." + fullKey
			}
			if sub, ok := value.(map[string]any); ok && len(sub) > 0 {
				if err := walk(fullKey, sub); err != nil {
					return err
				}
				continue
			}
			encoded, err := encodeOverrideValue(value)
			if err != nil {
				return err
			}
			overrides = append(overrides, fullKey+"="+encoded)
		}
		return nil
	}
	if err := walk("", root); err != nil {
		return nil, err
	}
	return overrides, nil
}

// quoteTOMLKey renders one dotted `-c` override key segment. Bare TOML keys
// stay bare; anything else is quoted so a key containing dots, spaces, or
// punctuation cannot be re-parsed as additional path segments.
func quoteTOMLKey(key string) string {
	if key == "" {
		return `""`
	}
	for i := range len(key) {
		ch := key[i]
		bare := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-'
		if !bare {
			encoded, _ := json.Marshal(key)
			return string(encoded)
		}
	}
	return key
}

func encodeOverrideValue(value any) (string, error) {
	switch typed := value.(type) {
	case string, bool, int64, float64:
		raw, err := json.Marshal(typed)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	case []any:
		parts := make([]string, len(typed))
		for i, element := range typed {
			encoded, err := encodeOverrideValue(element)
			if err != nil {
				return "", err
			}
			parts[i] = encoded
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			encoded, err := encodeOverrideValue(typed[key])
			if err != nil {
				return "", err
			}
			parts = append(parts, quoteTOMLKey(key)+" = "+encoded)
		}
		return "{ " + strings.Join(parts, ", ") + " }", nil
	default:
		return "", errors.New("unsupported TOML override value type")
	}
}
