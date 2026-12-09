package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// codexContinuation persists ONLY bounded, opaque non-secret continuation
// state: hashed pending call keys + offsets, hashed own-session/turn markers,
// byte offset of the last turn_context model record, and resumable resolution
// probe coordinates when a turn overflows the 512-entry proof cap. Raw model
// names, tool names, targets, or message text are never persisted.
type codexContinuation struct {
	Tools          *toolLedger    `json:"t,omitempty"`
	OwnSessionKey  string         `json:"os,omitempty"`
	Foreign        bool           `json:"f,omitempty"`
	ModelOffset    int64          `json:"mo,omitempty"`
	HasModelOffset bool           `json:"hm,omitempty"`
	TurnKey        string         `json:"tk,omitempty"`
	TurnSeq        int            `json:"ts,omitempty"`
	Messages       *messageLedger `json:"m,omitempty"`
}

// pendingFallbackEvent holds an unpaired event_msg in the single unified
// pairing queue (covering both same-page and cross-page pairings). It stores
// ONLY opaque byte offset and SHA-256 fingerprint (never raw text) until
// either a matching canonical response_item consumes it one-to-one (keeping
// the canonical NativeEntryID) or a turn/EOF boundary flushes it.
type pendingFallbackEvent struct {
	Key          string `json:"k"`
	Offset       int64  `json:"o"`
	RecordSHA256 string `json:"h"`
	TurnKey      string `json:"tk,omitempty"`
	ModelOffset  int64  `json:"mo,omitempty"`
	HasModel     bool   `json:"hm,omitempty"`
	Foreign      bool   `json:"f,omitempty"`
}

// messageCounter tracks unpaired counts per opaque (turnScope, role,
// contentHash) key:
//   - Canonical: emitted canonical response_items awaiting an event_msg mirror
//     (each cancels at most one event_msg one-to-one).
//   - Event: legacy fallback event_msg credits.
type messageCounter struct {
	Canonical int `json:"c,omitempty"`
	Event     int `json:"e,omitempty"`
}

// codexResolutionProbe stores a verified, resumable read-only scan coordinate
// used while a fenced turn is searching ahead for either:
//   - a distinct turn-key boundary (turn closed), or
//   - EOF (still open).
//
// All offsets and digests are verified against the live file on every probe
// step and discarded on any rewrite, truncation, or turn advance.
type codexResolutionProbe struct {
	TurnKey        string `json:"tk,omitempty"`
	FileID         string `json:"fid,omitempty"`
	ScanOffset     int64  `json:"so,omitempty"`
	ScanPrefixSHA  string `json:"sp,omitempty"`
	ScanTailSHA    string `json:"st,omitempty"`
	ScanTurnSeq    int    `json:"sts,omitempty"`
	Closed         bool   `json:"cl,omitempty"`
	BoundaryOffset int64  `json:"bo,omitempty"`
	BoundaryPrefix string `json:"bp,omitempty"`
	BoundaryTail   string `json:"bt,omitempty"`
}

type messageLedger struct {
	Values            map[string]messageCounter `json:"v,omitempty"`
	Order             []string                  `json:"o,omitempty"`
	PendingQueue      []pendingFallbackEvent    `json:"pf,omitempty"`
	PublishedTurnKey  string                    `json:"ptk,omitempty"`
	PublishedEvents   map[string]int            `json:"pe,omitempty"`
	OverflowFencedKey string                    `json:"ofk,omitempty"`
	Resolution        *codexResolutionProbe     `json:"rp,omitempty"`
}

func newMessageLedger(ledger *messageLedger) *messageLedger {
	if ledger == nil {
		return &messageLedger{
			Values:          make(map[string]messageCounter, 16),
			PublishedEvents: make(map[string]int, 16),
		}
	}
	if ledger.Values == nil {
		ledger.Values = make(map[string]messageCounter, 16)
	}
	if ledger.PublishedEvents == nil {
		ledger.PublishedEvents = make(map[string]int, 16)
	}
	return ledger
}

func (l *messageLedger) touch(key string) {
	if _, exists := l.Values[key]; !exists {
		l.Order = append(l.Order, key)
	}
}

func (l *messageLedger) trim() {
	for len(l.Order) > maxMessageLedger {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Values, oldest)
	}
}

