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
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	if scan.Rewritten {
		cursor.Continuation = nil
		cursor.LastTurnSeq = 0
		cursor.CommittedOffset = 0
		cursor.PrefixSHA256 = ""
		cursor.TailSHA256 = ""
	}
	output, stopCoord := decodeCodexWithScan(ctx, scan.Records, ref, cursor, scan.More, scan.FileID, scan.NextOffset)
	delta := collector.DeltaFromScan(scan, output.Turns)
	codexApplyStopCoord(&delta, stopCoord)
	if output.Session != nil {
		delta.FallbackTime = output.Session.StartedAt
		delta.Session = output.Session
	}
	delta.Unsupported = output.Unsupported
	delta.Continuation = encodeContinuation(output.Continuation)
	return delta, nil
}

func decodeCodex(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) parseOutput {
	out, _ := decodeCodexWithScan(context.Background(), records, ref, cursor, false, cursor.FileID, 0)
	return out
}

func decodeCodexWithScan(
	ctx context.Context,
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	hasMorePages bool,
	expectedFileID string,
	scanNextOffset int64,
) (parseOutput, *codexCheckpointCoord) {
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
		model = reconstructCodexModel(ref.Path, modelOffset, expectedFileID)
	}
	turnKey := saved.TurnKey
	turnSeq := saved.TurnSeq
	lastTime := session.StartedAt
	if cursor.Session != nil && !cursor.Session.StartedAt.IsZero() {
		lastTime = cursor.Session.StartedAt
	}

	// Single unified pairing queue: every unmatched event_msg (whether from an
	// earlier page or the current page) enters messages.PendingQueue once.
	// Inline events in the current delta are also cached in livePending keyed
	// by (offset, recordSHA) so flushing works even when ref.Path is empty in
	// synthetic unit tests, while persisted continuation carries ONLY opaque
	// offsets + hashes.
	livePending := make(map[string]collector.TurnDraft)
	liveKey := func(pf pendingFallbackEvent) string {
		return itoa(int(pf.Offset)) + ":" + pf.RecordSHA256
	}

	currentCont := func() codexContinuation {
		return codexContinuation{
			Tools:          tools,
			OwnSessionKey:  ownSessionKey,
			Foreign:        foreign,
			ModelOffset:    modelOffset,
			HasModelOffset: hasModelOffset,
			TurnKey:        turnKey,
			TurnSeq:        turnSeq,
			Messages:       messages,
		}
	}

	// Track the last consumed byte coordinate so EOF/fence checkpoints always
	// pair exact decoder state with the verified byte offset and digests.
	lastCoord := codexCheckpointCoord{
		offsetEnd: cursor.CommittedOffset,
		prefixSHA: cursor.PrefixSHA256,
		tailSHA:   cursor.TailSHA256,
	}

	flushAtCoord := func(coord codexCheckpointCoord, targetTurnKey string, flushAll bool) {
		flushed := messages.popPending(targetTurnKey, flushAll)
		flushCodexDeferred(
			flushed, coord, turnKey, messages, livePending, liveKey,
			ref, expectedFileID, lastTime, currentCont, &drafts,
		)
	}

	// Flush any prior-turn pending fallbacks that were already triggered by an
	// earlier boundary (for example, partial-ACK resumption after a turn
	// boundary split across upload batches) BEFORE reading subsequent records
	// of the new turn so prior-turn messages stay strictly ahead of new-turn
	// messages.
	if len(messages.PendingQueue) > 0 {
		flushAtCoord(lastCoord, turnKey, false)
	}

	unsupported := 0
	var stopCoord *codexCheckpointCoord
	var fenceState *codexFenceLookahead

