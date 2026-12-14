package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

var (
	fileTools  = native.SetOf("read", "write", "edit", "patch", "list", "glob", "grep", "view")
	writeTools = native.SetOf("write", "edit", "patch")
	shellTools = native.SetOf("bash", "shell", "exec", "run", "terminal")
)

// Collector returns the OpenCode transcript collector provider. JSONL snapshot
// transcripts and native SQLite session databases share one decoder and one
// engine-owned row ledger.
func Collector() collector.Provider { return Provider{} }

type Provider struct{}

func (Provider) Kind() string { return "opencode" }

func (Provider) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	jsonlRefs, jsonlErr := native.WalkSources(ctx, "opencode", roots, func(path string, head []byte) native.Discovered {
		object, ok := native.DecodeObject(head)
		if !ok {
			return native.Discovered{}
		}
		if object["createdAt"] != nil || native.FieldString(object, "type") == "session" ||
			native.FieldString(object, "sessionId") != "" {
			return native.Discovered{}
		}
		opencodeShape := object["time_created"] != nil || object["sessionID"] != nil ||
			object["session_id"] != nil || (object["id"] != nil && object["data"] != nil)
		genericShape := object["role"] != nil && object["content"] != nil && native.PathLooksLikeOpencode(path)
		if !opencodeShape && !genericShape {
			return native.Discovered{}
		}
		id := native.FirstNonEmpty(
			native.FieldString(object, "sessionID"),
			native.FieldString(object, "session_id"),
			native.FallbackSessionID(path),
		)
		return native.Discovered{
			NativeID: id,
			CWD: native.FirstNonEmpty(
				native.FieldString(object, "worktree"),
				native.FieldString(object, "cwd"),
				native.FieldString(object, "directory"),
			),
			OK: id != "",
		}
	})
	sqliteRefs, sqliteErr := discoverSQLite(ctx, roots)
	refs := make([]collector.SourceRef, 0, len(jsonlRefs)+len(sqliteRefs))
	refs = append(refs, jsonlRefs...)
	refs = append(refs, sqliteRefs...)
	sort.Slice(refs, func(i, j int) bool { return refs[i].SourceID < refs[j].SourceID })
	return refs, errors.Join(jsonlErr, sqliteErr)
}

func (Provider) ParseIncremental(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, budget *collector.PollBudget) (collector.ParseDelta, error) {
	if isSQLitePath(ref.Path) {
		return collector.DecodeSnapshotSource(ctx, ref, cursor, sqliteSource{}, decoder{})
	}
	return collector.DecodeSnapshotFile(ctx, ref, cursor, decoder{}, recordIdentity)
}

func recordIdentity(record collector.Record) (string, string, bool) {
	object, ok := native.DecodeObject(record.Line)
	if !ok {
		return "", "", false
	}
	id := native.FirstNonEmpty(native.FieldString(object, "id"), native.FieldString(object, "messageID"))
	if id == "" {
		return "", "", false
	}
	version := ""
	for _, key := range []string{"updated_at", "time_updated", "updated"} {
		if millis := native.FieldInt(object, key); millis > 0 {
			version = fmt.Sprintf("%013d", millis)
			break
		}
	}
	return id, version, true
}

type decoder struct{}

func (decoder) Kind() string { return "opencode" }

func (decoder) Open(ref collector.SourceRef, cursor collector.SourceCursor, _ bool) (collector.DecoderSession, error) {
	session := native.NewCollectedSession("opencode", ref)
	hasBaselineStart := cursor.Session != nil && !cursor.Session.StartedAt.IsZero()
	if hasBaselineStart {
		session.StartedAt = cursor.Session.StartedAt
	}
	return &sessionView{
		ref:              ref,
		session:          session,
		hasBaselineStart: hasBaselineStart,
	}, nil
}

type sessionView struct {
	ref              collector.SourceRef
	session          *collector.CollectedSession
	hasBaselineStart bool
}

func (s *sessionView) Decode(record collector.Record, _ collector.DecodeRecordContext) (collector.DecodeStep, error) {
	drafts := make([]collector.TurnDraft, 0, 1)
	object, ok := native.DecodeObject(record.Line)
	if ok {
		s.decodeObject(object, &drafts)
	}
	return collector.DecodeStep{Drafts: drafts}, nil
}

