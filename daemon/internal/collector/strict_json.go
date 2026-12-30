package collector

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

func markSeen(slot *bool, key string) error {
	if *slot {
		return fmt.Errorf("duplicate field %q", key)
	}
	*slot = true
	return nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok || d != want {
		return fmt.Errorf("expected %q, got %v", want, tok)
	}
	return nil
}

func readObjectKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("expected string key, got %T", tok)
	}
	return s, nil
}

func readStrictString(dec *json.Decoder, field string) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("%s must be string", field)
	}
	return s, nil
}

func readStrictBool(dec *json.Decoder, field string) (bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return false, err
	}
	b, ok := tok.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be boolean", field)
	}
	return b, nil
}

func readStrictInt(dec *json.Decoder, field string) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s must be integer", field)
	}
	v, err := strconv.ParseInt(string(num), 10, 64)
	if err != nil || v < math.MinInt || v > math.MaxInt {
		return 0, fmt.Errorf("%s must be integer", field)
	}
	return int(v), nil
}
