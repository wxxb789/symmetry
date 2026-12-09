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

type messageLedger struct {
	Values map[string]string `json:"v,omitempty"`
	Order  []string          `json:"o,omitempty"`
}

func newMessageLedger(ledger *messageLedger) *messageLedger {
	if ledger == nil {
		return &messageLedger{Values: make(map[string]string, 16)}
	}
	if ledger.Values == nil {
		ledger.Values = make(map[string]string, 16)
	}
	return ledger
}

func (l *messageLedger) get(key string) (string, bool) {
	if l == nil || key == "" {
		return "", false
	}
	value, ok := l.Values[key]
	return value, ok
}

func (l *messageLedger) put(key, value string) {
	if key == "" {
		return
	}
	if _, exists := l.Values[key]; !exists {
		l.Order = append(l.Order, key)
	}
	l.Values[key] = value
	for len(l.Order) > maxMessageLedger {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Values, oldest)
	}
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

	// Pre-scan the delta to see which turn+role+content hashes appear as
	// canonical response_item messages, so event_msg mirrors with unequal
	// timestamps or either arrival order never duplicate a canonical message.
	// Canonical messages themselves are NEVER deduplicated against each other by
	// clock; only distinct representations (event_msg <-> response_item) within
	// the same turn scope correlate via hashed (turnScope, role, contentHash).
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
				IsImportedSeed: foreign,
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
				// Dedup only against an already-emitted event_msg mirror in the
				// same turn scope, never against another distinct canonical message.
				pairKey := codexMirrorKey(turnKey, role, text)
				if source, seen := messages.get(pairKey); seen && source == "event" {
					messages.put(pairKey, "canonical")
					continue
				}
				messages.put(pairKey, "canonical")
				resolved, ok := roleOf(role)
				if !ok {
					continue
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:  entryID,
					Role:           resolved,
					Model:          model,
					Content:        text,
					IsImportedSeed: foreign,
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
				extracted := extractToolTargets(name, structured)
				class := codexToolClass(payloadType, name, payload, structured)
				allowMissing := class == collector.ToolClassFile && nameIn(name, codexWriteTools)
				tools.record(callID, record.Offset, toolCallInfo{
					Name:         name,
					Class:        class,
					Paths:        extracted.Paths,
					Overflow:     extracted.Overflow,
					AllowMissing: allowMissing,
				})
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:      callID,
					Role:               collector.RoleToolCall,
					Model:              model,
					ToolName:           name,
					ToolClass:          class,
					StructuredPayload:  structured,
					FilesTouched:       extracted.Paths,
					ToolTargets:        extracted.Paths,
					TargetOverflow:     extracted.Overflow,
					AllowMissingTarget: allowMissing,
					IsImportedSeed:     foreign,
					OccurredAt:         occurredAt,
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
					NativeEntryID:      codexResultEntryID(entryID, callID),
					ParentEntryID:      callID,
					Role:               collector.RoleToolResult,
					ToolName:           info.Name,
					ToolClass:          class,
					Content:            content,
					StructuredPayload:  structuredOut,
					FilesTouched:       info.Paths,
					ToolTargets:        info.Paths,
					TargetOverflow:     info.Overflow,
					AllowMissingTarget: info.AllowMissing,
					IsImportedSeed:     foreign,
					OccurredAt:         occurredAt,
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
			if source, seen := messages.get(pairKey); seen && source == "canonical" {
				// Already emitted from the canonical response_item representation;
				// consume the mirror mark so a genuinely repeated second message
				// later in the same turn is not dropped.
				messages.put(pairKey, "matched")
				continue
			}
			messages.put(pairKey, "event")
			resolved, ok := roleOf(role)
			if !ok {
				continue
			}
			drafts = append(drafts, collector.TurnDraft{
				Role:           resolved,
				Model:          model,
				Content:        text,
				IsImportedSeed: foreign,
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
	}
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
	extracted := extractToolTargets(name, structured)
	class := codexToolClass(payloadType, name, payload, structured)
	return toolCallInfo{
		Name:         name,
		Class:        class,
		Paths:        extracted.Paths,
		Overflow:     extracted.Overflow,
		AllowMissing: class == collector.ToolClassFile && nameIn(name, codexWriteTools),
	}, true
}

// codexToolClass checks native payload type, shell evidence, and MCP evidence
// BEFORE the file-tool name allowlist so shell/MCP invocations can never pass
// as built-in file tools.
func codexToolClass(payloadType, name string, payload jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case payloadType == "local_shell_call":
		return collector.ToolClassShell
	case hasMCPMetadata(payload), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, codexShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case nameIn(name, codexFileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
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
