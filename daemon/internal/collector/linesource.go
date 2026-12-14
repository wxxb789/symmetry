package collector

import (
	"context"
	"errors"
	"io"
)

// lineBuilder drives one bounded JSONL scan through a record decoder while
// owning every native checkpoint, deferred-emission queue entry, and fence
// decision.
type lineBuilder struct {
	ref      SourceRef
	scan     ScanResult
	decoder  LineDecoder
	session  DecoderSession
	start    SourceCursor
	queue    []DeferredSegment
	carried  map[deferredIdentity]struct{}
	view     deferredView
	lines    map[int64][]byte
	drafts   []TurnDraft
	marks    []turnSourceMark
	pageSeen bool
	unsupp   int

	stableOffset int64
	stablePrefix string
	stableTail   string

	lastRecordDefers    int
	lastRecordState     DecoderState
	lastRecordQueuePrev []DeferredSegment
}

// DecodeLines scans one JSONL source and drives one record decoder through the
// engine-owned checkpoint and deferred-emission machinery.
func DecodeLines(ctx context.Context, ref SourceRef, cursor SourceCursor, decoder LineDecoder, budget *PollBudget) (ParseDelta, error) {
	scan, err := ScanJSONLVerifiedBudget(ctx, ref, cursor, budget)
	if err != nil {
		return ParseDelta{}, err
	}
	start := cursor
	start.Revision = 0
	if scan.Rewritten {
		start.Continuation = nil
		start.Deferred = nil
		start.LastTurnSeq = 0
		start.CommittedOffset = 0
		start.PrefixSHA256 = ""
		start.TailSHA256 = ""
		start.SplitCheckpoint = nil
	}
	session, err := decoder.Open(ref, start, scan.Rewritten)
	if err != nil {
		return ParseDelta{}, err
	}
	builder := &lineBuilder{
		ref:          ref,
		scan:         scan,
		decoder:      decoder,
		session:      session,
		start:        start,
		queue:        cloneDeferred(start.Deferred),
		carried:      deferredIdentities(start.Deferred),
		lines:        make(map[int64][]byte, len(scan.Records)),
		stableOffset: start.CommittedOffset,
		stablePrefix: start.PrefixSHA256,
		stableTail:   start.TailSHA256,
	}
	builder.view = deferredView{queue: &builder.queue}
	isolated := scan.OversizedSingleLine && len(scan.Records) == 1
	for _, record := range scan.Records {
		builder.lines[record.Offset] = record.Line
		step, err := session.Decode(record, DecodeRecordContext{IsolatedOversized: isolated, Deferred: builder.view})
		if err != nil {
			return ParseDelta{}, err
		}
		if err := builder.apply(step, record); err != nil {
			return ParseDelta{}, err
		}
		transient := false
		if step.Flush != nil {
			transient, err = builder.flush(*step.Flush, record.EndOffset, record.PrefixSHA256, record.TailSHA256)
			if err != nil {
				return ParseDelta{}, err
			}
			if transient {
				return builder.fencedDelta(), nil
			}
			if step.ResumeAfterFlush != nil {
				step.ResumeAfterFlush()
			}
		}
		if step.HoldAfterFlush {
			delta := builder.fencedDelta()
			delta.NextOffset = builder.stableOffset
			delta.More = true
			delta.OversizedSingleLine = false
			delta.OversizedRecordOffsetEnd = 0
			return delta, nil
		}
		builder.stableOffset = record.EndOffset
		builder.stablePrefix = record.PrefixSHA256
		builder.stableTail = record.TailSHA256
	}
	finish, err := session.Finish(scan.More, DecodeRecordContext{IsolatedOversized: isolated, Deferred: builder.view})
	if err != nil {
		return ParseDelta{}, err
	}
	if finish.Flush != nil {
		transient, err := builder.finishFlush(*finish.Flush)
		if err != nil {
			return ParseDelta{}, err
		}
		if transient {
			if isolated && scan.More {
				return builder.scanEndFencedDelta(), nil
			}
			return builder.rolledBackDelta(), nil
		}
	}
	return builder.delta(), nil
}