// activeTurnProofCount returns the total outstanding fallback proof entries
// held for turnKey across BOTH already-published fallback credits (accumulated
// across polls) and currently queued pending fallbacks in PendingQueue.
func (l *messageLedger) activeTurnProofCount(turnKey string) int {
	if l == nil {
		return 0
	}
	total := 0
	if l.PublishedTurnKey == turnKey {
		for _, cnt := range l.PublishedEvents {
			if cnt > 0 {
				total += cnt
			}
		}
	}
	for _, pf := range l.PendingQueue {
		if pf.TurnKey == turnKey {
			total++
		}
	}
	return total
}

// isOverflowFenced reports whether the active turn is currently fenced at the
// maxMessageLedger proof ceiling.
func (l *messageLedger) isOverflowFenced(turnKey string) bool {
	if l == nil {
		return false
	}
	return l.OverflowFencedKey != "" && l.OverflowFencedKey == turnKey
}

// releaseFenceIfUnderCap clears OverflowFencedKey once canonical pairing has
// freed proof capacity below maxMessageLedger for turnKey.
func (l *messageLedger) releaseFenceIfUnderCap(turnKey string) {
	if l == nil || !l.isOverflowFenced(turnKey) {
		return
	}
	if l.activeTurnProofCount(turnKey) < maxMessageLedger {
		l.OverflowFencedKey = ""
	}
}

// consumePending removes the earliest queued fallback event matching key
// (one-to-one across both current-page and cross-page entries) and returns
// it so callers can clean up any matching in-memory draft cache.
func (l *messageLedger) consumePending(key string) (pendingFallbackEvent, bool) {
	if l == nil || key == "" {
		return pendingFallbackEvent{}, false
	}
	for i, pf := range l.PendingQueue {
		if pf.Key == key {
			l.PendingQueue = append(l.PendingQueue[:i], l.PendingQueue[i+1:]...)
			l.releaseFenceIfUnderCap(pf.TurnKey)
			return pf, true
		}
	}
	return pendingFallbackEvent{}, false
}

// addCanonicalCredit records one emitted canonical response_item awaiting its
// event_msg mirror. Call ONLY when this canonical did NOT already consume a
// preceding/deferred event_msg so one canonical can never cancel two events.
func (l *messageLedger) addCanonicalCredit(key string) {
	if l == nil || key == "" {
		return
	}
	l.touch(key)
	cnt := l.Values[key]
	cnt.Canonical++
	l.Values[key] = cnt
	l.trim()
}

// addEventCredit records one fallback event_msg that was already published for
// an active turn. Active-turn published fallback credits live in
// PublishedEvents (never silently evicted by maxMessageLedger) and are cleared
// once the active turn advances to a new turnKey.
func (l *messageLedger) addEventCredit(turnKey, key string) {
	if l == nil || key == "" {
		return
	}
	if l.PublishedEvents == nil {
		l.PublishedEvents = make(map[string]int, 16)
	}
	if l.PublishedTurnKey != turnKey {
		clear(l.PublishedEvents)
		l.PublishedTurnKey = turnKey
	}
	l.PublishedEvents[key]++
}

// resetActiveTurnPublished clears active-turn published fallback credits and
// overflow fence once Codex advances to a distinct turn.
func (l *messageLedger) resetActiveTurnPublished(newTurnKey string) {
	if l == nil {
		return
	}
	if l.PublishedTurnKey != "" && l.PublishedTurnKey != newTurnKey {
		clear(l.PublishedEvents)
		l.PublishedTurnKey = ""
	}
	if l.OverflowFencedKey != "" && l.OverflowFencedKey != newTurnKey {
		l.OverflowFencedKey = ""
	}
	if l.Resolution != nil && l.Resolution.TurnKey != newTurnKey {
		l.Resolution = nil
	}
}

func (l *messageLedger) clearResolution() {
	if l != nil {
		l.Resolution = nil
	}
}

// hasClosedResolution reports whether the active fenced turn has a verified
// distinct turn boundary strictly ahead of currentOffset.
func (l *messageLedger) hasClosedResolution(turnKey, fileID string, currentOffset int64) bool {
	if l == nil || l.Resolution == nil || !l.Resolution.Closed {
		return false
	}
	if l.Resolution.TurnKey != turnKey {
		return false
	}
	if fileID != "" && l.Resolution.FileID != "" && l.Resolution.FileID != fileID {
		return false
	}
	return l.Resolution.BoundaryOffset > currentOffset
}

