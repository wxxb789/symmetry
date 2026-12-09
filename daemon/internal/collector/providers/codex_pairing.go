package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

const (
	// codexInitialTurnKey is the explicit non-empty identity assigned to the
	// implicit turn before the first turn_context or task_started marker.
	// Using a real non-empty key guarantees empty-string sentinels can never
	// collide with an active turn key (P2-R10d).
	codexInitialTurnKey = "__initial__"

	// codexClosedDrainMaxBatch bounds the number of turns emitted in a single
	// closed-turn drain pass (B1 canonicals or B2 fallback chunks) so every
	// pass stays strictly within wire batch caps and O(chunk) memory.
	codexClosedDrainMaxBatch = 100

	// codexClosedDrainChunkCap bounds the number of distinct event keys held in
	// memory during a single B2 block-nested-loop fallback scan (P2-R10b).
	codexClosedDrainChunkCap = 256
)

// codexContinuation persists ONLY bounded, opaque non-secret continuation
// state: hashed pending call keys + offsets, hashed own-session/turn markers,
// byte offset of the last turn_context model record, and resumable probe/drain
// coordinates when a turn overflows the 512-entry proof cap. Raw model names,
// tool names, targets, or message text are never persisted.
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
// used while a fenced turn is searching ahead for a distinct turn-key boundary.
// ModTimeUnixNano binds the probe to an exact file generation so any middle
// rewrite (even equal-length rewrites outside the head/tail windows) forces
// probe invalidation and restart from the fence.
type codexResolutionProbe struct {
	TurnKey         string `json:"tk,omitempty"`
	FileID          string `json:"fid,omitempty"`
	FenceOffset     int64  `json:"fo,omitempty"`
	ScanOffset      int64  `json:"so,omitempty"`
	ScanPrefixSHA   string `json:"sp,omitempty"`
	ScanTailSHA     string `json:"st,omitempty"`
	ScanTurnSeq     int    `json:"sts,omitempty"`
	ModTimeUnixNano int64  `json:"mt,omitempty"`
	HasClosedTurn   bool   `json:"cl,omitempty"`
}

const (
	codexDrainPhaseCanonicals = "b1"
	codexDrainPhaseFallbacks  = "b2"
)

// codexClosedTurnDrain tracks bounded two-phase draining of an overflowed
// closed turn strictly within [FenceOffset, BoundaryOffset). RangeSHA256
// authenticates [FenceOffset, BoundaryEndOff) so any truncation or rewrite
// before BoundaryOffset invalidates the drain before advancing past FenceOffset.
type codexClosedTurnDrain struct {
	TurnKey           string         `json:"tk,omitempty"`
	FileID            string         `json:"fid,omitempty"`
	FenceOffset       int64          `json:"fo,omitempty"`
	FencePrefixSHA    string         `json:"fp,omitempty"`
	FenceTailSHA      string         `json:"ft,omitempty"`
	BoundaryOffset    int64          `json:"bo,omitempty"`
	BoundaryPrefix    string         `json:"bp,omitempty"`
	BoundaryTail      string         `json:"bt,omitempty"`
	BoundaryEndOff    int64          `json:"beo,omitempty"`
	BoundaryEndPrefix string         `json:"bep,omitempty"`
	BoundaryEndTail   string         `json:"bet,omitempty"`
	BoundaryTurnKey   string         `json:"btk,omitempty"`
	BoundaryTurnSeq   int            `json:"bts,omitempty"`
	BoundaryModelOff  int64          `json:"bmo,omitempty"`
	BoundaryHasModel  bool           `json:"bhm,omitempty"`
	BoundaryTimeNano  int64          `json:"btn,omitempty"`
	RangeSHA256       string         `json:"rsha,omitempty"`
	ModTimeUnixNano   int64          `json:"mt,omitempty"`
	Phase             string         `json:"ph,omitempty"`
	SubOffset         int64          `json:"so,omitempty"`
	SubPrefixSHA      string         `json:"sp,omitempty"`
	SubTailSHA        string         `json:"st,omitempty"`
	LastTimeUnixNano  int64          `json:"lt,omitempty"`
	ModelOffset       int64          `json:"mo,omitempty"`
	HasModelOffset    bool           `json:"hm,omitempty"`
	Foreign           bool           `json:"f,omitempty"`
	OwnSessionKey     string         `json:"os,omitempty"`
	FenceLastTimeNano int64          `json:"flt,omitempty"`
	FenceModelOffset  int64          `json:"fmo,omitempty"`
	FenceHasModel     bool           `json:"fhm,omitempty"`
	FenceForeign      bool           `json:"ff,omitempty"`
	FenceOwnSession   string         `json:"fos,omitempty"`
	PreFenceProofs    map[string]int `json:"pfp,omitempty"`
}

