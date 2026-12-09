package scrubber

import "bytes"

// StreamScrubber redacts prose deltas while holding uncommitted candidate
// spans across arbitrary chunk boundaries. A candidate that exceeds
// MaxStreamCandidateBytes or is unresolved when the stream ends is withheld,
// never emitted raw.
type StreamScrubber struct {
	registry *Registry
	pending  []byte
	withheld *withheldSpan
	retained *credentialSet
	source   *credentialSet
	total    ScrubStats
}

// withheldPEM tracks one still-open PEM block continuation in withheld mode.
type withheldPEM struct {
	endMarker []byte
	pending   bool   // waiting for "-----BEGIN <LABEL>-----" to complete
	hdrBuf    []byte // bounded partial header bytes while pending
	tail      []byte
}

// withheldSpan is the bounded continuation state of a withheld candidate.
// It retains EVERY overlapping open detector simultaneously (exact credentials,
// PEM private key blocks, independent pre-'@'/post-'@' URI phases, token span,
// and bounded detector-start trackers for openers straddling the overflow
// boundary or beginning inside withheld bytes) and resumes normal scanning
// only when ALL active detectors reach their proven boundaries.
type withheldSpan struct {
	conts       []credContinuation
	pems        []withheldPEM
	pemOverflow bool // fail-closed: too many distinct open PEM trackers; stay withheld until flush/reset
	uriMask     uriPhaseMask
	openToken   bool
	// uriSchemeHeld is set fail-closed when provisional probing hits its
	// bounded buffer cap while a valid URI scheme run is still open; it keeps
	// consuming scheme bytes until either "://" promotes into uriMaskAuthority
	// or a non-scheme byte disproves the URI without losing scheme state.
	uriSchemeHeld bool
	// Bounded start trackers advanced across overflow and every withheld byte:
	// pemPrefixMask bit i (0 <= i < len(pemBeginBytes)) is set when the last
	// (i+1) consumed bytes equal pemBeginBytes[:i+1].
	pemPrefixMask uint16
	// uriSchemeOpen is true when the immediately preceding byte ended a valid
	// ASCII URI scheme ([A-Za-z][A-Za-z0-9+.-]*). uriSepMatched tracks partial
	// "://" progress (0, 1 for ":", 2 for ":/") immediately after a valid scheme.
	uriSchemeOpen bool
	uriSepMatched uint8
	// starterStates tracks active partial matches for each literalStarter.
	starterStates []withheldStarter
	// probeBuf buffers bytes provisionally examined while !active() (testing
	// whether a trailing partial opener promotes into an active detector). If
	// the tentative opener is disproven, probeBuf is returned to s.pending for
	// normal scanning so non-secret bytes are never dropped.
	probeBuf []byte
}

// maxWithheldPEMTrackers caps distinct open PEM trackers retained in withheld
// mode so pathological input with many unclosed PEM headers cannot grow memory
// or per-byte work without bound. Exceeding this cap transitions fail-closed
// into pemOverflow (staying withheld until flush/reset).
const maxWithheldPEMTrackers = 16

// withheldStarter tracks one in-progress literalStarter match inside withheld bytes.
type withheldStarter struct {
	idx    uint8
	offset uint8
}

// NewStreamScrubber returns a streaming prose scrubber and pins the registry's
// active credential snapshot at creation so a rotation before the first Feed
// cannot retire an in-flight producer's secret. registry may be nil.
func NewStreamScrubber(registry *Registry) *StreamScrubber {
	initial := registry.snapshot()
	return &StreamScrubber{
		registry: registry,
		retained: initial,
		source:   initial,
	}
}

