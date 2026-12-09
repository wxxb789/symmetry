package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

var (
	codexFileTools = setOf("apply_patch", "read_file", "write_file", "edit_file", "list_dir",
		"grep_files", "view_image", "create_file", "view")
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

// codexContinuation carries the poll-order-sensitive state across scans: the
// chosen authoritative representation per native turn, pending call ids, the
// owning session, and the active model.
type codexContinuation struct {
	Tools      *toolLedger    `json:"tools,omitempty"`
	OwnSession string         `json:"own_session,omitempty"`
	Foreign    bool           `json:"foreign,omitempty"`
	Model      string         `json:"model,omitempty"`
	Scope      string         `json:"scope,omitempty"`
	Scopes     *messageLedger `json:"scopes,omitempty"`
}

type messageLedger struct {
	Values map[string]string `json:"values,omitempty"`
	Order  []string          `json:"order,omitempty"`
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
	if l == nil {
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
	scopes := newMessageLedger(saved.Scopes)
	drafts := make([]collector.TurnDraft, 0, len(records))
	ownSessionID := saved.OwnSession
	foreign := saved.Foreign
	model := saved.Model
	scope := saved.Scope
	lastTime := session.StartedAt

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
		if session.StartedAt.IsZero() {
			session.StartedAt = occurredAt
		}
		switch fieldString(object, "type") {
		case "session_meta":
			payload := nested(object, "payload")
			if id := fieldString(payload, "id"); id != "" {
				if ownSessionID == "" {
					ownSessionID = id
				}
				foreign = ownSessionID != id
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
			}
			scope = firstNonEmpty(fieldString(payload, "turn_id"), fieldString(payload, "id"), scope)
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
				if _, seen := scopes.get(messageScope(scope, occurredAt, role)); seen {
					continue
				}
				scopes.put(messageScope(scope, occurredAt, role), "canonical")
				if entryID != "" {
					scopes.put("entry:"+entryID, "canonical")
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
					IsImportedSeed: foreign,
					OccurredAt:     occurredAt,
				})
			case "function_call", "custom_tool_call", "local_shell_call":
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
				paths := toolPaths(structured)
				tools.put(callID, toolMeta{Name: name, Paths: paths})
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					ToolClass:         codexToolClass(fieldString(payload, "type"), name, structured),
					StructuredPayload: structured,
					FilesTouched:      paths,
					ToolTargets:       paths,
					IsImportedSeed:    foreign,
					OccurredAt:        occurredAt,
				})
			case "function_call_output", "custom_tool_call_output":
				callID := fieldString(payload, "call_id")
				info := tools.get(callID)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:  resultEntryID(entryID, callID),
					ParentEntryID:  callID,
					Role:           collector.RoleToolResult,
					ToolName:       info.Name,
					ToolClass:      codexToolClass("", info.Name, nil),
					Content:        responseOutputText(fieldRaw(payload, "output")),
					FilesTouched:   info.Paths,
					ToolTargets:    info.Paths,
					IsImportedSeed: foreign,
					OccurredAt:     occurredAt,
				})
			}
		case "event_msg":
			payload := nested(object, "payload")
			if payload == nil {
				continue
			}
			var role string
			switch fieldString(payload, "type") {
			case "user_message":
				role = "user"
			case "agent_message":
				role = "assistant"
			default:
				continue
			}
			text := fieldString(payload, "message")
			if strings.TrimSpace(text) == "" {
				text = contentText(fieldRaw(payload, "content"))
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			key := messageScope(scope, occurredAt, role)
			if _, seen := scopes.get(key); seen {
				continue
			}
			scopes.put(key, "event")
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
			Tools: tools, OwnSession: ownSessionID, Foreign: foreign,
			Model: model, Scope: scope, Scopes: scopes,
		},
	}
}

// messageScope is the native message identity shared by the event and canonical
// representations of one message: they are written with the same timestamp.
// Distinct prompts have distinct timestamps, so repeated "continue" prompts are
// not collapsed; the turn id is the fallback when a record has no timestamp.
func messageScope(scope string, occurredAt time.Time, role string) string {
	key := occurredAt.UTC().Format(time.RFC3339Nano)
	if occurredAt.IsZero() {
		key = scope
	}
	return key + "\x00" + role
}

func codexToolClass(payloadType, name string, structured json.RawMessage) collector.ToolClass {
	switch {
	case payloadType == "local_shell_call":
		return collector.ToolClassShell
	case nameIn(name, codexFileTools):
		return collector.ToolClassFile
	case nameIn(name, codexShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case isMCPToolName(name):
		return collector.ToolClassMCP
	default:
		return collector.ToolClassOther
	}
}

func responseOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	if value := contentText(raw); value != "" {
		return value
	}
	return string(raw)
}
