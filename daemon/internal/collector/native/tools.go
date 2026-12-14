package native

import (
	"encoding/json"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

const (
	MaxPendingTools   = 256
	maxToolTargets    = 32
	initialToolLedger = 8
)

// ToolCallInfo is the in-memory resolved tool-call record extracted from the
// current delta or reconstructed by a bounded read of the call record.
type ToolCallInfo struct {
	Name     string
	Class    collector.ToolClass
	Targets  []collector.ToolTarget
	Overflow bool
}

// TargetPaths returns the path of each target.
func TargetPaths(targets []collector.ToolTarget) []string {
	if len(targets) == 0 {
		return nil
	}
	paths := make([]string, len(targets))
	for i, target := range targets {
		paths[i] = target.Path
	}
	return paths
}

// pendingToolRef is the ONLY per-call state persisted in durable cursor
// continuation: opaque hashed call key, native tool class, target overflow
// flag, source byte offset, and the SHA-256 fingerprint of the captured call
// record line. Reconstruction MUST authenticate the reread record bytes against
// RecordSHA256 so an in-place mutation cannot forge targets or class.
type pendingToolRef struct {
	Class        collector.ToolClass `json:"c"`
	Offset       int64               `json:"o"`
	RecordSHA256 string              `json:"h"`
	Overflow     bool                `json:"ov,omitempty"`
}

// ToolLedger tracks outstanding (uncompleted) tool calls across delta
// boundaries. Completed calls are consumed when their final result is observed,
// so completed calls never evict older still-pending calls. Overflow and failed
// reconstructions are counted in LostEvents so decoders surface them through
// ParseDelta.Unsupported (and Engine OnError) instead of dropping silently.
type ToolLedger struct {
	Pending  map[string]pendingToolRef `json:"p,omitempty"`
	Order    []string                  `json:"o,omitempty"`
	Overflow bool                      `json:"ov,omitempty"`
	live     map[string]ToolCallInfo
	lost     int
}

// NewToolLedger restores a ledger from durable continuation state.
func NewToolLedger(ledger *ToolLedger) *ToolLedger {
	if ledger == nil {
		return &ToolLedger{
			Pending: make(map[string]pendingToolRef, initialToolLedger),
			live:    make(map[string]ToolCallInfo, initialToolLedger),
		}
	}
	if ledger.Pending == nil {
		ledger.Pending = make(map[string]pendingToolRef, initialToolLedger)
	}
	ledger.live = make(map[string]ToolCallInfo, initialToolLedger)
	return ledger
}

// OpaqueKey returns a stable truncated digest for an untrusted native identity.
func OpaqueKey(kind, raw string) string {
	if raw == "" {
		return ""
	}
	h := sha256Hex(kind + "\x00" + raw)
	return h[:24]
}

// LineSHA256 returns the hex SHA-256 of one native record line.
func LineSHA256(line []byte) string {
	return sha256Bytes(line)
}

// Record stores one pending call keyed by its native call id.
func (l *ToolLedger) Record(callID string, record collector.Record, info ToolCallInfo) {
	if l == nil || callID == "" {
		return
	}
	key := OpaqueKey("call", callID)
	l.live[key] = info
	if _, exists := l.Pending[key]; !exists {
		l.Order = append(l.Order, key)
	}
	l.Pending[key] = pendingToolRef{
		Class:        info.Class,
		Offset:       record.Offset,
		RecordSHA256: LineSHA256(record.Line),
		Overflow:     info.Overflow,
	}
	for len(l.Order) > MaxPendingTools {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Pending, oldest)
		delete(l.live, oldest)
		l.Overflow = true
		l.lost++
	}
}

// Has reports whether callID is a known pending or live call.
func (l *ToolLedger) Has(callID string) bool {
	if l == nil || callID == "" {
		return false
	}
	key := OpaqueKey("call", callID)
	if _, ok := l.live[key]; ok {
		return true
	}
	_, ok := l.Pending[key]
	return ok
}