// apply consumes one decode step: cancels, deferred queueing, and draft
// checkpoint stamping all happen here so decoders never touch engine fields.
func (b *lineBuilder) apply(step DecodeStep, record Record) error {
	b.queue = removeDeferredKeys(b.queue, step.Cancel)
	queueBefore := cloneDeferred(b.queue)
	stamped := make([]DeferredSegment, 0, len(step.Defer))
	for _, segment := range step.Defer {
		segment.Offset = record.Offset
		segment.EndOffset = record.EndOffset
		segment.SHA256 = hashHex(record.Line)
		stamped = append(stamped, segment)
	}
	queue, err := appendDeferred(b.queue, stamped)
	if err != nil {
		return err
	}
	b.queue = queue
	b.lastRecordDefers = len(stamped)
	b.lastRecordState = step.State
	b.lastRecordQueuePrev = queueBefore
	if len(step.Drafts) > 0 {
		digest := hashHex(record.Line)
		for i := range step.Drafts {
			draft := &step.Drafts[i]
			draft.SourceOffsetEnd = record.EndOffset
			draft.SourcePrefixSHA256 = record.PrefixSHA256
			draft.SourceTailSHA256 = record.TailSHA256
			draft.SourceRecordDigest = digest
			draft.RecordContinuation = step.State
			draft.OriginOffsetEnd = 0
			draft.DeferredCheckpoint = false
			draft.RecordSession = cloneSession(step.Session)
		}
		for range step.Drafts {
			b.marks = append(b.marks, turnSourceMark{
				offsetEnd:     record.EndOffset,
				prefixSHA:     record.PrefixSHA256,
				tailSHA:       record.TailSHA256,
				recordDigest:  digest,
				continuation:  step.State,
				session:       step.Session,
				deferredQueue: cloneDeferred(b.queue),
			})
		}
		b.drafts = append(b.drafts, step.Drafts...)
		b.pageSeen = true
	}
	return nil
}

// flush materializes every queued segment selected by req in FIFO order.
// A transient failure leaves the failed segment and every later queued segment
// in place and returns true.
func (b *lineBuilder) flush(req FlushRequest, boundaryOffset int64, prefix, tail string) (bool, error) {
	for {
		segment, ok := nextFlushCandidate(b.queue, req)
		if !ok {
			return false, nil
		}
		line, err := b.recordLine(segment)
		if err != nil {
			if errors.Is(err, ErrDeferredTerminal) {
				b.queue = removeDeferredKeys(b.queue, []string{segment.Key})
				b.unsupp++
				continue
			}
			return true, nil
		}
		materialized, err := b.session.Materialize(segment, line)
		if err != nil {
			if errors.Is(err, ErrDeferredTransient) {
				return true, nil
			}
			b.queue = removeDeferredKeys(b.queue, []string{segment.Key})
			b.unsupp++
			continue
		}
		b.queue = removeDeferredKeys(b.queue, []string{segment.Key})
		b.appendDeferredDraft(segment, materialized, boundaryOffset, prefix, tail, b.session.Session())
	}
}

