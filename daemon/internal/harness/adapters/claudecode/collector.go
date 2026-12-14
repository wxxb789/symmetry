package claudecode

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

var (
	claudeFileTools = native.SetOf("Read", "Write", "Edit", "MultiEdit", "NotebookRead", "NotebookEdit",
		"Glob", "Grep", "LS", "View", "Create", "StrReplace", "ApplyPatch")
	claudeWriteTools = native.SetOf("Write", "Edit", "MultiEdit", "NotebookEdit", "Create", "StrReplace", "ApplyPatch")
	claudeShellTools = native.SetOf("Bash", "BashOutput", "KillShell")
)

// Collector returns the Claude Code transcript collector provider.
func Collector() collector.Provider { return Provider{} }

type Provider struct{}

func (Provider) Kind() string { return "claude_code" }

func (Provider) Discover(ctx context.Context, roots []string) ([]collector.SourceRef, error) {
	return native.WalkSources(ctx, "claude_code", roots, classify)
}

func classify(path string, head []byte) native.Discovered {
	object, ok := native.DecodeObject(head)
	if !ok {
		return native.Discovered{}
	}
	// Every provider receives the same discovery roots, and camelCase
	// `sessionId` is the one header discriminator only Claude Code writes
	// (OpenCode explicitly rejects it), so a bare filename never qualifies.
	sessionID := native.FieldString(object, "sessionId")
	isSidechain := native.FieldBool(object, "isSidechain") ||
		native.FieldString(object, "agentId") != "" ||
		native.FieldString(object, "agent_id") != "" ||
		strings.HasPrefix(strings.ToLower(native.FallbackSessionID(path)), "agent-")
	if sessionID == "" && !isSidechain {
		return native.Discovered{}
	}
	ownerID := native.FirstNonEmpty(sessionID, native.FallbackSessionID(path))
	if ownerID == "" {
		return native.Discovered{}
	}
	return native.Discovered{
		NativeID:       claudeSessionIdentity(path, object, ownerID),
		OwnerSessionID: ownerID,
		CWD:            native.FieldString(object, "cwd"),
		GitBranch:      native.FieldString(object, "gitBranch"),
		HarnessVersion: native.FieldString(object, "version"),
		OK:             true,
	}
}

// claudeSessionIdentity separates sidechain files (`agent-*.jsonl` or
// `isSidechain: true` / `agentId`) from their owning session so main and
// sidechain transcripts never collide on (harness, native_session_id, turn_seq)
// while preserving OwnerSessionID linkage.
func claudeSessionIdentity(path string, object native.JSONObject, ownerID string) string {
	agentID := native.FieldString(object, "agentId")
	if agentID == "" {
		agentID = native.FieldString(object, "agent_id")
	}
	base := native.FallbackSessionID(path)
	isSidechain := native.FieldBool(object, "isSidechain") || agentID != "" || strings.HasPrefix(strings.ToLower(base), "agent-")
	if !isSidechain {
		return ownerID
	}
	disc := agentID
	if disc == "" {
		disc = base
	}
	if disc == "" || disc == ownerID {
		disc = filepath.Base(path)
	}
	return ownerID + "#sidechain:" + disc
}

func (Provider) ParseIncremental(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, budget *collector.PollBudget) (collector.ParseDelta, error) {
	return collector.DecodeLines(ctx, ref, cursor, decoder{}, budget)
}

type decoder struct{}

func (decoder) Kind() string { return "claude_code" }

func (decoder) Open(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) (collector.DecoderSession, error) {
	return newSession(ref, cursor, rewritten), nil
}

type continuation struct {
	Tools *native.ToolLedger `json:"tools,omitempty"`
}

type session struct {
	ref          collector.SourceRef
	cursor       collector.SourceCursor
	session      *collector.CollectedSession
	tools        *native.ToolLedger
	ownerSession string
	lastTime     time.Time
}

func newSession(ref collector.SourceRef, cursor collector.SourceCursor, rewritten bool) *session {
	saved := continuation{}
	if rewritten {
		cursor.Continuation = nil
	} else {
		native.DecodeContinuation(cursor, &saved)
	}
	s := &session{
		ref:          ref,
		cursor:       cursor,
		session:      native.NewCollectedSession("claude_code", ref),
		tools:        native.NewToolLedger(saved.Tools),
		ownerSession: native.FirstNonEmpty(ref.OwnerSessionID, ref.NativeSessionID),
		lastTime:     cursorStart(cursor),
	}
	return s
}

