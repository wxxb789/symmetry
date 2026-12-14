package codex

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/native"
)

var (
	fileTools = native.SetOf("apply_patch", "read_file", "write_file", "edit_file", "list_dir",
		"grep_files", "view_image", "create_file", "view")
	writeTools = native.SetOf("apply_patch", "write_file", "edit_file", "create_file")
	shellTools = native.SetOf("shell", "exec_command", "shell_command", "local_shell", "container.exec",
		"shell_interact", "write_stdin")
)

func reconstructCall(line []byte, callID string) (native.ToolCallInfo, bool) {
	object, ok := native.DecodeObject(line)
	if !ok || native.FieldString(object, "type") != "response_item" {
		return native.ToolCallInfo{}, false
	}
	payload := native.Nested(object, "payload")
	if payload == nil {
		return native.ToolCallInfo{}, false
	}
	payloadType := native.FieldString(payload, "type")
	if payloadType != "function_call" && payloadType != "custom_tool_call" && payloadType != "local_shell_call" {
		return native.ToolCallInfo{}, false
	}
	id := native.FieldString(payload, "call_id")
	if id == "" {
		id = native.FieldString(payload, "id")
	}
	if id != callID {
		return native.ToolCallInfo{}, false
	}
	name := native.FieldString(payload, "name")
	callInfo, _, _ := parseToolCall(payloadType, name, payload)
	return callInfo, true
}

// singleInput returns the SINGLE provider-evidenced payload input field for a
// Codex tool call. If both `arguments` and `input` are present and
// non-null/non-empty, competing is true so classification and target proof fail
// closed rather than letting classification inspect one field while target
// extraction parses another.
func singleInput(payload native.JSONObject) (raw json.RawMessage, competing bool) {
	if payload == nil {
		return nil, false
	}
	args := native.FieldRaw(payload, "arguments")
	inp := native.FieldRaw(payload, "input")
	hasArgs := len(args) > 0 && string(args) != "null"
	hasInp := len(inp) > 0 && string(inp) != "null"
	if hasArgs && hasInp {
		return nil, true
	}
	if hasArgs {
		return args, false
	}
	if hasInp {
		return inp, false
	}
	return nil, false
}

// parseToolCall uses ONE provider-evidenced input value for BOTH tool
// classification and exhaustive target extraction.
func parseToolCall(payloadType, name string, payload native.JSONObject) (native.ToolCallInfo, json.RawMessage, string) {
	rawInput, competing := singleInput(payload)
	if competing {
		return native.ToolCallInfo{
			Name:     name,
			Class:    collector.ToolClassOther,
			Overflow: true,
		}, nil, ""
	}
	structured := native.NormalizeArguments(rawInput)
	contentStr := ""
	if len(structured) == 0 {
		contentStr, _ = native.DecodeStructuredOrText(rawInput)
	}
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		patchInput := structured
		if len(patchInput) == 0 {
			patchInput = rawInput
		}
		class := toolClass(payloadType, name, payload, patchInput)
		if class != collector.ToolClassFile {
			return native.ToolCallInfo{
				Name:     name,
				Class:    class,
				Overflow: true,
			}, structured, contentStr
		}
		extracted := native.ExtractApplyPatchTargets(patchInput)
		if extracted.Overflow || len(extracted.Targets) == 0 {
			return native.ToolCallInfo{
				Name:     name,
				Class:    collector.ToolClassOther,
				Overflow: true,
			}, structured, contentStr
		}
		return native.ToolCallInfo{
			Name:     name,
			Class:    collector.ToolClassFile,
			Targets:  extracted.Targets,
			Overflow: false,
		}, structured, contentStr
	}
	class := toolClass(payloadType, name, payload, structured)
	allowMissing := class == collector.ToolClassFile && native.NameIn(name, writeTools)
	extracted := native.ExtractToolTargets(name, structured, allowMissing)
	return native.ToolCallInfo{
		Name:     name,
		Class:    class,
		Targets:  extracted.Targets,
		Overflow: extracted.Overflow,
	}, structured, contentStr
}

