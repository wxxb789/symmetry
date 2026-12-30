// Package harness is the coding-agent CLI integration seam: bounded discovery
// probes, honest capability projection, turn launch planning (trusted executable
// resolution, read-only enforcement, seed binding, stream decoding), native
// config bindings, and switch-target knowledge. It never starts a turn process:
// internal/supervise owns every process tree. Each supported CLI lives in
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
	// Copilot is the GitHub Copilot CLI (`copilot`).
	Copilot Kind = "copilot"
)