func (s *sessionView) decodeObject(object native.JSONObject, drafts *[]collector.TurnDraft) {
	entryID := native.FirstNonEmpty(native.FieldString(object, "id"), native.FieldString(object, "messageID"))
	parentID := native.FirstNonEmpty(native.FieldString(object, "parentID"), native.FieldString(object, "parent_id"))
	occurredAt := firstTime(
		native.TimestampFromAny(native.FieldRaw(object, "time_created")),
		native.TimestampFromAny(native.FieldRaw(object, "created")),
		native.TimestampFromAny(native.FieldRaw(object, "updated_at")),
		native.TimestampFromAny(native.FieldRaw(object, "timestamp")),
	)
	if !s.hasBaselineStart && !occurredAt.IsZero() {
		if s.session.StartedAt.IsZero() || occurredAt.Before(s.session.StartedAt) {
			s.session.StartedAt = occurredAt
		}
	}
	rowType := native.FieldString(object, "type")
	data := native.Nested(object, "data")
	if data != nil {
		*drafts = appendData(*drafts, data, rowType, entryID, parentID, occurredAt)
		return
	}
	role, valid := roleOf(native.FirstNonEmpty(native.FieldString(object, "role"), rowType))
	if !valid {
		return
	}
	text, structuredOut := native.DecodeStructuredOrText(native.FieldRaw(object, "content"))
	if text == "" && len(structuredOut) == 0 {
		text = native.FieldString(object, "text")
	}
	toolName := native.FirstNonEmpty(native.FieldString(object, "tool_name"), native.FieldString(object, "tool"))
	*drafts = append(*drafts, collector.TurnDraft{
		NativeEntryID:     entryID,
		ParentEntryID:     parentID,
		Role:              role,
		ToolName:          toolName,
		ToolClass:         toolClass(toolName, object, nil),
		Content:           text,
		StructuredPayload: structuredOut,
		OccurredAt:        occurredAt,
	})
}