// Feed consumes one arbitrary chunk and returns only bytes that are safe to
// emit now. Candidate tails stay buffered until resolved or withheld.
func (s *StreamScrubber) Feed(chunk []byte) ([]byte, ScrubStats) {
	var stats ScrubStats
	if len(chunk) > 0 {
		s.pending = append(s.pending, chunk...)
	}
	credentials := s.credentials()
	var out []byte
	if s.withheld != nil {
		emitted, done := s.advanceWithheld(credentials)
		out = append(out, emitted...)
		if !done {
			s.total.Add(stats)
			return out, stats
		}
	}
	out = append(out, s.drain(credentials, false, &stats)...)
	s.total.Add(stats)
	return out, stats
}

// FlushIncomplete withholds any unresolved trailing span. Use it when a
// producer intentionally ends a stream mid-span.
func (s *StreamScrubber) FlushIncomplete() ([]byte, ScrubStats) {
	return s.flush()
}

// FlushOnShutdown withholds any unresolved trailing span so a daemon restart
// cannot emit a partially resolved credential.
func (s *StreamScrubber) FlushOnShutdown() ([]byte, ScrubStats) {
	return s.flush()
}

func (s *StreamScrubber) flush() ([]byte, ScrubStats) {
	var stats ScrubStats
	if s.withheld != nil {
		if s.withheld.active() {
			// Active withheld detector (including pemOverflow) never reached
			// its boundary before stream end: discard remaining pending bytes.
			s.withheld = nil
			s.pending = s.pending[:0]
			s.total.Add(stats)
			return nil, stats
		}
		if len(s.withheld.probeBuf) > 0 {
			s.restoreProbe(s.withheld.probeBuf, s.pending)
		}
	}
	s.withheld = nil
	out := s.drain(s.credentials(), true, &stats)
	if len(s.pending) > 0 {
		out = append(out, WithheldSpanPlaceholder...)
		stats.WithheldSpans++
		s.pending = s.pending[:0]
	}
	s.total.Add(stats)
	return out, stats
}

// drain commits every resolved span. Unresolved bytes stay in pending.
func (s *StreamScrubber) drain(credentials *credentialSet, final bool, stats *ScrubStats) []byte {
	mode := scanStream
	if final {
		mode = scanFlush
	}
	var out []byte
	for len(s.pending) > 0 {
		chosen, ok := resolveNextSpan(s.pending, mode, credentials)
		if ok {
			out = append(out, s.pending[:chosen.start]...)
			rest := s.pending[chosen.start:]
			span := chosen.end - chosen.start
			if span <= 0 || span > len(rest) {
				span = len(rest)
			}
			if chosen.open {
				if !final && len(rest) <= MaxStreamCandidateBytes {
					s.pending = s.pending[:copy(s.pending, rest)]
					break
				}
				out = append(out, WithheldSpanPlaceholder...)
				stats.WithheldSpans++
				if !final {
					s.enterWithheld(chosen, rest, nil)
					if s.withheld == nil {
						continue
					}
				} else {
					s.pending = s.pending[:0]
				}
				break
			}
			if span > MaxStreamCandidateBytes {
				out = append(out, WithheldSpanPlaceholder...)
				stats.WithheldSpans++
				if !final {
					s.enterWithheld(chosen, rest[:span], rest[span:])
					if s.withheld != nil {
						emitted, done := s.advanceWithheld(credentials)
						out = append(out, emitted...)
						if !done {
							break
						}
					}
				} else {
					s.pending = s.pending[:copy(s.pending, rest[span:])]
				}
				continue
			}
			out = append(out, redactionPlaceholder(chosen.kind)...)
			stats.RedactedCount++
			s.pending = s.pending[:copy(s.pending, rest[span:])]
			continue
		}
		hold := suffixHold(s.pending)
		if final {
			hold = 0
		}
		if emit := len(s.pending) - hold; emit > 0 {
			out = append(out, s.pending[:emit]...)
			s.pending = s.pending[:copy(s.pending, s.pending[emit:])]
		}
		if !final && len(s.pending) > MaxStreamCandidateBytes {
			// A trailing partial opener (e.g. a valid letter-led URI scheme
			// run exceeding MaxStreamCandidateBytes before "://" arrives)
			// overflowed the candidate bound. Withhold it and carry its opener
			// state into withheld mode instead of dropping or buffering
			// unboundedly.
			out = append(out, WithheldSpanPlaceholder...)
			stats.WithheldSpans++
			s.enterWithheld(candidate{kind: kindURI}, s.pending, nil)
			if s.withheld != nil && (s.withheld.uriSchemeOpen || s.withheld.uriSepMatched != 0) {
				s.withheld.uriSchemeHeld = true
			}
			break
		}
		break
	}
	return out
}

