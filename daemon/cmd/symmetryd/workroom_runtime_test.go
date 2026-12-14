package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

func TestKnownHarnessAdapterUsesCanonicalHarnessKind(t *testing.T) {
	for _, binary := range []string{"claude", "claude-code", "claude_code", "claude.exe"} {
		adapter, known := knownHarnessAdapter(binary)
		if !known || adapter != string(harness.ClaudeCode) {
			t.Fatalf("%s adapter = %q, known=%v; want %q", binary, adapter, known, harness.ClaudeCode)
		}
	}
	if adapter, known := knownHarnessAdapter("codex"); !known || adapter != "codex" {
		t.Fatalf("codex adapter = %q, known=%v", adapter, known)
	}
	if _, known := knownHarnessAdapter("not-a-harness"); known {
		t.Fatal("an unknown binary must not be a known adapter")
	}
}

func TestCopilotDispatchFailsClosed(t *testing.T) {
	adapter, known := knownHarnessAdapter("copilot")
	if !known || adapter != string(harness.Copilot) {
		t.Fatalf("copilot adapter = %q, known=%v", adapter, known)
	}

	resolved, got, trusted, err := resolveTrustedHarnessExecutable(filepath.Join("bin", "copilot"))
	if err == nil || trusted {
		t.Fatalf("copilot dispatch must fail closed, got trusted=%v err=%v", trusted, err)
	}
	if got == nil || got.Kind() != harness.Copilot || resolved == "" {
		t.Fatalf("copilot dispatch identity = %q/%v", resolved, got)
	}
	if !strings.Contains(err.Error(), "unimplemented") {
		t.Fatalf("copilot dispatch error = %v, want unimplemented", err)
	}
}

func TestInferLaunchHarnessKindIsCanonical(t *testing.T) {
	for _, binary := range []string{"claude", "claude-code", "claude_code", "claude.exe"} {
		if got := inferLaunchHarnessKind("/usr/local/bin/" + binary); got != string(harness.ClaudeCode) {
			t.Fatalf("%s launch kind = %q, want %q", binary, got, harness.ClaudeCode)
		}
	}
}