func (s *session) Decode(record collector.Record, _ collector.DecodeRecordContext) (collector.DecodeStep, error) {
	drafts := make([]collector.TurnDraft, 0, 1)
	object, ok := native.DecodeObject(record.Line)
	if ok && !native.FieldBool(object, "isMeta") {
		s.decodeObject(object, record, &drafts)
	}
	return collector.DecodeStep{Drafts: drafts, State: s.Continuation()}, nil
}

func (s *session) decodeObject(object native.JSONObject, record collector.Record, drafts *[]collector.TurnDraft) {
	if branch := native.FieldString(object, "gitBranch"); branch != "" {
		s.session.GitBranch = branch
	}
	if version := native.FieldString(object, "version"); version != "" {
		s.session.HarnessVersion = version
	}
	occurredAt := native.TimestampFromAny(native.FieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = s.lastTime
	} else {
		s.lastTime = occurredAt
	}
	if s.session.StartedAt.IsZero() && s.cursor.Session == nil && !occurredAt.IsZero() {
		s.session.StartedAt = occurredAt
	}
	loggedSession := native.FieldString(object, "sessionId")
	imported := loggedSession != "" && loggedSession != s.ownerSession && loggedSession != s.ref.NativeSessionID
	entryID := native.FieldString(object, "uuid")
	parentID := native.FieldString(object, "parentUuid")

	if native.FieldBool(object, "isCompactSummary") || native.FieldString(object, "subtype") == "compact_boundary" ||
		native.FieldString(object, "type") == "summary" {
		content := native.FieldString(object, "summary")
		if content == "" {
			content = native.ContentText(native.FieldRaw(native.Nested(object, "message"), "content"))
		}
		*drafts = append(*drafts, collector.TurnDraft{
			NativeEntryID:  entryID,
			ParentEntryID:  parentID,
			Role:           collector.RoleCompaction,
			Content:        content,
			NativeSeedHint: imported,
			OccurredAt:     occurredAt,
		})
		return
	}

	message := native.Nested(object, "message")
	if message == nil {
		return
	}
	role := native.FieldString(message, "role")
	if role == "" {
		role = native.FieldString(object, "type")
	}
	resolvedRole, ok := native.RoleOf(role)
	if !ok {
		return
	}
	model := native.FieldString(message, "model")
	contentRaw := native.FieldRaw(message, "content")
	var plain string
	if json.Unmarshal(contentRaw, &plain) == nil {
		if strings.TrimSpace(plain) != "" {
			*drafts = append(*drafts, collector.TurnDraft{
				NativeEntryID:  entryID,
				ParentEntryID:  parentID,
				Role:           resolvedRole,
				Model:          model,
				Content:        plain,
				NativeSeedHint: imported,
				OccurredAt:     occurredAt,
			})
		}
		return
	}
	blocks, ok := native.BlocksOf(contentRaw)
	if !ok {
		return
	}
	var textParts []string
	for index, block := range blocks {
		switch native.FieldString(block, "type") {
		case "text":
			if value := native.FieldString(block, "text"); value != "" {
				textParts = append(textParts, value)
			}
		case "tool_use":
			if role != "assistant" {
				continue
			}
			name := native.FieldString(block, "name")
			input := native.FieldRaw(block, "input")
			structured := native.NormalizeArguments(input)
			callID := native.FieldString(block, "id")
			if callID == "" {
				callID = entryID + ":tool:" + native.Itoa(index)
			}
			class := claudeToolClass(name, block, structured)
			allowMissing := class == collector.ToolClassFile && native.NameIn(name, claudeWriteTools)
			extracted := native.ExtractToolTargets(name, structured, allowMissing)
			s.tools.Record(callID, record, native.ToolCallInfo{
				Name:     name,
				Class:    class,
				Targets:  extracted.Targets,
				Overflow: extracted.Overflow,
			})
			*drafts = append(*drafts, collector.TurnDraft{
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
				NativeSeedHint:    imported,
				OccurredAt:        occurredAt,
			})
		case "tool_result":
			if role != "user" {
				continue
			}
			callID := native.FieldString(block, "tool_use_id")
			info, resolved := s.tools.Resolve(callID, true, s.ref.Path, s.cursor.FileID, reconstructClaudeCall)
			class := collector.ToolClassOther
			if resolved {
				class = info.Class
			}
			var payload json.RawMessage
			if native.FieldBool(block, "is_error") {
				payload = json.RawMessage(`{"is_error":true}`)
			}
			content, structuredOut := native.DecodeStructuredOrText(native.FieldRaw(block, "content"))
			if len(structuredOut) > 0 && len(payload) == 0 {
				payload = structuredOut
			}
			*drafts = append(*drafts, collector.TurnDraft{
				NativeEntryID:     claudeResultEntryID(entryID, callID, index),
				ParentEntryID:     callID,
				Role:              collector.RoleToolResult,
				ToolName:          info.Name,
				ToolClass:         class,
				Content:           content,
				StructuredPayload: payload,
				FilesTouched:      native.TargetPaths(info.Targets),
				ToolTargets:       info.Targets,
				TargetOverflow:    info.Overflow,
				NativeSeedHint:    imported,
				OccurredAt:        occurredAt,
			})
		}
	}
	if text := strings.Join(textParts, "\n"); strings.TrimSpace(text) != "" {
		*drafts = append(*drafts, collector.TurnDraft{
			NativeEntryID:  entryID,
			ParentEntryID:  parentID,
			Role:           resolvedRole,
			Model:          model,
			Content:        text,
			NativeSeedHint: imported,
			OccurredAt:     occurredAt,
		})
	}
}