func toolClass(payloadType, name string, payload native.JSONObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case payloadType == "local_shell_call":
		return collector.ToolClassShell
	case native.HasMCPMetadata(payload), native.IsMCPToolName(name):
		return collector.ToolClassMCP
	case native.NameIn(name, shellTools), native.HasCommandArgument(structured):
		return collector.ToolClassShell
	case payloadType == "custom_tool_call":
		if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
			if _, competing := singleInput(payload); competing {
				return collector.ToolClassOther
			}
			input := structured
			if len(input) == 0 && payload != nil {
				input, _ = singleInput(payload)
			}
			if validPatchInput(input) {
				return collector.ToolClassFile
			}
		}
		return collector.ToolClassOther
	case native.NameIn(name, fileTools):
		if !fileSchemaValid(name, structured) {
			return collector.ToolClassOther
		}
		return collector.ToolClassFile
	default:
		return collector.ToolClassOther
	}
}

func validPatchInput(input json.RawMessage) bool {
	extracted := native.ExtractApplyPatchTargets(input)
	return !extracted.Overflow && len(extracted.Targets) > 0
}

func fileSchemaValid(name string, structured json.RawMessage) bool {
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		return validPatchInput(structured)
	}
	object, ok := native.DecodeObject(structured)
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

func resultEntryID(entryID, callID string) string {
	if entryID != "" {
		return entryID
	}
	if callID == "" {
		return ""
	}
	return callID + ":result"
}

func reconstructModel(path string, offset int64, expectedFileID string, cache map[int64]string) string {
	if path == "" || offset < 0 {
		return ""
	}
	if cached, ok := cache[offset]; ok {
		return cached
	}
	line, err := readRecordAt(path, offset, expectedFileID)
	if err != nil {
		return ""
	}
	object, ok := native.DecodeObject(line)
	if !ok || native.FieldString(object, "type") != "turn_context" {
		return ""
	}
	model := native.FieldString(native.Nested(object, "payload"), "model")
	cache[offset] = model
	return model
}

type reconStatus int

const (
	reconOK reconStatus = iota
	reconTransient
	reconTerminal
)

var readRecordAt = native.ReadRecordAt

// deferredPayload is the decoder-owned, plaintext-free locator stored in a
// deferred segment so the engine-owned queue never persists transcript text.
type deferredPayload struct {
	ModelOffset int64 `json:"mo,omitempty"`
	HasModel    bool  `json:"hm,omitempty"`
	Foreign     bool  `json:"f,omitempty"`
}

// reconstructFallback rebuilds one deferred fallback event from its exact
// digest-verified native record bytes.
func reconstructFallback(
	line []byte,
	payload deferredPayload,
	fallbackTime time.Time,
	path string,
	expectedFileID string,
	modelCache map[int64]string,
) (collector.TurnDraft, reconStatus) {
	object, ok := native.DecodeObject(line)
	if !ok || native.FieldString(object, "type") != "event_msg" {
		return collector.TurnDraft{}, reconTerminal
	}
	eventPayload := native.Nested(object, "payload")
	if eventPayload == nil {
		return collector.TurnDraft{}, reconTerminal
	}
	evType := native.FieldString(eventPayload, "type")
	role := "user"
	if evType == "agent_message" {
		role = "assistant"
	} else if evType != "user_message" {
		return collector.TurnDraft{}, reconTerminal
	}
	text := native.FieldString(eventPayload, "message")
	if strings.TrimSpace(text) == "" {
		text = native.ContentText(native.FieldRaw(eventPayload, "content"))
	}
	if strings.TrimSpace(text) == "" {
		return collector.TurnDraft{}, reconTerminal
	}
	resolved, ok := native.RoleOf(role)
	if !ok {
		return collector.TurnDraft{}, reconTerminal
	}
	occurredAt := native.TimestampFromAny(native.FieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = fallbackTime
	}
	model := ""
	if payload.HasModel {
		model = reconstructModel(path, payload.ModelOffset, expectedFileID, modelCache)
	}
	return collector.TurnDraft{
		Role:           resolved,
		Model:          model,
		Content:        text,
		NativeSeedHint: payload.Foreign,
		OccurredAt:     occurredAt,
	}, reconOK
}
