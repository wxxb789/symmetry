package collector

import "testing"

func TestSensitivePathBlocksCopilotHome(t *testing.T) {
	for _, path := range []string{
		"~/.copilot/config.json",
		"/home/alice/.copilot/mcp-config.json",
		`C:\Users\alice\.copilot\session-state\events.jsonl`,
	} {
		if !sensitivePath(path) {
			t.Fatalf("copilot home path %q was not classified sensitive", path)
		}
	}
	if sensitivePath("docs/copilot-instructions.md") {
		t.Fatal("a filename containing copilot was misclassified as the Copilot home directory")
	}
}
