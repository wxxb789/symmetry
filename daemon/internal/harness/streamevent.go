package harness

import "strings"

// StreamEventKind classifies one native provider stream frame.
type StreamEventKind uint8

const (
	// StreamEventNone is a recognized frame with no supervised-run state change.
	StreamEventNone StreamEventKind = iota
	// StreamEventSessionStarted carries the frame that binds the native session.
	StreamEventSessionStarted
	// StreamEventTurnStarted opens the native turn window for a bound session.
	StreamEventTurnStarted
	// StreamEventItem is one tool/message item observed inside an open turn.
	StreamEventItem
	// StreamEventTurnFailed reports the provider failed the turn.
	StreamEventTurnFailed
	// StreamEventTurnCompleted reports the provider finished the turn.
	StreamEventTurnCompleted
	// StreamEventResult reports a terminal result frame with an explicit verdict.
	StreamEventResult
)

// StreamEvent is one adapter-decoded native provider frame. Adapters translate
// their own wire shapes into this vocabulary; the supervised run bridge owns the
// turn state machine, so no caller outside internal/harness names a CLI.
type StreamEvent struct {
	Kind StreamEventKind
	// SessionID is the frame's native session correlation value.
	SessionID string
	// OpenTurn reports that the frame also proves the native turn window opened.
	OpenTurn bool
	// SessionRequired reports that a frame carrying tool evidence without a
	// session correlation invalidates turn completeness.
	SessionRequired bool
	// SeedSHA256 is the frame's optional canonical-seed digest attestation.
	SeedSHA256 string
	// HasSeedSHA256 reports whether the frame carried that attestation.
	HasSeedSHA256 bool
	// ReplyText is human-visible assistant text carried by the frame.
	ReplyText string
	// ToolNames are invoked tool names observed in the frame.
	ToolNames []string
	// UnknownToolEffect reports tool evidence the adapter cannot bound.
	UnknownToolEffect bool
	// ToolUse reports the frame carries a tool-use content block at all.
	ToolUse bool
	// HasUsage reports the frame carries the provider's turn usage object.
	HasUsage bool
	// Succeeded reports the result frame's own success classification.
	Succeeded bool
}

// SeedAttestation reads an optional `seed_sha256` attestation from a provider
// frame. Only a present, non-blank string counts; absent fields stay absent.
func SeedAttestation(raw map[string]any) (string, bool) {
	sha, ok := raw["seed_sha256"].(string)
	sha = strings.TrimSpace(sha)
	if !ok || sha == "" {
		return "", false
	}
	return sha, true
}

var knownMutatingTools = map[string]struct{}{
	"edit": {}, "write": {}, "apply_patch": {}, "bash": {}, "shell": {},
	"sh": {}, "pwsh": {}, "powershell": {}, "cmd": {},
	"ast_edit": {}, "delete": {}, "rm": {}, "mv": {}, "create_file": {},
	"write_file": {}, "run_command": {}, "exec": {}, "patch": {},
}

var knownReadOnlyTools = map[string]struct{}{
	"read": {}, "read_file": {}, "glob": {}, "grep": {}, "find": {},
	"ls": {}, "list_dir": {}, "search": {}, "web_search": {}, "web_fetch": {},
	"lsp": {}, "ast_grep": {}, "recall": {}, "reflect": {}, "todo": {},
}

// ClassifyToolName reports whether a provider tool name is known-mutating and
// whether its effect is unknown to the daemon's bounded vocabulary. Unrecognized
// tools are never assumed read-only.
func ClassifyToolName(name string) (mutating, unknown bool) {
	lower := strings.ToLower(strings.TrimSpace(name))
	if _, ok := knownMutatingTools[lower]; ok {
		return true, false
	}
	if _, ok := knownReadOnlyTools[lower]; ok {
		return false, false
	}
	return false, true
}