// hasOpenCapacity reports whether turnKey can accept another fallback proof
// without exceeding maxMessageLedger.
func (l *messageLedger) hasOpenCapacity(turnKey string) bool {
	return l != nil && !l.isOverflowFenced(turnKey) && l.activeTurnProofCount(turnKey) < maxMessageLedger
}

// consumeEventCredit consumes one published-fallback Event credit one-to-one.
func (l *messageLedger) consumeEventCredit(turnKey, key string) bool {
	if l == nil || key == "" {
		return false
	}
	if l.PublishedTurnKey == turnKey && l.PublishedEvents[key] > 0 {
		l.PublishedEvents[key]--
		if l.PublishedEvents[key] == 0 {
			delete(l.PublishedEvents, key)
		}
		l.releaseFenceIfUnderCap(turnKey)
		return true
	}
	cnt := l.Values[key]
	if cnt.Event > 0 {
		cnt.Event--
		l.Values[key] = cnt
		return true
	}
	return false
}

// consumeCanonicalCredit consumes one Canonical credit for an event_msg mirror.
func (l *messageLedger) consumeCanonicalCredit(key string) bool {
	if l == nil || key == "" {
		return false
	}
	cnt := l.Values[key]
	if cnt.Canonical > 0 {
		cnt.Canonical--
		l.Values[key] = cnt
		return true
	}
	return false
}

// enqueuePending pushes an unmatched event_msg onto the single unified pairing
// queue up to maxMessageLedger total active-turn proofs (PublishedEvents +
// PendingQueue across polls). When the active turn is already at or above the
// cap (or already fenced), refuse silent eviction, set OverflowFencedKey, and
// return ok=false so the caller fences before advancing past this record.
func (l *messageLedger) enqueuePending(ev pendingFallbackEvent) bool {
	if l.isOverflowFenced(ev.TurnKey) || l.activeTurnProofCount(ev.TurnKey) >= maxMessageLedger {
		l.OverflowFencedKey = ev.TurnKey
		return false
	}
	l.PendingQueue = append(l.PendingQueue, ev)
	return true
}

// popPending removes and returns queued fallback events belonging to a turn
// other than currentTurnKey (or all queued events when flushAll is true).
func (l *messageLedger) popPending(currentTurnKey string, flushAll bool) []pendingFallbackEvent {
	if l == nil || len(l.PendingQueue) == 0 {
		return nil
	}
	if flushAll {
		flushed := l.PendingQueue
		l.PendingQueue = nil
		return flushed
	}
	var flushed []pendingFallbackEvent
	kept := l.PendingQueue[:0]
	for _, pf := range l.PendingQueue {
		if pf.TurnKey != currentTurnKey {
			flushed = append(flushed, pf)
		} else {
			kept = append(kept, pf)
		}
	}
	l.PendingQueue = kept
	return flushed
}

// codexCheckpointCoord holds the verified file byte coordinate and parser-bound
// head/tail digests at a scan or record boundary.
type codexCheckpointCoord struct {
	offsetEnd   int64
	prefixSHA   string
	tailSHA     string
	probeMore   bool
	probeActive bool
}