// enterWithheld unifies the withheld boundary transition for both open
// oversized spans and closed oversized spans: it preserves all active open
// detectors (when found.open) AND seeds bounded partial detector-start state
// from the consumed span so partial PEM openers, URI schemes, and literal
// starters straddling the boundary are never dropped. Any remaining bytes
// after the committed span are retained in s.pending.
func (s *StreamScrubber) enterWithheld(found candidate, consumed, remaining []byte) {
	span := &withheldSpan{
		uriMask:   found.uriMask | phaseToMask(found.uriState),
		openToken: found.openToken,
	}
	if len(found.conts) > 0 {
		span.conts = append([]credContinuation(nil), found.conts...)
	}
	appendPEM := func(label []byte, headerDone bool, partialHdr []byte, bodyStart int) {
		if headerDone {
			marker := buildPEMEndMarker(label)
			relStart := bodyStart - found.start
			if relStart < 0 {
				relStart = 0
			}
			if relStart > len(consumed) {
				relStart = len(consumed)
			}
			postHeader := consumed[relStart:]
			keep := len(marker) - 1
			if keep > len(postHeader) {
				keep = len(postHeader)
			}
			span.addResolvedPEM(marker, bytes.Clone(postHeader[len(postHeader)-keep:]))
			return
		}
		hdr := partialHdr
		if len(hdr) > maxPendingPEMHeaderBytes {
			hdr = hdr[:maxPendingPEMHeaderBytes]
		}
		span.addPendingPEM(hdr)
	}
	for _, p := range found.openPEMs {
		appendPEM(p.label, p.headerDone, p.partialHdr, p.bodyStart)
	}
	// Fallback in case a candidate was constructed without populating open fields.
	if found.open && !span.active() {
		switch found.kind {
		case kindPEM:
			appendPEM(found.label, found.headerDone, found.partialHdr, found.bodyStart)
		case kindURI:
			span.uriMask = uriMaskAuthority
		case kindTeamCred:
			span.conts = append([]credContinuation(nil), found.conts...)
		default:
			span.openToken = true
		}
	}
	span.seedStartTrackers(consumed)
	if span.stillTracking() {
		s.withheld = span
	} else {
		s.withheld = nil
	}
	if len(remaining) > 0 {
		s.pending = s.pending[:copy(s.pending, remaining)]
	} else {
		s.pending = s.pending[:0]
	}
}

