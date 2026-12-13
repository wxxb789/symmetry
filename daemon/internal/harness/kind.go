// Package harness discovers installed coding-agent CLIs and projects their
// honest capability matrix without hashing executable bytes.
package harness

import "slices"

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

var kindOrder = []Kind{
	ClaudeCode,
	Codex,
	Omp,
	Pi,
	Omo,
	Opencode,
	Dsh,
	Antigravity,
}

// Kinds returns the discovery order for every supported CLI family.
func Kinds() []Kind {
	return append([]Kind(nil), kindOrder...)
}

// Valid reports whether kind is a supported CLI family.
func (kind Kind) Valid() bool {
	return slices.Contains(kindOrder, kind)
}

// Executable returns the PATH name the CLI installs.
func (kind Kind) Executable() string {
	switch kind {
	case ClaudeCode:
		return "claude"
	case Codex:
		return "codex"
	case Omp:
		return "omp"
	case Pi:
		return "pi"
	case Omo:
		return "omo"
	case Opencode:
		return "opencode"
	case Dsh:
		return "dsh"
	case Antigravity:
		return "agy"
	case Copilot:
		return "copilot"
	}
	return ""
}

// ModelProbeArgs returns the read-only argv of a documented listing command.
// An empty result means the CLI publishes no documented listing surface, and
// discovery must report "not_advertised" rather than scraping `--help`, whose
// option examples are not inventory.
func (kind Kind) ModelProbeArgs() []string {
	switch kind {
	case Opencode:
		return []string{"models"}
	}
	return nil
}

// declaredCapabilities is each adapter's design-target matrix. It is a claim,
// never a discovery result: Discover only verifies executable availability and
// version identity, and downgrades native_mid_turn until a turn receipt proves it.
func (kind Kind) declaredCapabilities() Capabilities {
	base := Capabilities{
		StreamEvents:        true,
		Cancel:              true,
		SteerMode:           SteerNextTurn,
		Resume:              true,
		ReadonlyEnforcement: ReadonlyToolFlag,
		UsageReporting:      UsageUnknown,
	}
	switch kind {
	case ClaudeCode, Pi, Omo, Opencode, Antigravity:
		return base
	case Codex:
		base.SteerMode = SteerNativeMidTurn
		base.ReadonlyEnforcement = ReadonlyOSSandbox
		return base
	case Omp:
		base.SteerMode = SteerNativeMidTurn
		return base
	case Dsh:
		base.SteerMode = SteerUnsupported
		base.Resume = false
		return base
	}
	return Capabilities{SteerMode: SteerUnsupported, ReadonlyEnforcement: ReadonlyNone, UsageReporting: UsageUnknown}
}
