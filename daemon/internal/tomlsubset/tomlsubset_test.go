package tomlsubset

import (
	"strings"
	"testing"
)

func TestParseTOMLSubsetScalars(t *testing.T) {
	src := `
title = "hello # not a comment"
literal = 'raw # literal'
escaped = "line\nbreak \"quoted\""
path = 'C:\work\repo'
enabled = true
disabled = false
count = 8080
big = 9007199254740993
negative = -9007199254740993
ratio = 1.5
list = [1, 2]
`
	root, err := Parse(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	wantStrings := map[string]string{
		"title":   "hello # not a comment",
		"literal": "raw # literal",
		"escaped": "line\nbreak \"quoted\"",
		"path":    `C:\work\repo`,
	}
	for key, want := range wantStrings {
		if got, _ := root[key].(string); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	if root["enabled"] != true || root["disabled"] != false {
		t.Fatalf("booleans = %v/%v", root["enabled"], root["disabled"])
	}
	for key, want := range map[string]int64{"count": 8080, "big": 9007199254740993, "negative": -9007199254740993} {
		got, ok := root[key].(int64)
		if !ok {
			t.Fatalf("%s is %T, want int64 (no float64 precision loss)", key, root[key])
		}
		if got != want {
			t.Fatalf("%s = %d, want %d", key, got, want)
		}
	}
	if got, ok := root["ratio"].(float64); !ok || got != 1.5 {
		t.Fatalf("ratio = %v (%T), want float64 1.5", root["ratio"], root["ratio"])
	}
	list, ok := root["list"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("list = %v (%T), want a two-element array", root["list"], root["list"])
	}
}

func TestParseTOMLSubsetTablesAndQuotedKeys(t *testing.T) {
	src := `
[server]
host = "127.0.0.1"
"nested.key".port = 22

[server.tls]
"cert.file" = "a.pem"
"a\"b" = 1

[profiles."team.alpha"]
level = 2
`
	root, err := Parse(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	server, ok := root["server"].(map[string]any)
	if !ok {
		t.Fatalf("server = %T, want table", root["server"])
	}
	if server["host"] != "127.0.0.1" {
		t.Fatalf("server.host = %v", server["host"])
	}
	nested, ok := server["nested.key"].(map[string]any)
	if !ok {
		t.Fatalf("server.nested.key = %T, want table", server["nested.key"])
	}
	if port, ok := nested["port"].(int64); !ok || port != 22 {
		t.Fatalf("server.nested.key.port = %v (%T), want int64 22", nested["port"], nested["port"])
	}
	tls, ok := server["tls"].(map[string]any)
	if !ok {
		t.Fatalf("server.tls = %T, want table", server["tls"])
	}
	if tls["cert.file"] != "a.pem" {
		t.Fatalf("server.tls.cert.file = %v", tls["cert.file"])
	}
	if got, ok := tls[`a"b`].(int64); !ok || got != 1 {
		t.Fatalf(`server.tls."a\"b" = %v (%T), want int64 1`, tls[`a"b`], tls[`a"b`])
	}
	profiles, ok := root["profiles"].(map[string]any)
	if !ok {
		t.Fatalf("profiles = %T, want table", root["profiles"])
	}
	team, ok := profiles["team.alpha"].(map[string]any)
	if !ok {
		t.Fatalf("profiles.team.alpha = %T, want table", profiles["team.alpha"])
	}
	if level, ok := team["level"].(int64); !ok || level != 2 {
		t.Fatalf("profiles.team.alpha.level = %v", team["level"])
	}
}

func TestParseTOMLSubsetRejectsUnsafeInput(t *testing.T) {
	cases := map[string]string{
		"unterminated quoted header key":   `["unterminated]`,
		"unterminated table header":        "[server",
		"empty table header":               "[]",
		"trailing dot header":              "[server.]",
		"duplicate key":                    "a = 1\na = 2",
		"duplicate key in re-opened table": "[t]\na = 1\n[t]\na = 1",
		"table conflicts with scalar":      "a = 1\n[a]",
		"multiline basic string":           `a = """x"""`,
		"multiline literal string":         `a = '''x'''`,
		"array of tables":                  "[[server]]",
		"unterminated value string":        `a = "unterminated`,
		"missing equals":                   `"a = 1`,
		"unsupported value":                "a = @nope",
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(src); err == nil {
				t.Fatalf("expected %q to fail closed", src)
			}
		})
	}
}

func TestSplitTOMLPathRejectsUnterminatedQuotedKey(t *testing.T) {
	_, err := splitTOMLPath(`"abc`)
	if err == nil || !strings.Contains(err.Error(), "unterminated quoted key") {
		t.Fatalf("error = %v, want explicit unterminated quoted key", err)
	}
}