// seedStartTrackers initializes bounded detector-start state from the tail of
// rest at the overflow boundary so a proper prefix of "-----BEGIN" (or a URI
// scheme/"://" or literal starter) straddling overflow promotes seamlessly when
// the next chunk arrives.
func (w *withheldSpan) seedStartTrackers(rest []byte) {
	// 1. Seed all proper prefixes of "-----BEGIN" ending at len(rest).
	maxLen := len(pemBeginBytes) - 1
	if maxLen > len(rest) {
		maxLen = len(rest)
	}
	for l := 1; l <= maxLen; l++ {
		if bytes.Equal(rest[len(rest)-l:], pemBeginBytes[:l]) {
			w.pemPrefixMask |= 1 << uint(l-1)
		}
	}
	// 2. Seed URI scheme + partial "://" ending at len(rest).
	// Derive scheme viability from the full contiguous trailing scheme run
	// in rest (not just a 32-byte suffix) so a valid letter-led scheme ending
	// in a long run of digits/+/./- never loses its opener state across overflow.
	sepLen := suffixPrefix(rest, uriSchemeSep)
	schemeEnd := len(rest) - sepLen
	schemeStart := schemeEnd
	for schemeStart > 0 && isSchemeByte(rest[schemeStart-1]) {
		schemeStart--
	}
	if schemeStart < schemeEnd && isASCIILetter(rest[schemeStart]) {
		if sepLen > 0 {
			w.uriSepMatched = uint8(sepLen)
		} else {
			w.uriSchemeOpen = true
		}
	}
	// 3. Seed literal starter prefixes ending at len(rest).
	for idx, starter := range literalStarters {
		limit := len(starter.sets) - 1
		if limit > len(rest) {
			limit = len(rest)
		}
		for l := 1; l <= limit; l++ {
			matched := true
			for off := range l {
				if bytes.IndexByte(starter.sets[off], rest[len(rest)-l+off]) < 0 {
					matched = false
					break
				}
			}
			if matched {
				w.starterStates = append(w.starterStates, withheldStarter{idx: uint8(idx), offset: uint8(l)})
			}
		}
	}
}

// advanceStartTrackers advances bounded opener trackers over one byte already
// consumed inside withheld mode, promoting any newly completed opener (PEM
// "-----BEGIN", URI "scheme://", literal starter, or exact credential prefix)
// into active withheld detectors.
func (w *withheldSpan) advanceStartTrackers(b byte, credentials *credentialSet, uriAlreadyStepped bool) {
	// 1. Exact credential starters beginning at b.
	if credentials != nil {
		for _, valueIndex := range credentials.starts[b] {
			value := credentials.values[valueIndex]
			if len(value) > 1 {
				w.addCredContinuation(credContinuation{value: value, offset: 1})
			}
		}
	}

	// 2. PEM "-----BEGIN" opener tracker (handles overlapping dashes like "------BEGIN").
	w.stepPEMPrefix(b, true)

	// 3. URI scheme + "://" opener tracker. Skip when step 5 already advanced
	// stepURIOpener for this byte in advanceWithheld.
	if !uriAlreadyStepped {
		w.stepURIOpener(b, true)
	}

	// 4. Literal starters (e.g. sk-ant-, ghp_, AKIA, eyJ, sig=).
	w.stepLiteralStarters(b, true)
}

// stepURIOpener advances the URI "scheme://" opener tracker by b. When
// allowNewStart is false, only an already-open scheme or partial "://" can
// advance; returns true iff an existing URI opener progressed or completed.
func (w *withheldSpan) stepURIOpener(b byte, allowNewStart bool) bool {
	switch w.uriSepMatched {
	case 1:
		if b == '/' {
			w.uriSepMatched = 2
			w.uriSchemeOpen = false
			return true
		}
		w.uriSepMatched = 0
		w.uriSchemeOpen = allowNewStart && isASCIILetter(b)
		return false
	case 2:
		if b == '/' {
			w.uriMask |= uriMaskAuthority
			w.uriSepMatched = 0
			w.uriSchemeOpen = false
			return true
		}
		w.uriSepMatched = 0
		w.uriSchemeOpen = allowNewStart && isASCIILetter(b)
		return false
	default:
		if w.uriSchemeOpen {
			if b == ':' {
				w.uriSepMatched = 1
				w.uriSchemeOpen = false
				return true
			}
			if isSchemeByte(b) {
				return true
			}
			w.uriSchemeOpen = allowNewStart && isASCIILetter(b)
			return false
		}
		if allowNewStart && isASCIILetter(b) {
			w.uriSchemeOpen = true
		}
		return false
	}
}