// Resolve looks up callID in the pending ledger. If the call originated in an
// earlier delta, reconstruct decodes the single source record at ref.Offset
// AFTER verifying its SHA-256 fingerprint matches ref.RecordSHA256. On missing
// or mismatched call records, resolve fails closed (ToolClassOther, no targets,
// Overflow=true) and increments LostCount so the loss is surfaced explicitly.
func (l *ToolLedger) Resolve(
	callID string,
	consume bool,
	sourcePath string,
	expectedFileID string,
	reconstruct func(line []byte, callID string) (ToolCallInfo, bool),
) (ToolCallInfo, bool) {
	if l == nil || callID == "" {
		return ToolCallInfo{}, false
	}
	key := OpaqueKey("call", callID)
	info, inLive := l.live[key]
	ref, inPending := l.Pending[key]
	if !inLive && !inPending {
		if l.Overflow {
			l.lost++
		}
		return ToolCallInfo{}, false
	}
	if !inLive {
		reconstructed := false
		info = ToolCallInfo{
			Class:    collector.ToolClassOther,
			Overflow: true,
		}
		if reconstruct != nil && sourcePath != "" && ref.Offset >= 0 && ref.RecordSHA256 != "" {
			line, err := ReadRecordAt(sourcePath, ref.Offset, expectedFileID)
			if err == nil {
				if LineSHA256(line) == ref.RecordSHA256 {
					if recovered, ok := reconstruct(line, callID); ok && recovered.Class == ref.Class {
						recovered.Overflow = ref.Overflow || recovered.Overflow
						info = recovered
						reconstructed = true
					}
				}
			}
		}
		if !reconstructed {
			l.lost++
		}
	}
	if consume {
		delete(l.live, key)
		delete(l.Pending, key)
		for i, entry := range l.Order {
			if entry == key {
				l.Order = append(l.Order[:i], l.Order[i+1:]...)
				break
			}
		}
	}
	return info, true
}

// LostCount reports bounded lost events observed by this ledger instance.
func (l *ToolLedger) LostCount() int {
	if l == nil {
		return 0
	}
	return l.lost
}

// TargetExtraction holds the statically extracted targets from a built-in file
// tool's arguments. Overflow is true when more than MaxToolTargets paths are
// present OR when any target field has a malformed/non-string type so ad-hoc
// scope fails closed instead of silently dropping unverified paths.
type TargetExtraction struct {
	Targets  []collector.ToolTarget
	Overflow bool
}

// ExtractTargets extracts path operands from a generic tool argument object.
func ExtractTargets(input json.RawMessage, allowMissing bool) TargetExtraction {
	object, ok := DecodeObject(input)
	if !ok {
		return TargetExtraction{}
	}
	var targets []collector.ToolTarget
	var overflow bool
	for _, key := range []string{
		"file_path", "filePath", "path", "notebook_path", "notebookPath",
		"file", "target_file", "targetFile", "filepath",
	} {
		raw := FieldRaw(object, key)
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			overflow = true
			continue
		}
		if strings.TrimSpace(value) == "" {
			overflow = true
			continue
		}
		targets = append(targets, collector.ToolTarget{Path: value, AllowMissing: allowMissing})
	}
	for _, key := range []string{"files", "paths", "file_paths"} {
		raw := FieldRaw(object, key)
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var many []json.RawMessage
		if json.Unmarshal(raw, &many) == nil {
			for _, elem := range many {
				var value string
				if json.Unmarshal(elem, &value) != nil || strings.TrimSpace(value) == "" {
					overflow = true
					continue
				}
				targets = append(targets, collector.ToolTarget{Path: value, AllowMissing: allowMissing})
			}
			continue
		}
		var one string
		if json.Unmarshal(raw, &one) == nil {
			if strings.TrimSpace(one) == "" {
				overflow = true
			} else {
				targets = append(targets, collector.ToolTarget{Path: one, AllowMissing: allowMissing})
			}
			continue
		}
		overflow = true
	}
	if len(targets) > maxToolTargets {
		overflow = true
		targets = targets[:maxToolTargets]
	}
	return TargetExtraction{Targets: targets, Overflow: overflow}
}

// ExtractApplyPatchTargets extracts every file path referenced by a patch
// document with per-operand missing-leaf permission:
//   - `*** Add File:` and `*** Move to:` are creation-capable (AllowMissing: true)
//   - `*** Update File:` and `*** Delete File:` require an existing target (AllowMissing: false)
//
// Any missing envelope (`*** Begin Patch` / `*** End Patch`), unknown `*** `
// file header, empty/malformed header, missing target, or overflow fails
// closed. Never falls back to generic path extraction.
func ExtractApplyPatchTargets(input json.RawMessage) TargetExtraction {
	text, ok := extractPatchDocumentText(input)
	if !ok {
		return TargetExtraction{Overflow: true}
	}
	return ParseApplyPatchDocument(text)
}

