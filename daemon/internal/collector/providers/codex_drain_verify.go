package providers

import (
	"context"
	"maps"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type codexDrainVerifyOutcome int

const (
	codexDrainVerifyOK codexDrainVerifyOutcome = iota
	codexDrainVerifyYield
	codexDrainVerifyAbort
	codexDrainVerifyRewrite
)

// codexVerifyClosedDrainRange validates [FenceOffset, BoundaryEndOff) for an
// active closed-turn drain within the single shared pollBudget.
//   - P2-R14b: Called whenever the drain will read from disk (never bypassed on
//     a fresh file open).
//   - P2-R14d: If full-range verification fails while B1 has an ACKed prefix
//     and remaining budget cannot also verify the ACK prefix in the same poll,
//     sets drain.RangeInvalidated = true and yields so the VERY NEXT poll skips
//     the already-failed full-range check and immediately verifies the ACK
//     prefix instead of starving forever!
func codexVerifyClosedDrainRange(
	ref collector.SourceRef,
	expectedFileID string,
	drain *codexClosedTurnDrain,
	messages *messageLedger,
	budget *codexPollBudget,
) codexDrainVerifyOutcome {
	if ref.Path == "" || len(drain.RangeChunkEnds) == 0 {
		return codexDrainVerifyOK
	}
	if !drain.RangeInvalidated {
		// Allow single-progress override ONLY when this poll has not already
		// done heavy probe/scan work (otherwise yield cleanly so the next poll
		// verifies the range with a fresh single poll budget!).
		allowRangeProgress := budget.recordsConsumed == 0 && budget.bytesConsumed <= 2*(64<<10)
		okRange, hitBud := codexVerifyRangeChunksBoundedMode(
			ref.Path, expectedFileID, drain.FenceOffset,
			drain.RangeChunkEnds, drain.RangeChunkSHAs, budget, allowRangeProgress,
		)
		if hitBud {
			return codexDrainVerifyYield
		}
		if okRange {
			return codexDrainVerifyOK
		}
		// Full range failed verification!
		if drain.B2Published || messages.ReliedRange != nil {
			return codexDrainVerifyRewrite
		}
		drain.RangeInvalidated = true
	}
	// Full range is invalidated; check whether an ACKed B1 prefix
	// [FenceOffset, CanonDrainOffset) is still intact.
	if drain.CanonAcked && drain.CanonDrainOffset > drain.FenceOffset {
		if len(drain.CanonChunkEnds) == 0 || len(drain.CanonChunkEnds) != len(drain.CanonChunkSHAs) ||
			drain.CanonChunkEnds[len(drain.CanonChunkEnds)-1] != drain.CanonDrainOffset {
			// P1-R14a: Never silently drop an ACKed B1 prefix without proof.
			return codexDrainVerifyRewrite
		}
		// Allow single-progress override ONLY when this poll has not already
		// spent bytes verifying the full range (otherwise yield with
		// RangeInvalidated=true so the next poll verifies the ACK prefix cleanly
		// within one single poll budget, P2-R14c, P2-R14d!).
		allowPrefixProgress := budget.recordsConsumed == 0 && budget.bytesConsumed <= 2*(64<<10)
		okPrefix, prefixHitBud := codexVerifyRangeChunksBoundedMode(
			ref.Path, expectedFileID, drain.FenceOffset,
			drain.CanonChunkEnds, drain.CanonChunkSHAs, budget, allowPrefixProgress,
		)
		if prefixHitBud {
			// Yield cleanly while keeping drain.RangeInvalidated = true so the
			// next poll immediately verifies ONLY the ACK prefix (P2-R14d).
			return codexDrainVerifyYield
		}
		if !okPrefix {
			// P1-R13a / P1-R14a: Bytes inside the already-ACKed B1 prefix
			// [FenceOffset, CanonDrainOffset) changed -> rotate incarnation!
			return codexDrainVerifyRewrite
		}
		messages.B1Ack = &codexB1AckProgress{
			TurnKey:          drain.TurnKey,
			FileID:           drain.FileID,
			FenceOffset:      drain.FenceOffset,
			CanonDrainOffset: drain.CanonDrainOffset,
			CanonPrefixSHA:   drain.CanonDrainPrefix,
			CanonTailSHA:     drain.CanonDrainTail,
			ChunkEnds:        append([]int64(nil), drain.CanonChunkEnds...),
			ChunkSHAs:        append([]string(nil), drain.CanonChunkSHAs...),
			LastTimeNano:     drain.LastTimeUnixNano,
			HasLastTime:      drain.HasLastTime,
			ModelOffset:      drain.ModelOffset,
			HasModelOffset:   drain.HasModelOffset,
			Foreign:          drain.Foreign,
			OwnSessionKey:    drain.OwnSessionKey,
			MetaOffset:       drain.MetaOffset,
			HasMetaOffset:    drain.HasMetaOffset,
			PreFenceProofs:   maps.Clone(drain.PreFenceProofs),
		}
	}
	messages.clearClosedDrain()
	messages.clearResolution()
	return codexDrainVerifyAbort
}

// codexMakeDrainScanner builds the single bounded range scanner shared by B1
// and B2. It reports segStart (the exact start offset that each record's
// PrefixRangeSHA256 is relative to, or -1 if relative to an earlier offset)
// and enforces the single unified pollBudget pre-I/O without replenishing
// budgets mid-poll (P1-R14a, P2-R14b, P2-R14c, P2-R14d).
func codexMakeDrainScanner(
	ctx context.Context,
	ref collector.SourceRef,
	expectedFileID string,
	records []collector.Record,
	startIdx int,
	scanStartOffset int64,
	inMemoryWindow bool,
	budget *codexPollBudget,
) func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record, int64) bool) (ok bool, hitBudget bool) {
	return func(fromPre, fromTail string, startOff, endOff int64, visit func(collector.Record, int64) bool) (ok bool, hitBudget bool) {
		if ref.Path == "" || inMemoryWindow {
			segStart := scanStartOffset
			if ref.Path == "" {
				segStart = -1
			}
			for i := startIdx; i < len(records); i++ {
				rec := records[i]
				if rec.Offset < startOff {
					continue
				}
				if endOff > 0 && rec.Offset >= endOff {
					break
				}
				if !budget.spendRecordLargePermitted(rec.EndOffset - rec.Offset) {
					return true, true
				}
				if !visit(rec, segStart) {
					return true, false
				}
				if budget.exhausted {
					return true, true
				}
			}
			return true, false
		}
		curOff := startOff
		curPre := fromPre
		curTail := fromTail
		for curOff < endOff {
			if budget.recordsLeft <= 0 {
				budget.exhausted = true
				return true, true
			}
			// P2-R14c / P2-R14d: Strict single poll budget; allow one large
			// record (>remaining budget, <=maxLineBytes) ONLY when 0 records
			// have been consumed yet in this poll so valid 1.4+ MiB records
			// always make guaranteed progress without repeating verification
			// forever.
			strictCap := budget.recordsConsumed > 0
			if strictCap && budget.bytesLeft <= 0 {
				budget.exhausted = true
				return true, true
			}
			pageMaxBytes := budget.bytesLeft
			pageMaxLines := budget.recordsLeft
			oversizedVerifyProgress := !strictCap && pageMaxBytes <= 0
			if oversizedVerifyProgress {
				// Range verification alone consumed >=2 MiB (e.g., a verified
				// >2 MiB closed turn with >65k no-ops); allow ONE bounded
				// progress page so multi-MiB turns advance steadily while
				// still charging all bytes against the single poll budget.
				pageMaxBytes = codexDrainPollMaxBytes
				if pageMaxLines > codexDrainPollMaxRecords {
					pageMaxLines = codexDrainPollMaxRecords
				}
			}
			segStart := curOff
			var recCharged int64
			var hitBudInCallback bool
			res, err := collector.ProbeJSONLPageStrict(
				ctx, ref.Path, expectedFileID,
				curOff, endOff, curPre, curTail,
				pageMaxBytes, pageMaxLines, strictCap,
				func(rec collector.Record) bool {
					recLen := rec.EndOffset - rec.Offset
					if oversizedVerifyProgress {
						if budget.recordsLeft <= 0 {
							budget.exhausted = true
							hitBudInCallback = true
							return false
						}
						budget.recordsLeft--
						budget.recordsConsumed++
						budget.bytesConsumed += recLen
					} else if !budget.spendRecordLargePermitted(recLen) {
						hitBudInCallback = true
						return false
					}
					recCharged += recLen
					return visit(rec, segStart)
				},
			)
			if oversizedVerifyProgress {
				budget.exhausted = true
			}
			if oversizedVerifyProgress && !res.More && !hitBudInCallback && res.NextOffset >= endOff {
				budget.exhausted = false
			}
			if extra := res.RawBytesRead - recCharged; extra > 0 {
				budget.chargeRawBytes(extra)
			}
			if err != nil || res.Rewritten {
				return false, false
			}
			if hitBudInCallback || budget.exhausted {
				return true, true
			}
			if oversizedVerifyProgress {
				return true, res.NextOffset < endOff
			}
			if res.Stopped || res.NextOffset <= curOff {
				return true, false
			}
			curOff = res.NextOffset
			curPre = res.PrefixSHA256
			curTail = res.TailSHA256
			if !res.More {
				break
			}
		}
		return true, false
	}
}