// stepLiteralStarters advances active literal-starter prefix matches by b.
func (w *withheldSpan) stepLiteralStarters(b byte, allowNewStart bool) bool {
	extended := false
	if len(w.starterStates) > 0 {
		writeIdx := 0
		for i := range w.starterStates {
			st := w.starterStates[i]
			sets := literalStarters[st.idx].sets
			if int(st.offset) < len(sets) && bytes.IndexByte(sets[st.offset], b) >= 0 {
				extended = true
				if int(st.offset)+1 == len(sets) {
					w.openToken = true
				} else {
					st.offset++
					w.starterStates[writeIdx] = st
					writeIdx++
				}
			}
		}
		w.starterStates = w.starterStates[:writeIdx]
	}
	if allowNewStart {
		for idx, starter := range literalStarters {
			if bytes.IndexByte(starter.sets[0], b) >= 0 {
				if len(starter.sets) == 1 {
					w.openToken = true
				} else {
					w.addStarterState(uint8(idx), 1)
				}
			}
		}
	}
	return extended
}

func (w *withheldSpan) addPendingPEM(hdr []byte) {
	if w.pemOverflow {
		return
	}
	for _, existing := range w.pems {
		if existing.pending && bytes.Equal(existing.hdrBuf, hdr) {
			return
		}
	}
	if len(w.pems) >= maxWithheldPEMTrackers {
		w.pemOverflow = true
		w.pems = nil
		return
	}
	w.pems = append(w.pems, withheldPEM{
		pending: true,
		hdrBuf:  bytes.Clone(hdr),
	})
}

func (w *withheldSpan) addResolvedPEM(endMarker, tail []byte) {
	if w.pemOverflow {
		return
	}
	for i := range w.pems {
		if !w.pems[i].pending && bytes.Equal(w.pems[i].endMarker, endMarker) {
			if len(tail) < len(w.pems[i].tail) {
				w.pems[i].tail = tail
			}
			return
		}
	}
	if len(w.pems) >= maxWithheldPEMTrackers {
		w.pemOverflow = true
		w.pems = nil
		return
	}
	w.pems = append(w.pems, withheldPEM{
		endMarker: endMarker,
		tail:      tail,
	})
}

// mergeWithheldPEM appends or coalesces p into dst[:writeIdx], returning the
// updated writeIdx. Equivalent resolved end-marker continuations (same
// endMarker) are coalesced to the newest post-header boundary (shortest
// eligible tail) so an older tracker's pre-header tail can never allow a fresh
// BEGIN header's closing dashes to satisfy END prematurely. Equivalent pending
// headers are coalesced by hdrBuf.
func mergeWithheldPEM(dst []withheldPEM, writeIdx int, p withheldPEM) int {
	if p.pending {
		for i := range writeIdx {
			if dst[i].pending && bytes.Equal(dst[i].hdrBuf, p.hdrBuf) {
				return writeIdx
			}
		}
		dst[writeIdx] = p
		return writeIdx + 1
	}
	for i := range writeIdx {
		if !dst[i].pending && bytes.Equal(dst[i].endMarker, p.endMarker) {
			if len(p.tail) < len(dst[i].tail) {
				dst[i].tail = p.tail
			}
			return writeIdx
		}
	}
	dst[writeIdx] = p
	return writeIdx + 1
}

func (w *withheldSpan) addCredContinuation(cand credContinuation) {
	for _, existing := range w.conts {
		if existing.offset == cand.offset && bytes.Equal(existing.value, cand.value) {
			return
		}
	}
	w.conts = append(w.conts, cand)
}

func (w *withheldSpan) addStarterState(idx, offset uint8) {
	for _, existing := range w.starterStates {
		if existing.idx == idx && existing.offset == offset {
			return
		}
	}
	w.starterStates = append(w.starterStates, withheldStarter{idx: idx, offset: offset})
}

