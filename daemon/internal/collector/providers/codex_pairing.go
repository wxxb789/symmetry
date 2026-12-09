package providers

import (
	"errors"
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

	// codexClosedDrainB2ChunkEvents bounds the number of event_msg records
	// collected into one B2 counting chunk (<= 256 distinct keys); emitted
	// fallbacks still cap strictly at codexClosedDrainMaxBatch (100) per pass.
	codexClosedDrainB2ChunkEvents = 256

	// codexDrainPollMaxRecords and codexDrainPollMaxBytes bound total scan
	// work performed in ONE ParseIncremental call across boundary probing,
	// content verification, B1 scanning, and B2 chunk scans (P2-R10b).
	codexDrainPollMaxRecords = 2048
	codexDrainPollMaxBytes   = 2 << 20

	// codexDrainPollRecordCap bounds total records scanned across B1+B2 in one
	// closed-turn drain poll (P2-R10b). Set to 2049 so a 1-event + 2048-noop
	// closed turn finishes B1 in 1 poll while still strictly bounding work.
	codexDrainPollRecordCap = 2049
)

// codexContinuation persists ONLY bounded, opaque non-secret continuation
// state: hashed pending call keys + offsets, hashed own-session/turn markers,
// byte offset of the last turn_context model record, and resumable probe/drain
// coordinates when a turn overflows the 512-entry proof cap. Raw model names,
// tool names, targets, or message text are never persisted.
const (
	codexStagedMaxString = 256
)

type codexPendingDep struct {
	Kind         string `json:"k,omitempty"` // "model", "meta", "tool"
	Offset       int64  `json:"o,omitempty"`
	CallKey      string `json:"ck,omitempty"`
	RecordSHA256 string `json:"h,omitempty"`
}

// codexStagedMeta holds the bounded non-transcript metadata result resolved
// from ONE explicitly yielded PendingDep (model string, git.branch string, or
// tool call summary). Never persists raw transcript message text; cleared on
// the immediately following poll once consumed.
type codexStagedMeta struct {
	Kind         string                 `json:"k,omitempty"` // "model", "meta", "tool"
	Offset       int64                  `json:"o,omitempty"`
	CallKey      string                 `json:"ck,omitempty"`
	RecordSHA256 string                 `json:"h,omitempty"`
	Model        string                 `json:"m,omitempty"`
	GitBranch    string                 `json:"gb,omitempty"`
	ToolName     string                 `json:"tn,omitempty"`
	ToolClass    collector.ToolClass    `json:"tc,omitempty"`
	ToolTargets  []collector.ToolTarget `json:"tt,omitempty"`
	ToolOverflow bool                   `json:"to,omitempty"`
}

