package providers

import (
	"encoding/json"
	"maps"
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

// codexResolvePendingDep resolves ONE explicitly yielded metadata dependency
// ("model", "meta", or "tool") on a fresh poll BEFORE scanning/verifying any
// oversized record (P1-R18b, P2-R18d, P2-R18e). Returns the staged metadata
// summary (never raw transcript text) so a subsequent poll can consume it with
// zero metadata I/O if this poll must yield before the oversized record.
func codexResolvePendingDep(
	path, expectedFileID string,
	dep *codexPendingDep,
	tools *toolLedger,
	budget *codexPollBudget,
) *codexStagedMeta {
	if path == "" || dep == nil || dep.Kind == "" || budget == nil {
		return nil
	}
	switch dep.Kind {
	case "model":
		if dep.Offset < 0 {
			return nil
		}
		m, hitBud := reconstructCodexModelBudgeted(path, dep.Offset, expectedFileID, budget)
		if hitBud {
			return nil
		}
		if len(m) > codexStagedMaxString {
			m = m[:codexStagedMaxString]
		}
		return &codexStagedMeta{Kind: "model", Offset: dep.Offset, Model: m}
	case "meta":
		if dep.Offset < 0 {
			return nil
		}
		line, err := readRecordAtBudgeted(path, dep.Offset, expectedFileID, budget)
		if err != nil {
			return nil
		}
		branch := ""
		if obj, ok := decodeObject(line); ok && fieldString(obj, "type") == "session_meta" {
			if git := nested(nested(obj, "payload"), "git"); git != nil {
				branch = fieldString(git, "branch")
			}
		}
		if len(branch) > codexStagedMaxString {
			branch = branch[:codexStagedMaxString]
		}
		if budget.prefetchedMeta == nil {
			budget.prefetchedMeta = make(map[int64]string, 2)
		}
		budget.prefetchedMeta[dep.Offset] = branch
		return &codexStagedMeta{Kind: "meta", Offset: dep.Offset, GitBranch: branch}
	case "tool":
		if dep.Offset < 0 || dep.CallKey == "" || dep.RecordSHA256 == "" {
			return nil
		}
		line, err := readRecordAtBudgeted(path, dep.Offset, expectedFileID, budget)
		if err != nil {
			return nil
		}
		info := toolCallInfo{Class: collector.ToolClassOther, Overflow: true}
		if lineSHA256(line) == dep.RecordSHA256 {
			if obj, okObj := decodeObject(line); okObj {
				p := nested(obj, "payload")
				cid := firstNonEmpty(fieldString(p, "call_id"), fieldString(p, "id"))
				if recovered, okRec := reconstructCodexCall(line, cid); okRec {
					if tools != nil {
						if refTool, okRef := tools.Pending[dep.CallKey]; okRef {
							if recovered.Class == refTool.Class {
								recovered.Overflow = refTool.Overflow || recovered.Overflow
								info = recovered
							}
						} else {
							info = recovered
						}
					} else {
						info = recovered
					}
				}
			}
		}
		if budget.prefetchedTools == nil {
			budget.prefetchedTools = make(map[string]toolCallInfo, 2)
		}
		budget.prefetchedTools[dep.CallKey] = info
		return &codexStagedMeta{
			Kind:         "tool",
			Offset:       dep.Offset,
			CallKey:      dep.CallKey,
			RecordSHA256: dep.RecordSHA256,
			ToolName:     info.Name,
			ToolClass:    info.Class,
			ToolTargets:  info.Targets,
			ToolOverflow: info.Overflow,
		}
	}
	return nil
}

// codexHydrateStagedMeta populates budget's in-memory metadata caches from a
// previously staged single-dependency result (zero disk I/O so the fresh poll
// keeps allowOversizedFirst() == true for the oversized record!).
func codexHydrateStagedMeta(staged *codexStagedMeta, budget *codexPollBudget) {
	if staged == nil || budget == nil {
		return
	}
	switch staged.Kind {
	case "model":
		if budget.modelCache == nil {
			budget.modelCache = make(map[int64]string, 4)
		}
		budget.modelCache[staged.Offset] = staged.Model
	case "meta":
		if budget.prefetchedMeta == nil {
			budget.prefetchedMeta = make(map[int64]string, 2)
		}
		budget.prefetchedMeta[staged.Offset] = staged.GitBranch
	case "tool":
		if staged.CallKey != "" {
			if budget.prefetchedTools == nil {
				budget.prefetchedTools = make(map[string]toolCallInfo, 2)
			}
			budget.prefetchedTools[staged.CallKey] = toolCallInfo{
				Name:     staged.ToolName,
				Class:    staged.ToolClass,
				Targets:  staged.ToolTargets,
				Overflow: staged.ToolOverflow,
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

func codexFinishClosedTurnDrain(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	fenceCoord codexCheckpointCoord,
	messages *messageLedger,
	session *collector.CollectedSession,
	turnKey *string,
	turnSeq *int,
	ownSessionKey *string,
	foreign *bool,
	modelOffset *int64,
	hasModelOffset *bool,
	model *string,
	lastTime *time.Time,
	endTime time.Time,
	drafts *[]collector.TurnDraft,
	currentCont func() codexContinuation,
	budget *codexPollBudget,
) (codexCheckpointCoord, bool) {
	closedTurnKey := *turnKey
	var preCommitSessionSnap *collector.CollectedSession
	if session != nil {
		copied := *session
		preCommitSessionSnap = &copied
	}
	if len(messages.PendingQueue) > 0 {
		flushed := messages.popPending(closedTurnKey, true)
		if flushCodexDeferred(
			flushed, fenceCoord, closedTurnKey, messages, nil,
			func(pf pendingFallbackEvent) string { return itoa(int(pf.Offset)) + ":" + pf.RecordSHA256 },
			ref, expectedFileID, endTime, preCommitSessionSnap, currentCont, drafts, budget,
		) {
			return fenceCoord, true
		}
	}
	if drain.HasMetaOffset && ref.Path != "" {
		if codexApplySessionMetaAtOffset(ref.Path, expectedFileID, drain.MetaOffset, session, budget) {
			return fenceCoord, true
		}
	}
	if drain.OwnSessionKey != "" {
		*ownSessionKey = drain.OwnSessionKey
		*foreign = drain.Foreign
	}
	if drain.HasModelOffset {
		*modelOffset = drain.ModelOffset
		*hasModelOffset = true
		*model = ""
	}

	commitOffset := drain.BoundaryEndOff
	commitPrefix := drain.BoundaryEndPrefix
	commitTail := drain.BoundaryEndTail
	if commitOffset <= 0 {
		commitOffset = drain.BoundaryOffset
		commitPrefix = drain.BoundaryPrefix
		commitTail = drain.BoundaryTail
	}
	boundaryCoord := codexCheckpointCoord{
		offsetEnd: commitOffset,
		prefixSHA: commitPrefix,
		tailSHA:   commitTail,
		probeMore: true,
	}
	if drain.BoundaryTurnKey != "" {
		*turnKey = drain.BoundaryTurnKey
		*turnSeq = drain.BoundaryTurnSeq
	}
	if drain.BoundaryHasModel {
		*modelOffset = drain.BoundaryModelOff
		*hasModelOffset = true
		*model = ""
	}
	// P2-R12c: When the boundary record itself is untimestamped, inherit the
	// latest nonzero timestamp observed on ANY consumed record in the turn
	// (including unknown top-level records), never dropping it for the last
	// emitted event's earlier timestamp.
	if drain.BoundaryHasTime {
		*lastTime = codexDecodeTime(drain.BoundaryTimeNano, true)
	} else if drain.HasLastConsumedTS {
		*lastTime = codexDecodeTime(drain.LastConsumedTimeNS, true)
	} else {
		*lastTime = endTime
	}
	messages.clearClosedDrain()
	messages.clearResolution()
	messages.clearB1Ack()
	messages.clearReliedRange()
	messages.OverflowFencedKey = ""
	if messages.PublishedTurnKey == normalizeCodexTurnKey(closedTurnKey) {
		clear(messages.PublishedEvents)
		messages.PublishedTurnKey = ""
	}
	return boundaryCoord, false
}

// codexInitClosedDrain builds a codexClosedTurnDrain for [fenceCoord, hit),
// using ONLY the single-pass discovery-bound content proof carried in hit
// (NEVER re-hashing [FenceOffset, BoundaryEndOff) from disk, P2-R9e!),
// restoring intact B1Ack progress AND its immutable PreFenceProofs snapshot
// when available (P1-R9b, P1-R12a), and encoding zero timestamps safely without
// UnixNano() wrap (P2-R10f).
func codexInitClosedDrain(
	ref collector.SourceRef,
	expectedFileID string,
	fenceCoord codexCheckpointCoord,
	hit codexBoundaryHit,
	turnKey string,
	lastTime time.Time,
	modelOffset int64,
	hasModelOffset bool,
	foreign bool,
	ownSessionKey string,
	messages *messageLedger,
	budget *codexPollBudget,
	skipRangeVerify bool,
) (drain *codexClosedTurnDrain, ok bool, hitBudget bool) {
	var rangeEnds []int64
	var rangeSHAs []string
	if ref.Path != "" {
		if len(hit.rangeChunkEnds) == 0 || len(hit.rangeChunkEnds) != len(hit.rangeChunkSHAs) ||
			hit.rangeChunkEnds[len(hit.rangeChunkEnds)-1] != hit.endOffset {
			return nil, false, false
		}
		if !skipRangeVerify {
			okVer, verHitBud := codexVerifyRangeChunksBoundedMode(ref.Path, expectedFileID, fenceCoord.offsetEnd, hit.rangeChunkEnds, hit.rangeChunkSHAs, budget, true)
			if verHitBud {
				return nil, false, true
			}
			if !okVer {
				return nil, false, false
			}
		}
		rangeEnds = append([]int64(nil), hit.rangeChunkEnds...)
		rangeSHAs = append([]string(nil), hit.rangeChunkSHAs...)
	}
	fenceTimeNS, fenceHasTime := codexEncodeTime(lastTime)
	b1SubOff := fenceCoord.offsetEnd
	b1SubPre := fenceCoord.prefixSHA
	b1SubTail := fenceCoord.tailSHA
	b1TimeNS, b1HasTime := fenceTimeNS, fenceHasTime
	b1ModelOff, b1HasModel := modelOffset, hasModelOffset
	b1Foreign, b1OwnKey := foreign, ownSessionKey
	b1MetaOff, b1HasMeta := int64(0), false
	b1CanonOff, b1CanonPre, b1CanonTail := int64(0), "", ""
	var b1CanonEnds []int64
	var b1CanonSHAs []string
	b1CanonAcked := false
	preFenceProofs := messages.snapshotPreFenceProofs(turnKey)

	if ack := messages.B1Ack; ack != nil &&
		ack.TurnKey == turnKey &&
		ack.FenceOffset == fenceCoord.offsetEnd &&
		ack.CanonDrainOffset > fenceCoord.offsetEnd &&
		ack.CanonDrainOffset <= hit.startOffset &&
		(expectedFileID == "" || ack.FileID == "" || ack.FileID == expectedFileID) {
		okAck, hitBud := true, false
		if !skipRangeVerify {
			okAck, hitBud = codexVerifyRangeChunksBoundedMode(ref.Path, expectedFileID, ack.FenceOffset, ack.ChunkEnds, ack.ChunkSHAs, budget, true)
		}
		if hitBud {
			return nil, false, true
		}
		if okAck && !hitBud {
			b1SubOff = ack.CanonDrainOffset
			b1SubPre = ack.CanonPrefixSHA
			b1SubTail = ack.CanonTailSHA
			b1TimeNS, b1HasTime = ack.LastTimeNano, ack.HasLastTime
			b1ModelOff, b1HasModel = ack.ModelOffset, ack.HasModelOffset
			b1Foreign, b1OwnKey = ack.Foreign, ack.OwnSessionKey
			b1MetaOff, b1HasMeta = ack.MetaOffset, ack.HasMetaOffset
			b1CanonOff, b1CanonPre, b1CanonTail = ack.CanonDrainOffset, ack.CanonPrefixSHA, ack.CanonTailSHA
			b1CanonEnds = append([]int64(nil), ack.ChunkEnds...)
			b1CanonSHAs = append([]string(nil), ack.ChunkSHAs...)
			b1CanonAcked = true
			if ack.PreFenceProofs != nil {
				preFenceProofs = maps.Clone(ack.PreFenceProofs)
			}
		}
	}
	messages.clearB1Ack()
	return &codexClosedTurnDrain{
		TurnKey:            turnKey,
		FileID:             expectedFileID,
		FenceOffset:        fenceCoord.offsetEnd,
		FencePrefixSHA:     fenceCoord.prefixSHA,
		FenceTailSHA:       fenceCoord.tailSHA,
		BoundaryOffset:     hit.startOffset,
		BoundaryPrefix:     hit.prevPrefix,
		BoundaryTail:       hit.prevTail,
		BoundaryEndOff:     hit.endOffset,
		BoundaryEndPrefix:  hit.endPrefix,
		BoundaryEndTail:    hit.endTail,
		BoundaryTurnKey:    hit.nextTurnKey,
		BoundaryTurnSeq:    hit.nextTurnSeq,
		BoundaryModelOff:   hit.modelOffset,
		BoundaryHasModel:   hit.hasModel,
		BoundaryTimeNano:   hit.occurredAtNS,
		BoundaryHasTime:    hit.hasTime,
		RangeChunkEnds:     rangeEnds,
		RangeChunkSHAs:     rangeSHAs,
		Phase:              codexDrainPhaseCanonicals,
		SubOffset:          b1SubOff,
		SubPrefixSHA:       b1SubPre,
		SubTailSHA:         b1SubTail,
		LastTimeUnixNano:   b1TimeNS,
		HasLastTime:        b1HasTime,
		LastConsumedTimeNS: b1TimeNS,
		HasLastConsumedTS:  b1HasTime,
		ModelOffset:        b1ModelOff,
		HasModelOffset:     b1HasModel,
		Foreign:            b1Foreign,
		OwnSessionKey:      b1OwnKey,
		MetaOffset:         b1MetaOff,
		HasMetaOffset:      b1HasMeta,
		FenceLastTimeNano:  fenceTimeNS,
		FenceHasLastTime:   fenceHasTime,
		FenceModelOffset:   modelOffset,
		FenceHasModel:      hasModelOffset,
		FenceForeign:       foreign,
		FenceOwnSession:    ownSessionKey,
		PreFenceProofs:     preFenceProofs,
		CanonDrainOffset:   b1CanonOff,
		CanonDrainPrefix:   b1CanonPre,
		CanonDrainTail:     b1CanonTail,
		CanonChunkEnds:     b1CanonEnds,
		CanonChunkSHAs:     b1CanonSHAs,
		CanonAcked:         b1CanonAcked,
	}, true, false
}