// finishFlush drains the end-of-scan queue. Deferred segments carried over from
// an earlier scan are emitted before this scan's ordinary drafts so a recovered
// transcript keeps its exact native order.
func (b *lineBuilder) finishFlush(req FlushRequest) (bool, error) {
	if len(b.carried) > 0 && b.pageSeen {
		carriedSession, err := b.decoder.Open(b.ref, b.start, b.scan.Rewritten)
		if err != nil {
			return false, err
		}
		var carriedDrafts []TurnDraft
		var carriedMarks []turnSourceMark
		var emitted []DeferredSegment
		for _, segment := range cloneDeferred(b.queue) {
			if _, ok := b.carried[deferredIdentityOf(segment)]; !ok {
				continue
			}
			line, err := b.recordLine(segment)
			if err != nil {
				if errors.Is(err, ErrDeferredTerminal) {
					b.queue = removeDeferredKeys(b.queue, []string{segment.Key})
					b.unsupp++
					continue
				}
				return true, nil
			}
			materialized, err := carriedSession.Materialize(segment, line)
			if err != nil {
				if errors.Is(err, ErrDeferredTransient) {
					return true, nil
				}
				b.queue = removeDeferredKeys(b.queue, []string{segment.Key})
				b.unsupp++
				continue
			}
			b.queue = removeDeferredKeys(b.queue, []string{segment.Key})
			draft := b.deferredDraft(segment, materialized, b.start.CommittedOffset, b.start.PrefixSHA256, b.start.TailSHA256, b.start.Session)
			carriedDrafts = append(carriedDrafts, draft)
			carriedMarks = append(carriedMarks, turnSourceMark{
				offsetEnd:       draft.SourceOffsetEnd,
				originOffsetEnd: draft.OriginOffsetEnd,
				prefixSHA:       draft.SourcePrefixSHA256,
				tailSHA:         draft.SourceTailSHA256,
				continuation:    draft.RecordContinuation,
				session:         draft.RecordSession,
				deferred:        true,
				deferredQueue:   cloneDeferred(b.queue),
			})
			emitted = append(emitted, segment)
		}
		if len(carriedDrafts) > 0 {
			b.session.ApplyDeferredCredits(emitted)
			b.drafts = append(carriedDrafts, b.drafts...)
			b.marks = append(carriedMarks, b.marks...)
			keys := make(map[string]struct{}, len(emitted))
			for _, segment := range emitted {
				keys[segment.Key] = struct{}{}
			}
			reconcileDeferredSnapshots(b.marks[len(carriedMarks):], keys)
			for i := len(carriedMarks); i < len(b.drafts); i++ {
				reconciled, rerr := b.session.Reconcile(b.drafts[i].RecordContinuation, emitted)
				if rerr != nil {
					return false, rerr
				}
				b.drafts[i].RecordContinuation = reconciled
			}
		}
	}
	return b.flush(req, b.stableOffset, b.stablePrefix, b.stableTail)
}

func (b *lineBuilder) deferredDraft(
	segment DeferredSegment,
	materialized Materialized,
	boundaryOffset int64,
	prefix, tail string,
	session *CollectedSession,
) TurnDraft {
	draft := materialized.Draft
	draft.SourceOffsetEnd = boundaryOffset
	draft.SourcePrefixSHA256 = prefix
	draft.SourceTailSHA256 = tail
	draft.OriginOffsetEnd = segment.EndOffset
	draft.RecordContinuation = materialized.Continuation
	draft.DeferredCheckpoint = true
	draft.RecordSession = cloneSession(materialized.Session)
	if draft.RecordSession == nil {
		draft.RecordSession = cloneSession(session)
	}
	return draft
}

func (b *lineBuilder) appendDeferredDraft(
	segment DeferredSegment,
	materialized Materialized,
	boundaryOffset int64,
	prefix, tail string,
	session *CollectedSession,
) {
	draft := b.deferredDraft(segment, materialized, boundaryOffset, prefix, tail, session)
	b.drafts = append(b.drafts, draft)
	b.marks = append(b.marks, turnSourceMark{
		offsetEnd:       draft.SourceOffsetEnd,
		originOffsetEnd: draft.OriginOffsetEnd,
		prefixSHA:       draft.SourcePrefixSHA256,
		tailSHA:         draft.SourceTailSHA256,
		recordDigest:    draft.SourceRecordDigest,
		continuation:    draft.RecordContinuation,
		session:         draft.RecordSession,
		deferred:        true,
		deferredQueue:   cloneDeferred(b.queue),
	})
}

func (b *lineBuilder) recordLine(segment DeferredSegment) ([]byte, error) {
	if line, ok := b.lines[segment.Offset]; ok {
		if hashHex(line) == segment.SHA256 {
			return line, nil
		}
		return nil, ErrDeferredTerminal
	}
	line, err := ReadRecordAtFn(b.ref.Path, segment.Offset, b.scan.FileID)
	if err != nil {
		if errors.Is(err, ErrSourceChangedDuringRead) || errors.Is(err, io.EOF) {
			return nil, ErrDeferredTerminal
		}
		return nil, ErrDeferredTransient
	}
	if hashHex(line) != segment.SHA256 {
		return nil, ErrDeferredTerminal
	}
	return line, nil
}