// flushCodexDeferred emits every deferred fallback in flushed at the exact
// verified boundary coordinate coord. Each emitted draft is marked
// DeferredCheckpoint=true and stamped with its own exact RecordContinuation
// containing ONLY the remaining unemitted suffix flushed[i+1:] (plus any
// still-pending events in messages.PendingQueue), while credit for flushed[i]
// is already recorded. This lets batching split cleanly under all three wire
// limits (100 turns, 2 MiB decompressed, 512 KiB compressed) and guarantees
// partial-ACK revocation never replays already-ACKed fallbacks or leaks future
// decoder state onto an earlier byte offset.
func flushCodexDeferred(
	flushed []pendingFallbackEvent,
	coord codexCheckpointCoord,
	currentTurnKey string,
	messages *messageLedger,
	livePending map[string]collector.TurnDraft,
	liveKey func(pendingFallbackEvent) string,
	ref collector.SourceRef,
	expectedFileID string,
	lastTime time.Time,
	currentCont func() codexContinuation,
	drafts *[]collector.TurnDraft,
) {
	if len(flushed) == 0 {
		return
	}
	savedQueue := messages.PendingQueue
	for i, pf := range flushed {
		var draft collector.TurnDraft
		var ok bool
		if d, found := livePending[liveKey(pf)]; found {
			delete(livePending, liveKey(pf))
			draft, ok = d, true
		} else {
			draft, ok = reconstructCodexFallbackEvent(ref.Path, expectedFileID, pf, lastTime)
		}
		if !ok {
			continue
		}
		if pf.TurnKey == currentTurnKey {
			messages.addEventCredit(pf.TurnKey, pf.Key)
		}
		remaining := flushed[i+1:]
		if len(remaining) > 0 || len(savedQueue) > 0 {
			combined := make([]pendingFallbackEvent, 0, len(remaining)+len(savedQueue))
			combined = append(combined, remaining...)
			combined = append(combined, savedQueue...)
			messages.PendingQueue = combined
		} else {
			messages.PendingQueue = nil
		}
		contSnap := encodeContinuation(currentCont())
		messages.PendingQueue = savedQueue

		draft.SourceOffsetEnd = coord.offsetEnd
		draft.SourcePrefixSHA256 = coord.prefixSHA
		draft.SourceTailSHA256 = coord.tailSHA
		draft.RecordContinuation = contSnap
		draft.DeferredCheckpoint = true
		*drafts = append(*drafts, draft)
	}
	messages.PendingQueue = savedQueue
}

// codexMirrorKey returns an opaque hashed key scoped to the native turn id,
// role, and content digest so canonical response_item and event_msg mirrors
// correlate regardless of timestamp drift or arrival order without persisting
// raw text or collapsing separate messages across turns.
func codexMirrorKey(turnKey, role, text string) string {
	return opaqueKey("codex_msg", turnKey+"\x00"+role+"\x00"+strings.TrimSpace(text))
}