type codexContinuation struct {
	Tools               *toolLedger    `json:"t,omitempty"`
	OwnSessionKey       string         `json:"os,omitempty"`
	Foreign             bool           `json:"f,omitempty"`
	ModelOffset         int64          `json:"mo,omitempty"`
	HasModelOffset      bool           `json:"hm,omitempty"`
	TurnKey             string         `json:"tk,omitempty"`
	TurnSeq             int            `json:"ts,omitempty"`
	LastConsumedTimeNS  int64          `json:"lct,omitempty"`
	HasLastConsumedTime bool           `json:"hlct,omitempty"`
	Messages            *messageLedger `json:"m,omitempty"`
	// PendingDep names the exact single metadata dependency ("model", "meta",
	// or "tool") whose read yielded on budget so the next fresh poll resolves
	// ONLY that dependency before spending budget on the oversized operation
	// (P1-R18b, P2-R18d, P2-R18e).
	PendingDep *codexPendingDep `json:"pd,omitempty"`
	// StagedMeta holds the bounded resolved metadata from a previous PendingDep
	// poll when resolving that dependency left insufficient budget for the
	// oversized operation in the same poll (cleared immediately on use).
	StagedMeta *codexStagedMeta `json:"sm,omitempty"`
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

// codexResolutionProbe stores a content-verified, resumable read-only scan
// coordinate used while a fenced turn searches ahead for a distinct turn-key
// boundary. It NEVER trusts mtime as content proof (P2-R9e): each resumed poll
// verifies [FenceOffset, ScanOffset) against ChunkSHAs inside the single
// shared per-poll budget before advancing past ScanOffset.
type codexResolutionProbe struct {
	TurnKey       string   `json:"tk,omitempty"`
	FileID        string   `json:"fid,omitempty"`
	FenceOffset   int64    `json:"fo,omitempty"`
	ScanOffset    int64    `json:"so,omitempty"`
	ScanPrefixSHA string   `json:"sp,omitempty"`
	ScanTailSHA   string   `json:"st,omitempty"`
	ScanTurnSeq   int      `json:"sts,omitempty"`
	ChunkEnds     []int64  `json:"ce,omitempty"`
	ChunkSHAs     []string `json:"cs,omitempty"`
	// Immediate-pair tracking across pages (P2-R11a): true while every record
	// seen after the overflow event(X) in [FenceOffset, ScanOffset) has been
	// a non-boundary, non-event, non-meta/compaction no-op (or same-turn
	// turn_context). Allows cross-page pairing with matching canonical(X)
	// without requiring a distinct next turn!
	PairEligible bool   `json:"pe,omitempty"`
	PairEventKey string `json:"pek,omitempty"`
	PairModelOff int64  `json:"pmo,omitempty"`
	PairHasModel bool   `json:"phm,omitempty"`
	PairTimeNS   int64  `json:"ptm,omitempty"`
	PairHasTime  bool   `json:"pht,omitempty"`
	// VerifiedChunks tracks incremental multi-poll chunk verification progress
	// across [FenceOffset, ScanOffset) without starving on >2 MiB prefixes (P2-R15c).
	VerifiedChunks int `json:"vc,omitempty"`
	// PrefixNeedsReverify marks that [FenceOffset, ScanOffset) was NOT
	// verified on the last poll (skipped only to advance past a >2 MiB line).
	// No immediate-pair or boundary commit is allowed until [FenceOffset,
	// ScanOffset) is re-verified against ChunkSHAs (P1-R17a)!
	PrefixNeedsReverify bool `json:"pnr,omitempty"`
	// CandidateOffset / CandidateVerified / CandidateModelOff / CandidateTimeNS
	// separate speculative discovery of an oversized immediate-pair canonical
	// from authority to emit it (P1-R18a):
	//   1. Poll A (prefix skipped) discovers matching canonical at CandidateOffset,
	//      records CandidateOffset + CandidateEndOff + CandidateChunkSHA, and
	//      sets VerifiedChunks = 0 so Poll B re-verifies [FenceOffset, ScanOffset)
	//      against current content.
	//   2. Poll B verifies [FenceOffset, ScanOffset) completely (catching any
	//      in-place boundary mutation!) and marks CandidatePrefixVerified = true.
	//   3. Once verified, the candidate record at CandidateOffset is read and
	//      emitted ONLY after checking CandidateChunkSHA and verifying no
	//      intervening prefix mutation occurred!
	CandidateOffset         int64  `json:"co,omitempty"`
	CandidateEndOff         int64  `json:"ceo,omitempty"`
	CandidatePrefixSHA      string `json:"cp,omitempty"`
	CandidateTailSHA        string `json:"ct,omitempty"`
	CandidateChunkSHA       string `json:"ccs,omitempty"`
	CandidateModelOff       int64  `json:"cmo,omitempty"`
	CandidateHasModel       bool   `json:"chm,omitempty"`
	CandidateTimeNS         int64  `json:"ctm,omitempty"`
	CandidateHasTime        bool   `json:"cht,omitempty"`
	CandidatePrefixVerified bool   `json:"cpv,omitempty"`
	// PendingBoundary preserves a boundary discovered on a poll that skipped
	// prefix verification (e.g. a >2 MiB boundary record) until
	// [FenceOffset, ScanOffset) is re-verified against current content
	// (P1-R18a / P2-R16d / P2-R17d).
	PendingBoundary *codexPendingBoundary `json:"pb,omitempty"`
}

type codexPendingBoundary struct {
	StartOffset    int64    `json:"so,omitempty"`
	EndOffset      int64    `json:"eo,omitempty"`
	PrevPrefix     string   `json:"pp,omitempty"`
	PrevTail       string   `json:"pt,omitempty"`
	EndPrefix      string   `json:"ep,omitempty"`
	EndTail        string   `json:"et,omitempty"`
	NextTurnKey    string   `json:"ntk,omitempty"`
	NextTurnSeq    int      `json:"nts,omitempty"`
	ModelOffset    int64    `json:"mo,omitempty"`
	HasModel       bool     `json:"hm,omitempty"`
	OccurredAtNS   int64    `json:"tm,omitempty"`
	HasTime        bool     `json:"ht,omitempty"`
	RangeChunkEnds []int64  `json:"rce,omitempty"`
	RangeChunkSHAs []string `json:"rcs,omitempty"`
}

const (
	codexDrainPhaseCanonicals = "b1"
	codexDrainPhaseFallbacks  = "b2"
)

// codexReliedRange records a content-authenticated byte range [StartOffset,
// EndOffset) whose stability was relied upon to publish B2 fallbacks (P2-R10c).
type codexReliedRange struct {
	FileID      string   `json:"fid,omitempty"`
	StartOffset int64    `json:"so,omitempty"`
	EndOffset   int64    `json:"eo,omitempty"`
	ChunkEnds   []int64  `json:"ce,omitempty"`
	ChunkSHAs   []string `json:"cs,omitempty"`
}

// codexDrainChunkProgress persists resumable B2 chunk counting state across
// polls when a single chunk scan hits the per-poll work budget (P2-R10b).
type codexDrainChunkProgress struct {
	ChunkStartOff  int64          `json:"cs,omitempty"`
	ChunkEndOff    int64          `json:"ce,omitempty"`
	ChunkEndPrefix string         `json:"cp,omitempty"`
	ChunkEndTail   string         `json:"ct,omitempty"`
	ChunkEndTimeNS int64          `json:"ctm,omitempty"`
	HasChunkEndTS  bool           `json:"cht,omitempty"`
	ChunkStopped   bool           `json:"cst,omitempty"`
	ChunkModelOff  int64          `json:"cmo,omitempty"`
	ChunkHasModel  bool           `json:"chm,omitempty"`
	ChunkForeign   bool           `json:"cf,omitempty"`
	ChunkOwnKey    string         `json:"cok,omitempty"`
	ChunkBaseOff   int64          `json:"cbo,omitempty"`
	ChunkBasePre   string         `json:"cbp,omitempty"`
	ChunkBaseTail  string         `json:"cbt,omitempty"`
	ChunkBaseTS    int64          `json:"cbts,omitempty"`
	ChunkBaseHasTS bool           `json:"cbht,omitempty"`
	ChunkBaseMod   int64          `json:"cbm,omitempty"`
	ChunkBaseHasM  bool           `json:"cbhm,omitempty"`
	ChunkBaseFor   bool           `json:"cbf,omitempty"`
	ChunkBaseOwn   string         `json:"cbo2,omitempty"`
	EventOffsets   []int64        `json:"eo,omitempty"`
	EventKeys      []string       `json:"ek,omitempty"`
	ScanOffset     int64          `json:"so,omitempty"`
	ScanPrefix     string         `json:"sp,omitempty"`
	ScanTail       string         `json:"st,omitempty"`
	PriorEventCnt  map[string]int `json:"pe,omitempty"`
	PostCanonCnt   map[string]int `json:"pc,omitempty"`
}

// codexB1AckProgress preserves verifiable B1 canonical ACK progress across
// suffix truncation after CanonDrainOffset (P1-R9b) AND preserves the original
// immutable PreFenceProofs snapshot (P1-R12a).
type codexB1AckProgress struct {
	TurnKey          string         `json:"tk,omitempty"`
	FileID           string         `json:"fid,omitempty"`
	FenceOffset      int64          `json:"fo,omitempty"`
	CanonDrainOffset int64          `json:"cdo,omitempty"`
	CanonPrefixSHA   string         `json:"cp,omitempty"`
	CanonTailSHA     string         `json:"ct,omitempty"`
	ChunkEnds        []int64        `json:"ce,omitempty"`
	ChunkSHAs        []string       `json:"cs,omitempty"`
	LastTimeNano     int64          `json:"lt,omitempty"`
	HasLastTime      bool           `json:"hlt,omitempty"`
	ModelOffset      int64          `json:"mo,omitempty"`
	HasModelOffset   bool           `json:"hm,omitempty"`
	Foreign          bool           `json:"f,omitempty"`
	OwnSessionKey    string         `json:"os,omitempty"`
	MetaOffset       int64          `json:"mto,omitempty"`
	HasMetaOffset    bool           `json:"hmt,omitempty"`
	PreFenceProofs   map[string]int `json:"pfp,omitempty"`
}

// codexClosedTurnDrain tracks bounded two-phase draining of an overflowed
// closed turn strictly within [FenceOffset, BoundaryOffset).
type codexClosedTurnDrain struct {
	TurnKey           string   `json:"tk,omitempty"`
	FileID            string   `json:"fid,omitempty"`
	FenceOffset       int64    `json:"fo,omitempty"`
	FencePrefixSHA    string   `json:"fp,omitempty"`
	FenceTailSHA      string   `json:"ft,omitempty"`
	BoundaryOffset    int64    `json:"bo,omitempty"`
	BoundaryPrefix    string   `json:"bp,omitempty"`
	BoundaryTail      string   `json:"bt,omitempty"`
	BoundaryEndOff    int64    `json:"beo,omitempty"`
	BoundaryEndPrefix string   `json:"bep,omitempty"`
	BoundaryEndTail   string   `json:"bet,omitempty"`
	BoundaryTurnKey   string   `json:"btk,omitempty"`
	BoundaryTurnSeq   int      `json:"bts,omitempty"`
	BoundaryModelOff  int64    `json:"bmo,omitempty"`
	BoundaryHasModel  bool     `json:"bhm,omitempty"`
	BoundaryTimeNano  int64    `json:"btn,omitempty"`
	BoundaryHasTime   bool     `json:"bht,omitempty"`
	RangeChunkEnds    []int64  `json:"rce,omitempty"`
	RangeChunkSHAs    []string `json:"rcs,omitempty"`
	Phase             string   `json:"ph,omitempty"`
	SubOffset         int64    `json:"so,omitempty"`
	SubPrefixSHA      string   `json:"sp,omitempty"`
	SubTailSHA        string   `json:"st,omitempty"`
	LastTimeUnixNano  int64    `json:"lt,omitempty"`
	HasLastTime       bool     `json:"hlt,omitempty"`
	ModelOffset       int64    `json:"mo,omitempty"`
	HasModelOffset    bool     `json:"hm,omitempty"`
	Foreign           bool     `json:"f,omitempty"`
	OwnSessionKey     string   `json:"os,omitempty"`
	MetaOffset        int64    `json:"mto,omitempty"`
	HasMetaOffset     bool     `json:"hmt,omitempty"`
	FenceLastTimeNano int64    `json:"flt,omitempty"`
	FenceHasLastTime  bool     `json:"fhlt,omitempty"`
	FenceModelOffset  int64    `json:"fmo,omitempty"`
	FenceHasModel     bool     `json:"fhm,omitempty"`
	FenceForeign      bool     `json:"ff,omitempty"`
	FenceOwnSession   string   `json:"fos,omitempty"`
	// LastConsumedTime tracks the latest nonzero timestamp observed on ANY
	// consumed record in [FenceOffset, BoundaryOffset), including unknown
	// top-level records, separately from emitted event timestamps (P2-R12c).
	LastConsumedTimeNS int64          `json:"lct,omitempty"`
	HasLastConsumedTS  bool           `json:"hlct,omitempty"`
	PreFenceProofs     map[string]int `json:"pfp,omitempty"`
	CanonDrainOffset   int64          `json:"cdo,omitempty"`
	CanonDrainPrefix   string         `json:"cdp,omitempty"`
	CanonDrainTail     string         `json:"cdt,omitempty"`
	CanonChunkEnds     []int64        `json:"cce,omitempty"`
	CanonChunkSHAs     []string       `json:"ccs,omitempty"`
	CanonAcked         bool           `json:"cak,omitempty"`
	// B1ProgressEnds/B1ProgressSHAs persist the running [FenceOffset, SubOffset)
	// proof when B1 yields mid-turn (e.g. after consuming an overflow event
	// before a 1.4 MiB canonical) so the next poll keeps an unbroken B1 prefix
	// proof without re-reading earlier records (P1-R14a, P2-R14d).
	B1ProgressEnds []int64  `json:"bpe,omitempty"`
	B1ProgressSHAs []string `json:"bps,omitempty"`
	B2Published    bool     `json:"b2p,omitempty"`
	// RangeInvalidated persists that [FenceOffset, BoundaryEndOff) already
	// failed verification while waiting for budget to verify the B1 ACK prefix
	// [FenceOffset, CanonDrainOffset) so the next poll does not starve
	// repeating the failed full-range check (P2-R14d).
	RangeInvalidated bool                     `json:"ri,omitempty"`
	Chunk            *codexDrainChunkProgress `json:"chk,omitempty"`
	// VerifiedRangeChunks tracks incremental multi-poll verification of
	// RangeChunkEnds for oversized (>2 MiB) turns so verification never
	// starves or opens a bonus 2 MiB page after exhausting budget (P2-R15b, P2-R15d).
	VerifiedRangeChunks int `json:"vrc,omitempty"`
	// VerifiedAckChunks tracks incremental multi-poll verification of
	// CanonChunkEnds when RangeInvalidated is true and the ACK prefix exceeds
	// one poll budget (P2-R15c).
	VerifiedAckChunks int `json:"vac,omitempty"`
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
	B1Ack             *codexB1AckProgress       `json:"b1a,omitempty"`
	ReliedRange       *codexReliedRange         `json:"rr,omitempty"`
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
	if l.B1Ack != nil && l.B1Ack.TurnKey != newTurnKey {
		l.B1Ack = nil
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

func (l *messageLedger) clearB1Ack() {
	if l != nil {
		l.B1Ack = nil
	}
}

func (l *messageLedger) clearReliedRange() {
	if l != nil {
		l.ReliedRange = nil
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
	sessionSnap *collector.CollectedSession,
	currentCont func() codexContinuation,
	drafts *[]collector.TurnDraft,
	budget *codexPollBudget,
) (hitBudget bool) {
	if len(flushed) == 0 {
		return false
	}
	currentTurnKey = normalizeCodexTurnKey(currentTurnKey)
	savedQueue := messages.PendingQueue
	for i, pf := range flushed {
		var draft collector.TurnDraft
		var ok bool
		var budYield bool
		if d, found := livePending[liveKey(pf)]; found {
			delete(livePending, liveKey(pf))
			draft, ok = d, true
		} else {
			draft, ok, budYield = reconstructCodexFallbackEvent(ref.Path, expectedFileID, pf, lastTime, budget)
		}
		if budYield {
			// P1-R17b: Retryable budget exhaustion MUST NOT discard queued
			// events! Re-queue flushed[i:] ahead of savedQueue so the next
			// fresh poll reconstructs and emits them intact.
			rest := flushed[i:]
			combined := make([]pendingFallbackEvent, 0, len(rest)+len(savedQueue))
			combined = append(combined, rest...)
			combined = append(combined, savedQueue...)
			messages.PendingQueue = combined
			return true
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
		if sessionSnap != nil {
			copied := *sessionSnap
			draft.RecordSession = &copied
		}
		draft.DeferredCheckpoint = true
		*drafts = append(*drafts, draft)
	}
	messages.PendingQueue = savedQueue
	return false
}

func codexMirrorKey(turnKey, role, text string) string {
	turnKey = normalizeCodexTurnKey(turnKey)
	return opaqueKey("codex_msg", turnKey+"\x00"+role+"\x00"+strings.TrimSpace(text))
}

func reconstructCodexModel(path string, offset int64, expectedFileID string, budget *codexPollBudget) string {
	m, _ := reconstructCodexModelBudgeted(path, offset, expectedFileID, budget)
	return m
}

func reconstructCodexModelBudgeted(path string, offset int64, expectedFileID string, budget *codexPollBudget) (string, bool) {
	return reconstructCodexModelMode(path, offset, expectedFileID, budget, false)
}

func reconstructCodexModelMode(path string, offset int64, expectedFileID string, budget *codexPollBudget, allowOversized bool) (string, bool) {
	if path == "" || offset < 0 {
		return "", false
	}
	if budget != nil && budget.modelCache != nil {
		if cached, ok := budget.modelCache[offset]; ok {
			return cached, false
		}
	}
	line, err := readRecordAtBudgetedMode(path, offset, expectedFileID, budget, allowOversized)
	if err != nil {
		if errors.Is(err, errReadRecordBudgetExhausted) {
			if budget != nil {
				budget.recordYieldDep(codexPendingDep{Kind: "model", Offset: offset})
			}
			return "", true
		}
		return "", false
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "turn_context" {
		return "", false
	}
	model := fieldString(nested(object, "payload"), "model")
	if budget != nil {
		if budget.modelCache == nil {
			budget.modelCache = make(map[int64]string, 4)
		}
		budget.modelCache[offset] = model
	}
	return model, false
}

func reconstructCodexFallbackEvent(
	path string,
	expectedFileID string,
	pf pendingFallbackEvent,
	fallbackTime time.Time,
	budget *codexPollBudget,
) (collector.TurnDraft, bool, bool) {
	if path == "" || pf.Offset < 0 || pf.RecordSHA256 == "" {
		return collector.TurnDraft{}, false, false
	}
	line, err := readRecordAtBudgeted(path, pf.Offset, expectedFileID, budget)
	if errors.Is(err, errReadRecordBudgetExhausted) {
		return collector.TurnDraft{}, false, true
	}
	if err != nil || lineSHA256(line) != pf.RecordSHA256 {
		return collector.TurnDraft{}, false, false
	}
	object, ok := decodeObject(line)
	if !ok || fieldString(object, "type") != "event_msg" {
		return collector.TurnDraft{}, false, false
	}
	payload := nested(object, "payload")
	if payload == nil {
		return collector.TurnDraft{}, false, false
	}
	evType := fieldString(payload, "type")
	role := "user"
	if evType == "agent_message" {
		role = "assistant"
	} else if evType != "user_message" {
		return collector.TurnDraft{}, false, false
	}
	text := fieldString(payload, "message")
	if strings.TrimSpace(text) == "" {
		text = contentText(fieldRaw(payload, "content"))
	}
	if strings.TrimSpace(text) == "" {
		return collector.TurnDraft{}, false, false
	}
	resolved, ok := roleOf(role)
	if !ok {
		return collector.TurnDraft{}, false, false
	}
	occurredAt := timestampFromAny(fieldRaw(object, "timestamp"))
	if occurredAt.IsZero() {
		occurredAt = fallbackTime
	}
	model := ""
	if pf.HasModel {
		m, hitBud := reconstructCodexModelBudgeted(path, pf.ModelOffset, expectedFileID, budget)
		if hitBud {
			return collector.TurnDraft{}, false, true
		}
		model = m
	}
	return collector.TurnDraft{
		Role:           resolved,
		Model:          model,
		Content:        text,
		NativeSeedHint: pf.Foreign,
		OccurredAt:     occurredAt,
	}, true, false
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
