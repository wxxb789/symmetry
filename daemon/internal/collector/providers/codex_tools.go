package providers

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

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
	callInfo, _, _ := parseCodexToolCall(payloadType, name, payload)
	return callInfo, true
}

// codexSingleInput returns the SINGLE provider-evidenced payload input field
// for a Codex tool call. If both `arguments` and `input` are present and
// non-null/non-empty, competing is true so classification and target proof fail
// closed rather than letting classification inspect one field while target
// extraction parses another.
func codexSingleInput(payload jsonObject) (raw json.RawMessage, competing bool) {
	if payload == nil {
		return nil, false
	}
	args := fieldRaw(payload, "arguments")
	inp := fieldRaw(payload, "input")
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

// parseCodexToolCall uses ONE provider-evidenced input value for BOTH tool
// classification and exhaustive target extraction.
func parseCodexToolCall(payloadType, name string, payload jsonObject) (toolCallInfo, json.RawMessage, string) {
	rawInput, competing := codexSingleInput(payload)
	if competing {
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassOther,
			Overflow: true,
		}, nil, ""
	}
	structured := normalizeArguments(rawInput)
	contentStr := ""
	if len(structured) == 0 {
		contentStr, _ = decodeStructuredOrText(rawInput)
	}
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		patchInput := structured
		if len(patchInput) == 0 {
			patchInput = rawInput
		}
		class := codexToolClass(payloadType, name, payload, patchInput)
		if class != collector.ToolClassFile {
			return toolCallInfo{
				Name:     name,
				Class:    class,
				Overflow: true,
			}, structured, contentStr
		}
		extracted := extractApplyPatchTargets(patchInput)
		if extracted.Overflow || len(extracted.Targets) == 0 {
			return toolCallInfo{
				Name:     name,
				Class:    collector.ToolClassOther,
				Overflow: true,
			}, structured, contentStr
		}
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassFile,
			Targets:  extracted.Targets,
			Overflow: false,
		}, structured, contentStr
	}
	class := codexToolClass(payloadType, name, payload, structured)
	allowMissing := class == collector.ToolClassFile && nameIn(name, codexWriteTools)
	extracted := extractToolTargets(name, structured, allowMissing)
	return toolCallInfo{
		Name:     name,
		Class:    class,
		Targets:  extracted.Targets,
		Overflow: extracted.Overflow,
	}, structured, contentStr
}

