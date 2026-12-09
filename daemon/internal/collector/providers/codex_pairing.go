package providers

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// maxCodexFenceLookaheadRecords bounds cross-page read-ahead when resolving an
// overflow fence so a turn boundary beyond the initial 2,048-record scan page
// is still reachable without unbounded file scanning.
const maxCodexFenceLookaheadRecords = 65536

// codexContinuation persists ONLY bounded, opaque non-secret continuation
// state: hashed pending call keys + offsets, hashed own-session/turn markers,
// and byte offset of the last turn_context model record. Raw model names, tool
// names, targets, or message text are never persisted in continuation state.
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

type messageLedger struct {
	Values            map[string]messageCounter `json:"v,omitempty"`
	Order             []string                  `json:"o,omitempty"`
	PendingQueue      []pendingFallbackEvent    `json:"pf,omitempty"`
	PublishedTurnKey  string                    `json:"ptk,omitempty"`
	PublishedEvents   map[string]int            `json:"pe,omitempty"`
	OverflowFencedKey string                    `json:"ofk,omitempty"`
	ReservedOverflow  map[string]int            `json:"ro,omitempty"`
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
		clear(l.ReservedOverflow)
	}
}

func (l *messageLedger) addReservedOverflow(turnKey, key string) {
	if l == nil || key == "" {
		return
	}
	if l.ReservedOverflow == nil {
		l.ReservedOverflow = make(map[string]int, 4)
	}
	l.OverflowFencedKey = turnKey
	l.ReservedOverflow[key]++
}

// reservedOverflowCount returns the total count of reserved overflow events
// held for turnKey.
func (l *messageLedger) reservedOverflowCount(turnKey string) int {
	if l == nil || l.OverflowFencedKey != turnKey {
		return 0
	}
	total := 0
	for _, cnt := range l.ReservedOverflow {
		if cnt > 0 {
			total += cnt
		}
	}
	return total
}

func (l *messageLedger) consumeReservedOverflow(turnKey, key string) bool {
	if l == nil || key == "" || l.OverflowFencedKey != turnKey {
		return false
	}
	if l.ReservedOverflow[key] > 0 {
		l.ReservedOverflow[key]--
		if l.ReservedOverflow[key] == 0 {
			delete(l.ReservedOverflow, key)
		}
		return true
	}
	return false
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
	offsetEnd int64
	prefixSHA string
	tailSHA   string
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
func codexApplyStopCoord(delta *collector.ParseDelta, stop *codexCheckpointCoord) {
	if stop == nil {
		return
	}
	delta.NextOffset = stop.offsetEnd
	delta.PrefixSHA256 = stop.prefixSHA
	delta.TailSHA256 = stop.tailSHA
	delta.More = false
}

// codexFenceLookahead caches exact one-to-one canonical availability and turn
// closure for a fenced turn. Each canonical response_item ahead in the same
// turn is counted once, reduced by any already-outstanding proof (PendingQueue
// + PublishedEvents) for that pairKey, and consumed at most once via
// reserveCanonical so repeated overflow events never double-claim one mirror.
type codexFenceLookahead struct {
	turnKey            string
	availableCanonical map[string]int
	turnClosed         bool
}

func (l *codexFenceLookahead) reserveCanonical(pairKey string) bool {
	if l == nil || pairKey == "" {
		return false
	}
	if l.availableCanonical[pairKey] > 0 {
		l.availableCanonical[pairKey]--
		return true
	}
	return false
}

func buildCodexFenceLookahead(
	ctx context.Context,
	records []collector.Record,
	startIdx int,
	turnKey string,
	turnSeq int,
	messages *messageLedger,
	path string,
	expectedFileID string,
	hasMorePages bool,
	scanNextOffset int64,
) *codexFenceLookahead {
	state := &codexFenceLookahead{
		turnKey:            turnKey,
		availableCanonical: make(map[string]int),
	}
	// Track outstanding proof already held for this turn so canonical mirrors
	// that will cancel already-published or already-queued fallbacks are not
	// double-counted as available for new overflow events.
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
		if messages.OverflowFencedKey == turnKey {
			for k, cnt := range messages.ReservedOverflow {
				if cnt > 0 {
					outstanding[k] += cnt
				}
			}
		}
	}
	simSeq := turnSeq
	visitObject := func(object jsonObject) bool {
		if nextKey, changed := codexNextTurnKey(object, turnKey, &simSeq); changed && nextKey != turnKey {
			state.turnClosed = true
			return false
		}
		if pairKey, ok := codexCanonicalMirrorKey(object, turnKey); ok {
			if outstanding[pairKey] > 0 {
				outstanding[pairKey]--
			} else {
				state.availableCanonical[pairKey]++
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
			return state
		}
	}
	// If the current scan page reached its limit without closing the fenced
	// turn, perform bounded read-only lookahead across subsequent pages without
	// advancing the acknowledged cursor or emitting records past the fence.
	if hasMorePages && path != "" && scanNextOffset > 0 {
		_ = collector.LookaheadJSONL(
			ctx, path, expectedFileID, scanNextOffset, maxCodexFenceLookaheadRecords,
			func(rec collector.Record) bool {
				object, ok := decodeObject(rec.Line)
				if !ok {
					return true
				}
				return visitObject(object)
			},
		)
	}
	return state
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