func (b *lineBuilder) baseDelta() ParseDelta {
	return DeltaFromScan(b.scan, b.drafts)
}

func (b *lineBuilder) fencedDelta() ParseDelta {
	delta := b.baseDelta()
	delta.NextOffset = b.stableOffset
	delta.PrefixSHA256 = b.stablePrefix
	delta.TailSHA256 = b.stableTail
	delta.More = false
	delta.Continuation = b.session.Continuation()
	delta.Deferred = cloneDeferred(b.queue)
	delta.TurnDeferred = b.turnDeferred()
	delta.Session = b.session.Session()
	delta.Unsupported = b.session.Unsupported() + b.unsupp
	if delta.Session != nil {
		delta.FallbackTime = delta.Session.StartedAt
	}
	return delta
}

func (b *lineBuilder) rolledBackDelta() ParseDelta {
	delta := DeltaFromScan(b.scan, nil)
	delta.NextOffset = b.start.CommittedOffset
	delta.PrefixSHA256 = b.start.PrefixSHA256
	delta.TailSHA256 = b.start.TailSHA256
	delta.More = false
	delta.Continuation = append([]byte(nil), b.start.Continuation...)
	delta.Deferred = cloneDeferred(b.start.Deferred)
	delta.Session = nil
	if b.start.Session != nil {
		delta.FallbackTime = b.start.Session.StartedAt
	}
	return delta
}

// scanEndFencedDelta holds a poll that stopped on an isolated oversized line
// after flushing its own deferred event failed transiently. The line itself was
// consumed; the poll stops without advancing further.
func (b *lineBuilder) scanEndFencedDelta() ParseDelta {
	delta := b.baseDelta()
	delta.NextOffset = b.scan.NextOffset
	delta.PrefixSHA256 = b.scan.PrefixSHA256
	delta.TailSHA256 = b.scan.TailSHA256
	delta.More = false
	delta.Continuation = b.session.Continuation()
	delta.Deferred = cloneDeferred(b.queue)
	delta.TurnDeferred = b.turnDeferred()
	delta.Session = b.session.Session()
	delta.Unsupported = b.session.Unsupported() + b.unsupp
	if delta.Session != nil {
		delta.FallbackTime = delta.Session.StartedAt
	}
	return delta
}

func (b *lineBuilder) delta() ParseDelta {
	delta := b.baseDelta()
	delta.Continuation = b.session.Continuation()
	delta.Deferred = cloneDeferred(b.queue)
	delta.TurnDeferred = b.turnDeferred()
	delta.Session = b.session.Session()
	delta.Unsupported = b.session.Unsupported() + b.unsupp
	if delta.Session != nil {
		delta.FallbackTime = delta.Session.StartedAt
	}
	if b.scan.OversizedSingleLine && len(b.scan.Records) == 1 &&
		b.lastRecordDefers > 0 && len(b.lastRecordState) > 0 {
		delta.RetiredContinuation = append([]byte(nil), b.lastRecordState...)
		delta.RetiredDeferred = cloneDeferred(b.lastRecordQueuePrev)
		delta.HasRetiredCont = true
	}
	return delta
}

func cloneSession(session *CollectedSession) *CollectedSession {
	if session == nil {
		return nil
	}
	copied := *session
	return &copied
}

// turnDeferred materializes the per-draft deferred queue checkpoints computed
// by the engine so partial-ACK reconciliation can rewind the queue exactly.
func (b *lineBuilder) turnDeferred() [][]DeferredSegment {
	if len(b.marks) == 0 {
		return nil
	}
	out := make([][]DeferredSegment, len(b.marks))
	for i := range b.marks {
		out[i] = cloneDeferred(b.marks[i].deferredQueue)
	}
	return out
}
