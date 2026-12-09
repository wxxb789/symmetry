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
	pending   bool // waiting for header newline before end marker is known
	tail      []byte
}

// withheldSpan is the bounded continuation state of a withheld candidate.
// It retains EVERY overlapping open detector simultaneously (exact credentials,
// PEM private key blocks, unified URI authority state, and token span) and
// resumes normal scanning only when ALL active detectors reach their proven
// boundaries.
type withheldSpan struct {
	conts     []credContinuation
	pems      []withheldPEM
	uriState  uriPhase
	openToken bool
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
		emitted, done := s.advanceWithheld()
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
					s.enterWithheld(chosen, rest)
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
				s.pending = s.pending[:copy(s.pending, rest[span:])]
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
		break
	}
	return out
}

func (s *StreamScrubber) enterWithheld(found candidate, rest []byte) {
	span := &withheldSpan{
		uriState:  found.uriState,
		openToken: found.openToken,
	}
	if len(found.conts) > 0 {
		span.conts = append([]credContinuation(nil), found.conts...)
	}
	for _, p := range found.openPEMs {
		if p.headerDone {
			marker := buildPEMEndMarker(p.label)
			keep := len(marker) - 1
			if keep > len(rest) {
				keep = len(rest)
			}
			span.pems = append(span.pems, withheldPEM{
				endMarker: marker,
				tail:      bytes.Clone(rest[len(rest)-keep:]),
			})
		} else {
			span.pems = append(span.pems, withheldPEM{pending: true})
		}
	}
	// Fallback in case a candidate was constructed without populating open fields.
	if !span.active() {
		switch found.kind {
		case kindPEM:
			if found.headerDone {
				marker := buildPEMEndMarker(found.label)
				keep := len(marker) - 1
				if keep > len(rest) {
					keep = len(rest)
				}
				span.pems = append(span.pems, withheldPEM{
					endMarker: marker,
					tail:      bytes.Clone(rest[len(rest)-keep:]),
				})
			} else {
				span.pems = append(span.pems, withheldPEM{pending: true})
			}
		case kindURI:
			span.uriState = uriPhaseAuthority
		case kindTeamCred:
			span.conts = append([]credContinuation(nil), found.conts...)
		default:
			span.openToken = true
		}
	}
	if span.active() {
		s.withheld = span
	} else {
		s.withheld = nil
	}
	s.pending = s.pending[:0]
}

func (w *withheldSpan) active() bool {
	return len(w.conts) > 0 || len(w.pems) > 0 || w.uriState != uriPhaseNone || w.openToken
}

// advanceWithheld consumes bytes byte-by-byte across ALL still-open detectors
// in s.withheld and reports whether normal scanning may resume. A byte is
// consumed as part of the withheld span whenever ANY active detector still
// accepts it; normal scanning resumes ONLY after every active detector has
// reached its own proven boundary.
func (s *StreamScrubber) advanceWithheld() ([]byte, bool) {
	w := s.withheld
	for len(s.pending) > 0 && w.active() {
		b := s.pending[0]
		consumed := false

		// 1. Exact credential continuations.
		if len(w.conts) > 0 {
			var matching []credContinuation
			completed := false
			for _, c := range w.conts {
				if c.offset < len(c.value) && c.value[c.offset] == b {
					if c.offset+1 == len(c.value) {
						completed = true
					} else {
						matching = append(matching, credContinuation{value: c.value, offset: c.offset + 1})
					}
				}
			}
			if len(matching) > 0 || completed {
				consumed = true
			}
			w.conts = matching
		}

		// 2. Open PEM private key blocks.
		if len(w.pems) > 0 {
			var nextPEMs []withheldPEM
			for _, p := range w.pems {
				if p.pending {
					consumed = true
					if b != '\n' {
						nextPEMs = append(nextPEMs, p)
					}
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
				nextPEMs = append(nextPEMs, p)
			}
			w.pems = nextPEMs
		}

		// 3. Unified URI authority state machine (same stepURIState as pre-overflow).
		if w.uriState != uriPhaseNone {
			nextPhase, done := stepURIState(w.uriState, b)
			if !done {
				consumed = true
			}
			w.uriState = nextPhase
		}

		// 4. Open generic token span.
		if w.openToken {
			if isSpanByte(b) {
				consumed = true
			} else {
				w.openToken = false
			}
		}

		if !consumed {
			// Every active detector terminated BEFORE b (i.e. b is a delimiter
			// or post-span byte). Leave b in s.pending so normal drain handles
			// it (preserving trailing delimiters and scanning any new secret).
			s.withheld = nil
			return nil, true
		}
		s.pending = s.pending[:copy(s.pending, s.pending[1:])]
		if !w.active() {
			s.withheld = nil
			return nil, true
		}
	}
	if !w.active() {
		s.withheld = nil
		return nil, true
	}
	return nil, false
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

// PendingBytes reports the currently held, uncommitted byte count.
func (s *StreamScrubber) PendingBytes() int {
	return len(s.pending)
}

// Total reports cumulative actions across feeds and flushes.
func (s *StreamScrubber) Total() ScrubStats {
	return s.total
}
