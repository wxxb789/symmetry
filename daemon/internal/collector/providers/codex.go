package providers

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	codexFileTools = setOf("apply_patch", "read_file", "write_file", "edit_file", "list_dir",
		"grep_files", "view_image", "create_file", "view")
	codexWriteTools = setOf("apply_patch", "write_file", "edit_file", "create_file")
	codexShellTools = setOf("shell", "exec_command", "shell_command", "local_shell", "container.exec",
		"shell_interact", "write_stdin")
)

type Codex struct{}

func (Codex) Kind() string { return "codex" }

func (Codex) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return walkSources(ctx, "codex", roots, func(path string, head []byte) discovered {
		object, ok := decodeObject(head)
		if !ok || fieldString(object, "type") != "session_meta" {
			return discovered{}
		}
		payload := nested(object, "payload")
		id := firstNonEmpty(fieldString(payload, "id"), fieldString(payload, "session_id"), fallbackSessionID(path))
		return discovered{
			NativeID:  id,
			CWD:       fieldString(payload, "cwd"),
			GitBranch: fieldString(nested(payload, "git"), "branch"),
			OK:        id != "",
		}
	})
}

func (Codex) ParseIncremental(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) (collector.ParseDelta, error) {
	return parseJSONLSource(ctx, ref, cursor, decodeCodex)
}

// codexContinuation persists ONLY bounded, opaque non-secret continuation
// state: hashed pending call keys + offsets, hashed own-session/turn markers,
// and byte offset of the last turn_context model record. Raw model names, tool
// names, targets, or message text are never persisted in continuation state.
type codexContinuation struct {
	Tools          *toolLedger    `json:"t,omitempty"`
	OwnSessionKey  string         `json:"os,omitempty"`
	Foreign        bool           `json:"f,omitempty"`
	ModelOffset    int64          `json:"mo,omitempty"`
	HasModelOffset bool           `json:"hm,omitempty"`
	TurnKey        string         `json:"tk,omitempty"`
	TurnSeq        int            `json:"ts,omitempty"`
	Messages       *messageLedger `json:"m,omitempty"`
}

// messageCounter tracks unpaired canonical/event message counts per opaque
// (turnScope, role, contentHash) key. Positive Canonical means canonical
// response_item messages have been emitted awaiting their event_msg mirrors;
// positive Event means an event_msg fallback was emitted awaiting a matching
// canonical response_item. Because counts are integer balances rather than a
// single boolean slot, N identical canonical messages + N identical mirrors
// cancel pairwise cleanly (producing N turns, not N+1).
type messageCounter struct {
	Canonical int `json:"c,omitempty"`
	Event     int `json:"e,omitempty"`
}

type messageLedger struct {
	Values map[string]messageCounter `json:"v,omitempty"`
	Order  []string                  `json:"o,omitempty"`
}

func newMessageLedger(ledger *messageLedger) *messageLedger {
	if ledger == nil {
		return &messageLedger{Values: make(map[string]messageCounter, 16)}
	}
	if ledger.Values == nil {
		ledger.Values = make(map[string]messageCounter, 16)
	}
	return ledger
}

func (l *messageLedger) touch(key string) {
	if _, exists := l.Values[key]; !exists {
		l.Order = append(l.Order, key)
	}
}

func (l *messageLedger) trim() {
	for len(l.Order) > maxMessageLedger {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Values, oldest)
	}
}

// recordCanonical accounts for one canonical response_item message. If an
// earlier delta already emitted an unmatched event_msg fallback for the same
// key, it consumes one pending Event credit and returns suppressed=true;
// otherwise it increments Canonical credit for a future event_msg mirror.
func (l *messageLedger) recordCanonical(key string) (suppressed bool) {
	if l == nil || key == "" {
		return false
	}
	l.touch(key)
	cnt := l.Values[key]
	if cnt.Event > 0 {
		cnt.Event--
		l.Values[key] = cnt
		l.trim()
		return true
	}
	cnt.Canonical++
	l.Values[key] = cnt
	l.trim()
	return false
}

// recordEvent accounts for one event_msg mirror. If an earlier canonical
// response_item emitted this key, it consumes one Canonical credit and returns
// suppressed=true; otherwise it increments Event credit.
func (l *messageLedger) recordEvent(key string) (suppressed bool) {
	if l == nil || key == "" {
		return false
	}
	l.touch(key)
	cnt := l.Values[key]
	if cnt.Canonical > 0 {
		cnt.Canonical--
		l.Values[key] = cnt
		l.trim()
		return true
	}
	cnt.Event++
	l.Values[key] = cnt
	l.trim()
	return false
}

