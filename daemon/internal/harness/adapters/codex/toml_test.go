package codex

import (
	"strings"
	"testing"
)

func TestCLIOverridesFromTOMLQuotesKeysAndKeepsInt64(t *testing.T) {
	raw := []byte(`
[model]
name = "gpt-5"
"weird.key" = true

[features]
"x y" = 1
big = 9007199254740993

[profiles."team.alpha"]
effort = "high"
`)
	overrides, err := cliOverridesFromTOML(raw)
	if err != nil {
		t.Fatalf("overrides: %v", err)
	}
	want := []string{
		"features.big=9007199254740993",
		`features."x y"=1`,
		`model.name="gpt-5"`,
		`model."weird.key"=true`,
		`profiles."team.alpha".effort="high"`,
	}
	if strings.Join(overrides, "\n") != strings.Join(want, "\n") {
		t.Fatalf("overrides = %v, want %v", overrides, want)
	}
}

func TestCLIOverridesFromTOMLRejectsUnsafeSubset(t *testing.T) {
	for _, src := range []string{"[[server]]", `a = """x"""`, "a = 1\na = 2"} {
		if _, err := cliOverridesFromTOML([]byte(src)); err == nil {
			t.Fatalf("expected %q to fail closed", src)
		}
	}
}
