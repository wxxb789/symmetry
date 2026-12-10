package harnesssync

import "testing"

func TestYAMLConfigCanExecuteClassifiesInertScalarMappings(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "empty", content: "", want: false},
		{name: "blank lines", content: "\n\n", want: false},
		{name: "comment only", content: "# team config\n# extensions: []\n", want: false},
		{name: "basic scalar", content: "model: omp-team-model\n", want: false},
		{
			name: "all allowlisted keys",
			content: "model: a\ndefault_model: b\nprovider: c\nthinking: d\nthinkingLevel: e\n" +
				"theme: f\nserviceTier: g\nhideThinking: true\nmaxFps: 60\nmotion: h\n" +
				"prepaint: i\nnoTitle: false\nspinnerInterval: 1.5\n",
			want: false,
		},
		{name: "inline comment", content: "model: dark # comment\n", want: false},
		{name: "double quoted colon and hash", content: "theme: \"a: b # c\"\n", want: false},
		{name: "single quoted", content: "provider: 'open ai'\n", want: false},
		{name: "empty quoted", content: "provider: \"\"\n", want: false},
		{name: "numeric and bool", content: "maxFps: 60\nhideThinking: true\nspinnerInterval: 1.5\n", want: false},
		{name: "blank line between keys", content: "model: a\n\nprovider: b\n", want: false},
		{name: "plain space scalar", content: "provider: open ai\n", want: false},
		{name: "plain brackets scalar", content: "model: a[b]\n", want: false},
		{name: "indented comment", content: "model: a\n  # explanation\n", want: false},
		{name: "indented comments after quoted value", content: "model: \"a\"\n  # one\n  # two\n", want: false},
		{name: "plain apostrophe with indented comment", content: "model: don't\n  # explanation\n", want: false},
		{name: "escaped quote", content: "model: \"a\\\"b\"\n", want: false},
		{name: "doubled single quote", content: "model: 'it''s'\n", want: false},
		{name: "quoted value with trailing comment", content: "model: \"a\" # comment\n", want: false},
		{name: "malformed mapping", content: "model: [unclosed\n", want: true},
		{name: "root sequence", content: "- model\n", want: true},
		{name: "root scalar", content: "model\n", want: true},
		{name: "empty document marker", content: "---\n", want: true},
		{name: "multi document", content: "model: a\n---\nmodel: b\n", want: true},
		{name: "document start marker", content: "---\nmodel: a\n", want: true},
		{name: "document start marker comment", content: "--- # config\nmodel: a\n", want: true},
		{name: "document end marker", content: "model: a\n...\n", want: true},
		{name: "yaml directive", content: "%YAML 1.1\n---\nmodel: a\n", want: true},
		{name: "tag directive", content: "%TAG ! tag:example.com,2000:\n---\nmodel: a\n", want: true},
		{name: "utf8 bom", content: "\xef\xbb\xbfmodel: a\n", want: true},
		{name: "utf16le bom", content: "\xff\xfemodel: a\n", want: true},
		{name: "unknown key", content: "extensions: none\n", want: true},
		{name: "unknown nested key", content: "model: a\nhooks: none\n", want: true},
		{name: "nested mapping", content: "model:\n  theme: dark\n", want: true},
		{name: "sequence value", content: "model:\n  - a\n", want: true},
		{name: "flow sequence", content: "model: [a]\n", want: true},
		{name: "flow mapping value", content: "model: {theme: dark}\n", want: true},
		{name: "flow root", content: "{model: dark}\n", want: true},
		{name: "anchor", content: "model: &a dark\n", want: true},
		{name: "alias", content: "base: &a dark\nmodel: *a\n", want: true},
		{name: "merge key", content: "base: &a dark\n<<: *a\n", want: true},
		{name: "duplicate key", content: "model: a\nmodel: b\n", want: true},
		{name: "duplicate normalized key", content: "default_model: a\ndefault-model: b\n", want: true},
		{name: "duplicate nested key", content: "model:\n  theme: a\n  theme: b\n", want: true},
		{name: "custom tag", content: "model: !custom dark\n", want: true},
		{name: "explicit standard tag", content: "model: !!str dark\n", want: true},
		{name: "literal block scalar", content: "model: |\n  dark\n", want: true},
		{name: "folded block scalar", content: "model: >\n  dark\n", want: true},
		{name: "indented scalar continuation", content: "model:\n  dark\n", want: true},
		{name: "multiline plain scalar", content: "model: foo\n  bar\n", want: true},
		{name: "multiline quoted scalar", content: "model: \"foo\n  bar\"\n", want: true},
		{name: "multiline quoted comment-like continuation", content: "model: \"foo\n  # bar\"\n", want: true},
		{name: "multiline single quoted comment-like continuation", content: "model: 'foo\n  # bar'\n", want: true},
		{name: "multiline tab scalar", content: "model: foo\n\tbar\n", want: true},
		{name: "block scalar comment-like content", content: "model: |\n  # text\n", want: true},
		{name: "null value", content: "model:\n", want: true},
		{name: "explicit null value", content: "model: null\n", want: true},
		{name: "tilde null value", content: "model: ~\n", want: true},
		{name: "null tag", content: "model: !!null\n", want: true},
		{name: "timestamp value", content: "model: 2024-01-01\n", want: true},
		{name: "timestamp tag", content: "model: !!timestamp 2024-01-01\n", want: true},
		{name: "lone CR unknown key", content: "# comment\rextensions: []\n", want: true},
		{name: "NEL separator", content: "# comment\u0085extensions: []\n", want: true},
		{name: "line separator", content: "# comment\u2028extensions: []\n", want: true},
		{name: "paragraph separator", content: "# comment\u2029extensions: []\n", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := yamlConfigCanExecute([]byte(tc.content)); got != tc.want {
				t.Fatalf("yamlConfigCanExecute(%q) = %t, want %t", tc.content, got, tc.want)
			}
		})
	}
}

func TestOMPOverlayCanExecuteJSONAndYAML(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "inert JSON", content: `{"model":"a","theme":"dark"}`, want: false},
		{name: "pretty inert JSON", content: "{\n  \"model\": \"a\",\n  \"theme\": \"dark\"\n}", want: false},
		{name: "JSON executable key", content: `{"model":"a","extensions":[]}`, want: true},
		{name: "JSON null value", content: `{"model":null}`, want: true},
		{name: "inert YAML", content: "model: a\nprovider: b\n", want: false},
		{name: "YAML executable key", content: "model: a\nextensions:\n  - path: /tmp/ext.js\n", want: true},
		{name: "comment only", content: "# nothing here\n", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ompOverlayCanExecute([]byte(tc.content)); got != tc.want {
				t.Fatalf("ompOverlayCanExecute(%q) = %t, want %t", tc.content, got, tc.want)
			}
		})
	}
}