// codexReconstructB2Chunk reconstructs chunk event drafts strictly within the
// shared poll budget (P2-R10b, P2-R14c).
func codexReconstructB2Chunk(
	ctx context.Context,
	path, expectedFileID string,
	drain *codexClosedTurnDrain,
	closedTurnKey string,
	prog *codexDrainChunkProgress,
	budget *codexPollBudget,
) (out []codexChunkEvent, aborted bool, hitBudget bool) {
	if path == "" {
		return nil, true, false
	}
	curTime := codexDecodeTime(prog.ChunkBaseTS, prog.ChunkBaseHasTS)
	curModel := ""
	curModelOff := prog.ChunkBaseMod
	curHasModel := prog.ChunkBaseHasM
	if prog.ChunkBaseHasM {
		curModel = reconstructCodexModel(path, prog.ChunkBaseMod, expectedFileID)
	}
	curForeign := prog.ChunkBaseFor
	curOwnKey := prog.ChunkBaseOwn

	wantedOffs := make(map[int64]int, len(prog.EventOffsets))
	for i, off := range prog.EventOffsets {
		wantedOffs[off] = i
	}
	out = make([]codexChunkEvent, len(prog.EventOffsets))
	filled := 0

	curOff := prog.ChunkBaseOff
	curPre := prog.ChunkBasePre
	curTail := prog.ChunkBaseTail
	if curOff == 0 && prog.ChunkStartOff > 0 {
		curOff = prog.ChunkStartOff
		curPre = drain.SubPrefixSHA
		curTail = drain.SubTailSHA
	}
	for curOff < prog.ChunkEndOff {
		if budget != nil && budget.recordsLeft <= 0 {
			budget.exhausted = true
			return nil, false, true
		}
		strictReconCap := budget != nil && budget.recordsConsumed > 0
		if strictReconCap && budget.bytesLeft <= 0 {
			budget.exhausted = true
			return nil, false, true
		}
		maxB := int64(codexDrainPollMaxBytes)
		maxR := codexDrainPollMaxRecords
		if budget != nil {
			maxB = budget.bytesLeft
			maxR = budget.recordsLeft
		}
		oversizedVerifyRecon := !strictReconCap && maxB <= 0
		if oversizedVerifyRecon {
			maxB = codexDrainPollMaxBytes
			if maxR > codexDrainPollMaxRecords {
				maxR = codexDrainPollMaxRecords
			}
		}
		var recCharged int64
		res, err := collector.ProbeJSONLPageStrict(
			ctx, path, expectedFileID,
			curOff, prog.ChunkEndOff, curPre, curTail,
			maxB, maxR, strictReconCap,
			func(rec collector.Record) bool {
				recLen := rec.EndOffset - rec.Offset
				if budget != nil {
					if oversizedVerifyRecon {
						if budget.recordsLeft <= 0 {
							budget.exhausted = true
							return false
						}
						budget.recordsLeft--
						budget.recordsConsumed++
						budget.bytesConsumed += recLen
					} else if !budget.spendRecordLargePermitted(recLen) {
						return false
					}
				}
				recCharged += recLen
				object, ok := decodeObject(rec.Line)
				if !ok {
					return true
				}
				occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
				if occurredAt.IsZero() {
					occurredAt = curTime
				} else {
					curTime = occurredAt
				}
				switch fieldString(object, "type") {
				case "session_meta":
					payload := nested(object, "payload")
					if id := fieldString(payload, "id"); id != "" {
						key := opaqueKey("session", id)
						if curOwnKey == "" {
							curOwnKey = key
						}
						curForeign = curOwnKey != key
					}
				case "turn_context":
					payload := nested(object, "payload")
					if value := fieldString(payload, "model"); value != "" {
						curModel = value
						curModelOff = rec.Offset
						curHasModel = true
					}
				}
				if idx, want := wantedOffs[rec.Offset]; want {
					pairKey, roleStr, text, isEv := codexEventMirrorKey(object, closedTurnKey)
					resolved, validRole := roleOf(roleStr)
					if isEv && validRole {
						out[idx] = codexChunkEvent{
							pairKey:       pairKey,
							role:          resolved,
							text:          text,
							occurredAt:    occurredAt,
							model:         curModel,
							modelOffset:   curModelOff,
							hasModel:      curHasModel,
							foreign:       curForeign,
							ownSessionKey: curOwnKey,
							offset:        rec.Offset,
							endOffset:     rec.EndOffset,
							prefixSHA:     rec.PrefixSHA256,
							tailSHA:       rec.TailSHA256,
						}
						filled++
					}
				}
				return true
			},
		)
		if extra := res.RawBytesRead - recCharged; extra > 0 && budget != nil {
			budget.chargeRawBytes(extra)
		}
		if oversizedVerifyRecon && budget != nil {
			budget.exhausted = true
		}
		if err != nil || res.Rewritten {
			return nil, true, false
		}
		if budget != nil && budget.exhausted && res.NextOffset < prog.ChunkEndOff {
			return nil, false, true
		}
		if res.NextOffset <= curOff {
			return nil, true, false
		}
		curOff = res.NextOffset
		curPre = res.PrefixSHA256
		curTail = res.TailSHA256
		if !res.More {
			break
		}
	}
	if filled != len(prog.EventOffsets) {
		return nil, true, false
	}
	return out, false, false
}