func codexToolClass(payloadType, name string, payload jsonObject, structured json.RawMessage) collector.ToolClass {
	switch {
	case payloadType == "local_shell_call":
		return collector.ToolClassShell
	case hasMCPMetadata(payload), isMCPToolName(name):
		return collector.ToolClassMCP
	case nameIn(name, codexShellTools), hasCommandArgument(structured):
		return collector.ToolClassShell
	case payloadType == "custom_tool_call":
		if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
			if _, competing := codexSingleInput(payload); competing {
				return collector.ToolClassOther
			}
			input := structured
			if len(input) == 0 && payload != nil {
				input, _ = codexSingleInput(payload)
			}
			if codexValidPatchInput(input) {
				return collector.ToolClassFile
			}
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

func codexValidPatchInput(input json.RawMessage) bool {
	extracted := extractApplyPatchTargets(input)
	return !extracted.Overflow && len(extracted.Targets) > 0
}

func codexFileSchemaValid(name string, structured json.RawMessage) bool {
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		return codexValidPatchInput(structured)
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

// codexPrefetchMeta preloads saved model and pending tool-call metadata BEFORE
// scanning an oversized (>2 MiB) next record when a prior poll yielded on
// metadata reconstruction budget (P2-R17e). Runs strictly inside the shared
// pollBudget; never persists raw model/tool data in Continuation.
func codexPrefetchMeta(
	path, expectedFileID string,
	peek codexContinuation,
	budget *codexPollBudget,
) {
	wantPrefetch := peek.PrefetchMetaFirst ||
		(peek.Messages != nil && peek.Messages.ClosedDrain != nil && peek.Messages.ClosedDrain.PrefetchMetaFirst)
	if path == "" || !wantPrefetch {
		return
	}
	// P2-R17e: Prefetch ONLY small metadata records (<= 64 KiB cap) so an
	// oversized (>2 MiB) model record is never eagerly read (nor wastes 2 MiB
	// trying and failing) before a small ClosedDrain scan, while small
	// model/tool records load cleanly ahead of an oversized (>2 MiB)
	// canonical/message!
	if budget != nil {
		// Cap prefetch read at 16 KiB so a >2 MiB model record never wastes
		// significant budget during prefetch; it is read lazily when needed.
		budget.prefetchMaxBytes = 16 << 10
		defer func() { budget.prefetchMaxBytes = 0 }()
	}
	if peek.Messages != nil && peek.Messages.ClosedDrain != nil {
		cd := peek.Messages.ClosedDrain
		if cd.HasModelOffset && cd.ModelOffset >= 0 {
			_, _ = reconstructCodexModelBudgeted(path, cd.ModelOffset, expectedFileID, budget)
		}
		if cd.FenceHasModel && cd.FenceModelOffset >= 0 {
			_, _ = reconstructCodexModelBudgeted(path, cd.FenceModelOffset, expectedFileID, budget)
		}
	} else if peek.HasModelOffset && peek.ModelOffset >= 0 {
		_, _ = reconstructCodexModelBudgeted(path, peek.ModelOffset, expectedFileID, budget)
	}
	if peek.Tools != nil && len(peek.Tools.Pending) > 0 && budget != nil {
		if budget.prefetchedTools == nil {
			budget.prefetchedTools = make(map[string]toolCallInfo, len(peek.Tools.Pending))
		}
		for _, k := range peek.Tools.Order {
			refTool, ok := peek.Tools.Pending[k]
			if !ok || refTool.Offset < 0 || refTool.RecordSHA256 == "" {
				continue
			}
			line, rerr := readRecordAtBudgeted(path, refTool.Offset, expectedFileID, budget)
			if rerr != nil {
				break
			}
			if lineSHA256(line) == refTool.RecordSHA256 {
				if obj, okObj := decodeObject(line); okObj {
					p := nested(obj, "payload")
					cid := firstNonEmpty(fieldString(p, "call_id"), fieldString(p, "id"))
					if recovered, okRec := reconstructCodexCall(line, cid); okRec && recovered.Class == refTool.Class {
						recovered.Overflow = refTool.Overflow || recovered.Overflow
						budget.prefetchedTools[k] = recovered
					}
				}
			}
		}
	}
}

// codexEmitImmediatePair emits an immediate pair canonical draft and updates
// lastCoord/model/lastTime. Returns (emitted, hitBudget).
func codexEmitImmediatePair(
	pairHit *codexImmediatePairHit,
	getModel func() (string, bool),
	modelOffset *int64,
	hasModelOffset *bool,
	model *string,
	modelLoaded *bool,
	lastTime *time.Time,
	foreign bool,
	session *collector.CollectedSession,
	drafts *[]collector.TurnDraft,
	lastCoord *codexCheckpointCoord,
	currentCont func() codexContinuation,
) (emitted bool, hitBudget bool) {
	if pairHit.hasModel {
		*modelOffset = pairHit.modelOff
		*hasModelOffset = true
		if pairHit.modelVal != "" {
			*model = pairHit.modelVal
			*modelLoaded = true
		} else {
			*modelLoaded = false
			*model = ""
		}
	}
	if pairHit.hasTime {
		*lastTime = codexDecodeTime(pairHit.lastTimeNS, true)
	}
	canonRec := pairHit.canonRec
	canonObj, _ := decodeObject(canonRec.Line)
	canonTS := timestampFromAny(fieldRaw(canonObj, "timestamp"))
	if canonTS.IsZero() {
		canonTS = *lastTime
	} else {
		*lastTime = canonTS
	}
	canonPayload := nested(canonObj, "payload")
	canonRole, okRole := roleOf(fieldString(canonPayload, "role"))
	if !okRole {
		return false, false
	}
	pairModel, modBud := getModel()
	if modBud {
		return false, true
	}
	beforeCanon := len(*drafts)
	*drafts = append(*drafts, collector.TurnDraft{
		NativeEntryID:   fieldString(canonPayload, "id"),
		Role:            canonRole,
		Model:           pairModel,
		Content:         contentText(fieldRaw(canonPayload, "content")),
		NativeSeedHint:  foreign,
		OccurredAt:      canonTS,
		SourceOffsetEnd: canonRec.EndOffset,
	})
	*lastCoord = codexCheckpointCoord{
		offsetEnd: canonRec.EndOffset,
		prefixSHA: canonRec.PrefixSHA256,
		tailSHA:   canonRec.TailSHA256,
	}
	stampRecordCheckpoint(*drafts, beforeCanon, canonRec, currentCont())
	if session != nil && beforeCanon < len(*drafts) {
		for i := beforeCanon; i < len(*drafts); i++ {
			copied := *session
			(*drafts)[i].RecordSession = &copied
		}
	}
	return true, false
}