func reconstructCodexModel(path string, offset int64, expectedFileID string) string {
	if path == "" || offset < 0 {
		return ""
	}
	line, err := readRecordAt(path, offset, expectedFileID)
	if err != nil {
		return ""
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "turn_context" {
		return ""
	}
	return fieldString(nested(object, "payload"), "model")
}

func reconstructCodexFallbackEvent(
	path string,
	expectedFileID string,
	pf pendingFallbackEvent,
	fallbackTime time.Time,
) (collector.TurnDraft, bool) {
	if path == "" || pf.Offset < 0 || pf.RecordSHA256 == "" {
		return collector.TurnDraft{}, false
	}
	line, err := readRecordAt(path, pf.Offset, expectedFileID)
	if err != nil || lineSHA256(line) != pf.RecordSHA256 {
		return collector.TurnDraft{}, false
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "event_msg" {
		return collector.TurnDraft{}, false
	}
	payload := nested(object, "payload")
	if payload == nil {
		return collector.TurnDraft{}, false
	}
	evType := fieldString(payload, "type")
	role := "user"
	if evType == "agent_message" {
		role = "assistant"
	} else if evType != "user_message" {
		return collector.TurnDraft{}, false
	}
	text := fieldString(payload, "message")
	if strings.TrimSpace(text) == "" {
		text = contentText(fieldRaw(payload, "content"))
	}
	if strings.TrimSpace(text) == "" {
		return collector.TurnDraft{}, false
	}
	resolved, ok := roleOf(role)
	if !ok {
		return collector.TurnDraft{}, false
	}
	occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = fallbackTime
	}
	model := ""
	if pf.HasModel {
		model = reconstructCodexModel(path, pf.ModelOffset, expectedFileID)
	}
	return collector.TurnDraft{
		Role:           resolved,
		Model:          model,
		Content:        text,
		NativeSeedHint: pf.Foreign,
		OccurredAt:     occurredAt,
	}, true
}

// codexApplyStopCoord overwrites scan's final checkpoint coordinates when Codex
// fences before the end of the scan (e.g. active-turn proof overflow) so the
// fenced record remains unconsumed and will be revisited on a future poll.
// When a resumable resolution probe is still advancing through no-ops toward
// a boundary or EOF, More remains true so Engine.Sync continues making bounded
// progress across passes without advancing the acknowledged byte offset.
func codexApplyStopCoord(delta *collector.ParseDelta, stop *codexCheckpointCoord) {
	if stop == nil {
		return
	}
	delta.NextOffset = stop.offsetEnd
	delta.PrefixSHA256 = stop.prefixSHA
	delta.TailSHA256 = stop.tailSHA
	delta.More = stop.probeMore
}

// codexFindBoundaryInSlice searches records[startIdx:] for the first record
// that switches to a distinct turnKey (closing the current turn). Returns the
// boundary record's EndOffset, digests, and true if found.
func codexFindBoundaryInSlice(
	records []collector.Record,
	startIdx int,
	turnKey string,
	turnSeq int,
) (boundaryOffset int64, prefixSHA, tailSHA string, simSeq int, found bool) {
	simSeq = turnSeq
	for i := startIdx; i < len(records); i++ {
		object, ok := decodeObject(records[i].Line)
		if !ok {
			continue
		}
		if nextKey, changed := codexNextTurnKey(object, turnKey, &simSeq); changed && nextKey != turnKey {
			return records[i].EndOffset, records[i].PrefixSHA256, records[i].TailSHA256, simSeq, true
		}
	}
	return 0, "", "", simSeq, false
}

// codexSamePageAvailableCanonicals counts canonical response_item messages
// strictly inside records[startIdx:] belonging to turnKey (stopping at any
// distinct turn boundary), minus any already-outstanding proof
// (PublishedEvents + PendingQueue) so each canonical in this page is paired
// strictly one-to-one without ever relying on records past the persisted cursor.
func codexSamePageAvailableCanonicals(
	records []collector.Record,
	startIdx int,
	turnKey string,
	turnSeq int,
	messages *messageLedger,
	matchedOverflow map[string]int,
) map[string]int {
	outstanding := make(map[string]int)
	if messages != nil {
		if messages.PublishedTurnKey == turnKey {
			for k, cnt := range messages.PublishedEvents {
				if cnt > 0 {
					outstanding[k] += cnt
				}
			}
		}
		for _, pf := range messages.PendingQueue {
			if pf.TurnKey == turnKey {
				outstanding[pf.Key]++
			}
		}
	}
	for k, cnt := range matchedOverflow {
		if cnt > 0 {
			outstanding[k] += cnt
		}
	}
	available := make(map[string]int)
	simSeq := turnSeq
	for i := startIdx; i < len(records); i++ {
		object, ok := decodeObject(records[i].Line)
		if !ok {
			continue
		}
		if nextKey, changed := codexNextTurnKey(object, turnKey, &simSeq); changed && nextKey != turnKey {
			break
		}
		if pairKey, ok := codexCanonicalMirrorKey(object, turnKey); ok {
			if outstanding[pairKey] > 0 {
				outstanding[pairKey]--
			} else {
				available[pairKey]++
			}
		}
	}
	return available
}

// codexResolveFenceClosure checks whether the fenced turn is closed by a
// verified distinct turn boundary ahead, or advances a resumable read-only
// probe by ONE bounded page without moving the acknowledged cursor or
// speculatively consuming any event past the commit point.
//
// Returns:
//   - closed=true: a verified boundary was confirmed for this exact file state
//     and stored in messages.Resolution (caller may drain the closed turn with
//     exact 1-to-1 pairing in bounded passes).
//   - closed=false, probeMore=true: the probe advanced by one bounded page
//     through non-boundary records and more bytes remain in the file; caller
//     fences at lastCoord with More=true so the next Engine pass resumes from
//     messages.Resolution.ScanOffset.
//   - closed=false, probeMore=false: the probe reached EOF without finding a
//     distinct turn boundary (genuine live open turn still in progress).
func codexResolveFenceClosure(
	ctx context.Context,
	records []collector.Record,
	startIdx int,
	turnKey string,
	turnSeq int,
	messages *messageLedger,
	path string,
	expectedFileID string,
	hasMorePages bool,
	scanCoord codexCheckpointCoord,
) (closed bool, probeMore bool) {
	// 1. Check whether a previously discovered closed boundary is still valid
	//    against the live file (verified by fileID + offset + head/tail hashes).
	if messages.hasClosedResolution(turnKey, expectedFileID, scanCoord.offsetEnd) && path != "" {
		probe := messages.Resolution
		valid, err := collector.VerifyFileWindow(
			path, expectedFileID,
			probe.BoundaryOffset, probe.BoundaryPrefix, probe.BoundaryTail,
		)
		if err == nil && valid {
			return true, false
		}
		messages.clearResolution()
	}

	// 2. Scan the remaining records of the current already-read scan page.
	if bOff, bPre, bTail, bSeq, found := codexFindBoundaryInSlice(records, startIdx, turnKey, turnSeq); found {
		messages.Resolution = &codexResolutionProbe{
			TurnKey:        turnKey,
			FileID:         expectedFileID,
			ScanOffset:     bOff,
			ScanPrefixSHA:  bPre,
			ScanTailSHA:    bTail,
			ScanTurnSeq:    bSeq,
			Closed:         true,
			BoundaryOffset: bOff,
			BoundaryPrefix: bPre,
			BoundaryTail:   bTail,
		}
		return true, false
	}

	// 3. No boundary in the current page. If we are already at EOF (or have no
	//    file path in synthetic unit tests), the turn is genuinely open.
	if !hasMorePages || path == "" || scanCoord.offsetEnd <= 0 {
		messages.clearResolution()
		return false, false
	}

	// 4. Advance ONE bounded probe page starting from either the saved verified
	//    resolution probe coordinate or the end of the current scan page.
	startOffset := scanCoord.offsetEnd
	startPrefix := scanCoord.prefixSHA
	startTail := scanCoord.tailSHA
	simSeq := turnSeq
	// Advance simSeq past the current scan page records we already inspected.
	for i := startIdx; i < len(records); i++ {
		if obj, ok := decodeObject(records[i].Line); ok {
			codexNextTurnKey(obj, turnKey, &simSeq)
		}
	}
	if rp := messages.Resolution; rp != nil && !rp.Closed &&
		rp.TurnKey == turnKey &&
		(expectedFileID == "" || rp.FileID == "" || rp.FileID == expectedFileID) &&
		rp.ScanOffset >= scanCoord.offsetEnd {
		startOffset = rp.ScanOffset
		startPrefix = rp.ScanPrefixSHA
		startTail = rp.ScanTailSHA
		simSeq = rp.ScanTurnSeq
	}

	foundBoundary := false
	probeSeq := simSeq
	res, err := collector.ProbeJSONLPage(
		ctx, path, expectedFileID,
		startOffset, startPrefix, startTail,
		func(rec collector.Record) bool {
			object, ok := decodeObject(rec.Line)
			if !ok {
				return true
			}
			if nextKey, changed := codexNextTurnKey(object, turnKey, &probeSeq); changed && nextKey != turnKey {
				foundBoundary = true
				return false
			}
			return true
		},
	)
	if err != nil {
		return false, false
	}
	if res.Rewritten {
		// File was truncated or rewritten ahead of the acknowledged cursor:
		// drop stale probe state and restart from scanCoord on next pass.
		messages.clearResolution()
		return false, hasMorePages
	}
	if foundBoundary {
		messages.Resolution = &codexResolutionProbe{
			TurnKey:        turnKey,
			FileID:         expectedFileID,
			ScanOffset:     res.NextOffset,
			ScanPrefixSHA:  res.PrefixSHA256,
			ScanTailSHA:    res.TailSHA256,
			ScanTurnSeq:    probeSeq,
			Closed:         true,
			BoundaryOffset: res.NextOffset,
			BoundaryPrefix: res.PrefixSHA256,
			BoundaryTail:   res.TailSHA256,
		}
		return true, false
	}
	messages.Resolution = &codexResolutionProbe{
		TurnKey:       turnKey,
		FileID:        expectedFileID,
		ScanOffset:    res.NextOffset,
		ScanPrefixSHA: res.PrefixSHA256,
		ScanTailSHA:   res.TailSHA256,
		ScanTurnSeq:   probeSeq,
		Closed:        false,
	}
	return false, res.More
}

// codexCollectClosedTurnCanonicals scans the verified closed-turn range
// [fromOffset, boundaryOffset) to count every canonical response_item message
// belonging to turnKey, minus any already-outstanding proof (PublishedEvents +
// PendingQueue), so draining a closed turn emits an overflow fallback event
// ONLY when no unmatched canonical mirror exists for it within the closed turn.
//
// This runs ONLY after the turn's distinct boundary has been verified in the
// current read generation, and NEVER advances the acknowledged cursor ahead of
// an unverified mirror: each emitted draft or skipped mirror is verified within
// the closed segment, or backed by reconstructible PendingQueue state if the
// closed segment spans multiple scan pages.
func codexClosedTurnAvailableCanonicals(
	ctx context.Context,
	records []collector.Record,
	startIdx int,
	turnKey string,
	turnSeq int,
	messages *messageLedger,
	matchedOverflow map[string]int,
	path string,
	expectedFileID string,
	scanCoord codexCheckpointCoord,
) (map[string]int, bool) {
	outstanding := make(map[string]int)
	if messages != nil {
		if messages.PublishedTurnKey == turnKey {
			for k, cnt := range messages.PublishedEvents {
				if cnt > 0 {
					outstanding[k] += cnt
				}
			}
		}
		for _, pf := range messages.PendingQueue {
			if pf.TurnKey == turnKey {
				outstanding[pf.Key]++
			}
		}
	}
	for k, cnt := range matchedOverflow {
		if cnt > 0 {
			outstanding[k] += cnt
		}
	}
	available := make(map[string]int)
	simSeq := turnSeq
	reachedBoundary := false
	visitObject := func(object jsonObject) bool {
		if nextKey, changed := codexNextTurnKey(object, turnKey, &simSeq); changed && nextKey != turnKey {
			reachedBoundary = true
			return false
		}
		if pairKey, ok := codexCanonicalMirrorKey(object, turnKey); ok {
			if outstanding[pairKey] > 0 {
				outstanding[pairKey]--
			} else {
				available[pairKey]++
			}
		}
		return true
	}
	for i := startIdx; i < len(records); i++ {
		object, ok := decodeObject(records[i].Line)
		if !ok {
			continue
		}
		if !visitObject(object) {
			return available, true
		}
	}
	if path == "" || scanCoord.offsetEnd <= 0 {
		return available, reachedBoundary
	}
	// Continue scanning bounded pages strictly up to the verified turn boundary.
	offset := scanCoord.offsetEnd
	prefix := scanCoord.prefixSHA
	tail := scanCoord.tailSHA
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		res, err := collector.ProbeJSONLPage(
			ctx, path, expectedFileID, offset, prefix, tail,
			func(rec collector.Record) bool {
				object, ok := decodeObject(rec.Line)
				if !ok {
					return true
				}
				return visitObject(object)
			},
		)
		if err != nil || res.Rewritten {
			return nil, false
		}
		if reachedBoundary {
			return available, true
		}
		if !res.More || res.NextOffset <= offset {
			return nil, false
		}
		offset = res.NextOffset
		prefix = res.PrefixSHA256
		tail = res.TailSHA256
	}
}