func decodeCodex(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) parseOutput {
	session := newCollectedSession("codex", ref)
	saved := codexContinuation{}
	decodeContinuation(cursor, &saved)
	tools := newToolLedger(saved.Tools)
	messages := newMessageLedger(saved.Messages)
	drafts := make([]collector.TurnDraft, 0, len(records))
	ownSessionKey := saved.OwnSessionKey
	foreign := saved.Foreign
	modelOffset := saved.ModelOffset
	hasModelOffset := saved.HasModelOffset
	model := ""
	if hasModelOffset {
		model = reconstructCodexModel(ref.Path, modelOffset, cursor.FileID)
	}
	turnKey := saved.TurnKey
	turnSeq := saved.TurnSeq
	lastTime := session.StartedAt
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		lastTime = cursor.Session.StartedAt
	}

	// Pre-scan the current delta so when both an event_msg and its canonical
	// response_item appear in the same batch (even event-first), we suppress
	// the lower-fidelity event_msg and preserve the canonical response_item
	// (along with its NativeEntryID).
	canonicalInDelta := prescanCodexCanonical(records, turnKey, turnSeq)
	canonicalSeen := make(map[string]int)

	for _, record := range records {
		object, ok := decodeObject(record.Line)
		if !ok {
			continue
		}
		occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
		if occurredAt.IsZero() {
			occurredAt = lastTime
		} else {
			lastTime = occurredAt
		}
		switch fieldString(object, "type") {
		case "session_meta":
			payload := nested(object, "payload")
			if headerTime := timestampFromAny(fieldRaw(payload, "timestamp")); !headerTime.IsZero() && session.StartedAt.IsZero() && cursor.Session == nil {
				session.StartedAt = headerTime
			} else if session.StartedAt.IsZero() && cursor.Session == nil && !occurredAt.IsZero() {
				session.StartedAt = occurredAt
			}
			if id := fieldString(payload, "id"); id != "" {
				key := opaqueKey("session", id)
				if ownSessionKey == "" {
					ownSessionKey = key
				}
				foreign = ownSessionKey != key
			}
			if git := nested(payload, "git"); git != nil {
				if branch := fieldString(git, "branch"); branch != "" {
					session.GitBranch = branch
				}
			}
		case "turn_context":
			payload := nested(object, "payload")
			if value := fieldString(payload, "model"); value != "" {
				model = value
				modelOffset = record.Offset
				hasModelOffset = true
			}
			if tid := firstNonEmpty(fieldString(payload, "turn_id"), fieldString(payload, "id")); tid != "" {
				turnKey = opaqueKey("turn", tid)
			} else {
				turnSeq++
				turnKey = opaqueKey("turnseq", itoa(turnSeq))
			}
		case "compacted", "compaction":
			payload := nested(object, "payload")
			content := fieldString(payload, "message")
			if content == "" {
				content = fieldString(payload, "summary")
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:  fieldString(payload, "id"),
				Role:           collector.RoleCompaction,
				Content:        content,
				NativeSeedHint: foreign,
				OccurredAt:     occurredAt,
			})
		case "response_item":
			payload := nested(object, "payload")
			if payload == nil {
				continue
			}
			entryID := fieldString(payload, "id")
			switch fieldString(payload, "type") {
			case "message":
				role := fieldString(payload, "role")
				if role != "user" && role != "assistant" {
					continue
				}
				text := contentText(fieldRaw(payload, "content"))
				if strings.TrimSpace(text) == "" {
					continue
				}
				pairKey := codexMirrorKey(turnKey, role, text)
				canonicalSeen[pairKey]++
				if messages.recordCanonical(pairKey) {
					continue
				}
				resolved, ok := roleOf(role)
				if !ok {
					continue
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:  entryID,
					Role:           resolved,
					Model:          model,
					Content:        text,
					NativeSeedHint: foreign,
					OccurredAt:     occurredAt,
				})
			case "function_call", "custom_tool_call", "local_shell_call":
				payloadType := fieldString(payload, "type")
				name := fieldString(payload, "name")
				callID := fieldString(payload, "call_id")
				if callID == "" {
					callID = entryID
				}
				arguments := fieldRaw(payload, "arguments")
				if len(arguments) == 0 {
					arguments = fieldRaw(payload, "input")
				}
				structured := normalizeArguments(arguments)
				class := codexToolClass(payloadType, name, payload, structured)
				allowMissing := class == collector.ToolClassFile && nameIn(name, codexWriteTools)
				targetInput := structured
				if len(targetInput) == 0 && payloadType == "custom_tool_call" && strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
					targetInput = arguments
				}
				extracted := extractToolTargets(name, targetInput, allowMissing)
				tools.record(callID, record, toolCallInfo{
					Name:     name,
					Class:    class,
					Targets:  extracted.Targets,
					Overflow: extracted.Overflow,
				})
				contentText := ""
				if len(structured) == 0 {
					contentText, _ = decodeStructuredOrText(arguments)
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					ToolClass:         class,
					Content:           contentText,
					StructuredPayload: structured,
					FilesTouched:      targetPaths(extracted.Targets),
					ToolTargets:       extracted.Targets,
					TargetOverflow:    extracted.Overflow,
					NativeSeedHint:    foreign,
					OccurredAt:        occurredAt,
				})
			case "function_call_output", "custom_tool_call_output":
				callID := fieldString(payload, "call_id")
				info, resolved := tools.resolve(callID, true, ref.Path, cursor.FileID, reconstructCodexCall)
				class := collector.ToolClassOther
				if resolved {
					class = info.Class
				}
				content, structuredOut := decodeStructuredOrText(fieldRaw(payload, "output"))
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     codexResultEntryID(entryID, callID),
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          info.Name,
					ToolClass:         class,
					Content:           content,
					StructuredPayload: structuredOut,
					FilesTouched:      targetPaths(info.Targets),
					ToolTargets:       info.Targets,
					TargetOverflow:    info.Overflow,
					NativeSeedHint:    foreign,
					OccurredAt:        occurredAt,
				})
			}
		case "event_msg":
			payload := nested(object, "payload")
			if payload == nil {
				continue
			}
			switch fieldString(payload, "type") {
			case "task_started":
				if tid := fieldString(payload, "turn_id"); tid != "" {
					turnKey = opaqueKey("turn", tid)
				}
				continue
			case "user_message", "agent_message":
			default:
				continue
			}
			role := "user"
			if fieldString(payload, "type") == "agent_message" {
				role = "assistant"
			}
			text := fieldString(payload, "message")
			if strings.TrimSpace(text) == "" {
				text = contentText(fieldRaw(payload, "content"))
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			pairKey := codexMirrorKey(turnKey, role, text)
			// If a canonical response_item with the same key appears later in
			// this delta, drop the event_msg mirror so the canonical draft (with
			// NativeEntryID) is emitted instead.
			if canonicalInDelta[pairKey] > canonicalSeen[pairKey] {
				canonicalInDelta[pairKey]--
				continue
			}
			if messages.recordEvent(pairKey) {
				continue
			}
			resolved, ok := roleOf(role)
			if !ok {
				continue
			}
			drafts = append(drafts, collector.TurnDraft{
				Role:           resolved,
				Model:          model,
				Content:        text,
				NativeSeedHint: foreign,
				OccurredAt:     occurredAt,
			})
		}
	}
	return parseOutput{
		Session: session,
		Turns:   drafts,
		Continuation: codexContinuation{
			Tools:          tools,
			OwnSessionKey:  ownSessionKey,
			Foreign:        foreign,
			ModelOffset:    modelOffset,
			HasModelOffset: hasModelOffset,
			TurnKey:        turnKey,
			TurnSeq:        turnSeq,
			Messages:       messages,
		},
		Unsupported: tools.lostCount(),
	}
}

