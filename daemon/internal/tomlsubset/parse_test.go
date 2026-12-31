package tomlsubset_test

import (
	"reflect"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/tomlsubset"
)

type table = map[string]any

func TestParse(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		src  string
		want table
	}{
		"strings keep # and escapes": {
			`basic = "a # \"b\"\t" # comment` + "\n" + `literal = 'c:\d # e'`,
			table{"basic": "a # \"b\"\t", "literal": `c:\d # e`},
		},
		"scalars": {
			"yes = true\nno = false\nbig = 9007199254740993\nneg = -3\nfloat = 1.5",
			table{"yes": true, "no": false, "big": int64(9007199254740993), "neg": int64(-3), "float": 1.5},
		},
		"arrays": {`a = ["x", "y=z"]`, table{"a": []any{"x", "y=z"}}},
		"tables and dotted keys": {
			"root = 1\r\n[a.b]\r\nc.d = 2\r\n[a.e]\r\n",
			table{"root": int64(1), "a": table{"b": table{"c": table{"d": int64(2)}}, "e": table{}}},
		},
		"quoted segments": {
			`["x.y" . 'z"w']` + "\n" + `"q\"=.r".s = 1`,
			table{"x.y": table{`z"w`: table{`q"=.r`: table{"s": int64(1)}}}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := tomlsubset.Parse(tc.src)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Parse(%q) = %#v, %v; want %#v", tc.src, got, err, tc.want)
			}
		})
	}
}

func TestParseFailsClosed(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"unterminated basic string":   `a = "x`,
		"unterminated literal string": `a = 'x`,
		"unterminated header":         "[a",
		"unterminated quoted key":     `"a = 1`,
		"unterminated header key":     `['a]`,
		"empty header":                "[]",
		"trailing dot in header":      "[a.]",
		"trailing dot in key":         "a. = 1",
		"duplicate key":               "a = 1\na = 2",
		"duplicate dotted key":        "a.b = 1\n[a]\nb = 2",
		"table over scalar":           "a = 1\n[a]",
		"dotted key through scalar":   "a = 1\na.b = 2",
		"multiline basic string":      `a = """x"""`,
		"multiline literal string":    `a = '''x'''`,
		"array of tables":             "[[a]]",
		"inline table":                "a = {b = 1}",
		"non-JSON array":              "a = ['x']",
		"bare word":                   "a = yes",
		"missing value":               "a =",
		"missing key":                 "= 1",
		"line without assignment":     "a",
		"space in bare key":           "a b = 1",
	}
	for name, src := range cases {
		if got, err := tomlsubset.Parse(src); err == nil {
			t.Errorf("%s: Parse(%q) = %#v, want an error", name, src, got)
		}
	}
}
