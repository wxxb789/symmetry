package contracts_test

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

func TestScanWireJSONNamesEachDefect(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ data, code string }{
		"duplicate key":        {`{"a":1,"a":2}`, "duplicate_key"},
		"nested duplicate key": {`{"outer":[{"b":1,"b":2}]}`, "duplicate_key"},
		"unsafe integer":       {`{"n":9007199254740992}`, "unsafe_integer"},
		"unsafe negative":      {`{"n":-9007199254740992}`, "unsafe_integer"},
		"trailing data":        {`{"a":1}garbage`, "trailing_data"},
		"unterminated string":  {`{"a":"x}`, "invalid_json"},
		"raw control byte":     {"{\"a\":\"\x01\"}", "invalid_json"},
		"lone surrogate":       {`{"a":"\ud800"}`, "invalid_utf8"},
		"invalid UTF-8":        {"{\"a\":\"\xff\"}", "invalid_utf8"},
		"safe bounds":          {`{"max":9007199254740991,"min":-9007199254740991}`, ""},
	} {
		code := ""
		if failure := contracts.ScanWireJSON([]byte(test.data)); failure != nil {
			code = failure.Code
		}
		if code != test.code {
			t.Errorf("%s: code %q, want %q", name, code, test.code)
		}
	}
}

// A duplicate member would be silently collapsed by decoding, so the raw scan
// must run before the schema sees the document.
func TestDecodeScansBeforeValidating(t *testing.T) {
	t.Parallel()
	validator := shared(t)
	valid := read(t, "fixtures/schema/terminal-receipt/valid/basic.json")
	if _, err := contracts.Decode(validator, "terminal-receipt", valid); err != nil {
		t.Fatalf("valid fixture rejected: %v", err)
	}
	duplicated := append([]byte(`{"replayed":false,"replayed":false,`), valid[1:]...)

	_, err := contracts.Decode(validator, "terminal-receipt", duplicated)

	failure, ok := err.(*contracts.Failure)
	if !ok || failure.Code != "duplicate_key" {
		t.Fatalf("err = %v, want duplicate_key", err)
	}
}
