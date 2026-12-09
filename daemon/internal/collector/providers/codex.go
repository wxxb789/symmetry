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
	scanCoord := codexCheckpointCoord{
		offsetEnd: scan.NextOffset,
		prefixSHA: scan.PrefixSHA256,
		tailSHA:   scan.TailSHA256,
	}
	output, stopCoord := decodeCodexWithScan(ctx, scan.Records, ref, cursor, scan.More, scan.FileID, scanCoord)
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
	out, _ := decodeCodexWithScan(context.Background(), records, ref, cursor, false, cursor.FileID, codexCheckpointCoord{})
	return out
}

func decodeCodexWithScan(
	ctx context.Context,
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	hasMorePages bool,
	expectedFileID string,
	scanCoord codexCheckpointCoord,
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
	// Save initial live model for preMatch rollback when ref.Path is empty.
	var preMatchModel string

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
	var closedTurnKey string
	var closedCanonicals map[string]int
	matchedOverflow := make(map[string]int)
	// samePageCanonicals caches remaining unmatched canonical mirrors present
	// strictly inside records[recIdx+1:] for the current turn, excluding
	// canonicals already owed to PublishedEvents + PendingQueue.
	var samePageTurnKey string
	var samePageCanonicals map[string]int
	// matchedOverflowCount tracks total active entries in matchedOverflow.
	// Note: when len(matchedOverflow) > 0 and we reach the end of the page or
	// fence, any unsatisfied matchedOverflow would mean we skipped an event
	// without reaching its canonical; restorePreMatch guarantees we NEVER
	// commit past an unsatisfied matchedOverflow skip.
	// Rollback snapshot saved before the first active matchedOverflow skip so
	// fencing before that canonical arrives restores exact pre-skip state.
	var preMatchActive bool
	var preMatchCoord codexCheckpointCoord
	var preMatchDrafts int
	var preMatchContBytes []byte
	var preMatchLastTime time.Time
	var preMatchLivePending map[string]collector.TurnDraft
	restorePreMatch := func() bool {
		if !preMatchActive {
			return false
		}
		drafts = drafts[:preMatchDrafts]
		var restored codexContinuation
		_ = json.Unmarshal(preMatchContBytes, &restored)
		tools = newToolLedger(restored.Tools)
		messages = newMessageLedger(restored.Messages)
		ownSessionKey = restored.OwnSessionKey
		foreign = restored.Foreign
		modelOffset = restored.ModelOffset
		hasModelOffset = restored.HasModelOffset
		if hasModelOffset {
			model = reconstructCodexModel(ref.Path, modelOffset, expectedFileID)
			if model == "" {
				model = preMatchModel
			}
		} else {
			model = ""
		}
		turnKey = restored.TurnKey
		turnSeq = restored.TurnSeq
		lastTime = preMatchLastTime
		livePending = preMatchLivePending
		lastCoord = preMatchCoord
		clear(matchedOverflow)
		preMatchActive = false
		preMatchContBytes = nil
		preMatchLivePending = nil
		return true
	}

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
		prevLastTime := lastTime
		occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
		if occurredAt.IsZero() {
			occurredAt = lastTime
		}
		commitLastTime := func() {
			if !occurredAt.IsZero() {
				lastTime = occurredAt
			}
		}
		switch fieldString(object, "type") {
		case "session_meta":
			commitLastTime()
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
			commitLastTime()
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
			if closedTurnKey != "" && closedTurnKey != turnKey {
				closedTurnKey = ""
				closedCanonicals = nil
				clear(matchedOverflow)
			}
			if samePageTurnKey != "" && samePageTurnKey != turnKey {
				samePageTurnKey = ""
				samePageCanonicals = nil
			}
			messages.resetActiveTurnPublished(turnKey)
			flushAtCoord(recCoord, turnKey, false)
			lastCoord = recCoord
			continue
		case "compacted", "compaction":
			commitLastTime()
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
			commitLastTime()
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
				} else if matchedOverflow[pairKey] > 0 {
					// Satisfied an earlier overflow event_msg within this same
					// scan page; emit canonically without adding an extra
					// Canonical credit.
					matchedOverflow[pairKey]--
					if matchedOverflow[pairKey] == 0 {
						delete(matchedOverflow, pairKey)
					}
					if len(matchedOverflow) == 0 {
						preMatchActive = false
						preMatchContBytes = nil
						preMatchLivePending = nil
					}
				} else {
					if samePageTurnKey == turnKey && samePageCanonicals[pairKey] > 0 {
						samePageCanonicals[pairKey]--
					}
					if closedTurnKey == turnKey && closedCanonicals[pairKey] > 0 {
						// This canonical was counted in closedCanonicals while
						// ahead of the decoder; consume that slot now that it
						// is behind us (recorded as a Canonical credit).
						closedCanonicals[pairKey]--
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
				commitLastTime()
				lastCoord = recCoord
				continue
			}
			switch fieldString(payload, "type") {
			case "task_started":
				commitLastTime()
				if tid := fieldString(payload, "turn_id"); tid != "" {
					turnKey = opaqueKey("turn", tid)
					if closedTurnKey != "" && closedTurnKey != turnKey {
						closedTurnKey = ""
						closedCanonicals = nil
						clear(matchedOverflow)
					}
					if samePageTurnKey != "" && samePageTurnKey != turnKey {
						samePageTurnKey = ""
						samePageCanonicals = nil
					}
					messages.resetActiveTurnPublished(turnKey)
					flushAtCoord(recCoord, turnKey, false)
				}
				lastCoord = recCoord
				continue
			case "user_message", "agent_message":
			default:
				commitLastTime()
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
				commitLastTime()
				lastCoord = recCoord
				continue
			}
			pairKey := codexMirrorKey(turnKey, role, text)
			// 1. Pair one-to-one with an earlier canonical response_item.
			if messages.consumeCanonicalCredit(pairKey) {
				commitLastTime()
				lastCoord = recCoord
				continue
			}
			// 2. Otherwise enqueue in the single unified PendingQueue so a
			// later canonical response_item (either later in this page or on
			// the next page) consumes it one-to-one and keeps its NativeEntryID.
			// Unmatched entries flush cleanly at the next turn boundary or EOF.
			resolved, ok := roleOf(role)
			if !ok {
				commitLastTime()
				lastCoord = recCoord
				continue
			}
			// Enforce the active-turn proof ceiling (PublishedEvents +
			// PendingQueue across polls) BEFORE advancing past this record.
			// Never speculatively consume an overflow event based on a mirror
			// past the verified commit point:
			//   (1) If a distinct unmatched canonical mirror is ALREADY in the
			//       current scan page (records[recIdx+1:]), skip this event
			//       now so the canonical emits later in THIS SAME page (one
			//       turn, zero cursor-crossing speculation).
			//   (2) Else check/advance the resumable turn-closure probe. Once
			//       a distinct turn boundary closes the turn, emit fallback
			//       directly for unmatched overflow events (never growing
			//       PublishedEvents past maxMessageLedger). If a closed turn's
			//       canonical mirror lies on a later page beyond this scan
			//       page, emit fallback now ONLY if no canonical exists in the
			//       closed turn; if a canonical exists on a later page, stop
			//       before this record if progress was already made on this
			//       page so the next scan page brings the mirror into range,
			//       or emit fallback directly when recIdx == 0 (never losing
			//       the event on unread-suffix truncation).
			if messages.isOverflowFenced(turnKey) || messages.activeTurnProofCount(turnKey) >= maxMessageLedger {
				if samePageTurnKey != turnKey {
					samePageTurnKey = turnKey
					samePageCanonicals = codexSamePageAvailableCanonicals(
						records, recIdx+1, turnKey, turnSeq, messages, matchedOverflow,
					)
				}
				if samePageCanonicals[pairKey] > 0 {
					samePageCanonicals[pairKey]--
					if closedTurnKey == turnKey && closedCanonicals[pairKey] > 0 {
						closedCanonicals[pairKey]--
					}
					// Guard: only skip when pairKey's canonical actually lies
					// in the remaining records of this page (guaranteed by
					// samePageCanonicals) and save rollback state if this is
					// the first active skip.
					if !preMatchActive {
						preMatchActive = true
						preMatchCoord = lastCoord
						preMatchDrafts = len(drafts)
						preMatchContBytes = encodeContinuation(currentCont())
						preMatchLastTime = prevLastTime
						preMatchModel = model
						preMatchLivePending = make(map[string]collector.TurnDraft, len(livePending))
						for k, v := range livePending {
							preMatchLivePending[k] = v
						}
					}
					matchedOverflow[pairKey]++
					commitLastTime()
					lastCoord = recCoord
					continue
				}
				if closedTurnKey != turnKey {
					closed, probeMore := codexResolveFenceClosure(
						ctx, records, recIdx+1, turnKey, turnSeq,
						messages, ref.Path, expectedFileID, hasMorePages, scanCoord,
					)
					if !closed {
						savedResolution := messages.Resolution
						if !restorePreMatch() {
							lastTime = prevLastTime
						}
						messages.Resolution = savedResolution
						messages.OverflowFencedKey = turnKey
						stopped := lastCoord
						stopped.probeMore = probeMore
						if !probeMore {
							unsupported++
						}
						stopCoord = &stopped
						break recordLoop
					}
					avail, okClosed := codexClosedTurnAvailableCanonicals(
						ctx, records, recIdx+1, turnKey, turnSeq,
						messages, matchedOverflow, ref.Path, expectedFileID, scanCoord,
					)
					if !okClosed {
						if !restorePreMatch() {
							lastTime = prevLastTime
						}
						messages.OverflowFencedKey = turnKey
						messages.clearResolution()
						stopped := lastCoord
						stopped.probeMore = hasMorePages
						if !hasMorePages {
							unsupported++
						}
						stopCoord = &stopped
						break recordLoop
					}
					closedTurnKey = turnKey
					closedCanonicals = avail
					messages.OverflowFencedKey = turnKey
				}
				if closedCanonicals[pairKey] > 0 {
					// Mirror exists in this closed turn on a LATER scan page.
					// If we already made forward progress on this page, stop
					// BEFORE this event (More=true) so the next scan page
					// starts here and brings the mirror into the same page.
					if recIdx > 0 && len(matchedOverflow) == 0 {
						lastTime = prevLastTime
						stopped := lastCoord
						stopped.probeMore = true
						stopCoord = &stopped
						break recordLoop
					}
					if !restorePreMatch() {
						lastTime = prevLastTime
					}
					stopped := lastCoord
					stopped.probeMore = false
					unsupported++
					stopCoord = &stopped
					break recordLoop
				}
				// No unmatched canonical exists ahead in this verified closed
				// turn: emit this fallback directly without growing
				// PublishedEvents past maxMessageLedger.
				commitLastTime()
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
			commitLastTime()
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
				lastTime = prevLastTime
				unsupported++
				stopped := lastCoord
				stopCoord = &stopped
				break recordLoop
			}
			// A newly queued pending event claims one future canonical mirror
			// of pairKey so any already-computed ahead pools stay exact.
			if samePageTurnKey == turnKey && samePageCanonicals[pairKey] > 0 {
				samePageCanonicals[pairKey]--
			}
			if closedTurnKey == turnKey && closedCanonicals[pairKey] > 0 {
				closedCanonicals[pairKey]--
			}
		}
		stampRecordCheckpoint(drafts, beforeDrafts, record, currentCont())
		lastCoord = recCoord
	}
	// At EOF (no further pages pending), or right before an overflow fence,
	// flush any remaining deferred fallbacks that never received a canonical
	// response_item at the exact verified coordinate lastCoord.
	if stopCoord != nil {
		// Only flush remaining PendingQueue at a resting fence (EOF / genuine
		// open-turn fence). While the resumable resolution probe is still
		// advancing across pages (probeMore=true), keep PendingQueue intact
		// until the boundary or EOF is reached.
		if !stopCoord.probeMore {
			flushAtCoord(*stopCoord, turnKey, true)
		}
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
