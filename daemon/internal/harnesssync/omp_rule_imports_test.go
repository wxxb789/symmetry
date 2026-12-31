package harnesssync

import "testing"

func TestOMPRuleImportDetection(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		content string
		want    bool
	}{
		"start of line":           {"@./sibling.txt\n", true},
		"after space":             {"see @docs/a.md now", true},
		"after tab":               {"see\t@~/a", true},
		"trailing punctuation":    {"read @a.md.", true},
		"document-start BOM":      {"\uFEFF@a.md", true},
		"later BOM":               {"x\n\uFEFF@a.md", false},
		"after closed fence":      {"```\ncode\n```\n@a.md", true},
		"after inline code":       {"`code` @a.md", true},
		"email":                   {"ops@example.com", false},
		"backtick fence":          {"```sh\nnpm i @types/node\n```\n", false},
		"tilde fence":             {"~~~\n @a.md\n~~~\n", false},
		"longer fence stays open": {"````\n```\n@a.md\n````\n", false},
		"inline code span":        {"run `npm i @types/node` first", false},
		"not a path start":        {"mention @?x", false},
		"only punctuation":        {"Note @. next", false},
		"punctuation before NBSP": {"Note @.\u00a0next", false},
		"after NBSP":              {"a\u00a0@b.md", false},
		"after ideographic space": {"a\u3000@b.md", false},
	} {
		if got := ompRuleContainsAtImport([]byte(test.content)); got != test.want {
			t.Errorf("%s: ompRuleContainsAtImport(%q) = %t, want %t", name, test.content, got, test.want)
		}
	}
}