// codexNextTurnKey mirrors the Codex decoder's exact turn-key transition logic
// for turn_context and task_started so a repeated marker for the SAME turnKey
// is never misclassified as turn closure.
func codexNextTurnKey(object jsonObject, currentTurnKey string, turnSeq *int) (string, bool) {
	switch fieldString(object, "type") {
	case "turn_context":
		payload := nested(object, "payload")
		if tid := firstNonEmpty(fieldString(payload, "turn_id"), fieldString(payload, "id")); tid != "" {
			next := opaqueKey("turn", tid)
			return next, next != currentTurnKey
		}
		*turnSeq++
		next := opaqueKey("turnseq", itoa(*turnSeq))
		return next, next != currentTurnKey
	case "event_msg":
		payload := nested(object, "payload")
		if payload != nil && fieldString(payload, "type") == "task_started" && fieldString(payload, "turn_id") != "" {
			next := opaqueKey("turn", fieldString(payload, "turn_id"))
			return next, next != currentTurnKey
		}
	}
	return currentTurnKey, false
}

func codexCanonicalMirrorKey(object jsonObject, turnKey string) (string, bool) {
	if fieldString(object, "type") != "response_item" {
		return "", false
	}
	payload := nested(object, "payload")
	if payload == nil || fieldString(payload, "type") != "message" {
		return "", false
	}
	role := fieldString(payload, "role")
	if role != "user" && role != "assistant" {
		return "", false
	}
	text := contentText(fieldRaw(payload, "content"))
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	return codexMirrorKey(turnKey, role, text), true
}

var _ = json.RawMessage(nil)