// extractPatchDocumentText extracts the single canonical patch text from a JSON
// string or a JSON object containing ONLY one recognized patch text field
// ("input", "patch", or "diff") with no competing/unknown keys.
func extractPatchDocumentText(input json.RawMessage) (string, bool) {
	if len(input) == 0 {
		return "", false
	}
	var text string
	if json.Unmarshal(input, &text) == nil {
		return text, strings.TrimSpace(text) != ""
	}
	object, ok := DecodeObject(input)
	if !ok || len(object) == 0 {
		return "", false
	}
	var found string
	foundCount := 0
	for key, raw := range object {
		switch key {
		case "input", "patch", "diff":
			var v string
			if json.Unmarshal(raw, &v) != nil || strings.TrimSpace(v) == "" {
				return "", false
			}
			found = v
			foundCount++
		default:
			// Reject any extra/competing key (e.g., a decoy "path"/"file_path"
			// or competing payload field) so classification and parsing can
			// never disagree on operands.
			return "", false
		}
	}
	if foundCount != 1 {
		return "", false
	}
	return found, true
}

// ParseApplyPatchDocument performs an exhaustive parse of an apply_patch
// document: it requires `*** Begin Patch` and `*** End Patch`, rejects any
// unknown `*** ` directive, enforces per-operand missing-leaf permission, and
// fails closed if zero targets are found or the target cap is exceeded.
func ParseApplyPatchDocument(text string) TargetExtraction {
	type headerSpec struct {
		prefix       string
		allowMissing bool
	}
	headers := []headerSpec{
		{prefix: "*** Add File:", allowMissing: true},
		{prefix: "*** Move to:", allowMissing: true},
		{prefix: "*** Update File:", allowMissing: false},
		{prefix: "*** Delete File:", allowMissing: false},
	}
	var targets []collector.ToolTarget
	inPatch := false
	sawBegin := false
	sawEnd := false
	for _, rawLine := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if !inPatch {
			if trimmed == "" {
				continue
			}
			if trimmed == "*** Begin Patch" && !sawBegin {
				inPatch = true
				sawBegin = true
				continue
			}
			return TargetExtraction{Overflow: true}
		}
		if trimmed == "*** End Patch" {
			inPatch = false
			sawEnd = true
			continue
		}
		if trimmed == "*** End of File" {
			continue
		}
		if strings.HasPrefix(trimmed, "*** ") {
			matched := false
			for _, spec := range headers {
				if rest, ok := strings.CutPrefix(trimmed, spec.prefix); ok {
					p := strings.TrimSpace(rest)
					if p == "" {
						return TargetExtraction{Overflow: true}
					}
					targets = append(targets, collector.ToolTarget{
						Path:         p,
						AllowMissing: spec.allowMissing,
					})
					matched = true
					break
				}
			}
			if !matched {
				return TargetExtraction{Overflow: true}
			}
		}
	}
	if !sawBegin || !sawEnd || inPatch || len(targets) == 0 {
		return TargetExtraction{Overflow: true}
	}
	if len(targets) > maxToolTargets {
		return TargetExtraction{Targets: targets[:maxToolTargets], Overflow: true}
	}
	return TargetExtraction{Targets: targets}
}

// ExtractToolTargets dispatches apply_patch documents to the exhaustive patch
// parser and every other tool to generic path extraction.
func ExtractToolTargets(name string, input json.RawMessage, allowMissing bool) TargetExtraction {
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		return ExtractApplyPatchTargets(input)
	}
	return ExtractTargets(input, allowMissing)
}

// HasCommandArgument reports whether a structured argument value carries a
// command field, which makes the invocation shell semantics regardless of the
// provider's tool spelling.
func HasCommandArgument(structured json.RawMessage) bool {
	object, ok := DecodeObject(structured)
	if !ok {
		return false
	}
	for _, key := range []string{"command", "cmd", "script", "shell_command"} {
		if len(FieldRaw(object, key)) > 0 {
			return true
		}
	}
	return false
}

// HasMCPMetadata reports explicit MCP/external-server fields on a tool call.
func HasMCPMetadata(object JSONObject) bool {
	if object == nil {
		return false
	}
	for _, key := range []string{"server", "server_name", "serverName", "mcp_server", "mcpServer"} {
		if FieldString(object, key) != "" {
			return true
		}
	}
	return false
}

// IsMCPToolName reports the documented MCP tool-name prefixes.
func IsMCPToolName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(lower, "mcp__") || strings.HasPrefix(lower, "mcp_") ||
		strings.HasPrefix(lower, "mcp.") || strings.HasPrefix(lower, "mcp:")
}

// NameIn reports whether name is a member of set.
func NameIn(name string, set map[string]struct{}) bool {
	_, ok := set[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// SetOf builds a case-insensitive tool-name set.
func SetOf(names ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[strings.ToLower(name)] = struct{}{}
	}
	return set
}