// stepPEMPrefix advances pemPrefixMask by b. When allowNewStart is true, a new
// '-' prefix can also begin at b. Returns true if an existing prefix advanced
// or promoted to a pending PEM header.
func (w *withheldSpan) stepPEMPrefix(b byte, allowNewStart bool) bool {
	var nextPEM uint16
	extended := false
	for l := 1; l < len(pemBeginBytes); l++ {
		if w.pemPrefixMask&(1<<uint(l-1)) == 0 {
			continue
		}
		if pemBeginBytes[l] == b {
			extended = true
			if l+1 == len(pemBeginBytes) {
				w.addPendingPEM(pemBeginBytes)
			} else {
				nextPEM |= 1 << uint(l)
			}
		}
	}
	if (allowNewStart || extended) && b == pemBeginBytes[0] {
		nextPEM |= 1
	}
	w.pemPrefixMask = nextPEM
	return extended
}

func (w *withheldSpan) active() bool {
	return w.pemOverflow || len(w.conts) > 0 || len(w.pems) > 0 || w.uriMask != 0 || w.openToken || w.uriSchemeHeld
}

func (w *withheldSpan) stillTracking() bool {
	return w.active() || w.pemPrefixMask != 0 || w.uriSchemeOpen || w.uriSepMatched != 0 || len(w.starterStates) > 0
}

// absorbPromotedProbe records any secondary detector starts that began inside
// the provisionally buffered probe bytes (plus the promoting byte b) once a
// tentative opener promotes into an active withheld detector.
func (w *withheldSpan) absorbPromotedProbe(b byte, credentials *credentialSet) {
	promoted := append(w.probeBuf, b)
	preserveURIOpen := w.uriSchemeOpen || w.uriSchemeHeld
	preserveURISep := w.uriSepMatched
	if credentials != nil {
		for i, pb := range promoted {
			rem := promoted[i:]
			for _, valueIndex := range credentials.starts[pb] {
				value := credentials.values[valueIndex]
				if len(rem) < len(value) && bytes.Equal(rem, value[:len(rem)]) {
					w.addCredContinuation(credContinuation{value: value, offset: len(rem)})
				}
			}
		}
	}
	w.seedStartTrackers(promoted)
	if preserveURIOpen && w.uriSepMatched == 0 {
		w.uriSchemeOpen = true
	}
	if preserveURISep > w.uriSepMatched {
		w.uriSepMatched = preserveURISep
	}
	w.probeBuf = w.probeBuf[:0]
}

// restoreProbe prepends any provisionally probed bytes back onto rem in
// s.pending so non-matching bytes are scanned normally when exiting withheld.
func (s *StreamScrubber) restoreProbe(probe, rem []byte) {
	if len(probe) == 0 {
		if len(rem) == 0 {
			s.pending = s.pending[:0]
		} else {
			s.pending = s.pending[:copy(s.pending, rem)]
		}
		return
	}
	restored := make([]byte, len(probe)+len(rem))
	copy(restored, probe)
	copy(restored[len(probe):], rem)
	s.pending = restored
}