type messageLedger struct {
	Values            map[string]messageCounter `json:"v,omitempty"`
	Order             []string                  `json:"o,omitempty"`
	PendingQueue      []pendingFallbackEvent    `json:"pf,omitempty"`
	PublishedTurnKey  string                    `json:"ptk,omitempty"`
	PublishedEvents   map[string]int            `json:"pe,omitempty"`
	OverflowFencedKey string                    `json:"ofk,omitempty"`
	Resolution        *codexResolutionProbe     `json:"rp,omitempty"`
	ClosedDrain       *codexClosedTurnDrain     `json:"cd,omitempty"`
}

func normalizeCodexTurnKey(turnKey string) string {
	if turnKey == "" {
		return codexInitialTurnKey
	}
	return turnKey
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
	turnKey = normalizeCodexTurnKey(turnKey)
	total := 0
	if l.PublishedTurnKey == turnKey {
		for _, cnt := range l.PublishedEvents {
			if cnt > 0 {
				total += cnt
			}
		}
	}
	for _, pf := range l.PendingQueue {
		if normalizeCodexTurnKey(pf.TurnKey) == turnKey {
			total++
		}
	}
	return total
}

func (l *messageLedger) isOverflowFenced(turnKey string) bool {
	if l == nil {
		return false
	}
	turnKey = normalizeCodexTurnKey(turnKey)
	return l.OverflowFencedKey != "" && l.OverflowFencedKey == turnKey
}

func (l *messageLedger) releaseFenceIfUnderCap(turnKey string) {
	if l == nil || !l.isOverflowFenced(turnKey) {
		return
	}
	if l.activeTurnProofCount(turnKey) < maxMessageLedger {
		l.OverflowFencedKey = ""
	}
}

// consumePending removes the earliest queued fallback event matching key
// (FIFO one-to-one across both current-page and cross-page entries).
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

// addEventCredit records one fallback event_msg published for an active turn.
func (l *messageLedger) addEventCredit(turnKey, key string) {
	if l == nil || key == "" {
		return
	}
	turnKey = normalizeCodexTurnKey(turnKey)
	if l.PublishedEvents == nil {
		l.PublishedEvents = make(map[string]int, 16)
	}
	if l.PublishedTurnKey != turnKey {
		clear(l.PublishedEvents)
		l.PublishedTurnKey = turnKey
	}
	l.PublishedEvents[key]++
}

// resetActiveTurnPublished clears active-turn published fallback credits,
// overflow fence, probe, and closed drain once Codex advances to a distinct turn.
func (l *messageLedger) resetActiveTurnPublished(newTurnKey string) {
	if l == nil {
		return
	}
	newTurnKey = normalizeCodexTurnKey(newTurnKey)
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
	if l.ClosedDrain != nil && l.ClosedDrain.TurnKey != newTurnKey {
		l.ClosedDrain = nil
	}
}

func (l *messageLedger) clearResolution() {
	if l != nil {
		l.Resolution = nil
	}
}

func (l *messageLedger) clearClosedDrain() {
	if l != nil {
		l.ClosedDrain = nil
	}
}