func (s *session) Finish(bool, collector.DecodeRecordContext) (collector.DecodeStep, error) {
	return collector.DecodeStep{}, nil
}

func (s *session) Materialize(collector.DeferredSegment, []byte) (collector.Materialized, error) {
	return collector.Materialized{}, collector.ErrDeferredTerminal
}

func (s *session) Reconcile(continuation collector.DecoderState, _ []collector.DeferredSegment) (collector.DecoderState, error) {
	return continuation, nil
}

func (s *session) Continuation() collector.DecoderState {
	return native.EncodeContinuation(continuation{Tools: s.tools})
}

func (s *session) Session() *collector.CollectedSession { return s.session }

func (s *session) Unsupported() int { return s.tools.LostCount() }

func reconstructClaudeCall(line []byte, callID string) (native.ToolCallInfo, bool) {
	object, ok := native.DecodeObject(line)
	if !ok {
		return native.ToolCallInfo{}, false
	}
	entryID := native.FieldString(object, "uuid")
	blocks, ok := native.BlocksOf(native.FieldRaw(native.Nested(object, "message"), "content"))
	if !ok {
		return native.ToolCallInfo{}, false
	}
	for index, block := range blocks {
		if native.FieldString(block, "type") != "tool_use" {
			continue
		}
		id := native.FieldString(block, "id")
		if id == "" {
			id = entryID + ":tool:" + native.Itoa(index)
		}
		if id != callID {
			continue
		}
		name := native.FieldString(block, "name")
		structured := native.NormalizeArguments(native.FieldRaw(block, "input"))
		class := claudeToolClass(name, block, structured)
		allowMissing := class == collector.ToolClassFile && native.NameIn(name, claudeWriteTools)
		extracted := native.ExtractToolTargets(name, structured, allowMissing)
		return native.ToolCallInfo{
			Name:     name,
			Class:    class,
			Targets:  extracted.Targets,
			Overflow: extracted.Overflow,
		}, true
	}
	return native.ToolCallInfo{}, false
}

// claudeToolClass checks shell/MCP evidence BEFORE the built-in file allowlist
// so an external MCP tool or command-carrying invocation cannot masquerade as
// a built-in file tool via a bare name.
func claudeToolClass(name string, block native.JSONObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case native.HasMCPMetadata(block), native.IsMCPToolName(name):
		return collector.ToolClassMCP
	case native.NameIn(name, claudeShellTools), native.HasCommandArgument(structured):
		return collector.ToolClassShell
	case native.NameIn(name, claudeFileTools):
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func claudeResultEntryID(entryID, callID string, index int) string {
	if entryID != "" && callID != "" {
		return entryID + ":" + callID
	}
	if entryID != "" {
		return entryID + ":result:" + native.Itoa(index)
	}
	if callID != "" {
		return callID + ":result"
	}
	return ""
}

func cursorStart(cursor collector.SourceCursor) time.Time {
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		return cursor.Session.StartedAt
	}
	return time.Time{}
}

func (s *session) ApplyDeferredCredits([]collector.DeferredSegment) {}