// advanceWithheld consumes bytes across ALL still-open detectors in s.withheld
// using an index scan and compacts s.pending at most once per call (O(n) per
// chunk instead of O(n^2)). A byte is consumed as part of the withheld span
// whenever ANY active detector still accepts it; normal scanning resumes ONLY
// after every active detector has reached its own proven boundary.
func (s *StreamScrubber) advanceWithheld(credentials *credentialSet) ([]byte, bool) {
	w := s.withheld
	if w.pemOverflow {
		s.pending = s.pending[:0]
		return nil, false
	}
	pos := 0
	for pos < len(s.pending) && w.stillTracking() {
		if w.pemOverflow {
			s.pending = s.pending[:0]
			return nil, false
		}
		b := s.pending[pos]
		consumed := false

		// 1. Exact credential continuations (compacted in place).
		if len(w.conts) > 0 {
			writeIdx := 0
			completed := false
			for i := range w.conts {
				c := w.conts[i]
				if c.offset < len(c.value) && c.value[c.offset] == b {
					if c.offset+1 == len(c.value) {
						completed = true
					} else {
						c.offset++
						w.conts[writeIdx] = c
						writeIdx++
					}
				}
			}
			if writeIdx > 0 || completed {
				consumed = true
			}
			w.conts = w.conts[:writeIdx]
		}

		// 2. Open PEM private key blocks (compacted in place).
		if len(w.pems) > 0 {
			writeIdx := 0
			for i := range w.pems {
				p := w.pems[i]
				if p.pending {
					if b == '\r' || b == '\n' {
						// Header line ended before closing "-----": not a valid
						// PEM private key header. Do not consume the newline as
						// PEM unless another detector still consumes it.
						continue
					}
					if len(p.hdrBuf) >= maxPendingPEMHeaderBytes {
						continue
					}
					p.hdrBuf = append(p.hdrBuf, b)
					consumed = true
					if label, closed, ok := resolvePendingPEMHeader(p.hdrBuf); closed {
						if !ok {
							// Closing "-----" completed a non-private-key PEM
							// header (e.g. CERTIFICATE): drop this pending PEM.
							continue
						}
						p.pending = false
						p.hdrBuf = nil
						p.endMarker = buildPEMEndMarker(label)
						p.tail = nil
					}
					writeIdx = mergeWithheldPEM(w.pems, writeIdx, p)
					continue
				}
				consumed = true
				p.tail = append(p.tail, b)
				if bytes.HasSuffix(p.tail, p.endMarker) {
					continue
				}
				if maxKeep := len(p.endMarker) - 1; len(p.tail) > maxKeep {
					p.tail = append(p.tail[:0], p.tail[len(p.tail)-maxKeep:]...)
				}
				writeIdx = mergeWithheldPEM(w.pems, writeIdx, p)
			}
			w.pems = w.pems[:writeIdx]
		}

		// 3. Independent pre-'@' and post-'@' URI phases (same stepURIState as pre-overflow).
		if w.uriMask != 0 {
			var nextMask uriPhaseMask
			if w.uriMask&uriMaskAuthority != 0 {
				nextPhase, done := stepURIState(uriPhaseAuthority, b)
				if !done {
					consumed = true
					nextMask |= phaseToMask(nextPhase)
				}
			}
			if w.uriMask&uriMaskPostAt != 0 {
				nextPhase, done := stepURIState(uriPhasePostAt, b)
				if !done {
					consumed = true
					nextMask |= phaseToMask(nextPhase)
				}
			}
			w.uriMask = nextMask
		}

		// 4. Open generic token span.
		if w.openToken {
			if isSpanByte(b) {
				consumed = true
			} else {
				w.openToken = false
			}
		}

		// 5. Fail-closed held long URI scheme run: consume scheme / "://"
		// bytes in withheld mode so bounded probing never drops a viable
		// long letter-led URI scheme back to normal scanning.
		uriStepped := false
		if w.uriSchemeHeld {
			if w.uriSchemeOpen || w.uriSepMatched != 0 {
				if w.stepURIOpener(b, false) {
					consumed = true
					uriStepped = true
					if w.uriMask != 0 {
						w.uriSchemeHeld = false
					}
				} else {
					w.uriSchemeHeld = false
				}
			} else {
				w.uriSchemeHeld = false
			}
		}

		if !consumed {
			// Every active detector terminated BEFORE b (or we entered from a
			// closed oversized span carrying only partial opener prefixes).
			// Probe partial opener trackers (PEM "-----BEGIN", URI scheme/"://",
			// literal starters) without discarding bytes permanently until one
			// promotes into an active detector.
			extended := false
			if w.pemPrefixMask != 0 && w.stepPEMPrefix(b, false) {
				extended = true
			}
			if (w.uriSchemeOpen || w.uriSepMatched != 0) && w.stepURIOpener(b, false) {
				extended = true
			}
			if len(w.starterStates) > 0 && w.stepLiteralStarters(b, false) {
				extended = true
			}
			if w.active() {
				w.absorbPromotedProbe(b, credentials)
				pos++
				continue
			}
			if extended {
				if len(w.probeBuf) >= MaxStreamCandidateBytes {
					// Candidate-bound overflow while a valid URI scheme run is
					// still open: fail closed by committing the probed bytes
					// into withheld mode and holding the viable scheme state so
					// a >MaxStreamCandidateBytes tail cannot drop uriSchemeOpen.
					if w.uriSchemeOpen || w.uriSepMatched != 0 {
						w.uriSchemeHeld = true
						w.absorbPromotedProbe(b, credentials)
						pos++
						continue
					}
				}
				w.probeBuf = append(w.probeBuf, b)
				pos++
				continue
			}
			s.restoreProbe(w.probeBuf, s.pending[pos:])
			s.withheld = nil
			return nil, true
		}
		// Advance bounded opener trackers over this consumed withheld byte so
		// any new detector (e.g. a split "-----BEGIN" across overflow or a new
		// PEM/URI/exact-credential opener starting inside withheld bytes)
		// promotes into active continuation state before exiting withheld mode.
		w.advanceStartTrackers(b, credentials, uriStepped)
		pos++
		if !w.stillTracking() {
			if pos > 0 {
				s.pending = s.pending[:copy(s.pending, s.pending[pos:])]
			}
			s.withheld = nil
			return nil, true
		}
	}
	if pos > 0 {
		s.pending = s.pending[:copy(s.pending, s.pending[pos:])]
	}
	if !w.stillTracking() {
		s.restoreProbe(w.probeBuf, s.pending)
		s.withheld = nil
		return nil, true
	}
	return nil, false
}