// prescanCodexCanonical counts canonical response_item messages per mirror key
// in the current delta so an event_msg that precedes its canonical item in the
// same delta is suppressed in favor of the higher-fidelity canonical item.
func prescanCodexCanonical(records []collector.Record, startTurnKey string, startTurnSeq int) map[string]int {
	counts := make(map[string]int)
	turnKey := startTurnKey
	turnSeq := startTurnSeq
	for _, record := range records {
		object, ok := decodeObject(record.Line)
		if !ok {
			continue
		}
		switch fieldString(object, "type") {
		case "turn_context":
			payload := nested(object, "payload")
			if tid := firstNonEmpty(fieldString(payload, "turn_id"), fieldString(payload, "id")); tid != "" {
				turnKey = opaqueKey("turn", tid)
			} else {
				turnSeq++
				turnKey = opaqueKey("turnseq", itoa(turnSeq))
			}
		case "event_msg":
			payload := nested(object, "payload")
			if payload != nil && fieldString(payload, "type") == "task_started" {
				if tid := fieldString(payload, "turn_id"); tid != "" {
					turnKey = opaqueKey("turn", tid)
				}
			}
		case "response_item":
			payload := nested(object, "payload")
			if payload == nil || fieldString(payload, "type") != "message" {
				continue
			}
			role := fieldString(payload, "role")
			if role != "user" && role != "assistant" {
				continue
			}
			text := contentText(fieldRaw(payload, "content"))
			if strings.TrimSpace(text) == "" {
				continue
			}
			counts[codexMirrorKey(turnKey, role, text)]++
		}
	}
	return counts
}
// codexMirrorKey returns an opaque hashed key scoped to the native turn id,
// role, and content digest so canonical response_item and event_msg mirrors
// correlate regardless of timestamp drift or arrival order without persisting
// raw text or collapsing separate messages across turns.
func codexMirrorKey(turnKey, role, text string) string {
	return opaqueKey("codex_msg", turnKey+"\x00"+role+"\x00"+strings.TrimSpace(text))
}