// consumeEventCredit consumes one published-fallback Event credit one-to-one.
func (l *messageLedger) consumeEventCredit(turnKey, key string) bool {
	if l == nil || key == "" {
		return false
	}
	turnKey = normalizeCodexTurnKey(turnKey)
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

// enqueuePending pushes an unmatched event_msg onto PendingQueue up to
// maxMessageLedger total active-turn proofs (PublishedEvents + PendingQueue).
func (l *messageLedger) enqueuePending(ev pendingFallbackEvent) bool {
	ev.TurnKey = normalizeCodexTurnKey(ev.TurnKey)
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
	currentTurnKey = normalizeCodexTurnKey(currentTurnKey)
	if flushAll {
		flushed := l.PendingQueue
		l.PendingQueue = nil
		return flushed
	}
	var flushed []pendingFallbackEvent
	kept := l.PendingQueue[:0]
	for _, pf := range l.PendingQueue {
		if normalizeCodexTurnKey(pf.TurnKey) != currentTurnKey {
			flushed = append(flushed, pf)
		} else {
			kept = append(kept, pf)
		}
	}
	l.PendingQueue = kept
	return flushed
}

// snapshotPreFenceProofs copies PublishedEvents + PendingQueue counts for
// turnKey into a bounded map (total sum strictly <= maxMessageLedger).
func (l *messageLedger) snapshotPreFenceProofs(turnKey string) map[string]int {
	turnKey = normalizeCodexTurnKey(turnKey)
	proofs := make(map[string]int)
	if l == nil {
		return proofs
	}
	if l.PublishedTurnKey == turnKey {
		for k, cnt := range l.PublishedEvents {
			if cnt > 0 {
				proofs[k] += cnt
			}
		}
	}
	for _, pf := range l.PendingQueue {
		if normalizeCodexTurnKey(pf.TurnKey) == turnKey {
			proofs[pf.Key]++
		}
	}
	return proofs
}

// codexCheckpointCoord holds the verified file byte coordinate and parser-bound
// head/tail digests at a scan or record boundary.
type codexCheckpointCoord struct {
	offsetEnd int64
	prefixSHA string
	tailSHA   string
	probeMore bool
}

// flushCodexDeferred emits every deferred fallback in flushed at the exact
// verified boundary coordinate coord with per-item RecordContinuation snapshots.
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
	currentTurnKey = normalizeCodexTurnKey(currentTurnKey)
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
		if normalizeCodexTurnKey(pf.TurnKey) == currentTurnKey {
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

func codexMirrorKey(turnKey, role, text string) string {
	turnKey = normalizeCodexTurnKey(turnKey)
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

func codexApplyStopCoord(delta *collector.ParseDelta, stop *codexCheckpointCoord) {
	if stop == nil {
		return
	}
	delta.NextOffset = stop.offsetEnd
	delta.PrefixSHA256 = stop.prefixSHA
	delta.TailSHA256 = stop.tailSHA
	delta.More = stop.probeMore
}

type codexBoundaryHit struct {
	startOffset  int64
	endOffset    int64
	prevPrefix   string
	prevTail     string
	endPrefix    string
	endTail      string
	nextTurnKey  string
	nextTurnSeq  int
	modelOffset  int64
	hasModel     bool
	occurredAtNS int64
	modNano      int64
}

func codexExtractBoundaryHit(rec collector.Record, object jsonObject, prevPre, prevTail, nextKey string, nextSeq int) codexBoundaryHit {
	hit := codexBoundaryHit{
		startOffset: rec.Offset,
		endOffset:   rec.EndOffset,
		prevPrefix:  prevPre,
		prevTail:    prevTail,
		endPrefix:   rec.PrefixSHA256,
		endTail:     rec.TailSHA256,
		nextTurnKey: nextKey,
		nextTurnSeq: nextSeq,
	}
	if ts := timestampFromAny(fieldRaw(object, "timestamp")); !ts.IsZero() {
		hit.occurredAtNS = ts.UnixNano()
	}
	if fieldString(object, "type") == "turn_context" {
		if value := fieldString(nested(object, "payload"), "model"); value != "" {
			hit.modelOffset = rec.Offset
			hit.hasModel = true
		}
	}
	return hit
}

func codexFindBoundaryInSlice(
	records []collector.Record,
	startIdx int,
	fenceCoord codexCheckpointCoord,
	turnKey string,
	turnSeq int,
) (codexBoundaryHit, bool) {
	simSeq := turnSeq
	prevPrefix := fenceCoord.prefixSHA
	prevTail := fenceCoord.tailSHA
	for i := startIdx; i < len(records); i++ {
		rec := records[i]
		object, ok := decodeObject(rec.Line)
		if ok {
			if nextKey, changed := codexNextTurnKey(object, turnKey, &simSeq); changed && nextKey != turnKey {
				return codexExtractBoundaryHit(rec, object, prevPrefix, prevTail, nextKey, simSeq), true
			}
		}
		prevPrefix = rec.PrefixSHA256
		prevTail = rec.TailSHA256
	}
	return codexBoundaryHit{}, false
}

// codexAdvanceBoundaryProbe implements Phase A (resumable boundary probe):
// checks the current scan page first, then advances ONE bounded probe page
// across the file looking for a distinct turn-key boundary.
// Invariant (P2-R9e): saved probe progress carries exact file ModTimeUnixNano;
// any mtime change invalidates the probe and restarts cleanly from fenceCoord.
func codexAdvanceBoundaryProbe(
	ctx context.Context,
	records []collector.Record,
	startIdx int,
	fenceCoord codexCheckpointCoord,
	turnKey string,
	turnSeq int,
	messages *messageLedger,
	path string,
	expectedFileID string,
	hasMorePages bool,
	scanCoord codexCheckpointCoord,
) (hit codexBoundaryHit, closed bool, probeMore bool) {
	turnKey = normalizeCodexTurnKey(turnKey)

	// 1. Check the remaining records of the current already-read scan page.
	if foundHit, found := codexFindBoundaryInSlice(records, startIdx, fenceCoord, turnKey, turnSeq); found {
		messages.clearResolution()
		return foundHit, true, false
	}

	// 2. At EOF (or synthetic memory-only call), the turn is genuinely open.
	if !hasMorePages || path == "" || scanCoord.offsetEnd <= 0 {
		messages.clearResolution()
		return codexBoundaryHit{}, false, false
	}

	// 3. Determine resume coordinate: reuse saved probe ONLY if it matches
	//    (turnKey, fileID, fenceOffset) and its ModTimeUnixNano still matches.
	startOffset := scanCoord.offsetEnd
	startPrefix := scanCoord.prefixSHA
	startTail := scanCoord.tailSHA
	expectedModNano := int64(0)
	simSeq := turnSeq
	for i := startIdx; i < len(records); i++ {
		if obj, ok := decodeObject(records[i].Line); ok {
			codexNextTurnKey(obj, turnKey, &simSeq)
		}
	}
	reusedSaved := false
	if rp := messages.Resolution; rp != nil && !rp.HasClosedTurn &&
		rp.TurnKey == turnKey &&
		rp.FenceOffset == fenceCoord.offsetEnd &&
		(expectedFileID == "" || rp.FileID == "" || rp.FileID == expectedFileID) &&
		rp.ScanOffset >= scanCoord.offsetEnd {
		startOffset = rp.ScanOffset
		startPrefix = rp.ScanPrefixSHA
		startTail = rp.ScanTailSHA
		simSeq = rp.ScanTurnSeq
		expectedModNano = rp.ModTimeUnixNano
		reusedSaved = true
	}

	foundBoundary := false
	var foundHit codexBoundaryHit
	prevPre := startPrefix
	prevTail := startTail
	probeSeq := simSeq
	res, err := collector.ProbeJSONLPage(
		ctx, path, expectedFileID,
		startOffset, 0, startPrefix, startTail, expectedModNano,
		func(rec collector.Record) bool {
			object, ok := decodeObject(rec.Line)
			if ok {
				if nextKey, changed := codexNextTurnKey(object, turnKey, &probeSeq); changed && nextKey != turnKey {
					foundBoundary = true
					foundHit = codexExtractBoundaryHit(rec, object, prevPre, prevTail, nextKey, probeSeq)
					return false
				}
			}
			prevPre = rec.PrefixSHA256
			prevTail = rec.TailSHA256
			return true
		},
	)
	if err != nil {
		return codexBoundaryHit{}, false, false
	}
	if res.Rewritten {
		messages.clearResolution()
		if reusedSaved {
			return codexBoundaryHit{}, false, true
		}
		return codexBoundaryHit{}, false, hasMorePages
	}
	if foundBoundary {
		foundHit.modNano = res.ModTimeUnixNano
		messages.clearResolution()
		return foundHit, true, false
	}
	if !res.More {
		messages.clearResolution()
		return codexBoundaryHit{}, false, false
	}
	messages.Resolution = &codexResolutionProbe{
		TurnKey:         turnKey,
		FileID:          expectedFileID,
		FenceOffset:     fenceCoord.offsetEnd,
		ScanOffset:      res.NextOffset,
		ScanPrefixSHA:   res.PrefixSHA256,
		ScanTailSHA:     res.TailSHA256,
		ScanTurnSeq:     probeSeq,
		ModTimeUnixNano: res.ModTimeUnixNano,
		HasClosedTurn:   false,
	}
	return codexBoundaryHit{}, false, true
}

func codexNextTurnKey(object jsonObject, currentTurnKey string, turnSeq *int) (string, bool) {
	currentTurnKey = normalizeCodexTurnKey(currentTurnKey)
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

func codexEventMirrorKey(object jsonObject, turnKey string) (pairKey, role, text string, ok bool) {
	if fieldString(object, "type") != "event_msg" {
		return "", "", "", false
	}
	payload := nested(object, "payload")
	if payload == nil {
		return "", "", "", false
	}
	switch fieldString(payload, "type") {
	case "user_message":
		role = "user"
	case "agent_message":
		role = "assistant"
	default:
		return "", "", "", false
	}
	text = fieldString(payload, "message")
	if strings.TrimSpace(text) == "" {
		text = contentText(fieldRaw(payload, "content"))
	}
	if strings.TrimSpace(text) == "" {
		return "", "", "", false
	}
	return codexMirrorKey(turnKey, role, text), role, text, true
}

var _ = json.RawMessage(nil)