type resultMeta struct {
	Status     string          `json:"status,omitempty"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	Structured json.RawMessage `json:"structured,omitempty"`
}

func appendData(
	drafts []collector.TurnDraft,
	data native.JSONObject,
	rowType, entryID, parentID string,
	occurredAt time.Time,
) []collector.TurnDraft {
	role := native.FirstNonEmpty(native.FieldString(data, "role"), rowType)
	model := native.FirstNonEmpty(native.FieldString(native.Nested(data, "model"), "id"), native.FieldString(data, "modelID"))
	switch role {
	case "user":
		text := native.FirstNonEmpty(native.FieldString(data, "text"), native.ContentText(native.FieldRaw(data, "content")))
		if strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          collector.RoleUser,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	case "assistant":
		blocks, ok := native.BlocksOf(native.FieldRaw(data, "content"))
		if !ok {
			text := native.FirstNonEmpty(native.FieldString(data, "text"), native.ContentText(native.FieldRaw(data, "content")))
			if strings.TrimSpace(text) != "" {
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID: entryID,
					ParentEntryID: parentID,
					Role:          collector.RoleAssistant,
					Model:         model,
					Content:       text,
					OccurredAt:    occurredAt,
				})
			}
			return drafts
		}
		var textParts []string
		for index, block := range blocks {
			switch native.FieldString(block, "type") {
			case "text":
				if value := native.FieldString(block, "text"); value != "" {
					textParts = append(textParts, value)
				}
			case "tool":
				callID := native.FirstNonEmpty(native.FieldString(block, "id"), entryID+":tool:"+native.Itoa(index))
				name := native.FieldString(block, "name")
				state := native.Nested(block, "state")
				structured := native.NormalizeArguments(native.FieldRaw(state, "input"))
				class := toolClass(name, block, structured)
				allowMissing := class == collector.ToolClassFile && native.NameIn(name, writeTools)
				extracted := native.ExtractToolTargets(name, structured, allowMissing)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					ParentEntryID:     entryID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          name,
					ToolClass:         class,
					StructuredPayload: structured,
					FilesTouched:      native.TargetPaths(extracted.Targets),
					ToolTargets:       extracted.Targets,
					TargetOverflow:    extracted.Overflow,
					OccurredAt:        occurredAt,
				})
				outputText, structuredResult := stateOutput(state)
				status := native.FieldString(state, "status")
				if outputText == "" && len(structuredResult) == 0 && status != "completed" && status != "error" {
					continue
				}
				meta := resultMeta{Status: status, Structured: structuredResult}
				resultPayload, _ := json.Marshal(meta)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID + ":result",
					ParentEntryID:     callID,
					Role:              collector.RoleToolResult,
					ToolName:          name,
					ToolClass:         class,
					Content:           outputText,
					StructuredPayload: resultPayload,
					FilesTouched:      native.TargetPaths(extracted.Targets),
					ToolTargets:       extracted.Targets,
					TargetOverflow:    extracted.Overflow,
					OccurredAt:        occurredAt,
				})
			}
		}
		if text := strings.Join(textParts, "\n"); strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          collector.RoleAssistant,
				Model:         model,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	case "compaction":
		content := native.FieldString(data, "summary")
		if strings.TrimSpace(content) == "" {
			return drafts
		}
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID: entryID,
			ParentEntryID: parentID,
			Role:          collector.RoleCompaction,
			Content:       content,
			OccurredAt:    occurredAt,
		})
	case "shell":
		command := native.FieldString(data, "command")
		callID := native.FirstNonEmpty(native.FieldString(data, "callID"), entryID+":call")
		name := "bash"
		if native.FieldString(data, "shellID") != "" {
			name = "shell"
			callID = native.FieldString(data, "shellID")
		}
		// Keep shell command purely in StructuredPayload so ScrubPayload scrubs
		// structured fields and assembly derives ContentText from the scrubbed
		// value (no separate raw Content projection).
		commandPayload, _ := json.Marshal(map[string]string{"command": command})
		drafts = append(drafts, collector.TurnDraft{
			NativeEntryID:     callID,
			ParentEntryID:     entryID,
			Role:              collector.RoleToolCall,
			ToolName:          name,
			ToolClass:         collector.ToolClassShell,
			StructuredPayload: commandPayload,
			OccurredAt:        occurredAt,
		})
		outputText, structuredOut := shellOutput(native.FieldRaw(data, "output"))
		if outputText != "" || len(structuredOut) > 0 || data["exit"] != nil {
			var exitPtr *int
			if data["exit"] != nil {
				exit := int(native.FieldInt(data, "exit"))
				exitPtr = &exit
			}
			resultPayload, _ := json.Marshal(resultMeta{ExitCode: exitPtr, Structured: structuredOut})
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:     callID + ":result",
				ParentEntryID:     callID,
				Role:              collector.RoleToolResult,
				ToolName:          name,
				ToolClass:         collector.ToolClassShell,
				Content:           outputText,
				StructuredPayload: resultPayload,
				OccurredAt:        occurredAt,
			})
		}
	case "system", "synthetic", "skill":
	default:
		text := native.FirstNonEmpty(native.FieldString(data, "text"), native.ContentText(native.FieldRaw(data, "content")))
		if role, valid := roleOf(role); valid && strings.TrimSpace(text) != "" {
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID: entryID,
				ParentEntryID: parentID,
				Role:          role,
				Model:         model,
				Content:       text,
				OccurredAt:    occurredAt,
			})
		}
	}
	return drafts
}

// stateOutput distinguishes prose output from structured JSON results so
// structured results flow through ScrubPayload rather than raw prose.
func stateOutput(state native.JSONObject) (string, json.RawMessage) {
	if state == nil {
		return "", nil
	}
	if text := native.ContentText(native.FieldRaw(state, "content")); text != "" {
		return text, nil
	}
	if raw := native.FieldRaw(state, "structured"); len(raw) > 0 && string(raw) != "null" {
		return native.DecodeStructuredOrText(raw)
	}
	return native.DecodeStructuredOrText(native.FieldRaw(state, "output"))
}

func shellOutput(raw json.RawMessage) (string, json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	if object, ok := native.DecodeObject(raw); ok {
		if value := native.FieldString(object, "output"); value != "" {
			return value, nil
		}
		if value := native.ContentText(native.FieldRaw(object, "content")); value != "" {
			return value, nil
		}
	}
	return native.DecodeStructuredOrText(raw)
}

func roleOf(role string) (collector.Role, bool) {
	switch strings.ToLower(role) {
	case "user":
		return collector.RoleUser, true
	case "assistant":
		return collector.RoleAssistant, true
	case "tool", "tool_result", "toolresult":
		return collector.RoleToolResult, true
	case "compaction":
		return collector.RoleCompaction, true
	default:
		return "", false
	}
}

func toolClass(name string, block native.JSONObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case native.HasMCPMetadata(block), native.IsMCPToolName(name):
		return collector.ToolClassMCP
	case native.NameIn(name, shellTools), native.HasCommandArgument(structured):
		return collector.ToolClassShell
	case native.NameIn(name, fileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func firstTime(values ...time.Time) time.Time {
	for _, value := range values {
		if !value.IsZero() {
			return value
		}
	}
	return time.Time{}
}

func (s *sessionView) Finish(bool, collector.DecodeRecordContext) (collector.DecodeStep, error) {
	return collector.DecodeStep{}, nil
}

func (s *sessionView) Materialize(collector.DeferredSegment, []byte) (collector.Materialized, error) {
	return collector.Materialized{}, collector.ErrDeferredTerminal
}

func (s *sessionView) Reconcile(continuation collector.DecoderState, _ []collector.DeferredSegment) (collector.DecoderState, error) {
	return continuation, nil
}

func (s *sessionView) Continuation() collector.DecoderState { return nil }

func (s *sessionView) Session() *collector.CollectedSession { return s.session }

func (s *sessionView) Unsupported() int { return 0 }

func (s *sessionView) ApplyDeferredCredits([]collector.DeferredSegment) {}