func reconstructCodexModel(path string, offset int64, expectedFileID string) string {
	if path == "" || offset < 0 {
		return ""
	}
	line, err := readRecordAt(path, offset, expectedFileID)
	if err != nil {
		return ""
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "turn_context" {
		return ""
	}
	return fieldString(nested(object, "payload"), "model")
}

func reconstructCodexCall(line []byte, callID string) (toolCallInfo, bool) {
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "response_item" {
		return toolCallInfo{}, false
	}
	payload := nested(object, "payload")
	if payload == nil {
		return toolCallInfo{}, false
	}
	payloadType := fieldString(payload, "type")
	if payloadType != "function_call" && payloadType != "custom_tool_call" && payloadType != "local_shell_call" {
		return toolCallInfo{}, false
	}
	id := fieldString(payload, "call_id")
	if id == "" {
		id = fieldString(payload, "id")
	}
	if id != callID {
		return toolCallInfo{}, false
	}
	name := fieldString(payload, "name")
	arguments := fieldRaw(payload, "arguments")
	if len(arguments) == 0 {
		arguments = fieldRaw(payload, "input")
	}
	structured := normalizeArguments(arguments)
	class := codexToolClass(payloadType, name, payload, structured)
	allowMissing := class == collector.ToolClassFile && nameIn(name, codexWriteTools)
	targetInput := structured
	if len(targetInput) == 0 && payloadType == "custom_tool_call" && strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		targetInput = arguments
	}
	extracted := extractToolTargets(name, targetInput, allowMissing)
	return toolCallInfo{
		Name:     name,
		Class:    class,
		Targets:  extracted.Targets,
		Overflow: extracted.Overflow,
	}, true
}

// codexToolClass checks native payload type, shell evidence, and MCP evidence
// BEFORE the file-tool name allowlist so shell/MCP invocations and arbitrary
// custom_tool_call invocations (except Codex's built-in apply_patch with
// valid patch input) can never pass as built-in file tools on bare name alone.
func codexToolClass(payloadType, name string, payload jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case payloadType == "local_shell_call":
		return collector.ToolClassShell
	case hasMCPMetadata(payload), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, codexShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case payloadType == "custom_tool_call":
		// Codex's custom_tool_call carries custom/freeform tools; only Codex's
		// built-in apply_patch with a recognized patch document is a bounded
		// file tool. All other custom_tool_call names fail closed as Other.
		if strings.EqualFold(strings.TrimSpace(name), "apply_patch") && codexHasPatchPayload(payload, structured) {
			return collector.ToolClassFile
		}
		return collector.ToolClassOther
	case nameIn(name, codexFileTools):
		if !codexFileSchemaValid(name, structured) {
			return collector.ToolClassOther
		}
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func codexHasPatchPayload(payload jsonObject, structured json.RawMessage) bool {
	var text string
	if object, ok := decodeObject(structured); ok {
		for _, key := range []string{"input", "patch", "diff"} {
			if v := fieldString(object, key); v != "" {
				text = v
				break
			}
		}
	}
	if text == "" && payload != nil {
		text = fieldString(payload, "input")
	}
	return strings.Contains(text, "*** Begin Patch")
}

// codexFileSchemaValid checks that a built-in function_call file tool uses a
// recognized structured schema whose keys do not include unknown extra path or
// command fields that target extraction could miss.
func codexFileSchemaValid(name string, structured json.RawMessage) bool {
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		return codexHasPatchPayload(nil, structured)
	}
	object, ok := decodeObject(structured)
	if !ok || len(object) == 0 {
		return false
	}
	for key := range object {
		switch key {
		case "file_path", "filePath", "path", "notebook_path", "notebookPath",
			"file", "target_file", "targetFile", "filepath",
			"files", "paths", "file_paths",
			"offset", "limit", "start_line", "end_line", "line", "lines",
			"content", "old_string", "new_string", "old_str", "new_str",
			"replace_all", "pattern", "query", "glob", "include", "exclude",
			"depth", "max_depth", "recursive", "encoding", "view_range",
			"indentation", "mode":
		default:
			return false
		}
	}
	return true
}
func codexResultEntryID(entryID, callID string) string {
	if entryID != "" {
		return entryID
	}
	if callID == "" {
		return ""
	}
	return callID + ":result"
}
