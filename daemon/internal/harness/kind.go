// Package harness is the coding-agent CLI integration seam: bounded discovery
// probes, honest capability projection, supervised stdio sessions, native
// config bindings, and switch-target knowledge. Each supported CLI lives in
// internal/harness/adapters/<kind> and registers through internal/harness/registry.
package harness

// Kind identifies one supported coding-agent CLI family.
type Kind string

const (
	ClaudeCode  Kind = "claude_code"
	Codex       Kind = "codex"
	Omp         Kind = "omp"
	Pi          Kind = "pi"
	Omo         Kind = "omo"
	Opencode    Kind = "opencode"
	Dsh         Kind = "dsh"
	Antigravity Kind = "antigravity"
	// Copilot is declared by the wire contract's HarnessKind enum but has no daemon
	// adapter yet: discovery and dispatch stay fail-closed until Goal 0031.
	Copilot Kind = "copilot"
)