// resolvePendingPEMHeader checks whether a buffered partial PEM header now
// completes a "-----BEGIN <LABEL>-----" header. It returns closed=true once
// closing dashes are observed (or the prefix cannot be a PEM begin header),
// with ok=true only when the label is a valid PRIVATE KEY label.
func resolvePendingPEMHeader(hdr []byte) (label []byte, closed bool, ok bool) {
	if !bytes.HasPrefix(hdr, pemBeginBytes) {
		return nil, true, false
	}
	headerStart := len(pemBeginBytes)
	if headerStart >= len(hdr) {
		return nil, false, false
	}
	if hdr[headerStart] != ' ' {
		return nil, true, false
	}
	headerStart++
	closeOffset := bytes.Index(hdr[headerStart:], pemDashBytes)
	if closeOffset < 0 {
		return nil, false, false
	}
	cand := hdr[headerStart : headerStart+closeOffset]
	if !bytes.Contains(cand, pemPrivateKey) || len(cand) > maxPEMLabelBytes || !validPEMLabel(cand) {
		return nil, true, false
	}
	return bytes.Clone(cand), true, true
}

// credentials returns the snapshot this stream may match: the active registry
// values plus every value it has already observed, so an atomic registry
// replacement cannot drop an in-flight credential.
func (s *StreamScrubber) credentials() *credentialSet {
	current := s.registry.snapshot()
	if s.retained != nil && s.source == current {
		return s.retained
	}
	s.retained = mergeCredentialSets(s.retained, current)
	s.source = current
	return s.retained
}

// Reset discards buffered bytes and cumulative counters.
func (s *StreamScrubber) Reset() {
	initial := s.registry.snapshot()
	s.pending = s.pending[:0]
	s.withheld = nil
	s.retained = initial
	s.source = initial
	s.total = ScrubStats{}
}

// PendingBytes reports the currently held, uncommitted byte count, including
// provisional probe bytes retained while checking a tentative opener.
func (s *StreamScrubber) PendingBytes() int {
	total := len(s.pending)
	if s.withheld != nil {
		total += len(s.withheld.probeBuf)
	}
	return total
}

// Total reports cumulative actions across feeds and flushes.
func (s *StreamScrubber) Total() ScrubStats {
	return s.total
}