recordLoop:
	for recIdx, record := range records {
		beforeDrafts := len(drafts)
		recCoord := codexCheckpointCoord{
			offsetEnd: record.EndOffset,
			prefixSHA: record.PrefixSHA256,
			tailSHA:   record.TailSHA256,
		}
		object, ok := decodeObject(record.Line)
		if !ok {
			lastCoord = recCoord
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
			if fenceState != nil && fenceState.turnKey != turnKey {
				fenceState = nil
			}
			messages.resetActiveTurnPublished(turnKey)
			flushAtCoord(recCoord, turnKey, false)
			lastCoord = recCoord
			continue
		case "compacted", "compaction":
			payload := nested(object, "payload")
			content := fieldString(payload, "message")
			if content == "" {
				content = fieldString(payload, "summary")
			}
			drafts = append(drafts, collector.TurnDraft{
				NativeEntryID:   fieldString(payload, "id"),
				Role:            collector.RoleCompaction,
				Content:         content,
				NativeSeedHint:  foreign,
				OccurredAt:      occurredAt,
				SourceOffsetEnd: record.EndOffset,
			})
		case "response_item":
			payload := nested(object, "payload")
			if payload == nil {
				lastCoord = recCoord
				continue
			}
			entryID := fieldString(payload, "id")
			switch fieldString(payload, "type") {
			case "message":
				role := fieldString(payload, "role")
				if role != "user" && role != "assistant" {
					lastCoord = recCoord
					continue
				}
				text := contentText(fieldRaw(payload, "content"))
				if strings.TrimSpace(text) == "" {
					lastCoord = recCoord
					continue
				}
				pairKey := codexMirrorKey(turnKey, role, text)
				// Single-use one-to-one pairing:
				//   1. If an unmatched event_msg is waiting in PendingQueue
				//      (from an earlier page OR earlier in this page), consume
				//      exactly ONE queued event and emit this canonical record
				//      with its NativeEntryID (do NOT add a Canonical credit).
				//   2. Else if an earlier EOF poll already published a fallback
				//      event for this message, consume ONE Event credit and
				//      skip re-emitting so one native message never produces
				//      two duplicate turns.
				//   3. Else this canonical arrived first: record ONE Canonical
				//      credit so a subsequent event_msg mirror cancels cleanly.
				if consumed, ok := messages.consumePending(pairKey); ok {
					delete(livePending, liveKey(consumed))
				} else if messages.consumeEventCredit(turnKey, pairKey) {
					lastCoord = recCoord
					continue
				} else if messages.consumeReservedOverflow(turnKey, pairKey) {
					// Satisfied an earlier reserved fenced event_msg; emit
					// canonically without adding an extra Canonical credit.
				} else {
					if fenceState != nil && fenceState.turnKey == turnKey {
						// This canonical was counted in fenceState's ahead pool
						// before we reached it; consume that slot now that it is
						// already behind us (recorded as a Canonical credit).
						fenceState.reserveCanonical(pairKey)
					}
					messages.addCanonicalCredit(pairKey)
				}
				resolved, ok := roleOf(role)
				if !ok {
					lastCoord = recCoord
					continue
				}
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:   entryID,
					Role:            resolved,
					Model:           model,
					Content:         text,
					NativeSeedHint:  foreign,
					OccurredAt:      occurredAt,
					SourceOffsetEnd: record.EndOffset,
				})
			case "function_call", "custom_tool_call", "local_shell_call":
				payloadType := fieldString(payload, "type")
				name := fieldString(payload, "name")
				callID := fieldString(payload, "call_id")
				if callID == "" {
					callID = entryID
				}
				callInfo, structured, contentText := parseCodexToolCall(payloadType, name, payload)
				tools.record(callID, record, callInfo)
				drafts = append(drafts, collector.TurnDraft{
					NativeEntryID:     callID,
					Role:              collector.RoleToolCall,
					Model:             model,
					ToolName:          callInfo.Name,
					ToolClass:         callInfo.Class,
					Content:           contentText,
					StructuredPayload: structured,
					FilesTouched:      targetPaths(callInfo.Targets),
					ToolTargets:       callInfo.Targets,
					TargetOverflow:    callInfo.Overflow,
					NativeSeedHint:    foreign,
					OccurredAt:        occurredAt,
					SourceOffsetEnd:   record.EndOffset,
				})
			case "function_call_output", "custom_tool_call_output":
				callID := fieldString(payload, "call_id")
				info, resolved := tools.resolve(callID, true, ref.Path, expectedFileID, reconstructCodexCall)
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
					SourceOffsetEnd:   record.EndOffset,
				})
			}
		case "event_msg":
			payload := nested(object, "payload")
			if payload == nil {
				lastCoord = recCoord
				continue
			}
			switch fieldString(payload, "type") {
			case "task_started":
				if tid := fieldString(payload, "turn_id"); tid != "" {
					turnKey = opaqueKey("turn", tid)
					if fenceState != nil && fenceState.turnKey != turnKey {
						fenceState = nil
					}
					messages.resetActiveTurnPublished(turnKey)
					flushAtCoord(recCoord, turnKey, false)
				}
				lastCoord = recCoord
				continue
			case "user_message", "agent_message":
			default:
				lastCoord = recCoord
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
				lastCoord = recCoord
				continue
			}
			pairKey := codexMirrorKey(turnKey, role, text)
			// 1. Pair one-to-one with an earlier canonical response_item.
			if messages.consumeCanonicalCredit(pairKey) {
				lastCoord = recCoord
				continue
			}
			// 2. Otherwise enqueue in the single unified PendingQueue so a
			// later canonical response_item (either later in this page or on
			// the next page) consumes it one-to-one and keeps its NativeEntryID.
			// Unmatched entries flush cleanly at the next turn boundary or EOF.
			resolved, ok := roleOf(role)
			if !ok {
				lastCoord = recCoord
				continue
			}
			// Enforce the active-turn proof ceiling (PublishedEvents +
			// PendingQueue across polls) and OverflowFencedKey BEFORE
			// advancing past this record.
			if messages.isOverflowFenced(turnKey) || messages.activeTurnProofCount(turnKey) >= maxMessageLedger {
				messages.OverflowFencedKey = turnKey
				if fenceState == nil || fenceState.turnKey != turnKey {
					fenceState = buildCodexFenceLookahead(
						ctx, records, recIdx+1, turnKey, turnSeq,
						messages, ref.Path, expectedFileID, hasMorePages, scanNextOffset,
					)
				}
				if fenceState.reserveCanonical(pairKey) {
					// A distinct canonical response_item for this exact message
					// (beyond already-outstanding proof) appears later in the
					// same turn and will publish it canonically.
					if messages.reservedOverflowCount(turnKey) < maxMessageLedger {
						messages.addReservedOverflow(turnKey, pairKey)
						lastCoord = recCoord
						continue
					}
					// Reserved overflow cap reached: restore the unused slot and
					// stop at lastCoord (do NOT fall through to turnClosed and
					// double-emit an event whose canonical mirror exists ahead).
					fenceState.availableCanonical[pairKey]++
					unsupported++
					stopped := lastCoord
					stopCoord = &stopped
					break recordLoop
				}
				if !fenceState.turnClosed {
					// Neither a distinct canonical mirror for this message nor a
					// turn boundary appears ahead: STOP at lastCoord, leaving
					// this record unconsumed in the file until pairing or a
					// verified turn boundary releases the fence, and surface
					// Unsupported.
					unsupported++
					stopped := lastCoord
					stopCoord = &stopped
					break recordLoop
				}
				if fenceState.turnClosed {
					// The turn ends later in this file (on this page or a
					// verified subsequent page) and no unmatched canonical for
					// this message exists ahead in the turn; emit this fallback
					// directly without growing PublishedEvents past the cap.
					drafts = append(drafts, collector.TurnDraft{
						Role:               resolved,
						Model:              model,
						Content:            text,
						NativeSeedHint:     foreign,
						OccurredAt:         occurredAt,
						SourceOffsetEnd:    record.EndOffset,
						SourcePrefixSHA256: record.PrefixSHA256,
						SourceTailSHA256:   record.TailSHA256,
						RecordContinuation: encodeContinuation(currentCont()),
						DeferredCheckpoint: true,
					})
					lastCoord = recCoord
					continue
				}
			}
			pf := pendingFallbackEvent{
				Key:          pairKey,
				Offset:       record.Offset,
				RecordSHA256: lineSHA256(record.Line),
				TurnKey:      turnKey,
				ModelOffset:  modelOffset,
				HasModel:     hasModelOffset,
				Foreign:      foreign,
			}
			livePending[liveKey(pf)] = collector.TurnDraft{
				Role:           resolved,
				Model:          model,
				Content:        text,
				NativeSeedHint: foreign,
				OccurredAt:     occurredAt,
			}
			if !messages.enqueuePending(pf) {
				delete(livePending, liveKey(pf))
				unsupported++
				stopped := lastCoord
				stopCoord = &stopped
				break recordLoop
			}
		}
		stampRecordCheckpoint(drafts, beforeDrafts, record, currentCont())
		lastCoord = recCoord
	}
	// At EOF (no further pages pending), or right before an overflow fence,
	// flush any remaining deferred fallbacks that never received a canonical
	// response_item at the exact verified coordinate lastCoord.
	if stopCoord != nil {
		flushAtCoord(*stopCoord, turnKey, true)
	} else if !hasMorePages {
		flushAtCoord(lastCoord, turnKey, true)
	}
	return parseOutput{
		Session:      session,
		Turns:        drafts,
		Continuation: currentCont(),
		Unsupported:  unsupported + tools.lostCount(),
	}, stopCoord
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
// classification and exhaustive target extraction. For apply_patch, both
// classification and target parsing require the exact same input shape to
// pass a complete exhaustive parse with zero competing fields.
func parseCodexToolCall(payloadType, name string, payload jsonObject) (toolCallInfo, json.RawMessage, string) {
	rawInput, competing := codexSingleInput(payload)
	if competing {
		// Fail closed on competing arguments + input payloads.
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassOther,
			Overflow: true,
		}, nil, ""
	}
	structured := normalizeArguments(rawInput)
	contentText := ""
	if len(structured) == 0 {
		contentText, _ = decodeStructuredOrText(rawInput)
	}
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		// Select ONE input shape: structured JSON object if present, otherwise
		// raw JSON string (custom_tool_call freeform patch).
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
			}, structured, contentText
		}
		extracted := extractApplyPatchTargets(patchInput)
		if extracted.Overflow || len(extracted.Targets) == 0 {
			return toolCallInfo{
				Name:     name,
				Class:    collector.ToolClassOther,
				Overflow: true,
			}, structured, contentText
		}
		return toolCallInfo{
			Name:     name,
			Class:    collector.ToolClassFile,
			Targets:  extracted.Targets,
			Overflow: false,
		}, structured, contentText
	}
	class := codexToolClass(payloadType, name, payload, structured)
	allowMissing := class == collector.ToolClassFile && nameIn(name, codexWriteTools)
	extracted := extractToolTargets(name, structured, allowMissing)
	return toolCallInfo{
		Name:     name,
		Class:    class,
		Targets:  extracted.Targets,
		Overflow: extracted.Overflow,
	}, structured, contentText
}

// codexToolClass checks native payload type, shell evidence, and MCP evidence
// BEFORE the file-tool name allowlist so shell/MCP invocations and arbitrary
// custom_tool_call invocations (except Codex's built-in apply_patch with
// an exhaustively parsed single-source patch input) can never pass as built-in
// file tools on bare name alone.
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
		// built-in apply_patch whose single input passes exhaustive patch
		// parsing is a bounded file tool. All other custom_tool_call names fail
		// closed as Other.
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

// codexFileSchemaValid checks that a built-in function_call file tool uses a
// recognized structured schema whose keys do not include unknown extra path or
// command fields that target extraction could miss.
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
